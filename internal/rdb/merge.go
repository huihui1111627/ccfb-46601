package rdb

// merge.go 实现 SQL 风格的 MERGE 语句：
//
//	MERGE INTO target [AS t] USING source AS s(...) ON <条件>
//	WHEN [NOT] MATCHED [AND cond] THEN ...
//	WHEN NOT MATCHED BY SOURCE [AND cond] THEN ...
//
// 三条硬保证：
//  1. 同一目标行被多个来源行匹配 -> 基数违规，整语句回滚（需求 2）；
//  2. 来源在语句开始时一次性物化，来源里引用目标表也只看到旧快照（需求 7）；
//  3. 每类 WHEN 分支按书写顺序取第一个满足条件者（需求 1）。

// materializedSource 是物化后的来源：带统一的别名和列名。
type materializedSource struct {
	alias string
	cols  []string
	rows  [][]Value
}

func (db *DB) execMerge(session string, s *MergeStmt, ec *eventCollector, dryRun bool, r *Result) error {
	t, ok := db.getTable(s.Target)
	if !ok {
		return rdbErr(CodeUndefinedTable, "表 %s 不存在", s.Target)
	}
	targetAlias := s.TargetAlias
	if targetAlias == "" {
		targetAlias = t.Name
	}

	// ---- 步骤 1：全程持有写锁，在写锁内物化来源。
	// 必须先拿写锁再物化：否则读锁释放到写锁获取之间，其他会话可能已经改表，
	// 本语句会拿着陈旧快照做匹配和更新，覆盖他人修改（丢失更新）。
	xLock(t, session, ec)
	defer t.mu.Unlock()
	src, refsTarget, err := db.materializeSource(session, t, s.Source)
	if err != nil {
		return err
	}
	if refsTarget {
		ec.add(session, EvInfo, t.Name,
			"来源引用了目标表，已按语句开始时的快照计算完全部来源行后再统一修改", nil)
	}
	snapshot := t.snapshotRows()

	tx := &txn{t: t}

	plan := &Plan{
		Kind:   "MERGE",
		Target: t.Name,
		Steps: []string{
			"写锁内物化全部来源行（引用目标表时取语句开始快照）",
			"对每个目标行/来源行计算 ON 匹配关系，检查目标行是否被多个来源行匹配",
			"按书写顺序评估 WHEN 分支，取第一个满足条件者",
			"统一应用修改；任一步失败则按 undo 日志整语句回滚",
		},
	}

	// ---- 步骤 3：匹配。snapshot 是语句开始时的目标行快照 ----
	matches := make([][]int, len(snapshot)) // target row idx -> source row idx 列表
	sourceMatch := make([]int, len(src.rows))
	for i := range sourceMatch {
		sourceMatch[i] = -1
	}
	for si, srow := range src.rows {
		sEnv := &EvalEnv{Rows: []NamedRow{
			{Name: src.alias, Cols: src.cols, Vals: srow},
		}}
		for ti, trow := range snapshot {
			env := envWithTarget(t, targetAlias, trow, sEnv)
			hit, err := evalCondition(s.On, env)
			if err != nil {
				return err
			}
			if hit {
				matches[ti] = append(matches[ti], si)
				sourceMatch[si] = ti
			}
		}
	}

	// 基数检查：同一目标行被多个来源行匹配，直接报错，不做任何修改（需求 2）。
	for ti, sis := range matches {
		if len(sis) > 1 {
			ec.add(session, EvConflict, t.Name, "同一目标行被多个来源行匹配，基数违规，语句回滚",
				map[string]any{"targetRow": snapshot[ti].ID, "sourceRows": intSlicePlusOne(sis)})
			return rdbErr(CodeCardinality,
				"目标行 %d 同时被 %d 个来源行（%v）匹配；MERGE 不允许悄悄改两次，整条语句失败且未留下任何修改",
				snapshot[ti].ID, len(sis), intSlicePlusOne(sis))
		}
	}

	// 分支按类归类，保持书写顺序。
	var matchedClauses, notMatchedClauses, bySourceClauses []int
	for i, c := range s.Clauses {
		switch c.Kind {
		case "MATCHED":
			matchedClauses = append(matchedClauses, i)
		case "NOT_MATCHED":
			notMatchedClauses = append(notMatchedClauses, i)
		case "BY_SOURCE":
			bySourceClauses = append(bySourceClauses, i)
		}
	}

	traces := []RowTrace{}
	inserted, updated, deleted, skippedIDs := []int64{}, []int64{}, []int64{}, []int64{}
	// pending 记录本语句已插入、尚未提交的行，后续插入要与它们做唯一性检查。
	pending := []*Row{}
	// current 维护每个快照下标对应的“当前行”：更新会替换它，删除置 nil。
	// 分支条件和 SET 表达式都基于当前值，与同一语句内前序动作的结果可见这一语义一致。
	current := make([]*Row, len(snapshot))
	copy(current, snapshot)

	// ---- 步骤 4a：逐来源行决策（MATCHED / NOT MATCHED） ----
	for si, srow := range src.rows {
		tr := RowTrace{
			SourceRowNum: si + 1,
			SourceRow:    namedValueMap(src.cols, srow),
			ClauseIndex:  -1,
		}
		sEnv := &EvalEnv{Rows: []NamedRow{{Name: src.alias, Cols: src.cols, Vals: srow}}}
		if ti := sourceMatch[si]; ti >= 0 {
			trow := current[ti]
			tr.Matched, tr.MatchedRowID, tr.TargetRowID = true, trow.ID, trow.ID
			tr.Before = valueMap(t, snapshot[ti].Values)
			env := envWithTarget(t, targetAlias, trow, sEnv)
			idx, act, err := db.pickClause(s, matchedClauses, env, &tr, ec, session, t)
			if err != nil {
				tx.rollback()
				return err
			}
			tr.ClauseIndex = idx
			tr.Action = act
			if err := db.applyMatched(t, tx, s.Clauses, idx, act, trow, env, &tr, dryRun, &updated, &deleted, &skippedIDs, ec, session); err != nil {
				tx.rollback()
				return err
			}
			// 同步工作状态：更新后 current 指向新行，删除后置空。
			switch act {
			case ActionUpdate:
				if r := t.Rows[trow.ID]; r != nil {
					current[ti] = r
				}
			case ActionDelete:
				current[ti] = nil
			}
		} else {
			tr.Matched = false
			env := envWithTarget(t, targetAlias, nil, sEnv)
			idx, act, err := db.pickClause(s, notMatchedClauses, env, &tr, ec, session, t)
			if err != nil {
				tx.rollback()
				return err
			}
			tr.ClauseIndex = idx
			tr.Action = act
			if act == ActionInsert {
				if err := db.applyMergeInsert(t, tx, s.Clauses[idx], env, &tr, dryRun, &inserted, &pending, ec, session); err != nil {
					tx.rollback()
					return err
				}
			} else if act == ActionSkip {
				skippedIDs = append(skippedIDs, tr.TargetRowID)
			} else if act == ActionNone {
				tr.Note = "没有任何 WHEN NOT MATCHED 分支命中，来源行被忽略"
			}
		}
		traces = append(traces, tr)
	}

	// ---- 步骤 4b：目标有、来源没有的行，走 WHEN NOT MATCHED BY SOURCE ----
	for ti := range snapshot {
		if len(matches[ti]) > 0 {
			continue // 被来源匹配上的行不在 BY SOURCE 范围
		}
		trow := current[ti]
		if trow == nil {
			continue // 已在 4a 被删除
		}
		env := &EvalEnv{Rows: []NamedRow{{Name: targetAlias, Cols: columnNames(t), Vals: trow.Values}}}
		tr := RowTrace{
			SourceRowNum: 0, // 0 表示这是“目标有、来源没有”的行
			Matched:      false,
			MatchedRowID: trow.ID,
			TargetRowID:  trow.ID,
			Before:       valueMap(t, snapshot[ti].Values),
			SourceRow:    map[string]Value{"__by_source__": BoolValue(true)},
		}
		idx, act, err := db.pickClause(s, bySourceClauses, env, &tr, ec, session, t)
		if err != nil {
			tx.rollback()
			return err
		}
		tr.ClauseIndex = idx
		tr.Action = act
		switch act {
		case ActionUpdate:
			newRow, err := applySet(t, trow, s.Clauses[idx].SetItems, env)
			if err != nil {
				tx.rollback()
				return err
			}
			if ixName, other, bad := t.uniqueConflict(newRow, trow.ID); bad {
				tx.rollback()
				ec.add(session, EvConflict, t.Name, "BY SOURCE 更新撞唯一索引，语句回滚",
					map[string]any{"index": ixName, "existingRow": other})
				return rdbErr(CodeUniqueViolation,
					"更新行 %d 后在唯一索引 %s 上与行 %d 冲突，整条语句失败且未留下任何修改",
					trow.ID, ixName, other)
			}
			tr.After = valueMap(t, newRow.Values)
			if !dryRun {
				tx.update(trow, newRow)
			}
			current[ti] = newRow
			updated = append(updated, trow.ID)
		case ActionDelete:
			tr.After = nil
			if !dryRun {
				tx.delete(trow)
			}
			current[ti] = nil
			deleted = append(deleted, trow.ID)
		case ActionSkip:
			skippedIDs = append(skippedIDs, trow.ID)
		case ActionNone:
			tr.Note = "没有任何 BY SOURCE 分支命中，目标行保持不变"
		}
		traces = append(traces, tr)
	}

	plan.Traces = traces
	plan.InsertedIDs = dedupSorted(inserted)
	plan.UpdatedIDs = dedupSorted(updated)
	plan.DeletedIDs = dedupSorted(deleted)
	plan.SkippedIDs = dedupSorted(skippedIDs)
	r.Plan = plan
	r.Affected = len(inserted) + len(updated) + len(deleted)

	if len(s.Returning) > 0 && !dryRun {
		ret, err := collectMergeReturning(t, s.Returning, traces, tx)
		if err != nil {
			tx.rollback()
			return err
		}
		r.Columns = ret.cols
		r.Rows = ret.rows
	}
	return nil
}

