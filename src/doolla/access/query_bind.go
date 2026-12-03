package access

import (
	"slices"
	"strconv"
	"strings"
)

// Plan is the authorized statement and its driver parameters. Scopes carries
// known finite row domains, keyed by stable logical table and column IDs.
type Plan struct {
	SQL     string
	Args    []any
	Tables  []string
	RuleIDs []string
	Scopes  map[string]map[string][]string
}

type baseRef struct {
	rel    *boundSource
	column string
}
type boundColumn struct {
	name     string
	refs     []baseRef
	identity *baseRef
}
type boundSource struct {
	seq          int
	name         string
	table        Table
	nested       *boundQuery
	cols         []boundColumn
	uses         map[string][]string
	requested    map[string][]string
	scopeColumns map[string]bool
	decision     Decision
}
type sourceColumn struct {
	src   *boundSource
	index int
}
type boundExpr struct {
	kind, value string
	distinct    bool
	col         sourceColumn
	args        []*boundExpr
	sub         *boundQuery
}
type boundField struct {
	expr *boundExpr
	name string
}
type boundJoin struct {
	kind   string
	source *boundSource
	on     *boundExpr
}
type boundTerm struct {
	expr     *boundExpr
	position int
	desc     bool
}
type boundQuery struct {
	fields         []boundField
	from           *boundSource
	joins          []boundJoin
	where, having  *boundExpr
	groups, orders []boundTerm
	distinct       bool
	limit          int
}

type cteBinding struct {
	tree    *queryTree
	visible map[string]*cteBinding
	used    bool
}
type bindScope struct {
	parents *bindScope
	sources []*boundSource
	ctes    map[string]*cteBinding
}
type queryBinder struct {
	snapshot             *Snapshot
	principal            Principal
	route                string
	bases                []*boundSource
	predicates           []*boundExpr
	nextSource, expanded int
}

// Plan binds every relation and expression before rendering. Arguments from an
// older policy snapshot cannot be mixed with the predicate of a newer one.
func (s *Snapshot) Plan(p Principal, route, dialect, statement string, requested map[string][]string) (Plan, error) {
	dialect = strings.ToLower(dialect)
	switch dialect {
	case "sqlserver":
		dialect = "mssql"
	case "mssql", "oracle", "trino", "sqlite":
	default:
		return Plan{}, queryError("unsupported governed SQL dialect")
	}
	tree, err := parseReadQuery(statement)
	if err != nil {
		return Plan{}, err
	}
	route = strings.ToLower(route)
	b := queryBinder{snapshot: s, principal: p, route: route}
	q, err := b.bind(tree, nil, nil)
	// Preserve resolved, registered resource IDs for the audit sink on denial.
	// A denied plan never contains runnable SQL or bound parameter values.
	trace := func() Plan {
		result := Plan{}
		for _, src := range b.bases {
			result.Tables = append(result.Tables, src.table.ID)
			result.RuleIDs = append(result.RuleIDs, src.decision.RuleIDs...)
		}
		slices.Sort(result.Tables)
		result.Tables = slices.Compact(result.Tables)
		slices.Sort(result.RuleIDs)
		result.RuleIDs = slices.Compact(result.RuleIDs)
		return result
	}
	if err != nil {
		return trace(), err
	}
	if err := b.checkScopePredicates(); err != nil {
		return trace(), err
	}
	foundRequested := map[string]bool{}
	domains := map[string]map[string][]string{}
	for _, src := range b.bases {
		// Literal scope predicates in a CASE arm, OR branch or LEFT JOIN ON
		// condition do not necessarily constrain the whole relation. Verify
		// each requested value, then preserve the original SQL semantics.
		if len(src.requested) > 0 {
			if _, err = s.Decide(p, src.table.ID, src.uses, src.requested); err != nil {
				return trace(), err
			}
		}
		explicit := map[string][]string{}
		for key, values := range requested {
			column := key
			if pos := strings.LastIndexByte(key, '.'); pos >= 0 {
				if key[:pos] != src.table.ID {
					continue
				}
				column = key[pos+1:]
			}
			fold := strings.ToLower(column)
			if src.scopeColumns[fold] {
				if len(values) == 0 || explicit[fold] != nil {
					return trace(), queryError("empty or duplicate requested row scope")
				}
				foundRequested[key] = true
				explicit[fold] = values
			} else if slices.ContainsFunc(src.table.Columns, func(c string) bool { return strings.EqualFold(c, column) }) {
				// An unqualified request applies to each matching base table.
				// Silently applying it only to another subquery could report
				// out-of-scope rows as part of the requested total.
				return trace(), queryError("requested column is not a registered scope on this table")
			}
		}
		d, err := s.Decide(p, src.table.ID, src.uses, explicit)
		if err != nil {
			return trace(), err
		}
		src.decision = d
		// Report a finite domain only if every occurrence has a proven finite
		// bound. Separate occurrences may legitimately have different bounds.
		visible := s.VisibleScope(p, src.table.ID, d)
		if prior, seen := domains[src.table.ID]; !seen {
			domains[src.table.ID] = visible
		} else {
			for col, values := range prior {
				if other, ok := visible[col]; ok {
					merged := append(slices.Clone(values), other...)
					slices.Sort(merged)
					prior[col] = slices.Compact(merged)
				} else {
					delete(prior, col)
				}
			}
		}
	}
	if len(foundRequested) != len(requested) {
		return trace(), queryError("unknown requested scope")
	}
	plan := trace()
	r := queryRenderer{snapshot: s, route: route, dialect: dialect}
	plan.SQL, err = r.query(q, true)
	if err != nil {
		return trace(), err
	}
	plan.Args = r.args
	plan.Scopes = domains
	return plan, nil
}

