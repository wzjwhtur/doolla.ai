// Package access defines Doolla's read policies independently of SQL dialects.
// Policy fields refer to registered resources; no policy value is executable SQL.
package access

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

var ErrDenied = errors.New("data access denied")

type Principal struct {
	Tenant     string              `json:"tenant"`
	ID         string              `json:"id"`
	Groups     []string            `json:"groups,omitempty"`
	Attributes map[string][]string `json:"attributes,omitempty"`
}

type Policy struct {
	Sources []Source `json:"sources"`
	Tables  []Table  `json:"tables"`
	Grants  []Grant  `json:"grants"`
}

type Source struct {
	ID string `json:"id"`
}

type Table struct {
	ID           string            `json:"id"`
	Source       string            `json:"source"`
	Bindings     map[string]string `json:"bindings"`
	Columns      []string          `json:"columns"`
	TenantColumn string            `json:"tenant_column,omitempty"`
}

// Group or Subject selects an authenticated principal within Tenant. An explicit
// "*" group matches any authenticated principal. An empty Table is a source gate.
type Grant struct {
	ID      string           `json:"id"`
	Tenant  string           `json:"tenant"`
	Group   string           `json:"group,omitempty"`
	Subject string           `json:"subject,omitempty"`
	Source  string           `json:"source"`
	Table   string           `json:"table,omitempty"`
	Effect  string           `json:"effect"`
	Actions []string         `json:"actions,omitempty"`
	Rows    []Condition      `json:"rows,omitempty"`
	Columns map[string]Field `json:"columns,omitempty"`
}

// Attribute names trusted principal data. Values is its static alternative.
// For a policy-owned relationship ParentKey must identify the parent of LocalKey.
// The parent and child must share a source, including a binding for each route.
type Condition struct {
	Column      string   `json:"column"`
	Attribute   string   `json:"attribute,omitempty"`
	Values      []string `json:"values,omitempty"`
	ParentTable string   `json:"parent_table,omitempty"`
	LocalKey    string   `json:"local_key,omitempty"`
	ParentKey   string   `json:"parent_key,omitempty"`
}

type Field struct {
	Mode string   `json:"mode"`
	Mask string   `json:"mask,omitempty"`
	Uses []string `json:"uses,omitempty"`
}

// Expr is a two-valued predicate. SQL renderers bind Values as parameters,
// resolve columns from registered metadata, and evaluate exists on the parent.
type Expr struct {
	Op          string   `json:"op"`
	Column      string   `json:"column,omitempty"`
	Values      []string `json:"values,omitempty"`
	Children    []Expr   `json:"children,omitempty"`
	ParentTable string   `json:"parent_table,omitempty"`
	LocalKey    string   `json:"local_key,omitempty"`
	ParentKey   string   `json:"parent_key,omitempty"`
}

type Decision struct {
	Filter      Expr              `json:"filter"`
	Masks       map[string]string `json:"masks,omitempty"`
	MaskFilters map[string]Expr   `json:"mask_filters,omitempty"`
	RuleIDs     []string          `json:"rule_ids"`
	// Scope contains enumerable policy bounds, not distinct values sampled from data.
	// Filter retains all correlations and restrictions, including relationship predicates.
	Scope        map[string][]string `json:"scope,omitempty"`
	ScopeColumns []string            `json:"scope_columns,omitempty"`
}

type Snapshot struct {
	policy  Policy
	digest  string
	tables  map[string]Table
	refs    map[string]string
	columns map[string]map[string]string
}

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var fieldUses = []string{"select", "filter", "join", "group", "order", "aggregate"}

func validName(v string) bool {
	return v != "" && len(v) <= 256 && strings.TrimSpace(v) == v && !strings.ContainsAny(v, "\x00\r\n\t")
}

func clonePolicy(p Policy) Policy {
	// This only traverses strings, slices and maps. The serialized form is also
	// the durable policy format and gives each snapshot exclusive ownership.
	b, _ := json.Marshal(p)
	var copy Policy
	_ = json.Unmarshal(b, &copy)
	return copy
}

