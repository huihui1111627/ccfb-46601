package rdb

import (
	"fmt"
	"math/rand"
	"sort"
)

// refsim.go 是与引擎完全独立的“逐行暴力模拟参照”。
// 它不用引擎的 Table/Index/txn/锁，只复用 AST 节点；
// 用朴素 map 切片和线性扫描重新实现 MERGE / ON CONFLICT 的语义，
// 差分测试把引擎结果与它逐表、逐行、逐动作对照。

type refColumn struct {
	name    string
	typ     ValueType
	notNull bool
}

type refTable struct {
	cols    []refColumn
	rows    [][]Value  // 每行按列顺序的值
	uniques [][]string // 唯一索引的列名集合
}

type refDB struct {
	tables map[string]*refTable
}

func newRefDB() *refDB { return &refDB{tables: map[string]*refTable{}} }

func (ref *refDB) apply(st Stmt) error {
	switch s := st.(type) {
	case *CreateTableStmt:
		t := &refTable{}
		for _, c := range s.Columns {
			t.cols = append(t.cols, refColumn{name: c.Name, typ: c.Type, notNull: c.NotNull})
		}
		ref.tables[s.Name] = t
	case *CreateIndexStmt:
		t := ref.tables[s.Table]
		if s.Unique {
			t.uniques = append(t.uniques, append([]string(nil), s.Columns...))
		}
	case *InsertStmt:
		return ref.applyInsert(s)
	case *MergeStmt:
		return ref.applyMerge(s)
	case *SelectStmt:
		// 差分测试不直接比较 SELECT，忽略
	}
	return nil
}

func colIndexOf(t *refTable, name string) int {
	for i, c := range t.cols {
		if c.name == name {
			return i
		}
	}
	return -1
}

// refEnv 是模拟器自己的求值环境，与引擎 EvalEnv 无任何共享代码。
type refEnv struct {
	scopes []refScope
	param  map[string]Value
}

type refScope struct {
	name string
	cols []string
	vals []Value
}

func (env *refEnv) get(table, col string) (Value, bool) {
	if table != "" {
		for i := len(env.scopes) - 1; i >= 0; i-- {
			if env.scopes[i].name == table {
				if v, ok := env.scopes[i].lookup(col); ok {
					return v, true
				}
			}
		}
		return NullValue(), false
	}
	for i := len(env.scopes) - 1; i >= 0; i-- {
		if v, ok := env.scopes[i].lookup(col); ok {
			return v, true
		}
	}
	return NullValue(), false
}

func (s refScope) lookup(col string) (Value, bool) {
	for i, c := range s.cols {
		if c == col {
			return s.vals[i], true
		}
	}
	return NullValue(), false
}

func refEval(e Expr, env *refEnv) (Value, error) {
	switch x := e.(type) {
	case *LiteralExpr:
		return x.Val, nil
	case *ColumnExpr:
		v, ok := env.get(x.Table, x.Name)
		if !ok {
			return NullValue(), fmt.Errorf("ref: 找不到列 %s", x.Name)
		}
		return v, nil
	case *ParamExpr:
		if v, ok := env.param[x.Name]; ok {
			return v, nil
		}
		return NullValue(), fmt.Errorf("ref: 未知伪列 $%s", x.Name)
	case *UnaryExpr:
		v, err := refEval(x.Expr, env)
		if err != nil {
			return v, err
		}
		switch x.Op {
		case "-":
			if v.IsNull() {
				return NullValue(), nil
			}
			if v.Type == TypeInt {
				return IntValue(-v.I), nil
			}
			return RealValue(-v.F), nil
		case "NOT":
			if v.IsNull() {
				return NullValue(), nil
			}
			return BoolValue(!v.B), nil
		case "IS NULL":
			isNull := v.IsNull()
			if x.IsNot {
				return BoolValue(!isNull), nil
			}
			return BoolValue(isNull), nil
		}
	case *BinaryExpr:
		if x.Op == "AND" || x.Op == "OR" {
			return refLogical(x, env)
		}
		l, err := refEval(x.Left, env)
		if err != nil {
			return l, err
		}
		r, err := refEval(x.Right, env)
		if err != nil {
			return r, err
		}
		return refBinop(x.Op, l, r)
	}
	return NullValue(), fmt.Errorf("ref: 未知表达式 %T", e)
}