// pickClause 按书写顺序评估候选分支，返回命中的分支下标与动作；
// 全部不命中时返回 (-1, NONE)。每个候选分支的判定都写进 trace。
func (db *DB) pickClause(s *MergeStmt, candidates []int, env *EvalEnv,
	tr *RowTrace, ec *eventCollector, session string, t *Table) (int, string, error) {
	for _, ci := range candidates {
		c := s.Clauses[ci]
		be := BranchEvaluation{ClauseIndex: ci, Kind: c.Kind}
		if c.AndCond != nil {
			be.AndCond = exprText(c.AndCond)
		}
		ok, err := evalCondition(c.AndCond, env)
		if err != nil {
			return -1, ActionError, err
		}
		condResult := ok
		be.CondResult = &condResult
		if ok {
			be.Taken = true
			be.Reason = "附加条件成立，选中该分支"
			tr.Evaluations = append(tr.Evaluations, be)
			ec.add(session, EvDecision, t.Name, "选中 WHEN 分支",
				map[string]any{"sourceRowNum": tr.SourceRowNum, "clauseIndex": ci, "kind": c.Kind, "action": c.Action})
			return ci, clauseAction(c), nil
		}
		be.Reason = "附加条件不成立（或为 NULL），继续看下一条"
		tr.Evaluations = append(tr.Evaluations, be)
	}
	return -1, ActionNone, nil
}

