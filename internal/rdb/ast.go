package rdb

// 本文件定义 SQL 语句的语法树。所有标识符在解析阶段已折叠为大写
// （双引号标识符除外，保留原样），表达式里的列名统一存大写形式。

// ---------- 表达式 ----------

type Expr interface{ exprNode() }

type LiteralExpr struct{ Val Value }
type ColumnExpr struct {
	// Table 为限定名的表/别名部分（大写），为空表示未限定。
	Table string
	Name  string // 大写（$ 伪列除外）
}
type UnaryExpr struct {
	Op    string // "-" "NOT" "IS NULL" "IS NOT NULL"
	Expr  Expr
	IsNot bool // IS [NOT] NULL 用
}
type BinaryExpr struct {
	Op          string // AND OR = <> < <= > >= + - * / ||
	Left, Right Expr
}
type ParamExpr struct{ Name string } // $action 等伪列

func (*LiteralExpr) exprNode() {}
func (*ColumnExpr) exprNode()  {}
func (*UnaryExpr) exprNode()   {}
func (*BinaryExpr) exprNode()  {}
func (*ParamExpr) exprNode()   {}

// ---------- 公共结构 ----------

type ColumnDef struct {
	Name     string
	Type     ValueType
	NotNull  bool
	Default_ Expr // 可为 nil
}

type SetItem struct {
	Column string
	Value  Expr
}

type MergeSource interface{ sourceNode() }

// ValuesSource 是 VALUES (...),(...) 来源。
type ValuesSource struct {
	Alias   string
	Columns []string
	Rows    [][]Expr
}

// QuerySource 是 (SELECT ...) AS alias(col,...) 来源。
type QuerySource struct {
	Alias   string
	Columns []string
	Select  *SelectStmt
}

func (*ValuesSource) sourceNode() {}
func (*QuerySource) sourceNode()  {}

// MergeClause 对应一条 WHEN 分支。
type MergeClause struct {
	Kind      string // MATCHED / NOT_MATCHED / BY_SOURCE
	AndCond   Expr   // AND <附加条件>，可为 nil
	Action    string // UPDATE / DELETE / INSERT / DO_NOTHING
	SetItems  []SetItem
	InsertCol []string
	InsertVal []Expr
}

// ---------- 语句 ----------

type Stmt interface{ stmtNode() }

type CreateTableStmt struct {
	Name    string
	Columns []ColumnDef
}

type CreateIndexStmt struct {
	Name    string
	Table   string
	Unique  bool
	Columns []string
}

type InsertStmt struct {
	Table     string
	Columns   []string // 为空表示按建表顺序给全部列赋值
	Rows      [][]Expr
	Conflict  *ConflictClause // ON CONFLICT ...
	Returning []Expr
}

// ConflictClause 是 INSERT ... ON CONFLICT 的冲突子句。
type ConflictClause struct {
	// TargetColumns 为 DO UPDATE 指定的冲突目标索引列；DO NOTHING 允许为空。
	TargetColumns []string
	DoUpdate      bool
	SetItems      []SetItem
	Where         Expr // DO UPDATE ... WHERE，不满足则跳过
}

type SelectStmt struct {
	Distinct bool
	Columns  []Expr // 可能是 *
	Star     bool
	From     string
	Where    Expr
}

type MergeStmt struct {
	Target      string
	TargetAlias string
	Source      MergeSource
	On          Expr
	Clauses     []MergeClause
	Returning   []Expr
}

func (*CreateTableStmt) stmtNode() {}
func (*CreateIndexStmt) stmtNode() {}
func (*InsertStmt) stmtNode()      {}
func (*SelectStmt) stmtNode()      {}
func (*MergeStmt) stmtNode()       {}