func refLogical(x *BinaryExpr, env *refEnv) (Value, error) {
	l, err := refEval(x.Left, env)
	if err != nil {
		return l, err
	}
	r, err := refEval(x.Right, env)
	if err != nil {
		return r, err
	}
	if x.Op == "AND" {
		if (!l.IsNull() && !l.B) || (!r.IsNull() && !r.B) {
			return BoolValue(false), nil
		}
		if l.IsNull() || r.IsNull() {
			return NullValue(), nil
		}
		return BoolValue(true), nil
	}
	if (!l.IsNull() && l.B) || (!r.IsNull() && r.B) {
		return BoolValue(true), nil
	}
	if l.IsNull() || r.IsNull() {
		return NullValue(), nil
	}
	return BoolValue(false), nil
}

func refBinop(op string, a, b Value) (Value, error) {
	if a.IsNull() || b.IsNull() {
		switch op {
		case "||":
			return NullValue(), nil
		}
		if op == "=" || op == "<>" || op == "<" || op == "<=" || op == ">" || op == ">=" {
			return NullValue(), nil
		}
		return NullValue(), nil
	}
	switch op {
	case "||":
		return TextValue(a.S + b.S), nil
	case "+", "-", "*", "/":
		if a.Type == TypeInt && b.Type == TypeInt {
			switch op {
			case "+":
				return IntValue(a.I + b.I), nil
			case "-":
				return IntValue(a.I - b.I), nil
			case "*":
				return IntValue(a.I * b.I), nil
			case "/":
				if b.I == 0 {
					return NullValue(), fmt.Errorf("ref: 除零")
				}
				return IntValue(a.I / b.I), nil
			}
		}
		af, bf := a.AsFloat(), b.AsFloat()
		switch op {
		case "+":
			return RealValue(af + bf), nil
		case "-":
			return RealValue(af - bf), nil
		case "*":
			return RealValue(af * bf), nil
		case "/":
			return RealValue(af / bf), nil
		}
	}
	c, _ := a.Compare(b)
	switch op {
	case "=":
		return BoolValue(c == 0), nil
	case "<>":
		return BoolValue(c != 0), nil
	case "<":
		return BoolValue(c < 0), nil
	case "<=":
		return BoolValue(c <= 0), nil
	case ">":
		return BoolValue(c > 0), nil
	case ">=":
		return BoolValue(c >= 0), nil
	}
	return NullValue(), fmt.Errorf("ref: 未知运算 %s", op)
}

func refCond(e Expr, env *refEnv) (bool, error) {
	if e == nil {
		return true, nil
	}
	v, err := refEval(e, env)
	if err != nil {
		return false, err
	}
	return !v.IsNull() && v.Type == TypeBool && v.B, nil
}

// refDup 检查 vals 在指定唯一索引上是否与 rows 中某行（except 下标除外）冲突。
func refDup(t *refTable, vals []Value, rows [][]Value, except int, cols []string) (int, bool) {
	for ri, row := range rows {
		if ri == except {
			continue
		}
		same := true
		for _, cn := range cols {
			ci := colIndexOf(t, cn)
			if vals[ci].IsNull() || row[ci].IsNull() {
				same = false
				break
			}
			if !vals[ci].Equals(row[ci]) {
				same = false
				break
			}
		}
		if same {
			return ri, true
		}
	}
	return -1, false
}

// refDupInWork 在带 alive 标志的完整 work 上检查唯一性，except 是 work 的原始下标，
// 避免 aliveRows 压缩后下标错位。
func refDupInWork(t *refTable, vals []Value, work [][]Value, alive []bool, except int, cols []string) bool {
	for ri, row := range work {
		if ri == except || !alive[ri] {
			continue
		}
		same := true
		for _, cn := range cols {
			ci := colIndexOf(t, cn)
			if vals[ci].IsNull() || row[ci].IsNull() {
				same = false
				break
			}
			if !vals[ci].Equals(row[ci]) {
				same = false
				break
			}
		}
		if same {
			return true
		}
	}
	return false
}

func refAnyDupInWork(t *refTable, vals []Value, work [][]Value, alive []bool, except int) bool {
	for _, cols := range t.uniques {
		if refDupInWork(t, vals, work, alive, except, cols) {
			return true
		}
	}
	return false
}

func refAnyUniqueDup(t *refTable, vals []Value, rows [][]Value, except int) (string, int, bool) {
	for _, cols := range t.uniques {
		if ri, dup := refDup(t, vals, rows, except, cols); dup {
			return joinNames(cols), ri, true
		}
	}
	return "", -1, false
}