func copyTable(t Table) Table {
	t.Columns = slices.Clone(t.Columns)
	t.Bindings = maps.Clone(t.Bindings)
	return t
}

func (s *Snapshot) Digest() string { return s.digest }
func (s *Snapshot) Policy() Policy { return clonePolicy(s.policy) }
func (s *Snapshot) Tables() []Table {
	out := make([]Table, 0, len(s.policy.Tables))
	for _, t := range s.policy.Tables {
		out = append(out, copyTable(t))
	}
	return out
}
func (s *Snapshot) Table(id string) (Table, bool) {
	t, ok := s.tables[id]
	return copyTable(t), ok
}
func (s *Snapshot) Resolve(route, physical string) (Table, bool) {
	return s.Table(s.refs[strings.ToLower(route)+"\x00"+strings.ToLower(physical)])
}

func Compile(p Policy) (*Snapshot, error) {
	s := &Snapshot{policy: clonePolicy(p), tables: map[string]Table{}, refs: map[string]string{}, columns: map[string]map[string]string{}}
	sources := map[string]bool{}
	for _, source := range s.policy.Sources {
		if !validName(source.ID) || sources[source.ID] {
			return nil, fmt.Errorf("invalid or duplicate source %q", source.ID)
		}
		sources[source.ID] = true
	}
	for i, t := range s.policy.Tables {
		if !validName(t.ID) || s.tables[t.ID].ID != "" || !sources[t.Source] || len(t.Bindings) == 0 || len(t.Columns) == 0 {
			return nil, fmt.Errorf("invalid table, source, or empty binding/columns %q", t.ID)
		}
		columns := map[string]string{}
		for _, c := range t.Columns {
			if !identifier.MatchString(c) || columns[strings.ToLower(c)] != "" {
				return nil, fmt.Errorf("invalid or duplicate column %s.%s", t.ID, c)
			}
			columns[strings.ToLower(c)] = c
		}
		s.columns[t.ID] = columns
		if t.TenantColumn != "" {
			col := columns[strings.ToLower(t.TenantColumn)]
			if col == "" {
				return nil, fmt.Errorf("unknown tenant column on %s", t.ID)
			}
			t.TenantColumn = col
		}
		bindings := map[string]string{}
		for route, physical := range t.Bindings {
			route = strings.ToLower(route)
			if !validName(route) || bindings[route] != "" {
				return nil, fmt.Errorf("invalid or duplicate route on %s", t.ID)
			}
			parts := strings.Split(physical, ".")
			if len(parts) > 3 {
				return nil, fmt.Errorf("unsupported physical binding %q", physical)
			}
			for _, part := range parts {
				if !identifier.MatchString(part) {
					return nil, fmt.Errorf("invalid physical binding %q", physical)
				}
			}
			k := route + "\x00" + strings.ToLower(physical)
			if _, dup := s.refs[k]; dup {
				return nil, fmt.Errorf("physical resource registered twice on %s: %s", route, physical)
			}
			s.refs[k] = t.ID
			bindings[route] = physical
		}
		t.Bindings = bindings
		s.tables[t.ID] = t
		s.policy.Tables[i] = t
	}
	ids := map[string]bool{}
	for i := range s.policy.Grants {
		g := &s.policy.Grants[i]
		if !validName(g.ID) || ids[g.ID] || !validName(g.Tenant) || !sources[g.Source] || (g.Group == "") == (g.Subject == "") ||
			(g.Group != "" && !validName(g.Group)) || (g.Subject != "" && !validName(g.Subject)) ||
			(g.Effect != "allow" && g.Effect != "deny") {
			return nil, fmt.Errorf("invalid principal, source, effect, or duplicate grant %q", g.ID)
		}
		ids[g.ID] = true
		if !validSubset(g.Actions, []string{"read", "discover"}) {
			return nil, fmt.Errorf("invalid actions in grant %s", g.ID)
		}
		if g.Table == "" {
			if len(g.Rows) > 0 || len(g.Columns) > 0 {
				return nil, fmt.Errorf("source grant %s cannot specify table rules", g.ID)
			}
			continue
		}
		t, ok := s.tables[g.Table]
		if !ok || t.Source != g.Source {
			return nil, fmt.Errorf("unknown table for source in grant %s", g.ID)
		}
		if err := s.validateTableGrant(g, t); err != nil {
			return nil, fmt.Errorf("grant %s: %w", g.ID, err)
		}
	}
	data, err := json.Marshal(s.policy)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	s.digest = hex.EncodeToString(sum[:])
	return s, nil
}