func clauseAction(c MergeClause) string {
	switch c.Action {
	case "UPDATE":
		return ActionUpdate
	case "DELETE":
		return ActionDelete
	case "INSERT":
		return ActionInsert
	case "DO_NOTHING":
		return ActionSkip
	}
	return ActionNone
}

func (db *DB) applyMatched(t *Table, tx *txn, clauses []MergeClause, idx int, act string,
	trow *Row, env *EvalEnv, tr *RowTrace, dryRun bool,
	updated, deleted, skipped *[]int64, ec *eventCollector, session string) error {
	switch act {
	case ActionUpdate:
		c := clauses[idx]
		newRow, err := applySet(t, trow, c.SetItems, env)
		if err != nil {
			return err
		}
		if ixName, other, bad := t.uniqueConflict(newRow, trow.ID); bad {
			ec.add(session, EvConflict, t.Name, "更新撞唯一索引，语句回滚",
				map[string]any{"index": ixName, "existingRow": other})
			return rdbErr(CodeUniqueViolation,
				"更新行 %d 后在唯一索引 %s 上与行 %d 冲突，整条语句失败且未留下任何修改",
				trow.ID, ixName, other)
		}
		tr.After = valueMap(t, newRow.Values)
		if !dryRun {
			tx.update(trow, newRow)
		}
		*updated = append(*updated, trow.ID)
	case ActionDelete:
		if !dryRun {
			tx.delete(trow)
		}
		*deleted = append(*deleted, trow.ID)
	case ActionSkip:
		tr.After = valueMap(t, trow.Values)
		*skipped = append(*skipped, trow.ID)
	case ActionNone:
		tr.After = valueMap(t, trow.Values)
		tr.Note = "没有任何匹配类分支命中，目标行保持不变"
	}
	return nil
}

