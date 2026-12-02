package rdb

import (
	"strings"
)

// Parse 把一段可能含多条语句（分号分隔）的 SQL 文本解析成语法树。
func Parse(src string) ([]Stmt, error) {
	toks, err := tokenize(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks}
	var stmts []Stmt
	for {
		p.skipSemicolons()
		if p.peek().Kind == TOK_EOF {
			break
		}
		s, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, s)
		p.skipSemicolons()
	}
	return stmts, nil
}

type parser struct {
	toks []Token
	pos  int
}

func (p *parser) peek() Token        { return p.toks[p.pos] }
func (p *parser) peekAt(k int) Token { return p.toks[min(p.pos+k, len(p.toks)-1)] }
func (p *parser) next() Token        { t := p.toks[p.pos]; p.pos++; return t }

func (p *parser) skipSemicolons() {
	for p.peek().Kind == TOK_PUNCT && p.peek().Text == ";" {
		p.pos++
	}
}

func (p *parser) atPunct(s string) bool {
	t := p.peek()
	return t.Kind == TOK_PUNCT && t.Text == s
}

func (p *parser) acceptPunct(s string) bool {
	if p.atPunct(s) {
		p.pos++
		return true
	}
	return false
}

func (p *parser) expectPunct(s string) error {
	if !p.acceptPunct(s) {
		return rdbErr(CodeSyntax, "语法错误：期望 %q，实际得到 %q（位置 %d）", s, p.peek().Text, p.peek().Pos)
	}
	return nil
}

func (p *parser) atKeyword(s string) bool {
	t := p.peek()
	return t.Kind == TOK_IDENT && isKeyword(t.Text, s)
}

func (p *parser) acceptKeyword(s string) bool {
	if p.atKeyword(s) {
		p.pos++
		return true
	}
	return false
}

func (p *parser) expectKeyword(s string) error {
	if !p.acceptKeyword(s) {
		return rdbErr(CodeSyntax, "语法错误：期望关键字 %s，实际得到 %q（位置 %d）", s, p.peek().Text, p.peek().Pos)
	}
	return nil
}

// expectIdent 取一个标识符；未加引号的已在词法层折叠为大写。
func (p *parser) expectIdent() (string, error) {
	t := p.peek()
	if t.Kind != TOK_IDENT {
		return "", rdbErr(CodeSyntax, "语法错误：期望标识符，实际得到 %q（位置 %d）", t.Text, t.Pos)
	}
	p.pos++
	return t.Text, nil
}

func (p *parser) parseStmt() (Stmt, error) {
	t := p.peek()
	if t.Kind != TOK_IDENT {
		return nil, rdbErr(CodeSyntax, "语法错误：意外的 %q（位置 %d）", t.Text, t.Pos)
	}
	switch {
	case p.atKeyword("CREATE"):
		return p.parseCreate()
	case p.atKeyword("INSERT"):
		return p.parseInsert()
	case p.atKeyword("SELECT"):
		return p.parseSelect()
	case p.atKeyword("MERGE"):
		return p.parseMerge()
	default:
		return nil, rdbErr(CodeSyntax, "语法错误：不支持的语句 %q（位置 %d）", t.Text, t.Pos)
	}
}

// ---------- DDL ----------

func (p *parser) parseCreate() (Stmt, error) {
	p.next() // CREATE
	if p.acceptKeyword("UNIQUE") {
		return p.parseCreateIndex(true)
	}
	if p.acceptKeyword("INDEX") {
		return p.parseCreateIndex(false)
	}
	if p.acceptKeyword("TABLE") {
		return p.parseCreateTable()
	}
	return nil, rdbErr(CodeSyntax, "语法错误：CREATE 后只允许 TABLE / INDEX / UNIQUE INDEX")
}