func validSubset(v, allowed []string) bool {
	seen := map[string]bool{}
	for _, name := range v {
		if seen[name] || !slices.Contains(allowed, name) {
			return false
		}
		seen[name] = true
	}
	return true
}

func (s *Snapshot) validateTableGrant(g *Grant, t Table) error {
	for i := range g.Rows {
		c := &g.Rows[i]
		if (c.Attribute == "") == (len(c.Values) == 0) || (c.Attribute != "" && !validName(c.Attribute)) {
			return errors.New("row condition needs either an attribute or static values")
		}
		for _, v := range c.Values {
			if !validValue(v) {
				return errors.New("invalid condition value")
			}
		}
		ref := t
		if c.ParentTable != "" {
			parent, found := s.tables[c.ParentTable]
			if !found || parent.Source != t.Source || parent.ID == t.ID {
				return errors.New("invalid policy relationship")
			}
			for route := range t.Bindings {
				if parent.Bindings[route] == "" {
					return fmt.Errorf("parent has no %s binding", route)
				}
			}
			c.LocalKey = s.columns[t.ID][strings.ToLower(c.LocalKey)]
			c.ParentKey = s.columns[parent.ID][strings.ToLower(c.ParentKey)]
			if c.LocalKey == "" || c.ParentKey == "" {
				return errors.New("unknown relationship key")
			}
			ref = parent
		} else if c.LocalKey != "" || c.ParentKey != "" {
			return errors.New("relationship keys require a parent table")
		}
		c.Column = s.columns[ref.ID][strings.ToLower(c.Column)]
		if c.Column == "" {
			return errors.New("unknown row column")
		}
	}
	fields := map[string]Field{}
	for name, f := range g.Columns {
		c := s.columns[t.ID][strings.ToLower(name)]
		if c == "" || fields[c].Mode != "" || !validSubset(f.Uses, fieldUses) {
			return fmt.Errorf("invalid column or use %q", name)
		}
		if g.Effect == "deny" && f.Mode == "" {
			f.Mode = "deny"
		}
		switch f.Mode {
		case "raw", "deny":
			if f.Mask != "" {
				return errors.New("mask requires masked field")
			}
		case "mask":
			if f.Mask != "last4" || !validSubset(f.Uses, []string{"select"}) {
				return errors.New("last4 masking permits select only")
			}
		default:
			return fmt.Errorf("invalid field mode %q", f.Mode)
		}
		if g.Effect == "deny" && f.Mode != "deny" {
			return errors.New("deny grant requires deny field mode")
		}
		fields[c] = f
	}
	g.Columns = fields
	return nil
}

func validValue(v string) bool { return v != "" && len(v) <= 4096 && !strings.ContainsRune(v, 0) }
func (g Grant) matches(u Principal, action string) bool {
	return (g.Tenant == u.Tenant || g.Tenant == "*") && ((g.Subject != "" && g.Subject == u.ID) || g.Group == "*" || (g.Group != "" && slices.Contains(u.Groups, g.Group))) &&
		(len(g.Actions) == 0 || slices.Contains(g.Actions, action))
}
func (f Field) permits(use string) bool {
	if len(f.Uses) > 0 {
		return slices.Contains(f.Uses, use)
	}
	return f.Mode != "mask" || use == "select"
}
func denied(reason string) error { return fmt.Errorf("%w: %s", ErrDenied, reason) }