func (r *boundSource) recordRequested(name string, values []string) {
	key := strings.ToLower(name)
	merged := append(r.requested[key], values...)
	slices.Sort(merged)
	r.requested[key] = slices.Compact(merged)
}
func (b *queryBinder) bind(t *queryTree, outer *bindScope, inherited map[string]*cteBinding) (*boundQuery, error) {
	b.expanded++
	if b.expanded > 8192 {
		return nil, queryError("query expansion limit exceeded")
	}
	ctes := make(map[string]*cteBinding, len(inherited)+len(t.with))
	for k, v := range inherited {
		ctes[k] = v
	}
	var definitions []*cteBinding
	for _, c := range t.with {
		key := strings.ToLower(c.name)
		if _, exists := ctes[key]; exists {
			return nil, queryError("duplicate common table expression")
		}
		env := make(map[string]*cteBinding, len(ctes))
		for k, v := range ctes {
			env[k] = v
		}
		def := &cteBinding{tree: c.tree, visible: env}
		ctes[key] = def
		definitions = append(definitions, def)
	}
	scope := &bindScope{parents: outer, ctes: ctes}
	q := &boundQuery{limit: t.limit, distinct: t.distinct}
	var err error
	q.from, err = b.source(t.from, scope)
	if err != nil {
		return nil, err
	}
	for _, j := range t.joins {
		src, err := b.source(j.source, scope)
		if err != nil {
			return nil, err
		}
		on, err := b.expr(j.on, scope, "join")
		if err != nil {
			return nil, err
		}
		q.joins = append(q.joins, boundJoin{j.kind, src, on})
	}
	for _, f := range t.fields {
		if f.expr.kind == "star" {
			if f.alias != "" {
				return nil, queryError("wildcard cannot have an alias")
			}
			added := 0
			for _, src := range scope.sources {
				if len(f.expr.name) > 0 && (len(f.expr.name) != 1 || !strings.EqualFold(src.name, f.expr.name[0])) {
					continue
				}
				// Discovery and star expansion expose only individually readable
				// fields. The final decision still intersects their row domains.
				var visible map[string]Field
				if src.nested == nil {
					var err error
					visible, err = b.snapshot.Describe(b.principal, src.table.ID)
					if err != nil {
						return nil, err
					}
				}
				for i, c := range src.cols {
					if src.nested == nil {
						if _, ok := visible[c.name]; !ok {
							continue
						}
						if _, err := b.snapshot.Decide(b.principal, src.table.ID, map[string][]string{c.name: {"select"}}, nil); err != nil {
							continue
						}
					}
					e := &boundExpr{kind: "column", col: sourceColumn{src, i}}
					markUses(e, "select")
					q.fields = append(q.fields, boundField{e, c.name})
					added++
				}
			}
			if added == 0 {
				return nil, queryError("wildcard has no visible columns")
			}
			continue
		}
		e, err := b.expr(f.expr, scope, "select")
		if err != nil {
			return nil, err
		}
		name := f.alias
		if name == "" {
			if e.kind == "column" {
				name = e.col.src.cols[e.col.index].name
			} else {
				name = "expr" + strconv.Itoa(len(q.fields)+1)
			}
		}
		q.fields = append(q.fields, boundField{e, name})
	}
	if t.distinct {
		for _, field := range q.fields {
			markUses(field.expr, "group")
		}
	}
	if t.where != nil {
		q.where, err = b.expr(t.where, scope, "filter")
		if err != nil {
			return nil, err
		}
	}
	if t.having != nil {
		q.having, err = b.expr(t.having, scope, "filter")
		if err != nil {
			return nil, err
		}
	}
	for _, g := range t.groups {
		term, err := b.term(g, scope, q, "group")
		if err != nil {
			return nil, err
		}
		q.groups = append(q.groups, term)
	}
	for _, o := range t.orders {
		term, err := b.term(o.expr, scope, q, "order")
		if err != nil {
			return nil, err
		}
		term.desc = o.desc
		q.orders = append(q.orders, term)
	}
	for _, def := range definitions {
		if !def.used {
			return nil, queryError("unused common table expression")
		}
	}
	return q, nil
}
func (b *queryBinder) source(r querySource, scope *bindScope) (*boundSource, error) {
	b.nextSource++
	if b.nextSource > 72 {
		return nil, queryError("too many query relations")
	}
	s := &boundSource{seq: b.nextSource, name: r.alias, uses: map[string][]string{}, requested: map[string][]string{}, scopeColumns: map[string]bool{}}
	if s.name == "" {
		s.name = r.name[len(r.name)-1]
	}
	for _, other := range scope.sources {
		if strings.EqualFold(s.name, other.name) {
			return nil, queryError("duplicate table alias")
		}
	}
	nested := r.nested
	ctes := scope.ctes
	if nested == nil && len(r.name) == 1 {
		if cte, ok := ctes[strings.ToLower(r.name[0])]; ok {
			cte.used = true
			nested = cte.tree
			ctes = cte.visible
		}
	}
	if nested != nil {
		query, err := b.bind(nested, nil, ctes)
		if err != nil {
			return nil, err
		}
		if len(query.orders) > 0 && query.limit == 0 {
			return nil, queryError("ORDER BY in a derived table requires a limit")
		}
		s.nested = query
		for _, f := range query.fields {
			for _, prior := range s.cols {
				if strings.EqualFold(prior.name, f.name) {
					return nil, queryError("duplicate output column in a derived table")
				}
			}
			s.cols = append(s.cols, boundColumn{name: f.name, refs: refsOf(f.expr), identity: identityOf(f.expr)})
		}
	} else {
		physical := strings.Join(r.name, ".")
		t, ok := b.snapshot.Resolve(b.route, physical)
		if !ok {
			// Resolve user shorthand only when the registered destination is
			// unique. Rendering always uses the complete registered binding.
			for _, entry := range b.snapshot.Tables() {
				path, exists := entry.Bindings[b.route]
				if exists && strings.HasSuffix(strings.ToLower(path), "."+strings.ToLower(physical)) {
					if ok {
						return nil, queryError("ambiguous governed table")
					}
					t = entry
					ok = true
				}
			}
		}
		if !ok {
			return nil, queryError("unavailable governed table")
		}
		s.table = t
		b.bases = append(b.bases, s)
		baseline, err := b.snapshot.Decide(b.principal, t.ID, nil, nil)
		s.decision = baseline // A denied decision can still identify the rule for the audit record.
		if err != nil {
			return nil, err
		}
		for _, c := range baseline.ScopeColumns {
			s.scopeColumns[strings.ToLower(c)] = true
		}
		for _, name := range t.Columns {
			ref := baseRef{s, name}
			s.cols = append(s.cols, boundColumn{name: name, refs: []baseRef{ref}, identity: &ref})
		}
	}
	scope.sources = append(scope.sources, s)
	return s, nil
}

