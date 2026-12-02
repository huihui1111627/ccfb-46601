package rdb

import "strings"

type TokenKind int

const (
	TOK_EOF TokenKind = iota
	TOK_IDENT
	TOK_NUMBER_INT
	TOK_NUMBER_REAL
	TOK_STRING
	TOK_PARAM       // $ident 形式的伪列（如 $action）
	TOK_PUNCT       // ( ) , ; . * + - / < > <= >= <> =
	TOK_DOUBLE_PIPE // ||
)

type Token struct {
	Kind TokenKind
	Text string // 原始文本（标识符保留原始大小写，关键字判定时再折叠）
	Val  Value
	Pos  int
}

// isKeyword 做大小写不敏感的关键字判断。
func isKeyword(s string, kw string) bool { return strings.EqualFold(s, kw) }

type lexer struct {
	src    string
	pos    int
	tokens []Token
}

func tokenize(src string) ([]Token, error) {
	l := &lexer{src: src}
	if err := l.run(); err != nil {
		return nil, err
	}
	return l.tokens, nil
}

func (l *lexer) run() error {
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			l.pos++
		case c == '-' && l.peek(1) == '-':
			l.skipLineComment()
		case c == '/' && l.peek(1) == '*':
			if err := l.skipBlockComment(); err != nil {
				return err
			}
		case c == '\'':
			if err := l.readString(); err != nil {
				return err
			}
		case c == '"':
			if err := l.readQuotedIdent(); err != nil {
				return err
			}
		case c == '$':
			l.readParam()
		case isDigit(c):
			l.readNumber()
		case isIdentStart(c):
			l.readIdent()
		default:
			if err := l.readPunct(); err != nil {
				return err
			}
		}
	}
	l.tokens = append(l.tokens, Token{Kind: TOK_EOF, Pos: l.pos})
	return nil
}

func (l *lexer) peek(k int) byte {
	if l.pos+k < len(l.src) {
		return l.src[l.pos+k]
	}
	return 0
}

func (l *lexer) skipLineComment() {
	for l.pos < len(l.src) && l.src[l.pos] != '\n' {
		l.pos++
	}
}

func (l *lexer) skipBlockComment() error {
	start := l.pos
	l.pos += 2
	for l.pos < len(l.src) {
		if l.src[l.pos] == '*' && l.peek(1) == '/' {
			l.pos += 2
			return nil
		}
		l.pos++
	}
	return rdbErr(CodeSyntax, "未闭合的块注释，起始于位置 %d", start)
}

func (l *lexer) readString() error {
	start := l.pos
	l.pos++ // 开引号
	var sb strings.Builder
	for {
		if l.pos >= len(l.src) {
			return rdbErr(CodeSyntax, "未闭合的字符串字面量，起始于位置 %d", start)
		}
		c := l.src[l.pos]
		if c == '\'' {
			if l.peek(1) == '\'' { // 转义的单引号
				sb.WriteByte('\'')
				l.pos += 2
				continue
			}
			l.pos++
			l.tokens = append(l.tokens, Token{Kind: TOK_STRING, Pos: start, Val: TextValue(sb.String())})
			return nil
		}
		sb.WriteByte(c)
		l.pos++
	}
}

func (l *lexer) readQuotedIdent() error {
	start := l.pos
	l.pos++
	var sb strings.Builder
	for {
		if l.pos >= len(l.src) {
			return rdbErr(CodeSyntax, "未闭合的引号标识符，起始于位置 %d", start)
		}
		c := l.src[l.pos]
		if c == '"' {
			if l.peek(1) == '"' {
				sb.WriteByte('"')
				l.pos += 2
				continue
			}
			l.pos++
			// 引号标识符保留原始大小写，靠 Text 字段承载
			l.tokens = append(l.tokens, Token{Kind: TOK_IDENT, Text: sb.String(), Pos: start})
			return nil
		}
		sb.WriteByte(c)
		l.pos++
	}
}

func (l *lexer) readParam() {
	start := l.pos
	l.pos++ // $
	begin := l.pos
	for l.pos < len(l.src) && (isIdentPart(l.src[l.pos]) || isDigit(l.src[l.pos])) {
		l.pos++
	}
	name := l.src[begin:l.pos]
	if name == "" {
		// 单独的 $ 当作普通标点，交给标点处理报错
		l.tokens = append(l.tokens, Token{Kind: TOK_PUNCT, Text: "$", Pos: start})
		return
	}
	l.tokens = append(l.tokens, Token{Kind: TOK_PARAM, Text: name, Pos: start})
}