func (ref *refDB) applyInsert(s *InsertStmt) error {
	t := ref.tables[s.Table]
	cc := s.Conflict
	var targetCols []string
	if cc != nil {
		targetCols = cc.TargetColumns
	}
	// 语句级原子性：在工作副本上处理，任一行失败整体丢弃，
	// 已应用的前序行修改不得留下（与引擎 undo 日志对齐）。
	work := make([][]Value, len(t.rows))
	for i, r := range t.rows {
		work[i] = append([]Value(nil), r...)
	}
	// 逐行处理，严格按来源顺序。
	for _, raw := range s.Rows {
		vals, err := refBuildRow(t, s.Columns, raw, &refEnv{})
		if err != nil {
			return err
		}
		// 找目标冲突行。
		var targetRow int = -1
		if len(targetCols) > 0 {
			if ri, dup := refDup(t, vals, work, -1, targetCols); dup {
				targetRow = ri
			}
		} else {
			for _, cols := range t.uniques {
				if ri, dup := refDup(t, vals, work, -1, cols); dup {
					targetRow = ri
					break
				}
			}
		}
		// 其他唯一索引：撞别的行就报错。
		for _, cols := range t.uniques {
			if joinNames(cols) == joinNames(targetCols) {
				continue
			}
			if ri, dup := refDup(t, vals, work, -1, cols); dup {
				if targetRow >= 0 && ri == targetRow {
					continue
				}
				// 直接返回，work 被丢弃，t.rows 保持语句前状态。
				return fmt.Errorf("%s: 非目标唯一索引冲突", CodeUniqueViolation)
			}
		}
		if targetRow < 0 {
			if _, ri, dup := refAnyUniqueDup(t, vals, work, -1); dup {
				return fmt.Errorf("%s: 插入冲突行 %d", CodeUniqueViolation, ri)
			}
			work = append(work, vals)
			continue
		}
		// 冲突路径。
		if cc == nil {
			return fmt.Errorf("%s: 普通插入冲突", CodeUniqueViolation)
		}
		if !cc.DoUpdate {
			continue
		}
		env := &refEnv{
			scopes: []refScope{
				{name: s.Table, cols: refColNames(t), vals: work[targetRow]},
				{name: "EXCLUDED", cols: refColNames(t), vals: vals},
			},
		}
		ok, err := refCond(cc.Where, env)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		newVals := append([]Value(nil), work[targetRow]...)
		for _, it := range cc.SetItems {
			ci := colIndexOf(t, it.Column)
			v, err := refEval(it.Value, env)
			if err != nil {
				return err
			}
			newVals[ci] = v
		}
		if _, ri, dup := refAnyUniqueDup(t, newVals, work, targetRow); dup {
			return fmt.Errorf("%s: 更新后冲突行 %d", CodeUniqueViolation, ri)
		}
		work[targetRow] = newVals
	}
	// 全部成功才提交。
	t.rows = work
	return nil
}

func refColNames(t *refTable) []string {
	out := make([]string, len(t.cols))
	for i, c := range t.cols {
		out[i] = c.name
	}
	return out
}

func refBuildRow(t *refTable, declCols []string, raw []Expr, env *refEnv) ([]Value, error) {
	vals := make([]Value, len(t.cols))
	for i := range vals {
		vals[i] = NullValue()
	}
	if len(declCols) > 0 {
		if len(declCols) != len(raw) {
			return nil, fmt.Errorf("ref: 列值数不匹配")
		}
		for i, cn := range declCols {
			v, err := refEval(raw[i], env)
			if err != nil {
				return nil, err
			}
			vals[colIndexOf(t, cn)] = v
		}
	} else {
		if len(raw) != len(t.cols) {
			return nil, fmt.Errorf("ref: 列值数不匹配")
		}
		for i := range raw {
			v, err := refEval(raw[i], env)
			if err != nil {
				return nil, err
			}
			vals[i] = v
		}
	}
	for i, c := range t.cols {
		if c.notNull && vals[i].IsNull() {
			return nil, fmt.Errorf("%s: 列 %s 为空", CodeNotNull, c.name)
		}
	}
	return vals, nil
}

