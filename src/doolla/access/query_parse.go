package access

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type sqlToken struct {
	kind, value string
	pos         int
}

func queryError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrDenied, fmt.Sprintf(format, args...))
}

func queryTokens(input string) ([]sqlToken, error) {
	if len(input) > 64<<10 || !utf8.ValidString(input) || strings.IndexByte(input, 0) >= 0 {
		return nil, queryError("invalid or oversized SQL")
	}
	var out []sqlToken
	depth := 0
	for i := 0; i < len(input); {
		start := i
		r, n := utf8.DecodeRuneInString(input[i:])
		if unicode.IsSpace(r) {
			i += n
			continue
		}
		if strings.HasPrefix(input[i:], "--") {
			i += 2
			for i < len(input) && input[i] != '\n' && input[i] != '\r' {
				i++
			}
			continue
		}
		if strings.HasPrefix(input[i:], "/*") {
			end := strings.Index(input[i+2:], "*/")
			if end < 0 {
				return nil, queryError("unterminated comment")
			}
			i += end + 4
			continue
		}
		kind := "symbol"
		var value string
		if (r == 'N' || r == 'n') && i+n < len(input) && input[i+n] == '\'' {
			i += n
			r = '\''
			n = 1
		}
		switch {
		case r == '\'' || r == '"' || r == '[':
			end := byte(r)
			if r == '[' {
				end = ']'
			}
			i += n
			kind = "identifier"
			if r == '\'' {
				kind = "string"
			}
			var val strings.Builder
			for {
				off := strings.IndexByte(input[i:], end)
				if off < 0 {
					return nil, queryError("unterminated quoted value at byte %d", start)
				}
				val.WriteString(input[i : i+off])
				i += off + 1
				if i == len(input) || input[i] != end {
					break
				}
				val.WriteByte(end)
				i++
			}
			value = val.String()
			if kind == "identifier" && (value == "" || len(value) > 128 || strings.ContainsAny(value, ".\r\n\t")) {
				return nil, queryError("invalid identifier at byte %d", start)
			}
		case unicode.IsLetter(r) || r == '_':
			i += n
			for i < len(input) {
				r, n = utf8.DecodeRuneInString(input[i:])
				if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
					break
				}
				i += n
			}
			kind = "word"
			value = input[start:i]
		case r >= '0' && r <= '9':
			for i < len(input) && input[i] >= '0' && input[i] <= '9' {
				i++
			}
			if i+1 < len(input) && input[i] == '.' && input[i+1] >= '0' && input[i+1] <= '9' {
				i++
				for i < len(input) && input[i] >= '0' && input[i] <= '9' {
					i++
				}
			}
			kind = "number"
			value = input[start:i]
		case strings.ContainsRune("(),.;*+-/=<>!", r):
			i += n
			value = input[start:i]
			if i < len(input) && ((r == '<' && (input[i] == '>' || input[i] == '=')) || ((r == '>' || r == '!') && input[i] == '=')) {
				i++
				value = input[start:i]
			}
			if value == "!" {
				return nil, queryError("unsupported operator")
			}
			if value == "(" {
				depth++
				if depth > 48 {
					return nil, queryError("query nesting limit exceeded")
				}
			}
			if value == ")" {
				depth--
				if depth < 0 {
					return nil, queryError("unbalanced parentheses")
				}
			}
		default:
			return nil, queryError("unsupported SQL token at byte %d", i)
		}
		out = append(out, sqlToken{kind, value, start})
		if len(out) > 3072 {
			return nil, queryError("query token limit exceeded")
		}
	}
	if depth != 0 {
		return nil, queryError("unbalanced parentheses")
	}
	return append(out, sqlToken{kind: "end", pos: len(input)}), nil
}

type queryExpr struct {
	kind, value string
	name        []string
	args        []*queryExpr
	query       *queryTree
	distinct    bool
}
type projection struct {
	expr  *queryExpr
	alias string
}
type querySource struct {
	name   []string
	nested *queryTree
	alias  string
}
type queryJoin struct {
	kind   string
	source querySource
	on     *queryExpr
}
type queryOrder struct {
	expr *queryExpr
	desc bool
}
type queryTree struct {
	with          []queryCTE
	fields        []projection
	from          querySource
	joins         []queryJoin
	where, having *queryExpr
	groups        []*queryExpr
	orders        []queryOrder
	distinct      bool
	limit         int
}
type queryCTE struct {
	name string
	tree *queryTree
}

type queryParser struct {
	tokens       []sqlToken
	index, depth int
}