func (l *lexer) readNumber() {
	start := l.pos
	isReal := false
	for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
		l.pos++
	}
	if l.pos < len(l.src) && l.src[l.pos] == '.' {
		isReal = true
		l.pos++
		for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
			l.pos++
		}
	}
	if l.pos < len(l.src) && (l.src[l.pos] == 'e' || l.src[l.pos] == 'E') {
		isReal = true
		l.pos++
		if l.pos < len(l.src) && (l.src[l.pos] == '+' || l.src[l.pos] == '-') {
			l.pos++
		}
		for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
			l.pos++
		}
	}
	text := l.src[start:l.pos]
	tok := Token{Pos: start, Text: text}
	if isReal {
		tok.Kind = TOK_NUMBER_REAL
		tok.Val = RealValue(parseFloatSimple(text))
	} else {
		tok.Kind = TOK_NUMBER_INT
		tok.Val = IntValue(parseIntSimple(text))
	}
	l.tokens = append(l.tokens, tok)
}

func (l *lexer) readIdent() {
	start := l.pos
	for l.pos < len(l.src) && isIdentPart(l.src[l.pos]) {
		l.pos++
	}
	text := l.src[start:l.pos]
	// 未加引号的标识符统一折叠成大写
	l.tokens = append(l.tokens, Token{Kind: TOK_IDENT, Text: strings.ToUpper(text), Pos: start})
}

func (l *lexer) readPunct() error {
	start := l.pos
	c := l.src[l.pos]
	two := ""
	if l.pos+1 < len(l.src) {
		two = l.src[l.pos : l.pos+2]
	}
	switch two {
	case "<=", ">=", "<>", "||":
		l.pos += 2
		if two == "||" {
			l.tokens = append(l.tokens, Token{Kind: TOK_DOUBLE_PIPE, Text: two, Pos: start})
		} else {
			l.tokens = append(l.tokens, Token{Kind: TOK_PUNCT, Text: two, Pos: start})
		}
		return nil
	}
	switch c {
	case '(', ')', ',', ';', '.', '*', '+', '-', '/', '<', '>', '=':
		l.pos++
		l.tokens = append(l.tokens, Token{Kind: TOK_PUNCT, Text: string(c), Pos: start})
		return nil
	}
	return rdbErr(CodeSyntax, "无法识别的字符 %q，位置 %d", string(c), l.pos)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isIdentStart(c byte) bool {
	return c == '_' ||
		(c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		c >= 0x80 // 简单支持非 ASCII 标识符
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || isDigit(c)
}

// 避免引入 strconv 的错误分支（词法保证合法），同时保留正常解析路径。
func parseIntSimple(s string) int64 {
	var n int64
	for i := 0; i < len(s); i++ {
		n = n*10 + int64(s[i]-'0')
	}
	return n
}

func parseFloatSimple(s string) float64 {
	var result float64
	var frac float64
	fracDigits := 0
	neg := false
	i := 0
	if i < len(s) && s[i] == '-' {
		neg = true
		i++
	}
	for ; i < len(s) && isDigit(s[i]); i++ {
		result = result*10 + float64(s[i]-'0')
	}
	if i < len(s) && s[i] == '.' {
		i++
		for ; i < len(s) && isDigit(s[i]); i++ {
			frac = frac*10 + float64(s[i]-'0')
			fracDigits++
		}
	}
	if fracDigits > 0 {
		result += frac / pow10(fracDigits)
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		expNeg := false
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			expNeg = s[i] == '-'
			i++
		}
		var exp int
		for ; i < len(s) && isDigit(s[i]); i++ {
			exp = exp*10 + int(s[i]-'0')
		}
		m := mathPow10(exp)
		if expNeg {
			result /= m
		} else {
			result *= m
		}
	}
	if neg {
		result = -result
	}
	return result
}

func pow10(n int) float64 {
	r := 1.0
	for i := 0; i < n; i++ {
		r *= 10
	}
	return r
}

// 指数部分范围很小，循环实现足够，避免依赖 math 包的导入分散。
func mathPow10(n int) float64 { return pow10(n) }