// A missing input column can still be an output alias in GROUP BY. Ambiguous
// input names must remain distinguishable from missing ones.
func (scope *bindScope) findColumn(path []string) (sourceColumn, error) {
	if len(path) < 1 || len(path) > 2 {
		return sourceColumn{}, queryError("qualify columns using their table alias")
	}
	for s := scope; s != nil; s = s.parents {
		var found sourceColumn
		qualifierFound := false
		for _, src := range s.sources {
			if len(path) == 2 && !strings.EqualFold(path[0], src.name) {
				continue
			}
			if len(path) == 2 {
				qualifierFound = true
			}
			for i, c := range src.cols {
				if !strings.EqualFold(path[len(path)-1], c.name) {
					continue
				}
				if found.src != nil {
					return sourceColumn{}, queryError("ambiguous column")
				}
				found = sourceColumn{src, i}
			}
		}
		if found.src != nil {
			return found, nil
		}
		if qualifierFound {
			break
		}
	}
	return sourceColumn{}, nil
}
func (b *queryBinder) term(ast *queryExpr, scope *bindScope, q *boundQuery, use string) (boundTerm, error) {
	n := 0
	if ast.kind == "number" {
		var err error
		n, err = strconv.Atoi(ast.value)
		if err != nil || n < 1 || n > len(q.fields) {
			return boundTerm{}, queryError("invalid column ordinal")
		}
	} else if ast.kind == "column" && len(ast.name) == 1 {
		for i, f := range q.fields {
			if strings.EqualFold(f.name, ast.name[0]) {
				if n != 0 {
					return boundTerm{}, queryError("ambiguous output alias")
				}
				n = i + 1
			}
		}
	}
	if n != 0 {
		e := q.fields[n-1].expr
		if use == "group" && ast.kind == "column" {
			input, err := scope.findColumn(ast.name)
			if err != nil {
				return boundTerm{}, err
			}
			if input.src != nil && (e.kind != "column" || e.col != input) {
				return boundTerm{}, queryError("ambiguous GROUP BY name; qualify the input column or use a distinct projection alias")
			}
		}
		markUses(e, use)
		return boundTerm{expr: e, position: n}, nil
	}
	e, err := b.expr(ast, scope, use)
	return boundTerm{expr: e}, err
}
func (b *queryBinder) expr(ast *queryExpr, scope *bindScope, use string) (*boundExpr, error) {
	b.expanded++
	if b.expanded > 8192 {
		return nil, queryError("query expansion limit exceeded")
	}
	e := &boundExpr{kind: ast.kind, value: ast.value, distinct: ast.distinct}
	childUse := use
	switch ast.kind {
	case "star":
		return nil, queryError("wildcard is only valid in a projection or COUNT(*)")
	case "column":
		c, err := scope.findColumn(ast.name)
		if err != nil {
			return nil, err
		}
		if c.src == nil {
			return nil, queryError("unavailable governed column")
		}
		e.col = c
		markUses(e, use)
	case "function":
		if aggregateFunction(ast.value) {
			if use == "join" || use == "group" {
				return nil, queryError("invalid aggregate position")
			}
			if len(ast.args) == 1 && ast.args[0].kind == "star" {
				if ast.value != "COUNT" || ast.distinct || len(ast.args[0].name) > 0 {
					return nil, queryError("invalid aggregate wildcard")
				}
				e.args = []*boundExpr{{kind: "star"}}
				return e, nil
			}
			childUse = "aggregate"
		}
	}
	for i, child := range ast.args {
		arg, err := b.expr(child, scope, childUse)
		if err != nil {
			return nil, err
		}
		if ast.kind == "case" && i%2 == 0 && i+1 < len(ast.args) {
			markUses(arg, "filter")
		}
		e.args = append(e.args, arg)
	}
	if use == "order" && childUse == "aggregate" {
		// ORDER BY SUM(x), its SELECT alias, and its ordinal all order
		// by data derived from x and must request the same field uses.
		markUses(e, "order")
	}
	if ast.query != nil {
		query, err := b.bind(ast.query, scope, scope.ctes)
		if err != nil {
			return nil, err
		}
		if len(query.orders) > 0 && query.limit == 0 {
			return nil, queryError("ORDER BY in a subquery requires a limit")
		}
		if ast.kind != "exists" && len(query.fields) != 1 {
			return nil, queryError("subquery requires exactly one output")
		}
		e.sub = query
		if ast.kind != "exists" {
			markUses(query.fields[0].expr, use)
		}
	}
	if isScopePredicate(e) {
		b.predicates = append(b.predicates, e)
	}
	return e, nil
}
func identityOf(e *boundExpr) *baseRef {
	if e.kind == "column" {
		return e.col.src.cols[e.col.index].identity
	}
	if e.kind == "scalar" && e.sub != nil {
		return identityOf(e.sub.fields[0].expr)
	}
	return nil
}
func refsOf(e *boundExpr) []baseRef {
	var refs []baseRef
	var visit func(*boundExpr)
	visit = func(e *boundExpr) {
		if e.kind == "column" {
			for _, ref := range e.col.src.cols[e.col.index].refs {
				if !slices.Contains(refs, ref) {
					refs = append(refs, ref)
				}
			}
		}
		for _, child := range e.args {
			visit(child)
		}
		if e.sub != nil && e.kind != "exists" {
			visit(e.sub.fields[0].expr)
		}
	}
	visit(e)
	return refs
}
func markUses(e *boundExpr, use string) {
	for _, origin := range refsOf(e) {
		uses := origin.rel.uses[origin.column]
		if !slices.Contains(uses, use) {
			origin.rel.uses[origin.column] = append(uses, use)
		}
	}
}
func scopeValue(e *boundExpr) (string, bool) {
	if e.kind == "string" || e.kind == "number" {
		return e.value, true
	}
	if e.kind == "unary" && (e.value == "+" || e.value == "-") && e.args[0].kind == "number" {
		if e.value == "-" {
			return "-" + e.args[0].value, true
		}
		return e.args[0].value, true
	}
	return "", false
}