func (p *queryParser) peek() sqlToken { return p.tokens[p.index] }
func (p *queryParser) is(sym string) bool {
	t := p.peek()
	return (t.kind == "word" || t.kind == "symbol") && strings.EqualFold(t.value, sym)
}
func (p *queryParser) eat(sym string) bool {
	if !p.is(sym) {
		return false
	}
	p.index++
	return true
}
func (p *queryParser) require(sym string) error {
	if !p.eat(sym) {
		return queryError("expected %s at byte %d", sym, p.peek().pos)
	}
	return nil
}
func (p *queryParser) identifier() (string, error) {
	t := p.peek()
	if t.kind != "identifier" && (t.kind != "word" || reservedWord(t.value)) {
		return "", queryError("expected an identifier at byte %d", t.pos)
	}
	p.index++
	return t.value, nil
}
func reservedWord(s string) bool {
	switch strings.ToUpper(s) {
	case "SELECT", "DISTINCT", "TOP", "FROM", "JOIN", "ON", "INNER", "LEFT", "RIGHT", "FULL", "CROSS", "OUTER", "WHERE", "GROUP", "BY", "HAVING", "ORDER", "ASC", "DESC", "LIMIT", "OFFSET", "FETCH", "NEXT", "FIRST", "ROW", "ROWS", "ONLY", "WITH", "RECURSIVE", "AS", "AND", "OR", "NOT", "IN", "BETWEEN", "LIKE", "IS", "NULL", "EXISTS", "CASE", "WHEN", "THEN", "ELSE", "END", "UNION", "INTERSECT", "EXCEPT", "INTO", "FOR", "OVER", "WINDOW", "APPLY", "PIVOT", "LATERAL", "USING", "NATURAL", "OPTION", "CONNECT", "START", "MODEL", "SAMPLE", "PARTITION", "MATCH_RECOGNIZE", "MINUS":
		return true
	}
	return false
}
func (p *queryParser) alias() (string, error) {
	if p.eat("AS") {
		return p.identifier()
	}
	t := p.peek()
	if t.kind == "identifier" || t.kind == "word" && !reservedWord(t.value) {
		return p.identifier()
	}
	return "", nil
}
func (p *queryParser) path(star bool) ([]string, error) {
	name, err := p.identifier()
	if err != nil {
		return nil, err
	}
	out := []string{name}
	for p.eat(".") {
		if star && p.eat("*") {
			return append(out, "*"), nil
		}
		name, err = p.identifier()
		if err != nil {
			return nil, err
		}
		out = append(out, name)
		if len(out) > 4 {
			return nil, queryError("identifier has too many parts")
		}
	}
	return out, nil
}
func (p *queryParser) boundedLimit() (int, error) {
	t := p.peek()
	if t.kind != "number" {
		return 0, queryError("expected a constant row limit")
	}
	v, err := strconv.Atoi(t.value)
	if err != nil || v < 1 || v > 1_000_000 {
		return 0, queryError("invalid row limit")
	}
	p.index++
	return v, nil
}
func (p *queryParser) source() (s querySource, err error) {
	if p.eat("(") {
		s.nested, err = p.selectTree()
		if err != nil {
			return s, err
		}
		if err = p.require(")"); err != nil {
			return s, err
		}
	} else {
		s.name, err = p.path(false)
		if err != nil {
			return s, err
		}
	}
	s.alias, err = p.alias()
	if err == nil && s.alias == "" && s.nested != nil {
		err = queryError("derived table requires an alias")
	}
	return s, err
}
func (p *queryParser) selectTree() (*queryTree, error) {
	t := new(queryTree)
	if p.eat("WITH") {
		for {
			name, err := p.identifier()
			if err != nil {
				return nil, err
			}
			if err = p.require("AS"); err != nil {
				return nil, err
			}
			if err = p.require("("); err != nil {
				return nil, err
			}
			q, err := p.selectTree()
			if err != nil {
				return nil, err
			}
			if err = p.require(")"); err != nil {
				return nil, err
			}
			t.with = append(t.with, queryCTE{name, q})
			if !p.eat(",") {
				break
			}
		}
	}
	if err := p.require("SELECT"); err != nil {
		return nil, err
	}
	t.distinct = p.eat("DISTINCT")
	if p.eat("TOP") {
		paren := p.eat("(")
		lim, err := p.boundedLimit()
		if err != nil {
			return nil, err
		}
		t.limit = lim
		if paren {
			if err = p.require(")"); err != nil {
				return nil, err
			}
		}
	}
	for {
		e, err := p.expr(1)
		if err != nil {
			return nil, err
		}
		alias, err := p.alias()
		if err != nil {
			return nil, err
		}
		t.fields = append(t.fields, projection{e, alias})
		if !p.eat(",") {
			break
		}
	}
	if err := p.require("FROM"); err != nil {
		return nil, err
	}
	base, err := p.source()
	if err != nil {
		return nil, err
	}
	t.from = base
	for {
		kind := ""
		switch {
		case p.eat("LEFT"):
			kind = "LEFT"
			p.eat("OUTER")
		case p.eat("INNER"):
			kind = "INNER"
		case p.is("JOIN"):
			kind = "INNER"
		}
		if kind == "" {
			break
		}
		if err = p.require("JOIN"); err != nil {
			return nil, err
		}
		src, err := p.source()
		if err != nil {
			return nil, err
		}
		if err = p.require("ON"); err != nil {
			return nil, err
		}
		on, err := p.expr(1)
		if err != nil {
			return nil, err
		}
		t.joins = append(t.joins, queryJoin{kind, src, on})
	}
	if p.eat("WHERE") {
		t.where, err = p.expr(1)
		if err != nil {
			return nil, err
		}
	}
	if p.eat("GROUP") {
		if err = p.require("BY"); err != nil {
			return nil, err
		}
		t.groups, err = p.expressions()
		if err != nil {
			return nil, err
		}
	}
	if p.eat("HAVING") {
		t.having, err = p.expr(1)
		if err != nil {
			return nil, err
		}
	}
	if p.eat("ORDER") {
		if err = p.require("BY"); err != nil {
			return nil, err
		}
		for {
			e, err := p.expr(1)
			if err != nil {
				return nil, err
			}
			desc := p.eat("DESC")
			if !desc {
				p.eat("ASC")
			}
			t.orders = append(t.orders, queryOrder{e, desc})
			if !p.eat(",") {
				break
			}
		}
	}
	if p.eat("LIMIT") {
		if t.limit != 0 {
			return nil, queryError("duplicate row limit")
		}
		t.limit, err = p.boundedLimit()
		if err != nil {
			return nil, err
		}
	} else if p.eat("FETCH") {
		if t.limit != 0 || !(p.eat("FIRST") || p.eat("NEXT")) {
			return nil, queryError("invalid FETCH clause")
		}
		t.limit, err = p.boundedLimit()
		if err != nil {
			return nil, err
		}
		if !(p.eat("ROWS") || p.eat("ROW")) {
			return nil, queryError("expected ROWS")
		}
		if err = p.require("ONLY"); err != nil {
			return nil, err
		}
	}
	return t, nil
}
func (p *queryParser) expressions() ([]*queryExpr, error) {
	var out []*queryExpr
	for {
		e, err := p.expr(1)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
		if !p.eat(",") {
			return out, nil
		}
	}
}
func precedence(v string) int {
	switch v {
	case "OR":
		return 1
	case "AND":
		return 2
	case "=", "<>", "!=", "<", "<=", ">", ">=", "IS", "LIKE", "IN", "BETWEEN", "NOT":
		return 3
	case "+", "-":
		return 4
	case "*", "/":
		return 5
	}
	return 0
}
func (p *queryParser) expr(min int) (*queryExpr, error) {
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > 96 {
		return nil, queryError("expression nesting limit exceeded")
	}
	e, err := p.primary()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		op := strings.ToUpper(t.value)
		prec := precedence(op)
		if (t.kind != "symbol" && t.kind != "word") || prec < min {
			break
		}
		p.index++
		neg := false
		if op == "NOT" {
			neg = true
			switch {
			case p.eat("IN"):
				op = "IN"
			case p.eat("BETWEEN"):
				op = "BETWEEN"
			case p.eat("LIKE"):
				op = "LIKE"
			default:
				return nil, queryError("unsupported NOT predicate")
			}
		}
		n := &queryExpr{kind: "binary", value: op, args: []*queryExpr{e}}
		switch op {
		case "IS":
			n.kind = "isnull"
			if p.eat("NOT") {
				n.value = "IS NOT NULL"
			} else {
				n.value = "IS NULL"
			}
			if err = p.require("NULL"); err != nil {
				return nil, err
			}
		case "IN":
			n.kind = "in"
			if err = p.require("("); err != nil {
				return nil, err
			}
			if p.is("SELECT") || p.is("WITH") {
				n.query, err = p.selectTree()
			} else {
				var items []*queryExpr
				items, err = p.expressions()
				n.args = append(n.args, items...)
			}
			if err != nil {
				return nil, err
			}
			if err = p.require(")"); err != nil {
				return nil, err
			}
		case "BETWEEN":
			n.kind = "between"
			low, err := p.expr(prec + 1)
			if err != nil {
				return nil, err
			}
			if err = p.require("AND"); err != nil {
				return nil, err
			}
			high, err := p.expr(prec + 1)
			if err != nil {
				return nil, err
			}
			n.args = append(n.args, low, high)
		default:
			next, err := p.expr(prec + 1)
			if err != nil {
				return nil, err
			}
			n.args = append(n.args, next)
			if op == "!=" {
				n.value = "<>"
			}
		}
		if neg {
			n = &queryExpr{kind: "unary", value: "NOT", args: []*queryExpr{n}}
		}
		e = n
	}
	return e, nil
}
func (p *queryParser) primary() (*queryExpr, error) {
	t := p.peek()
	switch {
	case p.eat("NOT"), p.eat("+"), p.eat("-"):
		op := strings.ToUpper(t.value)
		prec := 6
		if op == "NOT" {
			prec = 3
		}
		v, err := p.expr(prec)
		return &queryExpr{kind: "unary", value: op, args: []*queryExpr{v}}, err
	case p.eat("NULL"):
		return &queryExpr{kind: "null"}, nil
	case p.eat("*"):
		return &queryExpr{kind: "star"}, nil
	case p.eat("EXISTS"):
		if err := p.require("("); err != nil {
			return nil, err
		}
		q, err := p.selectTree()
		if err != nil {
			return nil, err
		}
		return &queryExpr{kind: "exists", query: q}, p.require(")")
	case p.eat("("):
		if p.is("SELECT") || p.is("WITH") {
			q, err := p.selectTree()
			if err != nil {
				return nil, err
			}
			return &queryExpr{kind: "scalar", query: q}, p.require(")")
		}
		e, err := p.expr(1)
		if err != nil {
			return nil, err
		}
		return e, p.require(")")
	case p.eat("CASE"):
		e := &queryExpr{kind: "case"}
		if !p.is("WHEN") {
			return nil, queryError("use searched CASE WHEN expressions")
		}
		for p.eat("WHEN") {
			c, err := p.expr(1)
			if err != nil {
				return nil, err
			}
			if err = p.require("THEN"); err != nil {
				return nil, err
			}
			v, err := p.expr(1)
			if err != nil {
				return nil, err
			}
			e.args = append(e.args, c, v)
		}
		if p.eat("ELSE") {
			v, err := p.expr(1)
			if err != nil {
				return nil, err
			}
			e.args = append(e.args, v)
		}
		return e, p.require("END")
	case t.kind == "string" || t.kind == "number":
		p.index++
		return &queryExpr{kind: t.kind, value: t.value}, nil
	default:
		name, err := p.path(true)
		if err != nil {
			return nil, err
		}
		if len(name) > 1 && name[len(name)-1] == "*" {
			return &queryExpr{kind: "star", name: name[:len(name)-1]}, nil
		}
		if !p.eat("(") {
			return &queryExpr{kind: "column", name: name}, nil
		}
		if len(name) != 1 {
			return nil, queryError("unregistered SQL function")
		}
		fn := strings.ToUpper(name[0])
		aggregate := aggregateFunction(fn)
		if !aggregate {
			switch fn {
			case "ABS", "ROUND", "COALESCE", "NULLIF", "LOWER", "UPPER", "TRIM", "LENGTH", "LEN":
			default:
				return nil, queryError("unregistered SQL function")
			}
		}
		distinct := p.eat("DISTINCT")
		if distinct && !aggregate {
			return nil, queryError("DISTINCT requires an aggregate")
		}
		params, err := p.expressions()
		if err != nil {
			return nil, err
		}
		if aggregate && len(params) != 1 {
			return nil, queryError("aggregate requires one argument")
		}
		if err = p.require(")"); err != nil {
			return nil, err
		}
		return &queryExpr{kind: "function", value: fn, args: params, distinct: distinct}, nil
	}
}
func aggregateFunction(s string) bool {
	switch s {
	case "COUNT", "SUM", "AVG", "MIN", "MAX":
		return true
	}
	return false
}

func parseReadQuery(input string) (*queryTree, error) {
	tokens, err := queryTokens(input)
	if err != nil {
		return nil, err
	}
	p := queryParser{tokens: tokens}
	t, err := p.selectTree()
	if err != nil {
		return nil, err
	}
	p.eat(";")
	if p.peek().kind != "end" {
		return nil, queryError("unsupported query clause at byte %d", p.peek().pos)
	}
	return t, nil
}
