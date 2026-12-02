package rdb

import (
	"sort"
	"sync"
	"time"
)

// 动作标签，同时用于计划和 RETURNING $action。
const (
	ActionInsert   = "INSERT"
	ActionUpdate   = "UPDATE"
	ActionDelete   = "DELETE"
	ActionSkip     = "SKIP"
	ActionNone     = "NONE" // 来源行没有任何分支命中
	ActionError    = "ERROR"
	ActionConflict = "CONFLICT"
)

// RowTrace 是计划里一行来源数据的完整决策轨迹。
type RowTrace struct {
	SourceRowNum int              `json:"sourceRowNum"`
	SourceRow    map[string]Value `json:"sourceRow"`
	Matched      bool             `json:"matched"`
	MatchedRowID int64            `json:"matchedRowId,omitempty"`
	// Evaluations 按书写顺序记录每个候选分支的判定结果。
	Evaluations []BranchEvaluation `json:"evaluations"`
	Action      string             `json:"action"`
	ClauseIndex int                `json:"clauseIndex"` // -1 表示未命中
	TargetRowID int64              `json:"targetRowId,omitempty"`
	Before      map[string]Value   `json:"before,omitempty"`
	After       map[string]Value   `json:"after,omitempty"`
	Note        string             `json:"note,omitempty"`
}

// BranchEvaluation 记录一条 WHEN 分支对当前来源行的判定。
type BranchEvaluation struct {
	ClauseIndex int    `json:"clauseIndex"`
	Kind        string `json:"kind"`
	AndCond     string `json:"andCond,omitempty"`
	CondResult  *bool  `json:"condResult"` // nil 表示无附加条件
	Taken       bool   `json:"taken"`
	Reason      string `json:"reason,omitempty"`
}

// Plan 是一条写语句的结构化执行计划。
type Plan struct {
	Kind        string     `json:"kind"` // MERGE / INSERT / UPSERT / CREATE ...
	Target      string     `json:"target,omitempty"`
	Steps       []string   `json:"steps"`
	Traces      []RowTrace `json:"traces,omitempty"`
	InsertedIDs []int64    `json:"insertedRowIds,omitempty"`
	UpdatedIDs  []int64    `json:"updatedRowIds,omitempty"`
	DeletedIDs  []int64    `json:"deletedRowIds,omitempty"`
	SkippedIDs  []int64    `json:"skippedRowIds,omitempty"`
}

// Result 是执行一条语句的对外结果。
type Result struct {
	Type          string    `json:"type"` // CREATE_TABLE / CREATE_INDEX / INSERT / MERGE / SELECT
	Table         string    `json:"table,omitempty"`
	Columns       []string  `json:"columns,omitempty"`
	Rows          [][]Value `json:"rows,omitempty"`
	Affected      int       `json:"affected"`
	Plan          *Plan     `json:"plan,omitempty"`
	Events        []Event   `json:"events,omitempty"`
	Error         *Error    `json:"error,omitempty"`
	ElapsedMicros int64     `json:"elapsedMicros"`
}

// DB 是整个小型数据库：内存表集合 + 全局结构锁 + 事件总线。
type DB struct {
	mu     sync.RWMutex // 只保护 tables 这张 map 的增删
	tables map[string]*Table
	bus    *EventBus
}

func NewDB() *DB {
	return &DB{tables: make(map[string]*Table), bus: newEventBus()}
}

func (db *DB) Bus() *EventBus { return db.bus }

func (db *DB) getTable(name string) (*Table, bool) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	t, ok := db.tables[name]
	return t, ok
}

func (db *DB) TableNames() []string {
	db.mu.RLock()
	defer db.mu.RUnlock()
	names := make([]string, 0, len(db.tables))
	for n := range db.tables {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Reset 清空所有表（网页“重置”按钮用）。
func (db *DB) Reset() {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.tables = make(map[string]*Table)
}

// xLock 获取目标表写锁并产生等待/获得事件。同一会话的嵌套调用由
// 每个 Exec 只锁一次保证不会发生，因此这里不做可重入计数。
func xLock(t *Table, session string, ec *eventCollector) {
	if t.mu.TryLock() {
		ec.add(session, EvLockAcquire, t.Name, "立即获得写锁", map[string]any{"mode": "X"})
		return
	}
	start := time.Now()
	ec.add(session, EvLockWait, t.Name, "写锁被其他会话占用，开始等待", map[string]any{"mode": "X"})
	t.mu.Lock()
	ec.add(session, EvLockAcquire, t.Name, "等待后获得写锁",
		map[string]any{"mode": "X", "waitedMicros": time.Since(start).Microseconds()})
}

func rLock(t *Table, session string, ec *eventCollector) {
	if t.mu.TryRLock() {
		ec.add(session, EvLockAcquire, t.Name, "立即获得读锁", map[string]any{"mode": "S"})
		return
	}
	start := time.Now()
	ec.add(session, EvLockWait, t.Name, "读锁等待（有会话正在写入）", map[string]any{"mode": "S"})
	t.mu.RLock()
	ec.add(session, EvLockAcquire, t.Name, "等待后获得读锁",
		map[string]any{"mode": "S", "waitedMicros": time.Since(start).Microseconds()})
}

// ---------- 语句级事务（undo 日志） ----------

// change 记录一次物理修改，出错时按 LIFO 回滚，保证语句原子性。
type change struct {
	kind   string // insert / delete / update
	row    *Row   // insert: 新行；delete: 旧行；update: 旧行
	newRow *Row   // 仅 update
}

type txn struct {
	t       *Table
	changes []change
}

func (tx *txn) insert(row *Row) {
	tx.t.Rows[row.ID] = row
	tx.t.addIndexEntries(row)
	tx.changes = append(tx.changes, change{kind: "insert", row: row})
}

func (tx *txn) delete(row *Row) {
	tx.t.removeIndexEntries(row)
	delete(tx.t.Rows, row.ID)
	tx.changes = append(tx.changes, change{kind: "delete", row: row})
}

// update 用 newRow 替换旧行，newRow 已带新索引键。
func (tx *txn) update(old, newRow *Row) {
	tx.t.removeIndexEntries(old)
	newRow.ID = old.ID
	tx.t.Rows[old.ID] = newRow
	tx.t.addIndexEntries(newRow)
	tx.changes = append(tx.changes, change{kind: "update", row: old, newRow: newRow})
}

// rollback 逆序撤销全部已完成修改，目标表恢复到语句开始时的状态。
func (tx *txn) rollback() {
	for i := len(tx.changes) - 1; i >= 0; i-- {
		c := tx.changes[i]
		switch c.kind {
		case "insert":
			tx.t.removeIndexEntries(c.row)
			delete(tx.t.Rows, c.row.ID)
		case "delete":
			tx.t.Rows[c.row.ID] = c.row
			tx.t.addIndexEntries(c.row)
		case "update":
			tx.t.removeIndexEntries(c.newRow)
			tx.t.Rows[c.row.ID] = c.row
			tx.t.addIndexEntries(c.row)
		}
	}
	tx.changes = nil
}

func valueMap(t *Table, vals []Value) map[string]Value {
	m := make(map[string]Value, len(t.Columns))
	for i, c := range t.Columns {
		m[c.Name] = vals[i]
	}
	return m
}
