package rdb

import (
	"fmt"
	"testing"
)

// TestDifferentialRandom 是核心自测：固定种子随机生成表数据和合并语句，
// 引擎与独立暴力模拟器跑完全相同的语句流，逐表逐行对照最终内容，
// 并要求双方对“报错/成功”的判断一致（尤其基数违规和唯一冲突）。
func TestDifferentialRandom(t *testing.T) {
	const iterations = 600
	const seed = int64(20261203)
	g := newSQLGen(seed)

	for iter := 0; iter < iterations; iter++ {
		g.log = g.log[:0]
		engine := NewDB()
		ref := newRefDB()

		// 同一套 DDL：两个唯一索引，覆盖多索引冲突场景。
		ddl := []string{
			`CREATE TABLE target (
				pk INTEGER NOT NULL,
				code TEXT NOT NULL,
				a INTEGER NOT NULL,
				b INTEGER NOT NULL,
				c INTEGER NOT NULL
			)`,
			`CREATE UNIQUE INDEX ux_target_pk ON target(pk)`,
			`CREATE UNIQUE INDEX ux_target_code ON target(code)`,
			`CREATE TABLE source (
				pk INTEGER NOT NULL,
				code TEXT NOT NULL,
				a INTEGER NOT NULL,
				b INTEGER NOT NULL,
				c INTEGER NOT NULL
			)`,
			`CREATE UNIQUE INDEX ux_source_pk ON source(pk)`,
		}
		var stmts []Stmt
		for _, q := range ddl {
			g.log = append(g.log, q)
			parsed, err := Parse(q)
			if err != nil {
				t.Fatalf("iter %d DDL 解析失败: %v", iter, err)
			}
			stmts = append(stmts, parsed...)
		}
		// 随机初始数据（行数受 code 域大小封顶）。
		stmts = append(stmts, g.randSeedInserts("target", 4+g.rng.Intn(3))...)
		stmts = append(stmts, g.randSeedInserts("source", 3+g.rng.Intn(3))...)
		// 一批合并语句。
		n := 4 + g.rng.Intn(5)
		for k := 0; k < n; k++ {
			stmts = append(stmts, g.randMergeOrUpsert(t, iter))
		}

		for si, st := range stmts {
			_, engErr := engine.execParsed(st)
			refErr := ref.apply(st)
			if !sameFailureKind(engErr, refErr) {
				t.Fatalf(`iter %d 语句 %d 成功/失败判断不一致
引擎: %v
参照: %v
生成语句序列:
%s`, iter, si, engErr, refErr, joinLog(g.log))
			}
			if engErr == nil {
				if err := compareTablesDebug(iter, si, engine, ref); err != nil {
					t.Fatalf("%v\n生成语句序列:\n%s", err, joinLog(g.log))
				}
			}
		}
	}
}

func joinLog(log []string) string {
	out := ""
	for i, q := range log {
		out += fmt.Sprintf("-- stmt %d\n%s;\n", i, q)
	}
	return out
}

func compareTablesDebug(iter, si int, engine *DB, ref *refDB) error {
	for name, rt := range ref.tables {
		et, ok := engine.getTable(name)
		if !ok {
			return fmt.Errorf("iter %d stmt %d: 引擎缺少表 %s", iter, si, name)
		}
		var engRows [][]Value
		for _, row := range et.snapshotRows() {
			engRows = append(engRows, append([]Value(nil), row.Values...))
		}
		sortRows(engRows)
		refRows := dumpRef(rt)
		if len(engRows) != len(refRows) {
			return fmt.Errorf("iter %d stmt %d 表 %s 行数不一致: 引擎 %d 参照 %d\n引擎: %v\n参照: %v",
				iter, si, name, len(engRows), len(refRows), engRows, refRows)
		}
		for i := range engRows {
			for j := range engRows[i] {
				if !engRows[i][j].Equals(refRows[i][j]) {
					return fmt.Errorf("iter %d stmt %d 表 %s 行 %d 列 %d 不一致: 引擎 %v 参照 %v",
						iter, si, name, i, j, engRows[i], refRows[i])
				}
			}
		}
	}
	return nil
}

func (db *DB) execParsed(st Stmt) (*Result, error) {
	ec := &eventCollector{bus: db.bus}
	r := db.execOne("diff", st, ec, false)
	if r.Error != nil {
		return r, r.Error
	}
	return r, nil
}

// sameFailureKind 比较两边是否在同一类错误上失败（成功对成功也算一致）。
func sameFailureKind(a, b error) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return errCode(a) == errorHead(b)
}