func (ref *refDB) applyMerge(s *MergeStmt) error {
	t := ref.tables[s.Target]
	alias := s.TargetAlias
	if alias == "" {
		alias = s.Target
	}
	// 1. 物化来源（语句开始快照）。
	srcAlias, srcCols, srcRows, err := refMaterialize(ref, s.Source)
	if err != nil {
		return err
	}
	snapshot := make([][]Value, len(t.rows))
	for i, r := range t.rows {
		snapshot[i] = append([]Value(nil), r...)
	}
	// 2. 匹配。
	matches := make([][]int, len(snapshot))
	sourceMatch := make([]int, len(srcRows))
	for i := range sourceMatch {
		sourceMatch[i] = -1
	}
	for si, srow := range srcRows {
		for ti, trow := range snapshot {
			env := &refEnv{scopes: []refScope{
				{name: alias, cols: refColNames(t), vals: trow},
				{name: srcAlias, cols: srcCols, vals: srow},
			}}
			hit, err := refCond(s.On, env)
			if err != nil {
				return err
			}
			if hit {
				matches[ti] = append(matches[ti], si)
				sourceMatch[si] = ti
			}
		}
	}
	for ti, sis := range matches {
		if len(sis) > 1 {
			return fmt.Errorf("%s: 目标行 %d 被 %d 个来源行匹配", CodeCardinality, ti, len(sis))
		}
	}
	// 3. 工作集在快照副本上修改，全部成功后再整体替换，模拟原子提交。
	work := make([][]Value, len(snapshot))
	for i, r := range snapshot {
		work[i] = append([]Value(nil), r...)
	}
	alive := make([]bool, len(work))
	for i := range work {
		alive[i] = true
	}
	pending := [][]Value{}

	// 分支分类（保持书写顺序）。
	var matchedK, notK, byK []int
	for i, c := range s.Clauses {
		switch c.Kind {
		case "MATCHED":
			matchedK = append(matchedK, i)
		case "NOT_MATCHED":
			notK = append(notK, i)
		case "BY_SOURCE":
			byK = append(byK, i)
		}
	}

	pick := func(candidates []int, env *refEnv) (int, string, error) {
		for _, ci := range candidates {
			ok, err := refCond(s.Clauses[ci].AndCond, env)
			if err != nil {
				return -1, ActionError, err
			}
			if ok {
				return ci, clauseAction(s.Clauses[ci]), nil
			}
		}
		return -1, ActionNone, nil
	}

	// 4a. 来源行。
	for si, srow := range srcRows {
		ti := sourceMatch[si]
		if ti >= 0 {
			// 条件与 SET 都基于 work[ti] 的当前值：同一语句内前面动作
			// （包括前序来源行的更新）的结果可见，与引擎保持一致。
			env := &refEnv{scopes: []refScope{
				{name: alias, cols: refColNames(t), vals: work[ti]},
				{name: srcAlias, cols: srcCols, vals: srow},
			}}
			ci, act, err := pick(matchedK, env)
			if err != nil {
				return err
			}
			switch act {
			case ActionUpdate:
				c := s.Clauses[ci]
				nv := append([]Value(nil), work[ti]...)
				for _, it := range c.SetItems {
					v, err := refEval(it.Value, env)
					if err != nil {
						return err
					}
					nv[colIndexOf(t, it.Column)] = v
				}
				if refAnyDupInWork(t, nv, work, alive, ti) {
					return fmt.Errorf("%s: 更新冲突", CodeUniqueViolation)
				}
				work[ti] = nv
			case ActionDelete:
				alive[ti] = false
			case ActionSkip, ActionNone:
			}
		} else {
			env := &refEnv{scopes: []refScope{{name: srcAlias, cols: srcCols, vals: srow}}}
			ci, act, err := pick(notK, env)
			if err != nil {
				return err
			}
			if act == ActionInsert {
				c := s.Clauses[ci]
				nv, err := refBuildRow(t, c.InsertCol, c.InsertVal, env)
				if err != nil {
					return err
				}
				existing := aliveRows(work, alive)
				if _, ri, dup := refAnyUniqueDup(t, nv, existing, -1); dup {
					return fmt.Errorf("%s: 插入与现有行冲突 %d", CodeUniqueViolation, ri)
				}
				if _, _, dup := refAnyUniqueDup(t, nv, pending, -1); dup {
					return fmt.Errorf("%s: 插入与同语句新行冲突", CodeUniqueViolation)
				}
				pending = append(pending, nv)
				work = append(work, nv)
				alive = append(alive, true)
			}
		}
	}
	// 4b. BY SOURCE。
	for ti := range snapshot {
		if len(matches[ti]) > 0 {
			continue
		}
		if !alive[ti] {
			continue
		}
		env := &refEnv{scopes: []refScope{{name: alias, cols: refColNames(t), vals: work[ti]}}}
		ci, act, err := pick(byK, env)
		if err != nil {
			return err
		}
		switch act {
		case ActionUpdate:
			c := s.Clauses[ci]
			nv := append([]Value(nil), work[ti]...)
			for _, it := range c.SetItems {
				v, err := refEval(it.Value, env)
				if err != nil {
					return err
				}
				nv[colIndexOf(t, it.Column)] = v
			}
			if refAnyDupInWork(t, nv, work, alive, ti) {
				return fmt.Errorf("%s: BY SOURCE 更新冲突", CodeUniqueViolation)
			}
			work[ti] = nv
		case ActionDelete:
			alive[ti] = false
		}
	}
	t.rows = aliveRows(work, alive)
	return nil
}

