package access

import (
	"database/sql"
	"strconv"
	"strings"
)

type queryRenderer struct {
	snapshot        *Snapshot
	route, dialect  string
	args            []any
	named           map[string]string
	nextPolicyAlias int
}

func (r *queryRenderer) quote(name string) string {
	if r.dialect == "mssql" {
		return "[" + strings.ReplaceAll(name, "]", "]]") + "]"
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
func (r *queryRenderer) physical(name string) string {
	// Configured Oracle bindings use ordinary, unquoted Oracle identifiers.
	if r.dialect == "oracle" {
		name = strings.ToUpper(name)
	}
	return r.quote(name)
}
func (r *queryRenderer) relation(name string) string {
	parts := strings.Split(name, ".")
	for i := range parts {
		parts[i] = r.physical(parts[i])
	}
	return strings.Join(parts, ".")
}
func (r *queryRenderer) param(value string) string {
	return r.argument(value, false)
}

func (r *queryRenderer) argument(value string, binary bool) string {
	if r.dialect == "mssql" || r.dialect == "oracle" {
		if r.named == nil {
			r.named = map[string]string{}
		}
		key := "text:" + value
		var argument any = value
		if binary {
			key = "raw:" + value
			argument = []byte(value)
		}
		if marker, ok := r.named[key]; ok {
			return marker
		}
		id := "p" + strconv.Itoa(len(r.args)+1)
		marker := "@" + id
		if r.dialect == "oracle" {
			marker = ":" + id
		}
		r.named[key] = marker
		r.args = append(r.args, sql.Named(id, argument))
		return marker
	}
	r.args = append(r.args, value)
	return "?"
}
func internalColumn(i int) string         { return "c" + strconv.Itoa(i) }
func relationAlias(s *boundSource) string { return "q" + strconv.Itoa(s.seq) }
func (r *queryRenderer) query(q *boundQuery, top bool) (string, error) {
	var s strings.Builder
	s.WriteString("SELECT ")
	if q.distinct {
		s.WriteString("DISTINCT ")
	}
	if r.dialect == "mssql" && q.limit > 0 {
		s.WriteString("TOP (" + strconv.Itoa(q.limit) + ") ")
	}
	for i, f := range q.fields {
		if i > 0 {
			s.WriteString(", ")
		}
		v, err := r.expression(f.expr)
		if err != nil {
			return "", err
		}
		s.WriteString(v + " AS ")
		if top {
			s.WriteString(r.quote(f.name))
		} else {
			s.WriteString(internalColumn(i))
		}
	}
	source, err := r.source(q.from)
	if err != nil {
		return "", err
	}
	s.WriteString(" FROM " + source)
	for _, j := range q.joins {
		src, err := r.source(j.source)
		if err != nil {
			return "", err
		}
		on, err := r.expression(j.on)
		if err != nil {
			return "", err
		}
		s.WriteString(" " + j.kind + " JOIN " + src + " ON " + on)
	}
	if q.where != nil {
		v, err := r.expression(q.where)
		if err != nil {
			return "", err
		}
		s.WriteString(" WHERE " + v)
	}
	if len(q.groups) > 0 {
		s.WriteString(" GROUP BY ")
		for i, g := range q.groups {
			if i > 0 {
				s.WriteString(", ")
			}
			if g.position != 0 && (r.dialect == "trino" || r.dialect == "sqlite") {
				s.WriteString(strconv.Itoa(g.position))
			} else {
				v, err := r.expression(g.expr)
				if err != nil {
					return "", err
				}
				s.WriteString(v)
			}
		}
	}
	if q.having != nil {
		v, err := r.expression(q.having)
		if err != nil {
			return "", err
		}
		s.WriteString(" HAVING " + v)
	}
	if len(q.orders) > 0 {
		s.WriteString(" ORDER BY ")
		for i, o := range q.orders {
			if i > 0 {
				s.WriteString(", ")
			}
			if o.position != 0 {
				s.WriteString(strconv.Itoa(o.position))
			} else {
				v, err := r.expression(o.expr)
				if err != nil {
					return "", err
				}
				s.WriteString(v)
			}
			if o.desc {
				s.WriteString(" DESC")
			}
		}
	}
	if q.limit > 0 {
		switch r.dialect {
		case "oracle":
			s.WriteString(" FETCH FIRST " + strconv.Itoa(q.limit) + " ROWS ONLY")
		case "sqlite", "trino":
			s.WriteString(" LIMIT " + strconv.Itoa(q.limit))
		}
	}
	if s.Len() > 1<<20 || len(r.args) > 2000 {
		return "", queryError("compiled query exceeds execution budget")
	}
	return s.String(), nil
}
func (r *queryRenderer) expression(e *boundExpr) (string, error) {
	switch e.kind {
	case "column":
		return relationAlias(e.col.src) + "." + internalColumn(e.col.index), nil
	case "null":
		return "NULL", nil
	case "string":
		return r.param(e.value), nil
	case "number":
		return e.value, nil // decimal digits and an optional decimal point, validated by the lexer
	case "star":
		return "*", nil
	case "exists", "scalar":
		v, err := r.query(e.sub, false)
		if err != nil {
			return "", err
		}
		if e.kind == "exists" {
			return "EXISTS (" + v + ")", nil
		}
		return "(" + v + ")", nil
	}
	parts := make([]string, len(e.args))
	for i, a := range e.args {
		v, err := r.expression(a)
		if err != nil {
			return "", err
		}
		parts[i] = v
	}
	switch e.kind {
	case "binary":
		return "(" + parts[0] + " " + e.value + " " + parts[1] + ")", nil
	case "unary":
		return "(" + e.value + " " + parts[0] + ")", nil
	case "isnull":
		return "(" + parts[0] + " " + e.value + ")", nil
	case "between":
		return "(" + parts[0] + " BETWEEN " + parts[1] + " AND " + parts[2] + ")", nil
	case "in":
		items := strings.Join(parts[1:], ", ")
		if e.sub != nil {
			v, err := r.query(e.sub, false)
			if err != nil {
				return "", err
			}
			items = v
		}
		return "(" + parts[0] + " IN (" + items + "))", nil
	case "function":
		fn := e.value
		if fn == "LENGTH" || fn == "LEN" {
			fn = "LENGTH"
			if r.dialect == "mssql" {
				fn = "LEN"
			}
		}
		prefix := ""
		if e.distinct {
			prefix = "DISTINCT "
		}
		return fn + "(" + prefix + strings.Join(parts, ", ") + ")", nil
	case "case":
		var s strings.Builder
		s.WriteString("CASE ")
		for i := 0; i+1 < len(parts); i += 2 {
			s.WriteString("WHEN " + parts[i] + " THEN " + parts[i+1] + " ")
		}
		if len(parts)%2 == 1 {
			s.WriteString("ELSE " + parts[len(parts)-1] + " ")
		}
		s.WriteString("END")
		return s.String(), nil
	}
	return "", queryError("unsupported bound expression")
}
func (r *queryRenderer) source(s *boundSource) (string, error) {
	alias := relationAlias(s)
	if s.nested != nil {
		q, err := r.query(s.nested, false)
		if err != nil {
			return "", err
		}
		return "(" + q + ") " + alias, nil
	}
	path, ok := s.table.Bindings[r.route]
	if !ok {
		return "", queryError("missing table binding")
	}
	var projections []string
	tableAlias := "b" + strconv.Itoa(s.seq)
	for i, c := range s.cols {
		if len(s.uses[c.name]) == 0 {
			continue
		}
		value := tableAlias + "." + r.physical(c.name)
		if mask := s.decision.Masks[c.name]; mask != "" {
			if mask != "last4" {
				return "", queryError("unsupported column mask")
			}
			condition, ok := s.decision.MaskFilters[c.name]
			if !ok {
				return "", queryError("missing mask predicate")
			}
			masked := r.last4(value)
			if condition.Op == "true" {
				value = masked
			} else {
				pred, err := r.predicate(condition, s.table, tableAlias)
				if err != nil {
					return "", err
				}
				value = "CASE WHEN " + pred + " THEN " + masked + " ELSE " + r.asText(value) + " END"
			}
		}
		projections = append(projections, value+" AS "+internalColumn(i))
	}
	if len(projections) == 0 {
		projections = []string{"1 AS row_marker"}
	}
	filter, err := r.predicate(s.decision.Filter, s.table, tableAlias)
	if err != nil {
		return "", err
	}
	return "(SELECT " + strings.Join(projections, ", ") + " FROM " + r.relation(path) + " " + tableAlias + " WHERE " + filter + ") " + alias, nil
}
func (r *queryRenderer) asText(expr string) string {
	switch r.dialect {
	case "mssql":
		return "CONVERT(nvarchar(max), " + expr + ")"
	case "oracle":
		return "CAST(" + expr + " AS VARCHAR2(4000))"
	case "trino":
		return "CAST(" + expr + " AS varchar)"
	default:
		return "CAST(" + expr + " AS TEXT)"
	}
}

// Policy values are application identity keys. Use binary comparison, even on
// case/accent-insensitive databases. SQL Server string equality also pads
// trailing spaces, so a text collation alone would grant a larger scope.
func (r *queryRenderer) scopeKey(value string) string {
	switch r.dialect {
	case "mssql":
		return "CONVERT(varbinary(max), " + r.asText(value) + ")"
	case "oracle":
		// Preserve national-character identifiers even if the database's
		// ordinary VARCHAR charset cannot represent all their code points.
		return "UTL_I18N.STRING_TO_RAW(TO_NCHAR(" + value + "), 'AL32UTF8')"
	case "trino":
		return "to_utf8(" + r.asText(value) + ")"
	default:
		return "(" + r.asText(value) + " COLLATE BINARY)"
	}
}
func (r *queryRenderer) last4(value string) string {
	s := r.asText(value)
	size := "LENGTH(" + s + ")"
	suffix := "'****' || SUBSTR(" + s + ", -4)"
	if r.dialect == "mssql" {
		// LEN drops trailing spaces. A sentinel counts those characters
		// without measuring UTF-16 bytes or trimming the disclosed suffix.
		size = "(LEN(" + s + " + N'#') - 1)"
		suffix = "N'****' + RIGHT(" + s + ", 4)"
	}
	if r.dialect == "trino" {
		suffix = "concat('****', substr(" + s + ", -4))"
	}
	return "CASE WHEN " + value + " IS NULL THEN NULL WHEN " + size + " <= 4 THEN '****' ELSE " + suffix + " END"
}

func (r *queryRenderer) predicate(expr Expr, table Table, alias string) (string, error) {
	switch expr.Op {
	case "true":
		return "1 = 1", nil
	case "false":
		return "1 = 0", nil
	case "in":
		if len(expr.Values) == 0 {
			return "1 = 0", nil
		}
		var parts []string
		col := r.scopeKey(alias + "." + r.physical(expr.Column))
		for start := 0; start < len(expr.Values); start += 900 {
			vals := expr.Values[start:min(start+900, len(expr.Values))]
			args := make([]string, len(vals))
			for i, v := range vals {
				if r.dialect == "oracle" {
					args[i] = r.argument(v, true)
				} else {
					args[i] = r.scopeKey(r.param(v))
				}
			}
			parts = append(parts, col+" IN ("+strings.Join(args, ", ")+")")
		}
		return "(" + strings.Join(parts, " OR ") + ")", nil
	case "and", "or":
		var parts []string
		for _, child := range expr.Children {
			v, err := r.predicate(child, table, alias)
			if err != nil {
				return "", err
			}
			parts = append(parts, "("+v+")")
		}
		if len(parts) == 0 {
			return "", queryError("empty policy predicate")
		}
		return "(" + strings.Join(parts, " "+strings.ToUpper(expr.Op)+" ") + ")", nil
	case "not":
		if len(expr.Children) != 1 {
			return "", queryError("invalid negated policy predicate")
		}
		v, err := r.predicate(expr.Children[0], table, alias)
		if err != nil {
			return "", err
		}
		return "(CASE WHEN " + v + " THEN 0 ELSE 1 END = 1)", nil
	case "exists":
		parent, ok := r.snapshot.Table(expr.ParentTable)
		if !ok || len(expr.Children) != 1 {
			return "", queryError("invalid row ownership relationship")
		}
		path, ok := parent.Bindings[r.route]
		if !ok {
			return "", queryError("missing ownership table binding on this route")
		}
		r.nextPolicyAlias++
		pa := "ow" + strconv.Itoa(r.nextPolicyAlias)
		join := r.scopeKey(pa+"."+r.physical(expr.ParentKey)) + " = " + r.scopeKey(alias+"."+r.physical(expr.LocalKey))
		if parent.TenantColumn != "" && table.TenantColumn != "" {
			join += " AND " + r.scopeKey(pa+"."+r.physical(parent.TenantColumn)) + " = " + r.scopeKey(alias+"."+r.physical(table.TenantColumn))
		}
		filter, err := r.predicate(expr.Children[0], parent, pa)
		if err != nil {
			return "", err
		}
		return "EXISTS (SELECT 1 FROM " + r.relation(path) + " " + pa + " WHERE " + join + " AND (" + filter + "))", nil
	}
	return "", queryError("unrecognized policy predicate")
}