// applyMergeInsert 处理 WHEN NOT MATCHED THEN INSERT。
// 新行必须与表中现有行、以及同语句前面已插入的行都不冲突。
func (db *DB) applyMergeInsert(t *Table, tx *txn, c MergeClause, env *EvalEnv,
	tr *RowTrace, dryRun bool, inserted *[]int64, pending *[]*Row,
	ec *eventCollector, session string) error {
	assigned := map[string]Expr{}
	if len(c.InsertCol) > 0 {
		if len(c.InsertCol) != len(c.InsertVal) {
			return rdbErr(CodeValueCount, "INSERT 子句的列名数与值数不一致")
		}
		for i, name := range c.InsertCol {
			if _, ok := t.columnIndex(name); !ok {
				return rdbErr(CodeUndefinedColumn, "表 %s 上没有列 %s", t.Name, name)
			}
			assigned[name] = c.InsertVal[i]
		}
	} else {
		if len(c.InsertVal) != len(t.Columns) {
			return rdbErr(CodeValueCount, "INSERT 子句值数 %d 与表列数 %d 不一致", len(c.InsertVal), len(t.Columns))
		}
		for i, col := range t.Columns {
			assigned[col.Name] = c.InsertVal[i]
		}
	}
	row, err := t.buildRow(assigned, env)
	if err != nil {
		return err
	}
	// 与现有行冲突检查。
	if ixName, other, bad := t.uniqueConflict(row, -1); bad {
		ec.add(session, EvConflict, t.Name, "MERGE 插入撞现有行唯一索引，语句回滚",
			map[string]any{"index": ixName, "existingRow": other})
		return rdbErr(CodeUniqueViolation,
			"MERGE 插入的新行在唯一索引 %s 上与行 %d 冲突，整条语句失败且未留下任何修改",
			ixName, other)
	}
	// 与本语句待提交的新行冲突检查。
	for _, p := range *pending {
		if conflictWithPending(t, row, p) {
			ec.add(session, EvConflict, t.Name, "MERGE 插入与同语句前面插入的行冲突，语句回滚",
				map[string]any{"pendingRow": p.ID})
			return rdbErr(CodeUniqueViolation,
				"MERGE 插入的新行与本语句前面插入的行 %d 在某个唯一索引上冲突，整条语句失败且未留下任何修改", p.ID)
		}
	}
	tr.TargetRowID = row.ID
	tr.After = valueMap(t, row.Values)
	if !dryRun {
		tx.insert(row)
	}
	*pending = append(*pending, row)
	*inserted = append(*inserted, row.ID)
	return nil
}

// conflictWithPending 判断候选行与一条待提交新行是否在任一唯一索引上键相同。
// 含 NULL 的键带 nonce，天然不会误判。
func conflictWithPending(t *Table, candidate, pending *Row) bool {
	for _, ix := range t.uniqueIndexes() {
		pos := ixIndexPos(t, ix)
		if candidate.indexKeys[pos][0] == pending.indexKeys[pos][0] {
			return true
		}
	}
	return false
}

