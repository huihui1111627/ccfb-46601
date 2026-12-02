package rdb

import (
	"strings"
	"testing"
)

func mustExec(t *testing.T, db *DB, sql string) []*Result {
	t.Helper()
	rs, err := db.Exec("test", sql, false)
	if err != nil {
		t.Fatalf("SQL 执行失败: %v\nSQL: %s", err, sql)
	}
	return rs
}

func setupClockTable(t *testing.T) *DB {
	t.Helper()
	db := NewDB()
	mustExec(t, db, `
		CREATE TABLE clocks (
			id INTEGER NOT NULL,
			name TEXT NOT NULL,
			status TEXT NOT NULL,
			beats INTEGER NOT NULL DEFAULT 0
		);
		CREATE UNIQUE INDEX ux_clocks_id ON clocks(id);
		CREATE UNIQUE INDEX ux_clocks_name ON clocks(name);
	`)
	return db
}

func TestSmokeBasicMerge(t *testing.T) {
	db := setupClockTable(t)
	mustExec(t, db, `INSERT INTO clocks(id,name,status,beats) VALUES (1,'北门','OK',10),(2,'南门','OK',20)`)

	rs := mustExec(t, db, `
		MERGE INTO clocks AS t
		USING (VALUES (1,'北门','DEAD',11),(3,'东门','OK',1)) AS s(id,name,status,beats)
		ON t.id = s.id
		WHEN MATCHED AND s.status = 'DEAD' THEN UPDATE SET status = s.status, beats = s.beats
		WHEN MATCHED THEN DO NOTHING
		WHEN NOT MATCHED THEN INSERT (id,name,status,beats) VALUES (s.id,s.name,s.status,s.beats)
		WHEN NOT MATCHED BY SOURCE THEN UPDATE SET status = 'LOST'
		RETURNING id, name, status, beats, $action
	`)
	r := rs[0]
	if r.Plan == nil || len(r.Plan.Traces) != 3 {
		t.Fatalf("应有 3 条来源+BY SOURCE 轨迹，得到 %+v", r.Plan)
	}
	rows := mustExec(t, db, `SELECT id,name,status,beats FROM clocks WHERE id = 1`)[0].Rows
	if got := rows[0][2].S; got != "DEAD" {
		t.Fatalf("id=1 状态应为 DEAD，得到 %s", got)
	}
	rows = mustExec(t, db, `SELECT status FROM clocks WHERE id = 2`)[0].Rows
	if got := rows[0][0].S; got != "LOST" {
		t.Fatalf("id=2 应被标为 LOST，得到 %s", got)
	}
	rows = mustExec(t, db, `SELECT id FROM clocks WHERE id = 3`)[0].Rows
	if len(rows) != 1 {
		t.Fatalf("id=3 应被插入")
	}
	if len(r.Rows) != 3 {
		t.Fatalf("RETURNING 应返回 3 行，得到 %d", len(r.Rows))
	}
	actions := map[string]string{}
	for _, row := range r.Rows {
		actions[row[0].String()] = row[4].S
	}
	if actions["1"] != "UPDATE" || actions["2"] != "UPDATE" || actions["3"] != "INSERT" {
		t.Fatalf("动作标注错误: %v", actions)
	}
}

func TestCardinalityViolationRollsBack(t *testing.T) {
	db := setupClockTable(t)
	mustExec(t, db, `INSERT INTO clocks(id,name,status,beats) VALUES (1,'北门','OK',10)`)
	before := mustExec(t, db, `SELECT beats FROM clocks WHERE id = 1`)[0].Rows[0][0].I

	_, err := db.Exec("test", `
		MERGE INTO clocks AS t
		USING (VALUES (1,'a',99),(1,'b',100)) AS s(id,name,beats)
		ON t.id = s.id
		WHEN MATCHED THEN UPDATE SET beats = s.beats
	`, false)
	if err == nil || errCode(err) != CodeCardinality {
		t.Fatalf("应报基数违规，得到 %v", err)
	}
	after := mustExec(t, db, `SELECT beats FROM clocks WHERE id = 1`)[0].Rows[0][0].I
	if after != before {
		t.Fatalf("语句失败后不得留下修改，before=%d after=%d", before, after)
	}
}