func errorHead(err error) string {
	msg := err.Error()
	for _, code := range []string{
		CodeCardinality, CodeUniqueViolation, CodeNotNull,
		CodeValueCount, CodeTypeMismatch, CodeUndefinedColumn,
	} {
		if len(msg) >= len(code) && msg[:len(code)] == code {
			return code
		}
	}
	return "OTHER"
}

func compareTables(t *testing.T, iter, si int, engine *DB, ref *refDB) {
	t.Helper()
	for name, rt := range ref.tables {
		et, ok := engine.getTable(name)
		if !ok {
			t.Fatalf("iter %d stmt %d: 引擎缺少表 %s", iter, si, name)
		}
		var engRows [][]Value
		for _, row := range et.snapshotRows() {
			engRows = append(engRows, append([]Value(nil), row.Values...))
		}
		sortRows(engRows)
		refRows := dumpRef(rt)
		if len(engRows) != len(refRows) {
			t.Fatalf("iter %d stmt %d 表 %s 行数不一致: 引擎 %d 参照 %d\n引擎: %v\n参照: %v",
				iter, si, name, len(engRows), len(refRows), engRows, refRows)
		}
		for i := range engRows {
			for j := range engRows[i] {
				if !engRows[i][j].Equals(refRows[i][j]) {
					t.Fatalf("iter %d stmt %d 表 %s 行 %d 列 %d 不一致: 引擎 %v 参照 %v",
						iter, si, name, i, j, engRows[i], refRows[i])
				}
			}
		}
	}
}

func (g *sqlGen) randSeedInserts(table string, n int) []Stmt {
	// code 域只有 colDomain 个取值，唯一约束下最多能插这么多行，
	// 超出会造成重试死循环，这里直接封顶。
	if n > g.colDomain {
		n = g.colDomain
	}
	out := make([]Stmt, 0, n)
	usedPK := map[int64]bool{}
	usedCode := map[string]bool{}
	attempts := 0
	for i := 0; i < n; {
		attempts++
		if attempts > 10000 {
			break
		}
		pk := int64(g.rng.Intn(g.keySpace * 2))
		code := fmt.Sprintf("'c%d'", g.rng.Intn(g.colDomain))
		// 初始数据保持唯一，避免插入阶段就失败、缩小后面合并的测试面
		if usedPK[pk] || usedCode[code] {
			continue
		}
		usedPK[pk] = true
		usedCode[code] = true
		q := fmt.Sprintf(
			"INSERT INTO %s(pk,code,a,b,c) VALUES (%d,%s,%d,%d,%d)",
			table, pk, code, g.rng.Intn(20), g.rng.Intn(20), g.rng.Intn(20))
		g.log = append(g.log, q)
		parsed, err := Parse(q)
		if err != nil {
			panic(err)
		}
		out = append(out, parsed...)
		i++
	}
	return out
}

func (g *sqlGen) randMergeOrUpsert(t *testing.T, iter int) Stmt {
	t.Helper()
	if g.rng.Intn(2) == 0 {
		return g.randUpsert()
	}
	return g.randMerge()
}

func (g *sqlGen) randUpsert() Stmt {
	// 目标列在 pk / code 两个唯一索引间随机，覆盖多索引目标选择。
	target := []string{"pk", "code"}[g.rng.Intn(2)]
	rows := 1 + g.rng.Intn(4)
	var rowSQL string
	for i := 0; i < rows; i++ {
		if i > 0 {
			rowSQL += ","
		}
		rowSQL += fmt.Sprintf("(%d,'c%d',%d,%d,%d)",
			g.intVal(), g.rng.Intn(g.colDomain),
			g.rng.Intn(20), g.rng.Intn(20), g.rng.Intn(20))
	}
	var sql string
	if g.rng.Intn(3) == 0 {
		sql = fmt.Sprintf(`INSERT INTO target(pk,code,a,b,c) VALUES %s ON CONFLICT(%s) DO NOTHING`,
			rowSQL, target)
	} else {
		where := ""
		if g.rng.Intn(2) == 0 {
			where = " WHERE EXCLUDED.a >= target.a"
		}
		sql = fmt.Sprintf(`INSERT INTO target(pk,code,a,b,c) VALUES %s
			ON CONFLICT(%s) DO UPDATE SET a = EXCLUDED.a, b = target.b + EXCLUDED.b%s`,
			rowSQL, target, where)
	}
	parsed, err := Parse(sql)
	if err != nil {
		panic(fmt.Sprintf("生成语句解析失败: %v\n%s", err, sql))
	}
	g.log = append(g.log, sql)
	return parsed[0]
}

