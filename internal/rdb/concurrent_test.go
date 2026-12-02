package rdb

import (
	"fmt"
	"sync"
	"testing"
)

// TestConcurrentUpsertStress 是需求 4 的强化压力测试：
// 大量会话对同一批尚不存在的键并发做 INSERT ON CONFLICT DO UPDATE，
// 检查三件事：
//  1. 没有任何会话报错；
//  2. 每个键最终只有一行（无重复）；
//  3. 计数器精确等于成功更新次数（无丢失更新），
//     即结果等价于这些语句的某个串行执行。
func TestConcurrentUpsertStress(t *testing.T) {
	db := NewDB()
	mustExec(t, db, `CREATE TABLE counters (
		key_id INTEGER NOT NULL,
		slug TEXT NOT NULL,
		hits INTEGER NOT NULL,
		owner INTEGER NOT NULL DEFAULT 0
	)`)
	mustExec(t, db, `CREATE UNIQUE INDEX ux_counters_key ON counters(key_id)`)
	mustExec(t, db, `CREATE UNIQUE INDEX ux_counters_slug ON counters(slug)`)

	const (
		keys     = 40
		perKey   = 25 // 每个键被并发 upsert 的次数
		sessions = 16
	)
	total := keys * perKey

	var wg sync.WaitGroup
	errCh := make(chan error, total)
	// 用带缓冲的信号量控制并发度，所有 goroutine 先就绪再一起起跑，
	// 最大化“同一不存在键同时插入”的碰撞概率。
	gate := make(chan struct{})
	sem := make(chan struct{}, sessions)

	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			<-gate
			session := fmt.Sprintf("sess-%d", n%sessions)
			slug := fmt.Sprintf("'k%d'", n%keys)
			sql := fmt.Sprintf(
				"INSERT INTO counters(key_id,slug,hits,owner) VALUES (%d,%s,1,%d) "+
					"ON CONFLICT(key_id) DO UPDATE SET hits = counters.hits + 1",
				n%keys, slug, n)
			if _, err := db.Exec(session, sql, false); err != nil {
				errCh <- err
			}
		}(i)
	}
	close(gate)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发 upsert 不应有错误: %v", err)
	}

	// 校验：每个键恰好一行，hits 精确等于 perKey，slug 也唯一。
	rs := mustExec(t, db, `SELECT key_id, slug, hits FROM counters`)[0]
	if len(rs.Rows) != keys {
		t.Fatalf("应有 %d 行（每键一行），实际 %d 行", keys, len(rs.Rows))
	}
	sumHits := int64(0)
	seenKey := map[int64]bool{}
	seenSlug := map[string]bool{}
	for _, row := range rs.Rows {
		key, slug, hits := row[0].I, row[1].S, row[2].I
		if seenKey[key] {
			t.Fatalf("键 %d 出现重复行", key)
		}
		seenKey[key] = true
		if seenSlug[slug] {
			t.Fatalf("slug %s 出现重复", slug)
		}
		seenSlug[slug] = true
		if hits != int64(perKey) {
			t.Fatalf("键 %d 的 hits=%d，期望 %d（存在丢失或重复更新）", key, hits, perKey)
		}
		sumHits += hits
	}
	if sumHits != int64(total) {
		t.Fatalf("hits 总和 %d 不等于语句总数 %d，结果不可串行化", sumHits, total)
	}
}

// TestConcurrentUpsertDistinctKeys 验证不同键的并发插入各自独立成行、互不覆盖。
func TestConcurrentUpsertDistinctKeys(t *testing.T) {
	db := NewDB()
	mustExec(t, db, `CREATE TABLE t (id INTEGER NOT NULL, v INTEGER NOT NULL)`)
	mustExec(t, db, `CREATE UNIQUE INDEX ux_t_id ON t(id)`)

	const n = 200
	var wg sync.WaitGroup
	gate := make(chan struct{})
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-gate
			_, err := db.Exec("c", fmt.Sprintf(
				"INSERT INTO t(id,v) VALUES (%d,%d) ON CONFLICT(id) DO UPDATE SET v = EXCLUDED.v", id, id*10), false)
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	close(gate)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发插入报错: %v", err)
	}
	rs := mustExec(t, db, `SELECT id, v FROM t`)[0]
	if len(rs.Rows) != n {
		t.Fatalf("应有 %d 行，实际 %d", n, len(rs.Rows))
	}
	for _, row := range rs.Rows {
		if row[1].I != row[0].I*10 {
			t.Fatalf("行 %d 的值被覆盖错误: v=%d", row[0].I, row[1].I)
		}
	}
}

