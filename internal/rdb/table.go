package rdb

import (
	"fmt"
	"sort"
	"sync"
)

// Index 是表上的二级索引。唯一索引在写入时负责冲突检测；
// 非唯一索引同样被维护，可用于展示和后续扩展。
type Index struct {
	Name    string
	Unique  bool
	Columns []int // 指向 Table.Columns 的下标
	// entries: 编码后的索引键 -> 命中的行 id 列表
	entries map[string][]int64
}

// Row 是目标表中的一行。indexKeys 与 Table.Indexes 一一对应，
// 保存该行在每个索引里的实际键，删除/更新时按它精确摘除。
type Row struct {
	ID        int64
	Values    []Value
	indexKeys [][]string
}

type Table struct {
	Name    string
	Columns []ColumnDef
	colIdx  map[string]int
	Indexes []*Index
	Rows    map[int64]*Row

	nextRowID int64
	keyNonce  int64 // 给含 NULL 的索引键制造互不相同的键

	mu sync.RWMutex
}

func newTable(name string, cols []ColumnDef) *Table {
	t := &Table{
		Name:      name,
		Columns:   cols,
		colIdx:    make(map[string]int, len(cols)),
		Rows:      make(map[int64]*Row),
		nextRowID: 1,
	}
	for i, c := range cols {
		if _, dup := t.colIdx[c.Name]; dup {
			return nil
		}
		t.colIdx[c.Name] = i
	}
	return t
}

func (t *Table) columnIndex(name string) (int, bool) {
	i, ok := t.colIdx[name]
	return i, ok
}

func (t *Table) indexNamed(name string) *Index {
	for _, ix := range t.Indexes {
		if ix.Name == name {
			return ix
		}
	}
	return nil
}

// findIndexByColumns 按列集合（顺序敏感）找索引。
func (t *Table) findIndexByColumns(cols []string) *Index {
	for _, ix := range t.Indexes {
		if len(ix.Columns) != len(cols) {
			continue
		}
		match := true
		for i, ci := range ix.Columns {
			if t.Columns[ci].Name != cols[i] {
				match = false
				break
			}
		}
		if match {
			return ix
		}
	}
	return nil
}

// uniqueIndexes 返回全部唯一索引。
func (t *Table) uniqueIndexes() []*Index {
	var out []*Index
	for _, ix := range t.Indexes {
		if ix.Unique {
			out = append(out, ix)
		}
	}
	return out
}

// buildRow 把按列名给出的值组装成物理行，处理默认值、NOT NULL 与类型检查。
// 调用方必须持有表的写锁（或在建表阶段）。
func (t *Table) buildRow(assigned map[string]Expr, env *EvalEnv) (*Row, error) {
	vals := make([]Value, len(t.Columns))
	for i, col := range t.Columns {
		if e, ok := assigned[col.Name]; ok {
			v, err := evalExpr(e, env)
			if err != nil {
				return nil, err
			}
			coerced, err := coerce(v, col.Type, col.Name)
			if err != nil {
				return nil, err
			}
			vals[i] = coerced
		} else if col.Default_ != nil {
			v, err := evalExpr(col.Default_, env)
			if err != nil {
				return nil, err
			}
			coerced, err := coerce(v, col.Type, col.Name)
			if err != nil {
				return nil, err
			}
			vals[i] = coerced
		} else {
			vals[i] = NullValue()
		}
		// NOT NULL 对所有来源的值统一生效，显式插入 NULL 也必须拦下。
		if col.NotNull && vals[i].IsNull() {
			return nil, rdbErr(CodeNotNull, "列 %s 声明为 NOT NULL，不能写入 NULL", col.Name)
		}
	}
	row := &Row{ID: t.nextRowID, Values: vals}
	t.nextRowID++
	row.indexKeys = t.computeIndexKeys(row)
	return row, nil
}

func coerce(v Value, want ValueType, colName string) (Value, error) {
	if v.IsNull() {
		return v, nil
	}
	if v.Type == want {
		return v, nil
	}
	// 允许整型无损写入实型列
	if want == TypeReal && v.Type == TypeInt {
		return RealValue(float64(v.I)), nil
	}
	return v, rdbErr(CodeTypeMismatch, "列 %s 的类型与提供的值 %s 不匹配", colName, v.String())
}

// computeIndexKeys 为行的每个索引生成键。含 NULL 的键追加唯一 nonce，
// 从而多个 NULL 在唯一索引上互不冲突（SQL 标准语义）。
func (t *Table) computeIndexKeys(row *Row) [][]string {
	keys := make([][]string, len(t.Indexes))
	for i, ix := range t.Indexes {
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
			key = fmt.Sprintf("%s\x00n%d", key, t.keyNonce)
		}
		keys[i] = []string{key}
	}
	return keys
}

func (t *Table) addIndexEntries(row *Row) {
	for i, ix := range t.Indexes {
		for _, key := range row.indexKeys[i] {
			ix.entries[key] = append(ix.entries[key], row.ID)
		}
	}
}

func (t *Table) removeIndexEntries(row *Row) {
	for i, ix := range t.Indexes {
		for _, key := range row.indexKeys[i] {
			ids := ix.entries[key]
			out := ids[:0]
			for _, id := range ids {
				if id != row.ID {
					out = append(out, id)
				}
			}
			if len(out) == 0 {
				delete(ix.entries, key)
			} else {
				ix.entries[key] = out
			}
		}
	}
}

// uniqueConflict 检查候选行（ignoreRowID 除外）是否撞上任一唯一索引。
// 返回冲突索引名与已存在的行 id。
func (t *Table) uniqueConflict(candidate *Row, ignoreRowID int64) (string, int64, bool) {
	for _, ix := range t.uniqueIndexes() {
		for _, key := range candidate.indexKeys[ixIndexPos(t, ix)] {
			for _, id := range ix.entries[key] {
				if id != ignoreRowID {
					return ix.Name, id, true
				}
			}
		}
	}
	return "", 0, false
}

func ixIndexPos(t *Table, ix *Index) int {
	for i, x := range t.Indexes {
		if x == ix {
			return i
		}
	}
	return -1
}

// targetConflict 只检查指定列集合的唯一索引，用于 ON CONFLICT(col)。
func (t *Table) targetConflict(ix *Index, candidate *Row, ignoreRowID int64) (int64, bool) {
	pos := ixIndexPos(t, ix)
	for _, key := range candidate.indexKeys[pos] {
		for _, id := range ix.entries[key] {
			if id != ignoreRowID {
				return id, true
			}
		}
	}
	return 0, false
}

// snapshotRows 返回当前全部行的稳定切片（按行 id 排序），用于来源物化与展示。
// 调用方持有至少读锁。
func (t *Table) snapshotRows() []*Row {
	out := make([]*Row, 0, len(t.Rows))
	for _, r := range t.Rows {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