func member(col string, values []string) Expr {
	v := slices.Clone(values)
	slices.Sort(v)
	return Expr{Op: "in", Column: col, Values: slices.Compact(v)}
}
func combine(op string, nodes ...Expr) Expr {
	identity, zero := "true", "false"
	if op == "or" {
		identity, zero = zero, identity
	}
	var children []Expr
	for _, n := range nodes {
		switch n.Op {
		case zero:
			return Expr{Op: zero}
		case identity:
			continue
		case op:
			children = append(children, n.Children...)
		default:
			children = append(children, n)
		}
	}
	if len(children) == 0 {
		return Expr{Op: identity}
	}
	if len(children) == 1 {
		return children[0]
	}
	return Expr{Op: op, Children: children}
}
func negate(e Expr) Expr {
	switch e.Op {
	case "true":
		return Expr{Op: "false"}
	case "false":
		return Expr{Op: "true"}
	}
	return Expr{Op: "not", Children: []Expr{e}}
}

func (s *Snapshot) rowExpr(p Principal, rows []Condition) (Expr, error) {
	type relation struct{ parent, local, key string }
	parents := map[relation][]Expr{}
	var order []relation
	var terms []Expr
	for _, c := range rows {
		values := c.Values
		if c.Attribute != "" {
			var ok bool
			values, ok = p.Attributes[c.Attribute]
			if !ok {
				return Expr{}, denied("missing trusted scope attribute")
			}
		}
		for _, v := range values {
			if !validValue(v) {
				return Expr{}, denied("invalid trusted scope value")
			}
		}
		e := member(c.Column, values)
		if len(values) == 0 {
			e = Expr{Op: "false"}
		}
		if c.ParentTable == "" {
			terms = append(terms, e)
			continue
		}
		r := relation{c.ParentTable, c.LocalKey, c.ParentKey}
		if _, ok := parents[r]; !ok {
			order = append(order, r)
		}
		parents[r] = append(parents[r], e)
	}
	for _, r := range order {
		parent := s.tables[r.parent]
		children := parents[r]
		if parent.TenantColumn != "" {
			children = append(children, member(parent.TenantColumn, []string{p.Tenant}))
		}
		terms = append(terms, Expr{Op: "exists", ParentTable: r.parent, LocalKey: r.local, ParentKey: r.key, Children: []Expr{combine("and", children...)}})
	}
	return combine("and", terms...), nil
}

type scopedGrant struct {
	grant Grant
	rows  Expr
}
type grantsForTable struct {
	allow   []scopedGrant
	deny    []scopedGrant
	base    Expr
	columns []string
	ids     []string
}

func (s *Snapshot) matching(p Principal, t Table, action string) (grantsForTable, error) {
	if !validName(p.ID) || !validName(p.Tenant) {
		return grantsForTable{}, denied("verified tenant and subject required")
	}
	sourceAllowed, sourceDenied := false, false
	var m grantsForTable
	var positive, excluded []Expr
	scopeColumns := map[string]bool{}
	for _, g := range s.policy.Grants {
		if g.Table == "" && g.Source == t.Source && g.matches(p, action) {
			m.ids = append(m.ids, g.ID)
			if g.Effect == "deny" {
				sourceDenied = true
			} else {
				sourceAllowed = true
			}
		}
	}
	if !sourceAllowed || sourceDenied {
		return m, denied("source access denied")
	}
	for _, g := range s.policy.Grants {
		if g.Table != t.ID || !g.matches(p, action) {
			continue
		}
		m.ids = append(m.ids, g.ID)
		e, err := s.rowExpr(p, g.Rows)
		if err != nil {
			return m, err
		}
		for _, c := range g.Rows {
			if c.ParentTable == "" {
				scopeColumns[c.Column] = true
			}
		}
		item := scopedGrant{g, e}
		if g.Effect == "allow" {
			m.allow = append(m.allow, item)
			positive = append(positive, e)
		} else if len(g.Columns) == 0 {
			excluded = append(excluded, e)
		} else {
			m.deny = append(m.deny, item)
		}
	}
	if len(m.allow) == 0 {
		return m, denied("table access denied")
	}
	m.base = combine("and", combine("or", positive...), negate(combine("or", excluded...)))
	if t.TenantColumn != "" {
		m.base = combine("and", member(t.TenantColumn, []string{p.Tenant}), m.base)
		scopeColumns[t.TenantColumn] = true
	}
	m.columns = slices.Sorted(maps.Keys(scopeColumns))
	slices.Sort(m.ids)
	return m, nil
}

