package rdb

import (
	"strings"
	"time"
)

// Exec 在指定会话名下执行一条 SQL 文本（可含多条语句，按顺序提交）。
// session 只用于事件标注；dryRun 只解析和做计划，不落任何修改。
func (db *DB) Exec(session, sql string, dryRun bool) ([]*Result, error) {
	stmts, err := Parse(sql)
	if err != nil {
		return nil, err
	}
	ec := &eventCollector{bus: db.bus}
	var out []*Result
	for _, st := range stmts {
		r := db.execOne(session, st, ec, dryRun)
		r.Events = append(r.Events, ec.events...)
		ec.events = nil
		out = append(out, r)
		if r.Error != nil {
			return out, r.Error
		}
	}
	return out, nil
}

func (db *DB) execOne(session string, st Stmt, ec *eventCollector, dryRun bool) *Result {
	start := time.Now()
	r := &Result{}
	switch s := st.(type) {
	case *CreateTableStmt:
		fillErr(r, db.execCreateTable(s, dryRun))
		r.Type, r.Table = "CREATE_TABLE", s.Name
	case *CreateIndexStmt:
		fillErr(r, db.execCreateIndex(session, s, ec, dryRun))
		r.Type, r.Table = "CREATE_INDEX", s.Table
	case *SelectStmt:
		fillErr(r, db.execSelect(session, s, ec, r))
		r.Type = "SELECT"
	case *InsertStmt:
		fillErr(r, db.execInsert(session, s, ec, dryRun, r))
		r.Type, r.Table = "INSERT", s.Table
	case *MergeStmt:
		fillErr(r, db.execMerge(session, s, ec, dryRun, r))
		r.Type, r.Table = "MERGE", s.Target
	default:
		fillErr(r, rdbErr(CodeSyntax, "不支持的语句类型"))
	}
	r.ElapsedMicros = time.Since(start).Microseconds()
	return r
}

func fillErr(r *Result, err error) {
	if err != nil {
		if e, ok := err.(*Error); ok {
			r.Error = e
		} else {
			r.Error = &Error{Code: CodeInvalidState, Message: err.Error()}
		}
	}
}

// ---------- DDL ----------

func (db *DB) execCreateTable(s *CreateTableStmt, dryRun bool) error {
	if len(s.Columns) == 0 {
		return rdbErr(CodeSyntax, "建表至少需要一列")
	}
	seen := map[string]bool{}
	for _, c := range s.Columns {
		if seen[c.Name] {
			return rdbErr(CodeDuplicateColumn, "表中存在重复列名 %s", c.Name)
		}
		seen[c.Name] = true
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if _, ok := db.tables[s.Name]; ok {
		return rdbErr(CodeDuplicateObject, "表 %s 已经存在", s.Name)
	}
	if dryRun {
		return nil
	}
	t := newTable(s.Name, s.Columns)
	if t == nil {
		return rdbErr(CodeDuplicateColumn, "表中存在重复列名")
	}
	db.tables[s.Name] = t
	return nil
}

func (db *DB) execCreateIndex(session string, s *CreateIndexStmt, ec *eventCollector, dryRun bool) error {
	t, ok := db.getTable(s.Table)
	if !ok {
		return rdbErr(CodeUndefinedTable, "表 %s 不存在", s.Table)
	}
	colPos := make([]int, len(s.Columns))
	for i, name := range s.Columns {
		ci, ok := t.columnIndex(name)
		if !ok {
			return rdbErr(CodeUndefinedColumn, "表 %s 上没有列 %s", s.Table, name)
		}
		colPos[i] = ci
	}
	xLock(t, session, ec)
	defer t.mu.Unlock()
	if t.indexNamed(s.Name) != nil {
		return rdbErr(CodeDuplicateObject, "索引 %s 已经存在", s.Name)
	}
	ix := &Index{Name: s.Name, Unique: s.Unique, Columns: colPos, entries: map[string][]int64{}}
	if dryRun {
		return nil
	}
	// 唯一索引在已有数据上建索引时，立刻验证历史数据没有重复。
	if s.Unique {
		seen := map[string]int64{}
		for _, row := range t.Rows {
			vals := make([]Value, len(colPos))
			hasNull := false
			for j, ci := range colPos {
				vals[j] = row.Values[ci]
				if vals[j].IsNull() {
					hasNull = true
				}
			}
			if hasNull {
				continue // NULL 不参与唯一性
			}
			key := encodeIndexKey(vals)
			if other, dup := seen[key]; dup {
				return rdbErr(CodeUniqueViolation,
					"无法建唯一索引 %s：行 %d 与行 %d 在列 %s 上取值相同",
					s.Name, other, row.ID, strings.Join(s.Columns, ","))
			}
			seen[key] = row.ID
		}
	}
	t.Indexes = append(t.Indexes, ix)
	// 回填已有行的索引数据。
	for _, row := range t.Rows {
		row.indexKeys = append(row.indexKeys, t.computeIndexKeysFor(ix, row))
		for _, key := range row.indexKeys[len(row.indexKeys)-1] {
			ix.entries[key] = append(ix.entries[key], row.ID)
		}
	}
	return nil
}

// computeIndexKeysFor 给单个新索引计算一行的键。
func (t *Table) computeIndexKeysFor(ix *Index, row *Row) []string {
	vals := make([]Value, len(ix.Columns))
	hasNull := false
	for j, ci := range ix.Columns {
		vals[j] = row.Values[ci]
		if vals[j].IsNull() {
			hasNull = true
		}
	}
	key := encodeIndexKey(vals)
	if hasNull {
		t.keyNonce++
		key = key + "\x00n" + itoa(t.keyNonce)
	}
	return []string{key}
}

// ---------- SELECT ----------

func (db *DB) execSelect(session string, s *SelectStmt, ec *eventCollector, r *Result) error {
	if s.From == "" {
		return rdbErr(CodeSyntax, "SELECT 必须带 FROM 子句")
	}
	t, ok := db.getTable(s.From)
	if !ok {
		return rdbErr(CodeUndefinedTable, "表 %s 不存在", s.From)
	}
	rLock(t, session, ec)
	defer t.mu.RUnlock()
	cols := s.Columns
	if s.Star {
		r.Columns = append(r.Columns, columnNames(t)...)
	} else {
		for _, c := range cols {
			r.Columns = append(r.Columns, columnLabel(c))
		}
	}
	for _, row := range t.snapshotRows() {
		env := &EvalEnv{Rows: []NamedRow{{Name: t.Name, Cols: columnNames(t), Vals: row.Values}}}
		ok, err := evalCondition(s.Where, env)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		var out []Value
		if s.Star {
			out = append(out, row.Values...)
		} else {
			for _, e := range cols {
				v, err := evalExpr(e, env)
				if err != nil {
					return err
				}
				out = append(out, v)
			}
		}
		r.Rows = append(r.Rows, out)
	}
	if s.Distinct {
		r.Rows = distinctRows(r.Rows)
	}
	return nil
}

func distinctRows(rows [][]Value) [][]Value {
	seen := map[string]bool{}
	out := rows[:0]
	for _, row := range rows {
		key := encodeIndexKey(row)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, row)
	}
	return out
}