// TestConcurrentMergeAndUpsert 混合 MERGE 与 upsert 并发，验证表级锁串行化下
// 不出现重复行、不 panic，且唯一约束始终成立。
// 预置全部键，使 MERGE 只走 MATCHED 更新路径（NOT MATCHED 插入撞键本就该报错，
// 那条路径由专门的唯一冲突测试覆盖），从而这里预期零错误。
func TestConcurrentMergeAndUpsert(t *testing.T) {
	db := NewDB()
	mustExec(t, db, `CREATE TABLE inv (id INTEGER NOT NULL, code TEXT NOT NULL, qty INTEGER NOT NULL)`)
	mustExec(t, db, `CREATE UNIQUE INDEX ux_inv_id ON inv(id)`)
	mustExec(t, db, `CREATE UNIQUE INDEX ux_inv_code ON inv(code)`)
	const keyCount = 15
	for k := 0; k < keyCount; k++ {
		mustExec(t, db, fmt.Sprintf(
			"INSERT INTO inv(id,code,qty) VALUES (%d,'c%d',0)", k, k))
	}

	const rounds = 30
	var wg sync.WaitGroup
	gate := make(chan struct{})
	errCh := make(chan error, rounds*2)
	for r := 0; r < rounds; r++ {
		id := r % keyCount
		// upsert 写线程
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			<-gate
			_, err := db.Exec("upserter", fmt.Sprintf(
				"INSERT INTO inv(id,code,qty) VALUES (%d,'c%d',1) ON CONFLICT(id) DO UPDATE SET qty = inv.qty + 1",
				k, k), false)
			if err != nil {
				errCh <- err
			}
		}(id)
		// merge 写线程（键已存在，必走 MATCHED）
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			<-gate
			sql := fmt.Sprintf(
				"MERGE INTO inv AS t USING (VALUES (%d,'c%d',5)) AS s(id,code,qty) ON t.id = s.id "+
					"WHEN MATCHED THEN UPDATE SET qty = t.qty + s.qty "+
					"WHEN NOT MATCHED THEN INSERT (id,code,qty) VALUES (s.id,s.code,s.qty)", k, k)
			if _, err := db.Exec("merger", sql, false); err != nil {
				errCh <- err
			}
		}(id)
	}
	close(gate)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("混合并发报错: %v", err)
	}
	rs := mustExec(t, db, `SELECT id, code FROM inv`)[0]
	if len(rs.Rows) != keyCount {
		t.Fatalf("行数应保持 %d，实际 %d", keyCount, len(rs.Rows))
	}
	seenID := map[int64]bool{}
	seenCode := map[string]bool{}
	for _, row := range rs.Rows {
		if seenID[row[0].I] {
			t.Fatalf("id %d 重复", row[0].I)
		}
		if seenCode[row[1].S] {
			t.Fatalf("code %s 重复", row[1].S)
		}
		seenID[row[0].I] = true
		seenCode[row[1].S] = true
	}
}

// TestConcurrentMergeInsertConflictRollsBack 验证多个 MERGE 并发插同一新键时，
// 表写锁把它们串行化：第一个插入，后续全部走 MATCHED 更新。
// 最终键 1 只有一行、v 被累加 n-1 次，无任何错误——结果等价于某个串行顺序。
func TestConcurrentMergeInsertConflictRollsBack(t *testing.T) {
	db := NewDB()
	mustExec(t, db, `CREATE TABLE m (id INTEGER NOT NULL, v INTEGER NOT NULL)`)
	mustExec(t, db, `CREATE UNIQUE INDEX ux_m_id ON m(id)`)

	const n = 20
	var wg sync.WaitGroup
	gate := make(chan struct{})
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			_, err := db.Exec("m",
				"MERGE INTO m AS t USING (VALUES (1,1)) AS s(id,v) ON t.id = s.id "+
					"WHEN MATCHED THEN UPDATE SET v = t.v + 1 "+
					"WHEN NOT MATCHED THEN INSERT (id,v) VALUES (s.id,s.v)", false)
			if err != nil {
				errCh <- err
			}
		}()
	}
	close(gate)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("串行化后不应有错误: %v", err)
	}
	rs := mustExec(t, db, `SELECT id, v FROM m`)[0]
	if len(rs.Rows) != 1 {
		t.Fatalf("键 1 最终只能有一行，实际 %d 行", len(rs.Rows))
	}
	// 第一个 MERGE 插入 v=1，其余 n-1 个各加 1，最终 v=n。
	if got := rs.Rows[0][1].I; got != int64(n) {
		t.Fatalf("v 应为 %d（1 次插入 + %d 次更新），实际 %d，存在丢失更新", n, n-1, got)
	}
}
