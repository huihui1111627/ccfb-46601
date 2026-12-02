package rdb

import "sort"

// execUpsert 实现 INSERT ... ON CONFLICT。
// 关键保证：
//   - 全流程在表写锁内，两个会话同时插同一个不存在的键时被串行化，
//     最终只剩一行，两个会话都不报错（需求 4）；
//   - 多唯一索引下先检查“其他”唯一索引，目标之外的冲突照常报错（需求 6）；
//   - 同语句前面刚插入的行也在索引里，后续行撞上去一样走冲突分支（需求 3）。
func (db *DB) execUpsert(session string, s *InsertStmt, ec *eventCollector, dryRun bool, r *Result) error {
	t, ok := db.getTable(s.Table)
	if !ok {
		return rdbErr(CodeUndefinedTable, "表 %s 不存在", s.Table)
	}
	cc := s.Conflict
	var targetIX *Index
	if len(cc.TargetColumns) > 0 {
		ix := t.findIndexByColumns(cc.TargetColumns)
		if ix == nil {
			return rdbErr(CodeConflictTarget,
				"ON CONFLICT(%s) 指定的列上没有匹配的索引", joinNames(cc.TargetColumns))
		}
		if !ix.Unique {
			return rdbErr(CodeConflictTarget, "ON CONFLICT 的目标索引必须是唯一索引")
		}
		targetIX = ix
	}
	if cc.DoUpdate && targetIX == nil {
		return rdbErr(CodeConflictTarget, "DO UPDATE 必须显式指定冲突目标列，例如 ON CONFLICT(id)")
	}

	xLock(t, session, ec)
	defer t.mu.Unlock()

	tx := &txn{t: t}
	plan := &Plan{Kind: "UPSERT", Target: t.Name, Steps: []string{
		"对目标表加写锁（同键并发插入在此串行化）",
		"逐行构造候选行：先检查其他唯一索引，再检查冲突目标",
		"目标冲突且为 DO UPDATE 时按 WHERE 决定更新或跳过",
	}}
	var inserted, updated, skipped []int64

	for ri, raw := range s.Rows {
		assigned, err := buildAssigned(t, s.Columns, raw, &EvalEnv{})
		if err != nil {
			return err
		}
		candidate, err := t.buildRow(assigned, &EvalEnv{})
		if err != nil {
			return err
		}
		trace := RowTrace{
			SourceRowNum: ri + 1,
			SourceRow:    valueMap(t, candidate.Values),
			ClauseIndex:  -1,
		}

		// 第一步：目标索引冲突检测（DO NOTHING 且未指定目标时，退化为任一唯一索引）。
		var conflictIX *Index
		var conflictRowID int64
		if targetIX != nil {
			if id, hit := t.targetConflict(targetIX, candidate, -1); hit {
				conflictIX, conflictRowID = targetIX, id
			}
		} else {
			for _, ix := range t.uniqueIndexes() {
				if id, hit := t.targetConflict(ix, candidate, -1); hit {
					conflictIX, conflictRowID = ix, id
					break
				}
			}
		}

		// 第二步：其余唯一索引的冲突分两种：
		//   - 撞的就是目标冲突同一行 -> 这是同一行在多个索引上的自然现象，放行，走更新；
		//   - 撞的是别的行 -> 目标之外的冲突，照常报错（需求 6）。
		for _, ix := range t.uniqueIndexes() {
			if ix == targetIX {
				continue
			}
			other, hit := t.targetConflict(ix, candidate, -1)
			if !hit {
				continue
			}
			if conflictRowID != 0 && other == conflictRowID {
				continue
			}
			ec.add(session, EvConflict, t.Name,
				"非目标唯一索引冲突，语句回滚",
				map[string]any{"index": ix.Name, "existingRow": other, "sourceRowNum": ri + 1})
			tx.rollback()
			trace.Action = ActionError
			trace.Note = "在非目标唯一索引 " + ix.Name + " 上冲突"
			plan.Traces = append(plan.Traces, trace)
			r.Plan = plan
			return rdbErr(CodeUniqueViolation,
				"第 %d 行在唯一索引 %s 上与行 %d 冲突，但该索引不是 ON CONFLICT 指定的目标；整条语句失败且未留下任何修改",
				ri+1, ix.Name, other)
		}

		if conflictIX == nil {
			// 无冲突：普通插入。
			trace.Action = ActionInsert
			trace.TargetRowID = candidate.ID
			trace.After = valueMap(t, candidate.Values)
			plan.Traces = append(plan.Traces, trace)
			if dryRun {
				inserted = append(inserted, candidate.ID)
				continue
			}
			tx.insert(candidate)
			inserted = append(inserted, candidate.ID)
			ec.add(session, EvDecision, t.Name, "无冲突，执行插入",
				map[string]any{"sourceRowNum": ri + 1, "rowId": candidate.ID})
			continue
		}

		// 冲突路径。
		existing := t.Rows[conflictRowID]
		trace.Matched = true
		trace.MatchedRowID = conflictRowID
		trace.TargetRowID = conflictRowID
		trace.Before = valueMap(t, existing.Values)
		ec.add(session, EvConflict, t.Name, "检测到唯一键冲突",
			map[string]any{
				"sourceRowNum": ri + 1,
				"index":        conflictIX.Name,
				"existingRow":  conflictRowID,
				"doUpdate":     cc.DoUpdate,
			})

		if !cc.DoUpdate {
			trace.Action = ActionSkip
			trace.ClauseIndex = 0
			trace.Note = "DO NOTHING：保留已有行"
			trace.After = valueMap(t, existing.Values)
			plan.Traces = append(plan.Traces, trace)
			skipped = append(skipped, conflictRowID)
			ec.add(session, EvDecision, t.Name, "DO NOTHING，跳过本行",
				map[string]any{"sourceRowNum": ri + 1, "rowId": conflictRowID})
			continue
		}

		// DO UPDATE：SET 表达式可引用本次本想插入的值（EXCLUDED 伪表，需求 3）。
		env := upsertEnv(t, existing, candidate)
		if cc.Where != nil {
			ok, err := evalCondition(cc.Where, env)
			if err != nil {
				tx.rollback()
				return err
			}
			if !ok {
				trace.Action = ActionSkip
				trace.ClauseIndex = 0
				trace.Note = "DO UPDATE 的 WHERE 不成立，本次不更新"
				trace.After = valueMap(t, existing.Values)
				plan.Traces = append(plan.Traces, trace)
				skipped = append(skipped, conflictRowID)
				ec.add(session, EvDecision, t.Name, "UPDATE WHERE 不成立，跳过",
					map[string]any{"sourceRowNum": ri + 1, "rowId": conflictRowID})
				continue
			}
		}
		updatedRow, err := applySet(t, existing, cc.SetItems, env)
		if err != nil {
			tx.rollback()
			return err
		}
		// 更新后的行同样要过“其他唯一索引”，避免借更新绕过约束（需求 6）。
		if ixName, other, bad := t.uniqueConflict(updatedRow, existing.ID); bad {
			tx.rollback()
			ec.add(session, EvConflict, t.Name, "更新后撞上新的唯一索引，语句回滚",
				map[string]any{"index": ixName, "existingRow": other})
			return rdbErr(CodeUniqueViolation,
				"更新行 %d 后在唯一索引 %s 上与行 %d 冲突，整条语句失败且未留下任何修改",
				existing.ID, ixName, other)
		}
		trace.Action = ActionUpdate
		trace.ClauseIndex = 0
		trace.After = valueMap(t, updatedRow.Values)
		plan.Traces = append(plan.Traces, trace)
		if dryRun {
			updated = append(updated, conflictRowID)
			continue
		}
		tx.update(existing, updatedRow)
		updated = append(updated, conflictRowID)
		ec.add(session, EvDecision, t.Name, "冲突转更新",
			map[string]any{"sourceRowNum": ri + 1, "rowId": conflictRowID, "index": conflictIX.Name})
	}

	plan.InsertedIDs = dedupSorted(inserted)
	plan.UpdatedIDs = dedupSorted(updated)
	plan.SkippedIDs = dedupSorted(skipped)
	r.Plan = plan
	r.Affected = len(inserted) + len(updated)

	if len(s.Returning) > 0 && !dryRun {
		ret, err := collectReturning(t, s.Returning, tx, ActionConflict, nil)
		if err != nil {
			tx.rollback()
			return err
		}
		r.Columns = ret.cols
		r.Rows = ret.rows
	}
	return nil
}