func columnNames(t *Table) []string {
	names := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		names[i] = c.Name
	}
	return names
}

func columnLabel(e Expr) string {
	switch x := e.(type) {
	case *ColumnExpr:
		if x.Table != "" {
			return x.Table + "." + x.Name
		}
		return x.Name
	case *ParamExpr:
		return "$" + strings.ToLower(x.Name)
	case *LiteralExpr:
		return x.Val.String()
	default:
		return "expr"
	}
}

// ---------- INSERT（无冲突子句的普通路径） ----------

func (db *DB) execInsert(session string, s *InsertStmt, ec *eventCollector, dryRun bool, r *Result) error {
	t, ok := db.getTable(s.Table)
	if !ok {
		return rdbErr(CodeUndefinedTable, "表 %s 不存在", s.Table)
	}
	if s.Conflict != nil {
		return db.execUpsert(session, s, ec, dryRun, r)
	}
	xLock(t, session, ec)
	defer t.mu.Unlock()
	tx := &txn{t: t}
	plan := &Plan{Kind: "INSERT", Target: t.Name, Steps: []string{
		"对目标表加写锁",
		"逐行求值 VALUES 并检查全部唯一索引",
		"任一行冲突则整语句回滚",
	}}
	inserted := []int64{}
	for ri, raw := range s.Rows {
		assigned, err := buildAssigned(t, s.Columns, raw, &EvalEnv{})
		if err != nil {
			return err
		}
		row, err := t.buildRow(assigned, &EvalEnv{})
		if err != nil {
			return err
		}
		if ixName, other, conflict := t.uniqueConflict(row, -1); conflict {
			tx.rollback()
			ec.add(session, EvConflict, t.Name, "唯一索引冲突，语句回滚",
				map[string]any{"index": ixName, "existingRow": other, "sourceRowNum": ri + 1})
			return rdbErr(CodeUniqueViolation,
				"插入第 %d 行时在唯一索引 %s 上与已有的行 %d 冲突，整条语句失败且未留下任何修改",
				ri+1, ixName, other)
		}
		if dryRun {
			plan.Traces = append(plan.Traces, RowTrace{
				SourceRowNum: ri + 1, Action: ActionInsert,
				SourceRow: valueMap(t, row.Values),
			})
			continue
		}
		tx.insert(row)
		inserted = append(inserted, row.ID)
	}
	if dryRun {
		r.Plan = plan
		return nil
	}
	if len(s.Returning) > 0 {
		ret, err := collectReturning(t, s.Returning, tx, ActionInsert, nil)
		if err != nil {
			tx.rollback()
			return err
		}
		r.Columns = ret.cols
		r.Rows = ret.rows
	}
	plan.InsertedIDs = inserted
	r.Plan = plan
	r.Affected = len(inserted)
	return nil
}

// buildAssigned 把一行 VALUES 表达式按列名映射；未显式给列时按建表顺序对应。
func buildAssigned(t *Table, declCols []string, raw []Expr, env *EvalEnv) (map[string]Expr, error) {
	if len(declCols) > 0 {
		if len(declCols) != len(raw) {
			return nil, rdbErr(CodeValueCount, "列名数 %d 与值数 %d 不一致", len(declCols), len(raw))
		}
		m := make(map[string]Expr, len(raw))
		for i, name := range declCols {
			if _, ok := t.columnIndex(name); !ok {
				return nil, rdbErr(CodeUndefinedColumn, "表 %s 上没有列 %s", t.Name, name)
			}
			if _, dup := m[name]; dup {
				return nil, rdbErr(CodeDuplicateColumn, "列 %s 在插入列表中重复出现", name)
			}
			m[name] = raw[i]
		}
		return m, nil
	}
	if len(t.Columns) != len(raw) {
		return nil, rdbErr(CodeValueCount, "值数 %d 与表 %s 的列数 %d 不一致", len(raw), t.Name, len(t.Columns))
	}
	m := make(map[string]Expr, len(raw))
	for i, c := range t.Columns {
		m[c.Name] = raw[i]
	}
	return m, nil
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