func aliveRows(work [][]Value, alive []bool) [][]Value {
	out := [][]Value{}
	for i, r := range work {
		if alive[i] {
			out = append(out, r)
		}
	}
	return out
}

func refMaterialize(ref *refDB, src MergeSource) (string, []string, [][]Value, error) {
	switch x := src.(type) {
	case *ValuesSource:
		rows := make([][]Value, len(x.Rows))
		for ri, raw := range x.Rows {
			row := make([]Value, len(raw))
			for i, e := range raw {
				v, err := refEval(e, &refEnv{})
				if err != nil {
					return "", nil, nil, err
				}
				row[i] = v
			}
			rows[ri] = row
		}
		return x.Alias, x.Columns, rows, nil
	case *QuerySource:
		from := ref.tables[x.Select.From]
		var rows [][]Value
		for _, trow := range from.rows {
			env := &refEnv{scopes: []refScope{{name: from.cols[0].name + "_x", cols: refColNames(from), vals: trow}}}
			env.scopes[0].name = x.Select.From
			ok, err := refCond(x.Select.Where, env)
			if err != nil {
				return "", nil, nil, err
			}
			if !ok {
				continue
			}
			if x.Select.Star {
				rows = append(rows, append([]Value(nil), trow...))
			} else {
				row := make([]Value, len(x.Select.Columns))
				for i, e := range x.Select.Columns {
					v, err := refEval(e, env)
					if err != nil {
						return "", nil, nil, err
					}
					row[i] = v
				}
				rows = append(rows, row)
			}
		}
		alias := x.Alias
		if alias == "" {
			alias = x.Select.From
		}
		return alias, x.Columns, rows, nil
	}
	return "", nil, nil, fmt.Errorf("ref: 未知来源")
}

// dumpRef 输出排序后的全表内容，用于和引擎对照。
func dumpRef(t *refTable) [][]Value {
	out := make([][]Value, len(t.rows))
	for i, r := range t.rows {
		out[i] = append([]Value(nil), r...)
	}
	sortRows(out)
	return out
}

func sortRows(rows [][]Value) {
	sort.Slice(rows, func(i, j int) bool {
		for k := range rows[i] {
			c, ok := rows[i][k].Compare(rows[j][k])
			if !ok {
				return false
			}
			if c != 0 {
				return c < 0
			}
		}
		return false
	})
}

// ---------- 固定种子的随机语句生成 ----------

type sqlGen struct {
	rng       *rand.Rand
	keySpace  int
	colDomain int
	log       []string
}

func newSQLGen(seed int64) *sqlGen {
	return &sqlGen{rng: rand.New(rand.NewSource(seed)), keySpace: 12, colDomain: 6}
}

func (g *sqlGen) intVal() int64 {
	// 让取值经常落在小集合里，制造匹配、冲突和重复来源行
	if g.rng.Intn(3) == 0 {
		return int64(g.rng.Intn(g.keySpace))
	}
	return int64(g.rng.Intn(g.keySpace * 3))
}

func (g *sqlGen) textVal() string {
	return fmt.Sprintf("'n%d'", g.rng.Intn(g.colDomain))
}

// randCond 生成引用来源/目标列的附加条件，约一半概率返回 nil。
func (g *sqlGen) randCond(srcAlias, tAlias string) Expr {
	if g.rng.Intn(2) == 0 {
		return nil
	}
	col := []string{"a", "b", "c"}[g.rng.Intn(3)]
	alias := []string{srcAlias, tAlias}[g.rng.Intn(2)]
	if alias == "" {
		alias = srcAlias
	}
	op := []string{"=", "<>", "<", ">="}[g.rng.Intn(4)]
	var rhs Expr
	if g.rng.Intn(2) == 0 {
		rhs = &LiteralExpr{Val: IntValue(g.intVal())}
	} else {
		rhs = &LiteralExpr{Val: NullValue()}
		op = "IS NULL"
	}
	if op == "IS NULL" {
		return &UnaryExpr{Op: "IS NULL", Expr: &ColumnExpr{Table: alias, Name: col}}
	}
	return &BinaryExpr{Op: op, Left: &ColumnExpr{Table: alias, Name: col}, Right: rhs}
}