// An explicit site/tenant request must be wholly satisfiable, even when the
// row predicate independently guarantees that unpublished data cannot escape.
// Keep the accepted scope comparison language deliberately small and exact.
func isScopePredicate(e *boundExpr) bool {
	switch e.kind {
	case "binary":
		switch e.value {
		case "AND", "OR", "+", "-", "*", "/":
			return false
		}
		return true
	case "unary":
		return e.value == "NOT"
	case "in", "between", "isnull":
		return true
	default:
		return false
	}
}

// A literal on the other side of an equality can express a scope request
// just as directly as a literal on the protected column itself. Collect the
// full equality chain before checking predicates so clause order, CTEs and
// aliases cannot change which policy must cover the requested values.
func (b *queryBinder) checkScopePredicates() error {
	edges := map[baseRef][]baseRef{}
	for _, e := range b.predicates {
		if e.kind == "binary" && e.value == "=" {
			left, right := identityOf(e.args[0]), identityOf(e.args[1])
			if left != nil && right != nil {
				edges[*left] = append(edges[*left], *right)
				edges[*right] = append(edges[*right], *left)
			}
		}
	}
	scopes := map[baseRef][]baseRef{}
	for _, src := range b.bases {
		for _, col := range src.table.Columns {
			if !src.scopeColumns[strings.ToLower(col)] {
				continue
			}
			first := baseRef{src, col}
			if _, seen := scopes[first]; seen {
				continue
			}
			members := []baseRef{first}
			scopes[first] = nil
			var protected []baseRef
			for i := 0; i < len(members); i++ {
				ref := members[i]
				if ref.rel.scopeColumns[strings.ToLower(ref.column)] {
					protected = append(protected, ref)
				}
				for _, next := range edges[ref] {
					if _, seen := scopes[next]; !seen {
						members = append(members, next)
						scopes[next] = nil
					}
				}
			}
			for _, member := range members {
				scopes[member] = protected
			}
		}
	}
	for _, e := range b.predicates {
		if err := checkScopePredicate(e, scopes); err != nil {
			return err
		}
	}
	return nil
}