// fieldScope keeps each field/operation entitlement tied to its original rows.
// A mask is an obligation on overlapping grants and cannot be lifted by joining
// a second group that grants access to the unmasked field.
func (m grantsForTable) fieldScope(column, use string) (allowed Expr, mask Expr) {
	var positives, blocked, masked []Expr
	for _, row := range m.allow {
		f, found := row.grant.Columns[column]
		if !found {
			continue
		}
		if f.Mode == "mask" {
			masked = append(masked, row.rows)
			if use != "select" {
				blocked = append(blocked, row.rows)
			}
		}
		if !f.permits(use) {
			continue
		}
		if f.Mode == "deny" {
			blocked = append(blocked, row.rows)
		} else {
			positives = append(positives, row.rows)
		}
	}
	for _, row := range m.deny {
		if f, found := row.grant.Columns[column]; found && f.permits(use) {
			blocked = append(blocked, row.rows)
		}
	}
	return combine("and", combine("or", positives...), negate(combine("or", blocked...))), combine("or", masked...)
}

func (s *Snapshot) Decide(p Principal, tableID string, uses map[string][]string, requested map[string][]string) (Decision, error) {
	t, ok := s.tables[tableID]
	if !ok {
		return Decision{}, denied("table access denied")
	}
	m, err := s.matching(p, t, "read")
	if err != nil {
		slices.Sort(m.ids)
		return Decision{RuleIDs: m.ids}, err
	}
	decision, err := s.decide(t, m, uses, requested, true)
	if err != nil {
		// A denial may report matched IDs for audit, without a usable filter.
		return Decision{RuleIDs: m.ids}, err
	}
	return decision, nil
}

