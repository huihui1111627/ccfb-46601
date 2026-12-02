package rdb

// EvalEnv 是表达式求值环境。Rows 按优先级从前到后查找未限定列；
// 限定列通过 Table 精确匹配。Param 承载 $action 等伪列。
type EvalEnv struct {
	Rows  []NamedRow
	Param map[string]Value
}

// NamedRow 是一行带别名的数据（来源行/目标行/EXCLUDED）。
type NamedRow struct {
	Name string // 别名或表名（大写）
	Cols []string
	Vals []Value
}

func (e *EvalEnv) lookup(col *ColumnExpr) (Value, error) {
	if col.Name == "*" {
		return NullValue(), rdbErr(CodeSyntax, "* 不能出现在表达式中")
	}
	if col.Table != "" {
		for i := len(e.Rows) - 1; i >= 0; i-- {
			if e.Rows[i].Name == col.Table {
				return e.Rows[i].get(col.Name)
			}
		}
		return NullValue(), rdbErr(CodeUndefinedColumn, "别名或表 %q 下找不到列 %s", col.Table, col.Name)
	}
	// 未限定：靠后的环境优先（例如 EXCLUDED 优先于目标行）
	found := Value{}
	hits := 0
	for i := len(e.Rows) - 1; i >= 0; i-- {
		if v, ok := e.Rows[i].tryGet(col.Name); ok {
			found = v
			hits++
			break
		}
	}
	if hits == 0 {
		return NullValue(), rdbErr(CodeUndefinedColumn, "找不到列 %s", col.Name)
	}
	return found, nil
}

func (r NamedRow) get(col string) (Value, error) {
	if v, ok := r.tryGet(col); ok {
		return v, nil
	}
	return NullValue(), rdbErr(CodeUndefinedColumn, "%q 中没有列 %s", r.Name, col)
}

func (r NamedRow) tryGet(col string) (Value, bool) {
	for i, c := range r.Cols {
		if c == col {
			return r.Vals[i], true
		}
	}
	return NullValue(), false
}

func evalExpr(e Expr, env *EvalEnv) (Value, error) {
	switch x := e.(type) {
	case *LiteralExpr:
		return x.Val, nil
	case *ColumnExpr:
		return env.lookup(x)
	case *ParamExpr:
		if env.Param != nil {
			if v, ok := env.Param[x.Name]; ok {
				return v, nil
			}
		}
		return NullValue(), rdbErr(CodeUndefinedColumn, "未知的伪列 $%s", x.Name)
	case *UnaryExpr:
		return evalUnary(x, env)
	case *BinaryExpr:
		return evalBinary(x, env)
	}
	return NullValue(), rdbErr(CodeInvalidState, "未知表达式类型 %T", e)
}

func evalUnary(x *UnaryExpr, env *EvalEnv) (Value, error) {
	switch x.Op {
	case "-":
		v, err := evalExpr(x.Expr, env)
		if err != nil {
			return v, err
		}
		if v.IsNull() {
			return NullValue(), nil
		}
		if v.Type == TypeInt {
			return IntValue(-v.I), nil
		}
		if v.Type == TypeReal {
			return RealValue(-v.F), nil
		}
		return NullValue(), rdbErr(CodeTypeMismatch, "一元负号不能用于 %s", v.String())
	case "NOT":
		v, err := evalExpr(x.Expr, env)
		if err != nil {
			return v, err
		}
		if v.IsNull() {
			return NullValue(), nil // UNKNOWN -> UNKNOWN
		}
		if v.Type != TypeBool {
			return NullValue(), rdbErr(CodeTypeMismatch, "NOT 只能作用于布尔表达式")
		}
		return BoolValue(!v.B), nil
	case "IS NULL":
		v, err := evalExpr(x.Expr, env)
		if err != nil {
			return v, err
		}
		isNull := v.IsNull()
		if x.IsNot {
			return BoolValue(!isNull), nil
		}
		return BoolValue(isNull), nil
	}
	return NullValue(), rdbErr(CodeInvalidState, "未知一元运算 %s", x.Op)
}

func evalBinary(x *BinaryExpr, env *EvalEnv) (Value, error) {
	switch x.Op {
	case "AND", "OR":
		return evalLogical(x, env)
	}
	left, err := evalExpr(x.Left, env)
	if err != nil {
		return left, err
	}
	right, err := evalExpr(x.Right, env)
	if err != nil {
		return right, err
	}
	switch x.Op {
	case "||":
		if left.IsNull() || right.IsNull() {
			return NullValue(), nil
		}
		if left.Type != TypeText || right.Type != TypeText {
			return NullValue(), rdbErr(CodeTypeMismatch, "|| 只能连接文本，得到 %s 和 %s", left.String(), right.String())
		}
		return TextValue(left.S + right.S), nil
	case "+", "-", "*", "/":
		return evalArith(x.Op, left, right)
	case "=", "<>", "<", "<=", ">", ">=":
		return evalCompare(x.Op, left, right)
	}
	return NullValue(), rdbErr(CodeInvalidState, "未知二元运算 %s", x.Op)
}