func checkScopePredicate(e *boundExpr, scopes map[baseRef][]baseRef) error {
	containsScope := false
	for _, ref := range refsOf(e) {
		if len(scopes[ref]) > 0 {
			containsScope = true
			break
		}
	}
	if !containsScope {
		return nil
	}
	if e.kind == "binary" && e.value == "=" {
		left, right := e.args[0], e.args[1]
		if identityOf(left) != nil && identityOf(right) != nil {
			return nil
		}
		for _, pair := range [][2]*boundExpr{{left, right}, {right, left}} {
			ref := identityOf(pair[0])
			val, ok := scopeValue(pair[1])
			if ref != nil && len(scopes[*ref]) > 0 && ok {
				for _, protected := range scopes[*ref] {
					protected.rel.recordRequested(protected.column, []string{val})
				}
				return nil
			}
		}
	}
	if e.kind == "in" && e.sub == nil {
		ref := identityOf(e.args[0])
		if ref != nil && len(scopes[*ref]) > 0 {
			var vals []string
			for _, a := range e.args[1:] {
				v, ok := scopeValue(a)
				if !ok {
					return queryError("scope membership requires literal values")
				}
				vals = append(vals, v)
			}
			for _, protected := range scopes[*ref] {
				protected.rel.recordRequested(protected.column, vals)
			}
			return nil
		}
	}
	return queryError("scope predicates require explicit equality or IN values")
}