func (s *Snapshot) decide(t Table, m grantsForTable, uses map[string][]string, requested map[string][]string, includeScope bool) (Decision, error) {
	d := Decision{Filter: m.base, Masks: map[string]string{}, MaskFilters: map[string]Expr{}, Scope: map[string][]string{}, ScopeColumns: m.columns, RuleIDs: m.ids}
	for _, input := range slices.Sorted(maps.Keys(uses)) {
		col := s.columns[t.ID][strings.ToLower(input)]
		u := uses[input]
		if col == "" || len(u) == 0 {
			return Decision{}, denied("unknown field or operation")
		}
		for _, use := range u {
			if !slices.Contains(fieldUses, use) {
				return Decision{}, denied("unknown field operation")
			}
			pred, mask := m.fieldScope(col, use)
			d.Filter = combine("and", d.Filter, pred)
			if use == "select" && mask.Op != "false" {
				d.Masks[col] = "last4"
				d.MaskFilters[col] = mask
			}
		}
	}
	explicit := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(requested)) {
		list := requested[name]
		col := s.columns[t.ID][strings.ToLower(name)]
		if col == "" {
			return Decision{}, denied("unknown scope column")
		}
		if !slices.Contains(m.columns, col) {
			return Decision{}, denied("column is not a policy scope")
		}
		if len(list) == 0 || explicit[col] != nil {
			return Decision{}, denied("invalid explicit scope")
		}
		for _, v := range list {
			if !validValue(v) {
				return Decision{}, denied("invalid explicit scope")
			}
		}
		explicit[col] = member(col, list).Values
		// The calling user is filtering on this field. Internal tenant and
		// policy predicates do not themselves grant this operation to a user.
		permitted, _ := m.fieldScope(col, "filter")
		d.Filter = combine("and", d.Filter, permitted)
	}
	proof := newScopeProof(d.Filter)
	possible, err := proof.possible(map[string]string{})
	if err != nil {
		return Decision{}, err
	}
	if !possible {
		return Decision{}, denied("table or field access denied")
	}
	if len(explicit) > 0 {
		// The user asked for all these scope combinations. Satisfying only one
		// would silently report a partial aggregate as the requested total.
		keys := slices.Sorted(maps.Keys(explicit))
		var verify func(int, map[string]string) error
		verify = func(i int, bound map[string]string) error {
			if i == len(keys) {
				ok, err := proof.possible(bound)
				if err != nil {
					return err
				}
				if !ok {
					return denied("requested scope exceeds permission")
				}
				return nil
			}
			k := keys[i]
			for _, v := range explicit[k] {
				bound[k] = v
				if err := verify(i+1, bound); err != nil {
					return err
				}
			}
			delete(bound, k)
			return nil
		}
		if err := verify(0, map[string]string{}); err != nil {
			return Decision{}, err
		}
		for _, key := range keys {
			d.Filter = combine("and", d.Filter, member(key, explicit[key]))
		}
	}
	if includeScope {
		proof = newScopeProof(d.Filter)
		for _, c := range proof.keys {
			label := proof.labels[c]
			if label == "" {
				continue
			} // relation presence is internal
			values := proof.domains[c]
			// A large or unbounded set remains represented exactly in Filter.
			// Summary generation may be omitted without changing the decision.
			if len(values) == 0 || len(values) > 256 {
				continue
			}
			ok, err := proof.possible(map[string]string{c: otherValue})
			if err != nil || ok {
				continue
			}
			var visible []string
			for _, v := range values {
				ok, err = proof.possible(map[string]string{c: v})
				if err != nil {
					break
				}
				if ok {
					visible = append(visible, v)
				}
			}
			if err == nil {
				d.Scope[label] = visible
			}
		}
	}
	return d, nil
}

// VisibleScope returns policy bounds safe to include in an end user's query
// receipt. Decide retains the complete explanation for trusted administrators.
// Emit only registered columns discoverable and readable in raw form throughout
// the result's row range. Relationship bindings are private policy metadata.
func (s *Snapshot) VisibleScope(p Principal, tableID string, d Decision) map[string][]string {
	t, ok := s.tables[tableID]
	if !ok || d.Filter.Op == "" || len(d.Scope) == 0 {
		return nil
	}
	read, err := s.matching(p, t, "read")
	if err != nil {
		return nil
	}
	discover, err := s.matching(p, t, "discover")
	if err != nil {
		return nil
	}
	public := map[string][]string{}
	for _, col := range t.Columns {
		values, finite := d.Scope[col]
		if !finite {
			continue
		}
		raw, mask := read.fieldScope(col, "select")
		identified, hidden := discover.fieldScope(col, "select")
		visible := combine("and", read.base, raw, negate(mask), discover.base, identified, negate(hidden))
		// Requiring visibility on at least one grant would disclose values
		// from another role's masked rows in the same aggregate.
		hiddenRows := combine("and", d.Filter, negate(visible))
		possible, err := newScopeProof(hiddenRows).possible(map[string]string{})
		if err == nil && !possible {
			public[col] = slices.Clone(values)
		}
	}
	return public
}

// Describe evaluates the discovery action separately from data reads. The
// resulting names and operations are suitable for model prompts and metadata.
func (s *Snapshot) Describe(p Principal, tableID string) (map[string]Field, error) {
	t, ok := s.tables[tableID]
	if !ok {
		return nil, denied("table access denied")
	}
	m, err := s.matching(p, t, "discover")
	if err != nil {
		return nil, err
	}
	if _, err = s.decide(t, m, nil, nil, false); err != nil {
		return nil, err
	}
	visible := map[string]Field{}
	for _, c := range t.Columns {
		f := Field{Mode: "raw"}
		for _, use := range fieldUses {
			d, err := s.decide(t, m, map[string][]string{c: {use}}, nil, false)
			if err != nil {
				continue
			}
			f.Uses = append(f.Uses, use)
			if mask := d.Masks[c]; mask != "" {
				f.Mode = "mask"
				f.Mask = mask
			}
		}
		if len(f.Uses) > 0 {
			visible[c] = f
		}
	}
	return visible, nil
}