// evalLogical 实现 SQL 三值逻辑：TRUE/FALSE/UNKNOWN(NULL)。
func evalLogical(x *BinaryExpr, env *EvalEnv) (Value, error) {
	l, err := evalExpr(x.Left, env)
	if err != nil {
		return l, err
	}
	if l.Type != TypeBool && !l.IsNull() {
		return NullValue(), rdbErr(CodeTypeMismatch, "逻辑运算只接受布尔表达式")
	}
	r, err := evalExpr(x.Right, env)
	if err != nil {
		return r, err
	}
	if r.Type != TypeBool && !r.IsNull() {
		return NullValue(), rdbErr(CodeTypeMismatch, "逻辑运算只接受布尔表达式")
	}
	lb, lnull := l.B, l.IsNull()
	rb, rnull := r.B, r.IsNull()
	if x.Op == "AND" {
		switch {
		case !lnull && !lb:
			return BoolValue(false), nil // FALSE AND 任意 = FALSE
		case !rnull && !rb:
			return BoolValue(false), nil
		case lnull || rnull:
			return NullValue(), nil
		default:
			return BoolValue(true), nil
		}
	}
	// OR
	switch {
	case !lnull && lb:
		return BoolValue(true), nil // TRUE OR 任意 = TRUE
	case !rnull && rb:
		return BoolValue(true), nil
	case lnull || rnull:
		return NullValue(), nil
	default:
		return BoolValue(false), nil
	}
}

func evalArith(op string, a, b Value) (Value, error) {
	if a.IsNull() || b.IsNull() {
		return NullValue(), nil
	}
	if !a.IsNumeric() || !b.IsNumeric() {
		return NullValue(), rdbErr(CodeTypeMismatch, "算术运算需要数字，得到 %s 和 %s", a.String(), b.String())
	}
	bothInt := a.Type == TypeInt && b.Type == TypeInt
	if bothInt {
		switch op {
		case "+":
			return IntValue(a.I + b.I), nil
		case "-":
			return IntValue(a.I - b.I), nil
		case "*":
			return IntValue(a.I * b.I), nil
		case "/":
			if b.I == 0 {
				return NullValue(), rdbErr(CodeInvalidState, "整数除零")
			}
			return IntValue(a.I / b.I), nil
		}
	}
	af, bf := a.AsFloat(), b.AsFloat()
	switch op {
	case "+":
		return RealValue(af + bf), nil
	case "-":
		return RealValue(af - bf), nil
	case "*":
		return RealValue(af * bf), nil
	case "/":
		if bf == 0 {
			return NullValue(), rdbErr(CodeInvalidState, "除零")
		}
		return RealValue(af / bf), nil
	}
	return NullValue(), rdbErr(CodeInvalidState, "未知算术运算 %s", op)
}

func evalCompare(op string, a, b Value) (Value, error) {
	if a.IsNull() || b.IsNull() {
		return NullValue(), nil
	}
	c, ok := a.Compare(b)
	if !ok {
		// 不可比较的类型：等号判 false，其余报错
		if op == "=" || op == "<>" {
			return BoolValue(op == "<>"), nil
		}
		return NullValue(), rdbErr(CodeTypeMismatch, "类型 %s 与 %s 不可比较", a.String(), b.String())
	}
	var res bool
	switch op {
	case "=":
		res = c == 0
	case "<>":
		res = c != 0
	case "<":
		res = c < 0
	case "<=":
		res = c <= 0
	case ">":
		res = c > 0
	case ">=":
		res = c >= 0
	default:
		return NullValue(), rdbErr(CodeInvalidState, "未知比较运算 %s", op)
	}
	return BoolValue(res), nil
}

// evalCondition 求值 WHERE/AND 附加条件；只有显式 TRUE 才算满足。
// 求值过程中的真实错误（找不到列、类型错误等）必须向上传播，
// 绝不能静默当成条件不成立。
func evalCondition(e Expr, env *EvalEnv) (bool, error) {
	if e == nil {
		return true, nil
	}
	v, err := evalExpr(e, env)
	if err != nil {
		return false, err
	}
	if v.IsNull() {
		return false, nil
	}
	if v.Type != TypeBool {
		return false, rdbErr(CodeTypeMismatch, "条件表达式必须是布尔值，得到 %s", v.String())
	}
	return v.B, nil
}

func actionParam(action string) map[string]Value {
	return map[string]Value{"ACTION": TextValue(action)}
}