// upsertEnv 构造更新表达式的求值环境：
//
//	EXCLUDED/别名 -> 本次想插入的值（优先级最高）；目标表名 -> 已有行。
//
// 未限定列先查 EXCLUDED 再查目标行，因此 SET c = c + 1 里的 c 取已有行，
// SET c = EXCLUDED.c 显式取插入值。
func upsertEnv(t *Table, existing, candidate *Row) *EvalEnv {
	return &EvalEnv{
		Rows: []NamedRow{
			{Name: t.Name, Cols: columnNames(t), Vals: existing.Values},
			{Name: "EXCLUDED", Cols: columnNames(t), Vals: candidate.Values},
		},
	}
}

// applySet 在旧行基础上应用 SET 列表，产生带新索引键的新行（旧行不动）。
func applySet(t *Table, old *Row, items []SetItem, env *EvalEnv) (*Row, error) {
	names := columnNames(t)
	newVals := make([]Value, len(old.Values))
	copy(newVals, old.Values)
	assigned := map[int]bool{}
	for _, it := range items {
		ci, ok := t.columnIndex(it.Column)
		if !ok {
			return nil, rdbErr(CodeUndefinedColumn, "表 %s 上没有列 %s", t.Name, it.Column)
		}
		v, err := evalExpr(it.Value, env)
		if err != nil {
			return nil, err
		}
		coerced, err := coerce(v, t.Columns[ci].Type, it.Column)
		if err != nil {
			return nil, err
		}
		if coerced.IsNull() && t.Columns[ci].NotNull {
			return nil, rdbErr(CodeNotNull, "列 %s 为 NOT NULL，不能更新成 NULL", it.Column)
		}
		newVals[ci] = coerced
		assigned[ci] = true
	}
	newRow := &Row{ID: old.ID, Values: newVals}
	newRow.indexKeys = t.computeIndexKeys(newRow)
	_ = names
	return newRow, nil
}

func dedupSorted(ids []int64) []int64 {
	if len(ids) == 0 {
		return ids
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := ids[:1]
	for _, id := range ids[1:] {
		if id != out[len(out)-1] {
			out = append(out, id)
		}
	}
	return out
}

func joinNames(names []string) string {
	out := ""
	for i, n := range names {
		if i > 0 {
			out += ","
		}
		out += n
	}
	return out
}