func (g *sqlGen) randMerge() Stmt {
	// 来源在“内联 VALUES（含重复 pk，制造基数违规）”和“source 表查询”间随机。
	var sql string
	if g.rng.Intn(2) == 0 {
		rows := 1 + g.rng.Intn(5)
		var body string
		for i := 0; i < rows; i++ {
			if i > 0 {
				body += ","
			}
			body += fmt.Sprintf("(%d,'c%d',%d,%d,%d)",
				g.intVal(), g.rng.Intn(g.colDomain),
				g.rng.Intn(20), g.rng.Intn(20), g.rng.Intn(20))
		}
		sql = fmt.Sprintf(`MERGE INTO target AS t
			USING (VALUES %s) AS s(pk,code,a,b,c)
			ON t.pk = s.pk
			%s`, body, g.randClauses("s"))
	} else {
		// 来源引用目标表自身（需求 7 的快照语义）也随机覆盖。
		from := []string{"source", "target"}[g.rng.Intn(2)]
		where := ""
		if g.rng.Intn(2) == 0 {
			where = fmt.Sprintf(" WHERE %s.a >= %d", from, g.rng.Intn(10))
		}
		sql = fmt.Sprintf(`MERGE INTO target AS t
			USING (SELECT pk, code, a, b, c FROM %s%s) AS s(pk,code,a,b,c)
			ON t.pk = s.pk
			%s`, from, where, g.randClauses("s"))
	}
	parsed, err := Parse(sql)
	if err != nil {
		panic(fmt.Sprintf("生成 MERGE 解析失败: %v\n%s", err, sql))
	}
	g.log = append(g.log, sql)
	return parsed[0]
}

// randClauses 生成多分支、带附加条件的 WHEN 子句，三类分支都可能出现，
// 每类 0~2 条，顺序在各类内部保持随机生成顺序。
// 附加条件里的别名必须与分支语义匹配：
//   - MATCHED：来源、目标别名都可用；
//   - NOT MATCHED：只有来源行，只能引用来源别名；
//   - BY SOURCE：只有目标行，只能引用目标别名。
func (g *sqlGen) randClauses(srcAlias string) string {
	var out string
	// MATCHED 分支
	if n := g.rng.Intn(3); n > 0 {
		for i := 0; i < n; i++ {
			cond := g.condText(srcAlias, "t")
			act := []string{
				"UPDATE SET a = s.a, b = t.b + 1",
				"DELETE",
				"DO NOTHING",
			}[g.rng.Intn(3)]
			out += " WHEN MATCHED" + cond + " THEN " + act
		}
	}
	// NOT MATCHED 分支
	if n := g.rng.Intn(3); n > 0 {
		for i := 0; i < n; i++ {
			cond := g.condText(srcAlias, srcAlias)
			if g.rng.Intn(2) == 0 {
				out += " WHEN NOT MATCHED" + cond +
					" THEN INSERT (pk,code,a,b,c) VALUES (s.pk,s.code,s.a,s.b,s.c)"
			} else {
				out += " WHEN NOT MATCHED" + cond + " THEN DO NOTHING"
			}
		}
	}
	// BY SOURCE 分支
	if n := g.rng.Intn(3); n > 0 {
		for i := 0; i < n; i++ {
			cond := g.condText("t", "t")
			act := []string{
				"UPDATE SET a = t.a + 1",
				"DELETE",
				"DO NOTHING",
			}[g.rng.Intn(3)]
			out += " WHEN NOT MATCHED BY SOURCE" + cond + " THEN " + act
		}
	}
	if out == "" {
		out = " WHEN MATCHED THEN DO NOTHING"
	}
	return out
}

func (g *sqlGen) condText(srcAlias, tAlias string) string {
	if g.rng.Intn(2) == 0 {
		return ""
	}
	col := []string{"a", "b", "c"}[g.rng.Intn(3)]
	alias := []string{srcAlias, tAlias}[g.rng.Intn(2)]
	switch g.rng.Intn(4) {
	case 0:
		return fmt.Sprintf(" AND %s.%s = %d", alias, col, g.rng.Intn(20))
	case 1:
		return fmt.Sprintf(" AND %s.%s >= %d", alias, col, g.rng.Intn(20))
	case 2:
		return fmt.Sprintf(" AND %s.%s <> %d", alias, col, g.rng.Intn(20))
	default:
		return fmt.Sprintf(" AND %s.%s IS NOT NULL", alias, col)
	}
}