// materializeSource 在调用方持有的读锁下把来源变成具体行。
// refsTarget 报告来源是否引用了目标表（用于事件提示）。
func (db *DB) materializeSource(session string, target *Table, src MergeSource) (ms *materializedSource, refsTarget bool, err error) {
	switch x := src.(type) {
	case *ValuesSource:
		ms = &materializedSource{alias: x.Alias, cols: x.Columns}
		for _, raw := range x.Rows {
			if len(raw) != len(x.Columns) {
				return nil, false, rdbErr(CodeValueCount, "VALUES 行的值数 %d 与来源列数 %d 不一致", len(raw), len(x.Columns))
			}
			row := make([]Value, len(raw))
			for i, e := range raw {
				v, err := evalExpr(e, &EvalEnv{})
				if err != nil {
					return nil, false, err
				}
				row[i] = v
			}
			ms.rows = append(ms.rows, row)
		}
		return ms, false, nil
	case *QuerySource:
		from, ok := db.getTable(x.Select.From)
		if !ok {
			return nil, false, rdbErr(CodeUndefinedTable, "来源表 %s 不存在", x.Select.From)
		}
		refsTarget = from == target
		ms = &materializedSource{alias: x.Alias, cols: x.Columns}
		if ms.alias == "" {
			ms.alias = from.Name
		}
		sel := x.Select
		for _, trow := range from.snapshotRows() {
			env := &EvalEnv{Rows: []NamedRow{{Name: from.Name, Cols: columnNames(from), Vals: trow.Values}}}
			ok, err := evalCondition(sel.Where, env)
			if err != nil {
				return nil, false, err
			}
			if !ok {
				continue
			}
			if sel.Star {
				if len(ms.cols) != len(trow.Values) {
					return nil, false, rdbErr(CodeValueCount, "来源列别名数 %d 与 %s 的列数 %d 不一致",
						len(ms.cols), from.Name, len(trow.Values))
				}
				ms.rows = append(ms.rows, append([]Value(nil), trow.Values...))
				continue
			}
			row := make([]Value, len(sel.Columns))
			for i, e := range sel.Columns {
				v, err := evalExpr(e, env)
				if err != nil {
					return nil, false, err
				}
				row[i] = v
			}
			ms.rows = append(ms.rows, row)
		}
		return ms, refsTarget, nil
	}
	return nil, false, rdbErr(CodeInvalidState, "未知来源类型 %T", src)
}

func envWithTarget(t *Table, alias string, trow *Row, sEnv *EvalEnv) *EvalEnv {
	rows := make([]NamedRow, 0, 2)
	if trow != nil {
		rows = append(rows, NamedRow{Name: alias, Cols: columnNames(t), Vals: trow.Values})
	}
	rows = append(rows, sEnv.Rows...)
	return &EvalEnv{Rows: rows}
}

func namedValueMap(cols []string, vals []Value) map[string]Value {
	m := make(map[string]Value, len(cols))
	for i, c := range cols {
		m[c] = vals[i]
	}
	return m
}

func intSlicePlusOne(xs []int) []int {
	out := make([]int, len(xs))
	for i, x := range xs {
		out[i] = x + 1
	}
	return out
}

// exprText 给计划展示用的简易表达式文本。
func exprText(e Expr) string {
	switch x := e.(type) {
	case *LiteralExpr:
		return x.Val.String()
	case *ColumnExpr:
		if x.Table != "" {
			return x.Table + "." + x.Name
		}
		return x.Name
	case *ParamExpr:
		return "$" + x.Name
	case *UnaryExpr:
		if x.Op == "IS NULL" {
			if x.IsNot {
				return exprText(x.Expr) + " IS NOT NULL"
			}
			return exprText(x.Expr) + " IS NULL"
		}
		return x.Op + exprText(x.Expr)
	case *BinaryExpr:
		return "(" + exprText(x.Left) + " " + x.Op + " " + exprText(x.Right) + ")"
	}
	return "?"
}
