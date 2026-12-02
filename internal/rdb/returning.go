package rdb

// returning.go 实现写语句的 RETURNING 子句，让语句把每一行受影响的数据
// 连同动作（$action）返回出来（需求 5）。

type returningResult struct {
	cols []string
	rows [][]Value
}

// returningFrame 是一行可返回数据的求值帧。
type returningFrame struct {
	t      *Table
	vals   []Value
	action string
}

func evalReturningList(t *Table, list []Expr, frames []returningFrame) (*returningResult, error) {
	expandStar := len(list) == 1
	var cols []string
	var exprs []Expr
	if ce, ok := list[0].(*ColumnExpr); ok && ce.Name == "*" {
		expandStar = true
	}
	if expandStar {
		for _, c := range t.Columns {
			cols = append(cols, c.Name)
			exprs = append(exprs, &ColumnExpr{Name: c.Name})
		}
	} else {
		for _, e := range list {
			cols = append(cols, columnLabel(e))
			exprs = append(exprs, e)
		}
	}
	out := &returningResult{cols: cols}
	for _, f := range frames {
		env := &EvalEnv{
			Rows:  []NamedRow{{Name: t.Name, Cols: columnNames(t), Vals: f.vals}},
			Param: actionParam(f.action),
		}
		row := make([]Value, len(exprs))
		for i, e := range exprs {
			v, err := evalExpr(e, env)
			if err != nil {
				return nil, err
			}
			row[i] = v
		}
		out.rows = append(out.rows, row)
	}
	return out, nil
}

// collectReturning 用于 INSERT / UPSERT：从事务当前物理状态重建受影响行。
// 对 UPSERT，同一行可能先插后改，这里按去重后的最终状态返回，动作按计划标注。
func collectReturning(t *Table, list []Expr, tx *txn, defaultAction string, actionByRow map[int64]string) (*returningResult, error) {
	affected := map[int64]string{}
	// 逆着 undo 日志找每个最终受影响行，再结合当前物理状态。
	for _, c := range tx.changes {
		switch c.kind {
		case "insert":
			affected[c.row.ID] = ActionInsert
		case "delete":
			affected[c.row.ID] = ActionDelete
		case "update":
			affected[c.newRow.ID] = ActionUpdate
		}
	}
	var ids []int64
	for id := range affected {
		ids = append(ids, id)
	}
	dedupSorted(ids)
	var frames []returningFrame
	for _, id := range ids {
		action := affected[id]
		if actionByRow != nil {
			if a, ok := actionByRow[id]; ok {
				action = a
			}
		}
		if row, ok := t.Rows[id]; ok {
			frames = append(frames, returningFrame{t: t, vals: row.Values, action: action})
		} else {
			// 已删除行：从 undo 日志找旧值
			for i := len(tx.changes) - 1; i >= 0; i-- {
				c := tx.changes[i]
				if c.kind == "delete" && c.row.ID == id {
					frames = append(frames, returningFrame{t: t, vals: c.row.Values, action: ActionDelete})
					break
				}
			}
		}
	}
	return evalReturningList(t, list, frames)
}

// collectMergeReturning 按计划轨迹返回 MERGE 受影响的行。
// SKIP / NONE 的行也返回，$action 会如实标注，方便网页核对。
func collectMergeReturning(t *Table, list []Expr, traces []RowTrace, tx *txn) (*returningResult, error) {
	var frames []returningFrame
	for _, tr := range traces {
		switch tr.Action {
		case ActionInsert, ActionUpdate:
			if row, ok := t.Rows[tr.TargetRowID]; ok {
				frames = append(frames, returningFrame{t: t, vals: row.Values, action: tr.Action})
			}
		case ActionDelete:
			if old := findDeletedRow(tx, tr.TargetRowID); old != nil {
				frames = append(frames, returningFrame{t: t, vals: old.Values, action: ActionDelete})
			}
		case ActionSkip, ActionNone:
			if row, ok := t.Rows[tr.TargetRowID]; ok {
				frames = append(frames, returningFrame{t: t, vals: row.Values, action: tr.Action})
			}
		}
	}
	return evalReturningList(t, list, frames)
}

func findDeletedRow(tx *txn, id int64) *Row {
	for i := len(tx.changes) - 1; i >= 0; i-- {
		c := tx.changes[i]
		if c.kind == "delete" && c.row.ID == id {
			return c.row
		}
		if c.kind == "update" && c.row.ID == id {
			return c.newRow
		}
	}
	return nil
}