// A row predicate tests membership in finite sets. For proving an explicitly
// requested scope, each column therefore has finitely many distinguishable
// values (the literals plus one representative for everything else). This
// preserves correlations such as (plant=A AND dept=X) OR (plant=B AND dept=Y).
// Unknown data is never inspected to guess a user's entitlement.
const otherValue = "\x00"

type scopeProof struct {
	expr    Expr
	domains map[string][]string
	labels  map[string]string
	keys    []string
	budget  int
}

func relationPrefix(prefix string, e Expr) string {
	return prefix + "@" + e.ParentTable + "/" + e.LocalKey + "/" + e.ParentKey + "."
}
func newScopeProof(e Expr) *scopeProof {
	p := &scopeProof{expr: e, domains: map[string][]string{}, labels: map[string]string{}, budget: 100000}
	sets := map[string]map[string]bool{}
	var collect func(Expr, string, string)
	collect = func(n Expr, prefix, label string) {
		switch n.Op {
		case "in":
			k := prefix + n.Column
			p.labels[k] = label + n.Column
			if sets[k] == nil {
				sets[k] = map[string]bool{}
			}
			for _, v := range n.Values {
				sets[k][v] = true
			}
		case "exists":
			prefix = relationPrefix(prefix, n)
			label += n.ParentTable + "[" + n.LocalKey + "=" + n.ParentKey + "]."
			sets[prefix] = map[string]bool{"present": true}
		}
		for _, c := range n.Children {
			collect(c, prefix, label)
		}
	}
	collect(e, "", "")
	for k, v := range sets {
		p.domains[k] = slices.Sorted(maps.Keys(v))
	}
	p.keys = slices.Sorted(maps.Keys(p.domains))
	return p
}

const (
	unknown = 0
	yes     = 1
	no      = -1
)

func predicateState(e Expr, prefix string, values map[string]string) int {
	switch e.Op {
	case "true":
		return yes
	case "false":
		return no
	case "in":
		v, bound := values[prefix+e.Column]
		if !bound {
			return unknown
		}
		if _, found := slices.BinarySearch(e.Values, v); found {
			return yes
		}
		return no
	case "not":
		return -predicateState(e.Children[0], prefix, values)
	case "exists":
		prefix = relationPrefix(prefix, e)
		v, known := values[prefix]
		if known && v != "present" {
			return no
		}
		result := predicateState(e.Children[0], prefix, values)
		if !known && result != no {
			return unknown
		}
		return result
	case "and", "or":
		target := yes
		if e.Op == "and" {
			target = no
		}
		result := -target
		for _, child := range e.Children {
			r := predicateState(child, prefix, values)
			if r == target {
				return target
			}
			if r == unknown {
				result = unknown
			}
		}
		return result
	}
	return no
}
func (p *scopeProof) possible(bound map[string]string) (bool, error) {
	p.budget--
	if p.budget < 0 {
		return false, denied("scope too complex to prove")
	}
	switch predicateState(p.expr, "", bound) {
	case yes:
		return true, nil
	case no:
		return false, nil
	}
	for _, k := range p.keys {
		if _, set := bound[k]; set {
			continue
		}
		test := func(v string) (bool, error) {
			bound[k] = v
			ok, err := p.possible(bound)
			delete(bound, k)
			return ok, err
		}
		for _, v := range p.domains[k] {
			if ok, err := test(v); ok || err != nil {
				return ok, err
			}
		}
		return test(otherValue)
	}
	return false, denied("unresolved policy predicate")
}
