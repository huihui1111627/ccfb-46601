package rdb

// inspect.go 提供给网页层的只读结构快照接口。

type TableInfo struct {
	Name     string       `json:"name"`
	Columns  []ColumnInfo `json:"columns"`
	Indexes  []IndexInfo  `json:"indexes"`
	RowCount int          `json:"rowCount"`
	Rows     [][]Value    `json:"rows"`
}

type ColumnInfo struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	NotNull    bool   `json:"notNull"`
	HasDefault bool   `json:"hasDefault"`
}

type IndexInfo struct {
	Name    string   `json:"name"`
	Unique  bool     `json:"unique"`
	Columns []string `json:"columns"`
}

func typeName(t ValueType) string {
	switch t {
	case TypeInt:
		return "INTEGER"
	case TypeReal:
		return "REAL"
	case TypeText:
		return "TEXT"
	case TypeBool:
		return "BOOLEAN"
	}
	return "NULL"
}

// Snapshot 返回一张表的结构和全部数据（按行 id 排序），供网页展示。
func (db *DB) Snapshot(name string) (*TableInfo, bool) {
	t, ok := db.getTable(name)
	if !ok {
		return nil, false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	info := &TableInfo{Name: t.Name, RowCount: len(t.Rows)}
	for _, c := range t.Columns {
		info.Columns = append(info.Columns, ColumnInfo{
			Name: c.Name, Type: typeName(c.Type), NotNull: c.NotNull, HasDefault: c.Default_ != nil,
		})
	}
	for _, ix := range t.Indexes {
		cols := make([]string, len(ix.Columns))
		for i, ci := range ix.Columns {
			cols[i] = t.Columns[ci].Name
		}
		info.Indexes = append(info.Indexes, IndexInfo{Name: ix.Name, Unique: ix.Unique, Columns: cols})
	}
	for _, row := range t.snapshotRows() {
		info.Rows = append(info.Rows, append([]Value(nil), row.Values...))
	}
	return info, true
}

// AllSnapshots 返回全部表的快照。
func (db *DB) AllSnapshots() []*TableInfo {
	var out []*TableInfo
	for _, name := range db.TableNames() {
		if info, ok := db.Snapshot(name); ok {
			out = append(out, info)
		}
	}
	return out
}