func (p *parser) parseCreateTable() (Stmt, error) {
	name, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	var cols []ColumnDef
	for {
		colName, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		typ, err := p.parseColumnType()
		if err != nil {
			return nil, err
		}
		def := ColumnDef{Name: colName, Type: typ}
		for {
			switch {
			case p.acceptKeyword("NOT"):
				if err := p.expectKeyword("NULL"); err != nil {
					return nil, err
				}
				def.NotNull = true
			case p.acceptKeyword("PRIMARY"):
				if err := p.expectKeyword("KEY"); err != nil {
					return nil, err
				}
				def.NotNull = true // 主键列隐式非空
			case p.acceptKeyword("DEFAULT"):
				e, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				def.Default_ = e
			default:
				goto colDone
			}
		}
	colDone:
		cols = append(cols, def)
		if p.acceptPunct(",") {
			// 表级约束（PRIMARY KEY(...) / UNIQUE(...)）暂不支持，只支持单列内联约束
			if p.atKeyword("PRIMARY") || p.atKeyword("UNIQUE") || p.atKeyword("CONSTRAINT") {
				return nil, rdbErr(CodeSyntax, "请使用 CREATE [UNIQUE] INDEX 建索引，不支持表级约束子句")
			}
			continue
		}
		break
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	return &CreateTableStmt{Name: name, Columns: cols}, nil
}

func (p *parser) parseColumnType() (ValueType, error) {
	t, err := p.expectIdent()
	if err != nil {
		return TypeNull, err
	}
	switch strings.ToUpper(t) {
	case "INTEGER", "INT", "BIGINT":
		// 兼容 INT(10) 之类的长度声明，直接丢弃
		if p.atPunct("(") {
			if err := p.skipParens(); err != nil {
				return TypeNull, err
			}
		}
		return TypeInt, nil
	case "REAL", "FLOAT", "DOUBLE":
		if p.atPunct("(") {
			if err := p.skipParens(); err != nil {
				return TypeNull, err
			}
		}
		return TypeReal, nil
	case "TEXT", "VARCHAR", "CHAR":
		if p.atPunct("(") {
			if err := p.skipParens(); err != nil {
				return TypeNull, err
			}
		}
		return TypeText, nil
	case "BOOLEAN", "BOOL":
		return TypeBool, nil
	default:
		return TypeNull, rdbErr(CodeSyntax, "不支持的列类型 %q", t)
	}
}

func (p *parser) skipParens() error {
	depth := 0
	for {
		if p.peek().Kind == TOK_EOF {
			return rdbErr(CodeSyntax, "括号未闭合")
		}
		if p.atPunct("(") {
			depth++
			p.pos++
			continue
		}
		if p.atPunct(")") {
			depth--
			p.pos++
			if depth == 0 {
				return nil
			}
			continue
		}
		p.pos++
	}
}

func (p *parser) parseCreateIndex(unique bool) (Stmt, error) {
	// 已经消费 CREATE [UNIQUE]；CREATE INDEX 路径的 INDEX 也已被 parseCreate 消费，
	// UNIQUE 路径的 INDEX 在这里消费。
	if unique {
		if err := p.expectKeyword("INDEX"); err != nil {
			return nil, err
		}
	}
	name, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	if err := p.expectKeyword("ON"); err != nil {
		return nil, err
	}
	table, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	var cols []string
	for {
		c, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		cols = append(cols, c)
		if p.acceptPunct(",") {
			continue
		}
		break
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	return &CreateIndexStmt{Name: name, Table: table, Unique: unique, Columns: cols}, nil
}

// ---------- INSERT / ON CONFLICT ----------

func (p *parser) parseInsert() (Stmt, error) {
	p.next() // INSERT
	if err := p.expectKeyword("INTO"); err != nil {
		return nil, err
	}
	table, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	stmt := &InsertStmt{Table: table}
	if p.acceptPunct("(") {
		for {
			c, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			stmt.Columns = append(stmt.Columns, c)
			if p.acceptPunct(",") {
				continue
			}
			break
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
	}
	if err := p.expectKeyword("VALUES"); err != nil {
		return nil, err
	}
	for {
		if err := p.expectPunct("("); err != nil {
			return nil, err
		}
		var row []Expr
		if !p.atPunct(")") {
			for {
				e, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				row = append(row, e)
				if p.acceptPunct(",") {
					continue
				}
				break
			}
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
		stmt.Rows = append(stmt.Rows, row)
		if p.acceptPunct(",") {
			continue
		}
		break
	}
	if p.acceptKeyword("ON") {
		cc, err := p.parseConflict()
		if err != nil {
			return nil, err
		}
		stmt.Conflict = cc
	}
	if p.acceptKeyword("RETURNING") {
		rets, err := p.parseReturningList()
		if err != nil {
			return nil, err
		}
		stmt.Returning = rets
	}
	return stmt, nil
}

func (p *parser) parseConflict() (*ConflictClause, error) {
	// ON 已消费
	if err := p.expectKeyword("CONFLICT"); err != nil {
		return nil, err
	}
	cc := &ConflictClause{}
	if p.acceptPunct("(") {
		for {
			c, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			cc.TargetColumns = append(cc.TargetColumns, c)
			if p.acceptPunct(",") {
				continue
			}
			break
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
	}
	if p.acceptKeyword("DO") {
		if p.acceptKeyword("NOTHING") {
			return cc, nil
		}
		if err := p.expectKeyword("UPDATE"); err != nil {
			return nil, err
		}
		cc.DoUpdate = true
		if err := p.expectKeyword("SET"); err != nil {
			return nil, err
		}
		items, err := p.parseSetList()
		if err != nil {
			return nil, err
		}
		cc.SetItems = items
		if p.acceptKeyword("WHERE") {
			w, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			cc.Where = w
		}
		return cc, nil
	}
	return nil, rdbErr(CodeSyntax, "ON CONFLICT 后必须是 DO NOTHING 或 DO UPDATE")
}

func (p *parser) parseSetList() ([]SetItem, error) {
	var items []SetItem
	for {
		col, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		if err := p.expectPunct("="); err != nil {
			return nil, err
		}
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		items = append(items, SetItem{Column: col, Value: e})
		if p.acceptPunct(",") {
			continue
		}
		break
	}
	return items, nil
}

func (p *parser) parseReturningList() ([]Expr, error) {
	if p.acceptPunct("*") {
		return []Expr{&ColumnExpr{Name: "*"}}, nil
	}
	var list []Expr
	for {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		list = append(list, e)
		if p.acceptPunct(",") {
			continue
		}
		break
	}
	return list, nil
}

// ---------- SELECT ----------

func (p *parser) parseSelect() (Stmt, error) {
	p.next() // SELECT
	s := &SelectStmt{}
	s.Distinct = p.acceptKeyword("DISTINCT")
	if p.acceptPunct("*") {
		s.Star = true
	} else {
		for {
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			// 支持 SELECT expr AS alias：别名仅用于来源列名推导
			if p.acceptKeyword("AS") {
				if _, err := p.expectIdent(); err != nil {
					return nil, err
				}
			}
			s.Columns = append(s.Columns, e)
			if p.acceptPunct(",") {
				continue
			}
			break
		}
	}
	if p.acceptKeyword("FROM") {
		from, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		s.From = from
	}
	if p.acceptKeyword("WHERE") {
		w, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		s.Where = w
	}
	return s, nil
}

// ---------- MERGE ----------

func (p *parser) parseMerge() (Stmt, error) {
	p.next() // MERGE
	if err := p.expectKeyword("INTO"); err != nil {
		return nil, err
	}
	target, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	m := &MergeStmt{Target: target}
	p.acceptKeyword("AS")
	if p.peek().Kind == TOK_IDENT && !p.atKeyword("USING") {
		alias, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		m.TargetAlias = alias
	}
	if err := p.expectKeyword("USING"); err != nil {
		return nil, err
	}
	src, err := p.parseMergeSource()
	if err != nil {
		return nil, err
	}
	m.Source = src
	if err := p.expectKeyword("ON"); err != nil {
		return nil, err
	}
	on, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	m.On = on
	for p.atKeyword("WHEN") {
		c, err := p.parseMergeClause()
		if err != nil {
			return nil, err
		}
		m.Clauses = append(m.Clauses, c)
	}
	if len(m.Clauses) == 0 {
		return nil, rdbErr(CodeSyntax, "MERGE 至少需要一个 WHEN 分支")
	}
	if p.acceptKeyword("RETURNING") {
		rets, err := p.parseReturningList()
		if err != nil {
			return nil, err
		}
		m.Returning = rets
	}
	return m, nil
}

func (p *parser) parseMergeSource() (MergeSource, error) {
	// 形式一：(VALUES ...) [AS] alias(col,...)  或  VALUES ... [AS] alias(col,...)
	// 形式二：(SELECT ...) [AS] alias(col,...)
	hasParen := p.acceptPunct("(")
	if p.atKeyword("VALUES") {
		p.next()
		vs := &ValuesSource{}
		for {
			if err := p.expectPunct("("); err != nil {
				return nil, err
			}
			var row []Expr
			if !p.atPunct(")") {
				for {
					e, err := p.parseExpr()
					if err != nil {
						return nil, err
					}
					row = append(row, e)
					if p.acceptPunct(",") {
						continue
					}
					break
				}
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
			vs.Rows = append(vs.Rows, row)
			if p.acceptPunct(",") {
				continue
			}
			break
		}
		if hasParen {
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
		}
		if err := p.parseSourceAlias(&vs.Alias, &vs.Columns); err != nil {
			return nil, err
		}
		if len(vs.Columns) == 0 {
			return nil, rdbErr(CodeSyntax, "VALUES 来源必须给出列名别名，例如 AS s(id, name)")
		}
		return vs, nil
	}
	if p.atKeyword("SELECT") {
		if !hasParen {
			return nil, rdbErr(CodeSyntax, "子查询来源必须用括号包围")
		}
		selStmt, err := p.parseSelect()
		if err != nil {
			return nil, err
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
		sel := selStmt.(*SelectStmt)
		qs := &QuerySource{Select: sel}
		if err := p.parseSourceAlias(&qs.Alias, &qs.Columns); err != nil {
			return nil, err
		}
		if len(qs.Columns) == 0 {
			if sel.Star {
				return nil, rdbErr(CodeSyntax, "SELECT * 的来源必须显式给出列名别名")
			}
			for _, c := range sel.Columns {
				ce, ok := c.(*ColumnExpr)
				if !ok || ce.Name == "*" {
					return nil, rdbErr(CodeSyntax, "来源子查询的列必须是简单列名，或显式给出列名别名")
				}
				qs.Columns = append(qs.Columns, ce.Name)
			}
		}
		return qs, nil
	}
	// 形式三：直接引用一张表 USING other_table [AS] alias(...)
	if p.peek().Kind == TOK_IDENT {
		tbl, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		sel := &SelectStmt{Star: true, From: tbl}
		qs := &QuerySource{Select: sel}
		if err := p.parseSourceAlias(&qs.Alias, &qs.Columns); err != nil {
			return nil, err
		}
		if len(qs.Columns) == 0 {
			qs.Alias = tbl // 无别名时用表名本身
		}
		return qs, nil
	}
	return nil, rdbErr(CodeSyntax, "USING 后只支持 VALUES、(SELECT ...) 或一张表")
}

func (p *parser) parseSourceAlias(alias *string, cols *[]string) error {
	p.acceptKeyword("AS")
	if p.peek().Kind != TOK_IDENT {
		return rdbErr(CodeSyntax, "来源必须有别名")
	}
	a, err := p.expectIdent()
	if err != nil {
		return err
	}
	*alias = a
	if p.acceptPunct("(") {
		for {
			c, err := p.expectIdent()
			if err != nil {
				return err
			}
			*cols = append(*cols, c)
			if p.acceptPunct(",") {
				continue
			}
			break
		}
		if err := p.expectPunct(")"); err != nil {
			return err
		}
	}
	return nil
}

func (p *parser) parseMergeClause() (MergeClause, error) {
	p.next() // WHEN
	c := MergeClause{}
	matched := true
	if p.acceptKeyword("NOT") {
		matched = false
	}
	if err := p.expectKeyword("MATCHED"); err != nil {
		return c, err
	}
	if !matched {
		// NOT MATCHED [BY SOURCE]
		if p.acceptKeyword("BY") {
			if err := p.expectKeyword("SOURCE"); err != nil {
				return c, err
			}
			c.Kind = "BY_SOURCE"
		} else {
			c.Kind = "NOT_MATCHED"
		}
	} else {
		c.Kind = "MATCHED"
	}
	if p.acceptKeyword("AND") {
		cond, err := p.parseExpr()
		if err != nil {
			return c, err
		}
		c.AndCond = cond
	}
	if err := p.expectKeyword("THEN"); err != nil {
		return c, err
	}
	switch {
	case p.acceptKeyword("DO"):
		if err := p.expectKeyword("NOTHING"); err != nil {
			return c, err
		}
		c.Action = "DO_NOTHING"
	case p.acceptKeyword("UPDATE"):
		if c.Kind == "NOT_MATCHED" {
			return c, rdbErr(CodeSyntax, "WHEN NOT MATCHED 分支不能执行 UPDATE")
		}
		if err := p.expectKeyword("SET"); err != nil {
			return c, err
		}
		items, err := p.parseSetList()
		if err != nil {
			return c, err
		}
		c.Action, c.SetItems = "UPDATE", items
	case p.acceptKeyword("DELETE"):
		if c.Kind == "NOT_MATCHED" {
			return c, rdbErr(CodeSyntax, "WHEN NOT MATCHED 分支不能执行 DELETE")
		}
		c.Action = "DELETE"
	case p.acceptKeyword("INSERT"):
		if c.Kind != "NOT_MATCHED" {
			return c, rdbErr(CodeSyntax, "INSERT 动作只能出现在 WHEN NOT MATCHED 分支")
		}
		c.Action = "INSERT"
		if p.acceptPunct("(") {
			for {
				col, err := p.expectIdent()
				if err != nil {
					return c, err
				}
				c.InsertCol = append(c.InsertCol, col)
				if p.acceptPunct(",") {
					continue
				}
				break
			}
			if err := p.expectPunct(")"); err != nil {
				return c, err
			}
		}
		if err := p.expectKeyword("VALUES"); err != nil {
			return c, err
		}
		if err := p.expectPunct("("); err != nil {
			return c, err
		}
		if !p.atPunct(")") {
			for {
				e, err := p.parseExpr()
				if err != nil {
					return c, err
				}
				c.InsertVal = append(c.InsertVal, e)
				if p.acceptPunct(",") {
					continue
				}
				break
			}
		}
		if err := p.expectPunct(")"); err != nil {
			return c, err
		}
	default:
		return c, rdbErr(CodeSyntax, "THEN 后只支持 UPDATE / DELETE / INSERT / DO NOTHING")
	}
	return c, nil
}

// ---------- 表达式（优先级爬升） ----------

func (p *parser) parseExpr() (Expr, error) { return p.parseOr() }

func (p *parser) parseOr() (Expr, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.atKeyword("OR") {
		p.next()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = &BinaryExpr{Op: "OR", Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseAnd() (Expr, error) {
	left, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.atKeyword("AND") {
		p.next()
		right, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		left = &BinaryExpr{Op: "AND", Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseNot() (Expr, error) {
	if p.acceptKeyword("NOT") {
		e, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return &UnaryExpr{Op: "NOT", Expr: e}, nil
	}
	return p.parseComparison()
}

func (p *parser) parseComparison() (Expr, error) {
	left, err := p.parseConcat()
	if err != nil {
		return nil, err
	}
	// IS [NOT] NULL
	if p.atKeyword("IS") {
		p.next()
		isNot := p.acceptKeyword("NOT")
		if err := p.expectKeyword("NULL"); err != nil {
			return nil, err
		}
		return &UnaryExpr{Op: "IS NULL", Expr: left, IsNot: isNot}, nil
	}
	t := p.peek()
	if t.Kind == TOK_PUNCT {
		switch t.Text {
		case "=", "<>", "<", "<=", ">", ">=":
			p.next()
			right, err := p.parseConcat()
			if err != nil {
				return nil, err
			}
			return &BinaryExpr{Op: t.Text, Left: left, Right: right}, nil
		}
	}
	return left, nil
}

func (p *parser) parseConcat() (Expr, error) {
	left, err := p.parseAdd()
	if err != nil {
		return nil, err
	}
	for p.peek().Kind == TOK_DOUBLE_PIPE {
		p.next()
		right, err := p.parseAdd()
		if err != nil {
			return nil, err
		}
		left = &BinaryExpr{Op: "||", Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseAdd() (Expr, error) {
	left, err := p.parseMul()
	if err != nil {
		return nil, err
	}
	for p.atPunct("+") || p.atPunct("-") {
		op := p.next().Text
		right, err := p.parseMul()
		if err != nil {
			return nil, err
		}
		left = &BinaryExpr{Op: op, Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseMul() (Expr, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.atPunct("*") || p.atPunct("/") {
		op := p.next().Text
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = &BinaryExpr{Op: op, Left: left, Right: right}
	}
	return left, nil
}

func (p *parser) parseUnary() (Expr, error) {
	if p.atPunct("-") {
		p.next()
		e, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return &UnaryExpr{Op: "-", Expr: e}, nil
	}
	if p.atPunct("+") {
		p.next()
		return p.parseUnary()
	}
	return p.parsePrimary()
}

func (p *parser) parsePrimary() (Expr, error) {
	t := p.peek()
	switch t.Kind {
	case TOK_NUMBER_INT, TOK_NUMBER_REAL, TOK_STRING:
		p.next()
		return &LiteralExpr{Val: t.Val}, nil
	case TOK_PARAM:
		p.next()
		return &ParamExpr{Name: strings.ToUpper(t.Text)}, nil
	case TOK_PUNCT:
		if t.Text == "(" {
			p.next()
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
			return e, nil
		}
		return nil, rdbErr(CodeSyntax, "语法错误：意外的 %q（位置 %d）", t.Text, t.Pos)
	case TOK_IDENT:
		// 关键字字面量
		switch {
		case p.atKeyword("NULL"):
			p.next()
			return &LiteralExpr{Val: NullValue()}, nil
		case p.atKeyword("TRUE"):
			p.next()
			return &LiteralExpr{Val: BoolValue(true)}, nil
		case p.atKeyword("FALSE"):
			p.next()
			return &LiteralExpr{Val: BoolValue(false)}, nil
		}
		// 标识符：普通列或限定列 table.column
		p.next()
		name := t.Text
		if p.atPunct(".") {
			p.next()
			colTok := p.peek()
			if colTok.Kind == TOK_PUNCT && colTok.Text == "*" {
				p.next()
				return &ColumnExpr{Table: name, Name: "*"}, nil
			}
			col, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			return &ColumnExpr{Table: name, Name: col}, nil
		}
		return &ColumnExpr{Name: name}, nil
	}
	return nil, rdbErr(CodeSyntax, "语法错误：意外的 %q（位置 %d）", t.Text, t.Pos)
}
