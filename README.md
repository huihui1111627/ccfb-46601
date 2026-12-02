# 钟楼报时合并写入演示（clockmerge）

一个用 Go 从零实现的小型关系数据库合并写入引擎，配一个可视化网页。
解决"两个同步程序同时跑导致同一座钟楼被插两行、重复来源行互相覆盖"的问题：
用 **MERGE 多分支合并**、**INSERT ... ON CONFLICT 插入转更新**、表级锁串行化和
语句级 undo 日志，保证并发下不重复、不丢更新、失败不留半成品。

## 运行

```bash
go run ./cmd/server -addr :8080
# 浏览器打开 http://localhost:8080
```

网页上可以：
- 输入 SQL 看**执行计划**：每一行来源数据匹配到没有、走了哪个 WHEN 分支、
  目标表哪些行被插入/更新/删除/跳过；
- 看 **RETURNING** 返回的每一行数据和它的动作（`$action`）；
- 右下角"并发演练场"一键发起 8 路同键写入，右侧 SSE 实时显示
  锁等待（`lock-wait`）、获得锁（`lock-acquire`）、冲突（`conflict`）、决策（`decision`）；
- "只看计划"模式只解析和模拟，不落任何修改。

## 自测

```bash
go test ./... -race -count=1
```

- `TestDifferentialRandom`：固定种子（`20261203`）随机生成 600 轮表数据和合并语句，
  覆盖多分支、附加条件、重复匹配、多个唯一索引、来源引用目标表自身；
  引擎结果与一个**完全独立的逐行暴力模拟器**（`refsim.go`，自带表结构和求值器，
  只复用 AST）逐表逐行对照，并要求双方对成功/失败的判断一致。
- `TestConcurrent*`：大量并发插入转更新，断言无重复行、无丢失更新、
  计数器精确等于语句数（结果等价于某个串行顺序）；`-race` 下无数据竞争。

## 支持的 SQL 语法

```sql
-- 建表 / 建唯一索引（可建多个）
CREATE TABLE clocks (
  id INTEGER NOT NULL,
  name TEXT NOT NULL,
  status TEXT NOT NULL,
  beats INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX ux_clocks_id ON clocks(id);
CREATE UNIQUE INDEX ux_clocks_name ON clocks(name);

-- MERGE：三类 WHEN 分支，每类可写多条带 AND 附加条件，按书写顺序取第一个满足者
MERGE INTO clocks AS t
USING (VALUES (1,'北门','DEAD',11),(3,'东门','OK',1)) AS s(id,name,status,beats)
ON t.id = s.id
WHEN MATCHED AND s.status = 'DEAD' THEN
  UPDATE SET status = s.status, beats = s.beats
WHEN MATCHED THEN DO NOTHING
WHEN NOT MATCHED THEN
  INSERT (id,name,status,beats) VALUES (s.id,s.name,s.status,s.beats)
WHEN NOT MATCHED BY SOURCE AND t.beats >= 0 THEN
  UPDATE SET status = 'LOST'
RETURNING id, name, status, beats, $action;

-- 来源也可以是一条查询（含引用目标表自身，按语句开始快照物化）
MERGE INTO clocks AS t
USING (SELECT id, name, status, beats FROM staging WHERE id > 0) AS s(...)
ON t.id = s.id WHEN MATCHED THEN UPDATE SET ... ;

-- 插入遇唯一键冲突转更新；EXCLUDED 引用本次本想插入的值，WHERE 可决定本次不更新
INSERT INTO clocks(id,name,status,beats) VALUES (1,'北门','OK',15)
ON CONFLICT(id) DO UPDATE
SET beats = EXCLUDED.beats
WHERE EXCLUDED.beats > clocks.beats;

-- 也可以冲突时什么都不做
INSERT INTO clocks(...) VALUES (...) ON CONFLICT DO NOTHING;

SELECT ... FROM table [WHERE ...] [DISTINCT];
```

类型：`INTEGER`、`REAL`、`TEXT`、`BOOLEAN`、`NULL`。比较运算 `= <> < <= > >=`、
逻辑 `AND OR NOT`（三值逻辑）、算术 `+ - * /`、文本连接 `||`、`IS [NOT] NULL`。
唯一索引里多个 `NULL` 互不相同（SQL 标准语义）。

## 七项需求如何落实

| # | 需求 | 实现位置 |
|---|------|----------|
| 1 | 三类情况各可写多个带附加条件分支，按书写顺序取第一个满足者 | `merge.go` 的 `pickClause` + 分支按 `MATCHED/NOT_MATCHED/BY_SOURCE` 分类保序 |
| 2 | 同一目标行被多个来源行匹配 → 整条报错且不留修改 | `merge.go` 基数检查（`CodeCardinality`）+ `txn.rollback()` undo 日志 |
| 3 | 冲突转更新可引用本想插入的值、可加条件不更新、同语句刚插的行也算冲突 | `upsert.go` 的 `EXCLUDED` 伪表、`WHERE`、索引即时维护 |
| 4 | 两会话同时插同一不存在的键 → 只一行、都不报错、等价串行 | 表级写锁 `xLock` 串行化；`TestConcurrentUpsertStress` 验证 |
| 5 | 语句返回每行受影响数据和动作 | `RETURNING ... $action`，`returning.go` |
| 6 | 多个唯一索引任一冲突都发现，只指定一个转更新，其余报错 | `upsert.go` 先查目标冲突行，其他索引撞"别的行"即 `CodeUniqueViolation` |
| 7 | 来源引用目标表自身时按语句开始快照物化再统一修改 | `merge.go` 写锁内 `materializeSource` + `snapshotRows()` |

## 关键设计

- **锁粒度**：表级 `sync.RWMutex`。写语句全程持写锁，在锁内物化来源，
  杜绝"读快照→释放→拿写锁"之间被他人改动造成的丢失更新。锁等待通过事件总线暴露给网页。
- **语句原子性**：每条写语句维护 undo 日志（`database.go` 的 `txn`），
  任何一步失败按 LIFO 逆序撤销，表和所有索引恢复到语句开始状态。
- **唯一索引**：每个索引一张 `编码键 -> 行ID列表` 的 map；含 NULL 的键追加 nonce，
  使 NULL 互不冲突。插入/更新/删除同步维护全部索引。
- **工作状态**：MERGE 在快照副本上维护 `current` 行，分支条件和 SET 表达式
  看到同语句前序动作的结果（标准 SQL 的当前值语义）。

## 目录结构

```
internal/rdb/      引擎：词法/语法分析、表达式求值、表与索引、MERGE、upsert、事务、事件
  refsim.go        独立暴力模拟器（差分测试参照，不经过引擎的表/锁/事务）
  *_test.go        差分随机测试、并发压力测试、约束与分支回归测试
internal/server/   HTTP API 与 SSE
internal/web/      单页演示台（go:embed 内嵌）
cmd/server/        入口
```
