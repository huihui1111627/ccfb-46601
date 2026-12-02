package rdb

import "testing"

func TestNotNullEnforcedOnExplicitNull(t *testing.T) {
	db := NewDB()
	mustExec(t, db, `CREATE TABLE t (a INTEGER NOT NULL, b INTEGER)`)

	// 显式插入 NULL 必须被拒。
	if _, err := db.Exec("x", "INSERT INTO t(a,b) VALUES (NULL,1)", false); err == nil || errCode(err) != CodeNotNull {
		t.Fatalf("显式 NULL 插入 NOT NULL 列应失败，得到 %v", err)
	}
	// 缺列且无默认值也必须被拒。
	if _, err := db.Exec("x", "INSERT INTO t(b) VALUES (1)", false); err == nil || errCode(err) != CodeNotNull {
		t.Fatalf("缺 NOT NULL 列应失败，得到 %v", err)
	}
	// 有默认值时缺列走默认值，应成功。
	mustExec(t, db, `CREATE TABLE t2 (a INTEGER NOT NULL DEFAULT 5, b INTEGER)`)
	mustExec(t, db, `INSERT INTO t2(b) VALUES (1)`)
	got := mustExec(t, db, `SELECT a FROM t2`)[0].Rows[0][0].I
	if got != 5 {
		t.Fatalf("默认值应为 5，得到 %d", got)
	}
	// upsert 的 UPDATE 把列改成 NULL 也应被拒。
	mustExec(t, db, `CREATE TABLE t3 (id INTEGER NOT NULL, v INTEGER NOT NULL)`)
	mustExec(t, db, `CREATE UNIQUE INDEX ux_t3 ON t3(id)`)
	mustExec(t, db, `INSERT INTO t3(id,v) VALUES (1,10)`)
	if _, err := db.Exec("x",
		`INSERT INTO t3(id,v) VALUES (1,NULL) ON CONFLICT(id) DO UPDATE SET v = EXCLUDED.v`, false); err == nil {
		t.Fatal("upsert 更新成 NULL 应被 NOT NULL 拒绝")
	}
	// 失败后原行不变。
	if got := mustExec(t, db, `SELECT v FROM t3`)[0].Rows[0][0].I; got != 10 {
		t.Fatalf("失败语句后 v 应仍为 10，得到 %d", got)
	}
}

func TestDryRunRollsBackNothing(t *testing.T) {
	db := setupClockTable(t)
	rs, err := db.Exec("x", `INSERT INTO clocks(id,name,status,beats) VALUES (9,'试','OK',1)`, true)
	if err != nil {
		t.Fatal(err)
	}
	if rs[0].Plan == nil {
		t.Fatal("dryRun 应返回计划")
	}
	cnt := mustExec(t, db, `SELECT id FROM clocks`)[0].Rows
	if len(cnt) != 0 {
		t.Fatalf("dryRun 不得落库，现有 %d 行", len(cnt))
	}
}

func TestMultiUniqueIndexAllChecked(t *testing.T) {
	db := setupClockTable(t)
	mustExec(t, db, `INSERT INTO clocks(id,name,status,beats) VALUES (1,'北门','OK',10)`)
	// 普通插入撞任一唯一索引都失败。
	if _, err := db.Exec("x", `INSERT INTO clocks(id,name,status,beats) VALUES (1,'别的门','OK',1)`, false); err == nil || errCode(err) != CodeUniqueViolation {
		t.Fatalf("撞 id 唯一索引应失败，得到 %v", err)
	}
	if _, err := db.Exec("x", `INSERT INTO clocks(id,name,status,beats) VALUES (99,'北门','OK',1)`, false); err == nil || errCode(err) != CodeUniqueViolation {
		t.Fatalf("撞 name 唯一索引应失败，得到 %v", err)
	}
	// 失败不留行。
	cnt := mustExec(t, db, `SELECT id FROM clocks`)[0].Rows
	if len(cnt) != 1 {
		t.Fatalf("失败语句后应仍只有 1 行，得到 %d", len(cnt))
	}
}

func TestBranchOrderingFirstMatchWins(t *testing.T) {
	db := setupClockTable(t)
	mustExec(t, db, `INSERT INTO clocks(id,name,status,beats) VALUES (1,'北门','OK',10)`)
	// 两个 MATCHED 分支条件都成立时，必须只执行书写在前的那个（DELETE）。
	mustExec(t, db, `
		MERGE INTO clocks AS t
		USING (VALUES (1,5)) AS s(id,beats)
		ON t.id = s.id
		WHEN MATCHED THEN DELETE
		WHEN MATCHED THEN UPDATE SET beats = s.beats
	`)
	cnt := mustExec(t, db, `SELECT id FROM clocks`)[0].Rows
	if len(cnt) != 0 {
		t.Fatalf("第一个分支 DELETE 应生效，表应清空，剩 %d 行", len(cnt))
	}
}

func TestNullsAreDistinctInUniqueIndex(t *testing.T) {
	db := NewDB()
	mustExec(t, db, `CREATE TABLE t (id INTEGER, v INTEGER)`)
	mustExec(t, db, `CREATE UNIQUE INDEX ux_t_id ON t(id)`)
	// SQL 标准：多个 NULL 互不相同，唯一索引允许。
	mustExec(t, db, `INSERT INTO t(id,v) VALUES (NULL,1),(NULL,2)`)
	if got := len(mustExec(t, db, `SELECT v FROM t`)[0].Rows); got != 2 {
		t.Fatalf("两个 NULL id 应都能插入，得到 %d 行", got)
	}
}