func TestUpsertConcurrentSameKey(t *testing.T) {
	db := setupClockTable(t)
	const sessions = 8
	errCh := make(chan error, sessions)
	done := make(chan struct{})
	for i := 0; i < sessions; i++ {
		go func() {
			<-done // 同时起跑
			_, err := db.Exec("sess", `
				INSERT INTO clocks(id,name,status,beats) VALUES (7,'西门','OK',1)
				ON CONFLICT(id) DO UPDATE SET beats = clocks.beats + 1
			`, false)
			errCh <- err
		}()
	}
	close(done)
	for i := 0; i < sessions; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("并发 upsert 不应报错: %v", err)
		}
	}
	rows := mustExec(t, db, `SELECT id, beats FROM clocks WHERE id = 7`)[0].Rows
	if len(rows) != 1 {
		t.Fatalf("同键并发后只能有一行，得到 %d 行", len(rows))
	}
	if got := rows[0][1].I; got != int64(sessions) {
		t.Fatalf("8 次 upsert 后 beats 应为 8（无丢失更新），得到 %d", got)
	}
}

func TestUpsertOtherUniqueIndexConflict(t *testing.T) {
	db := setupClockTable(t)
	mustExec(t, db, `INSERT INTO clocks(id,name,status,beats) VALUES (1,'北门','OK',10)`)
	// 目标是 id 不冲突，但 name='北门' 撞另一个唯一索引，必须报错。
	_, err := db.Exec("test", `
		INSERT INTO clocks(id,name,status,beats) VALUES (99,'北门','OK',1)
		ON CONFLICT(id) DO UPDATE SET beats = clocks.beats + 1
	`, false)
	if err == nil || errCode(err) != CodeUniqueViolation {
		t.Fatalf("非目标唯一索引冲突应报错，得到 %v", err)
	}
	cnt := mustExec(t, db, `SELECT id FROM clocks`)[0].Rows
	if len(cnt) != 1 {
		t.Fatalf("失败语句不得插入行，现有 %d 行", len(cnt))
	}
}

func TestSnapshotSelfReference(t *testing.T) {
	db := setupClockTable(t)
	mustExec(t, db, `INSERT INTO clocks(id,name,status,beats) VALUES (1,'北门','OK',10),(2,'南门','OK',20)`)
	// 来源就是目标表自身：只应看到语句开始的两行，新插入的行不会被 BY SOURCE 误删。
	rs := mustExec(t, db, `
		MERGE INTO clocks AS t
		USING (SELECT id, name, 'NEW' AS status, beats FROM clocks WHERE id = 1) AS s(id,name,status,beats)
		ON t.id = s.id
		WHEN MATCHED THEN UPDATE SET status = s.status
		WHEN NOT MATCHED BY SOURCE AND t.beats >= 0 THEN DELETE
	`)
	plan := rs[0].Plan
	if len(plan.Traces) != 2 {
		t.Fatalf("快照物化后应只有 2 条轨迹，得到 %d", len(plan.Traces))
	}
	cnt := mustExec(t, db, `SELECT id FROM clocks`)[0].Rows
	if len(cnt) != 1 || cnt[0][0].I != 1 {
		t.Fatalf("id=2 应被删除且只剩 id=1，得到 %v", cnt)
	}
}

func TestWhereSkipAndExcluded(t *testing.T) {
	db := setupClockTable(t)
	mustExec(t, db, `INSERT INTO clocks(id,name,status,beats) VALUES (1,'北门','OK',10)`)
	// WHERE 不成立 -> 跳过；EXCLUDED 引用插入值。
	mustExec(t, db, `
		INSERT INTO clocks(id,name,status,beats) VALUES (1,'北门','OK',5)
		ON CONFLICT(id) DO UPDATE SET beats = EXCLUDED.beats WHERE EXCLUDED.beats > clocks.beats
	`)
	got := mustExec(t, db, `SELECT beats FROM clocks WHERE id = 1`)[0].Rows[0][0].I
	if got != 10 {
		t.Fatalf("WHERE 不成立应跳过更新，beats 仍为 10，得到 %d", got)
	}
	mustExec(t, db, `
		INSERT INTO clocks(id,name,status,beats) VALUES (1,'北门','OK',15)
		ON CONFLICT(id) DO UPDATE SET beats = EXCLUDED.beats WHERE EXCLUDED.beats > clocks.beats
	`)
	got = mustExec(t, db, `SELECT beats FROM clocks WHERE id = 1`)[0].Rows[0][0].I
	if got != 15 {
		t.Fatalf("WHERE 成立应更新为 15，得到 %d", got)
	}
}

func TestErrorMessagesContainChinese(t *testing.T) {
	db := NewDB()
	_, err := db.Exec("t", "SELECT * FROM nope", false)
	if err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("错误消息应为中文，得到 %v", err)
	}
}
