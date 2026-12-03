package access

import (
	"errors"
	"slices"
	"testing"
)

func modelFixture() Policy {
	return Policy{
		Sources: []Source{{ID: "mes"}},
		Tables:  []Table{{ID: "orders", Source: "mes", Bindings: map[string]string{"oracle": "MES.ORDERS", "trino": "mes.prod.ORDERS"}, Columns: []string{"id", "Org", "Plant", "Dept", "Qty", "Cost", "Phone"}, TenantColumn: "Org"}},
		Grants: []Grant{
			{ID: "db", Tenant: "T1", Group: "*", Source: "mes", Effect: "allow"},
			{ID: "finance", Tenant: "T1", Group: "finance", Source: "mes", Table: "orders", Effect: "allow", Rows: []Condition{{Column: "Plant", Values: []string{"SZ"}}}, Columns: map[string]Field{"Plant": {Mode: "raw", Uses: []string{"filter"}}, "Qty": {Mode: "raw"}, "Cost": {Mode: "raw"}, "Phone": {Mode: "raw"}}},
			{ID: "production", Tenant: "T1", Group: "production", Source: "mes", Table: "orders", Effect: "allow", Rows: []Condition{{Column: "Plant", Attribute: "plants"}}, Columns: map[string]Field{"Plant": {Mode: "raw", Uses: []string{"filter"}}, "Qty": {Mode: "raw"}, "Phone": {Mode: "mask", Mask: "last4"}}},
		},
	}
}
func modelPrincipal() Principal {
	return Principal{ID: "user", Tenant: "T1", Groups: []string{"finance", "production"}, Attributes: map[string][]string{"plants": {"SH"}}}
}
func checkedCompile(t *testing.T, p Policy) *Snapshot {
	t.Helper()
	s, err := Compile(p)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestScopedFieldGrantsAndDenials(t *testing.T) {
	p := modelFixture()
	p.Grants = append(p.Grants, Grant{ID: "suspend", Tenant: "T1", Subject: "user", Source: "mes", Table: "orders", Effect: "deny", Rows: []Condition{{Column: "Dept", Values: []string{"blocked"}}}})
	s := checkedCompile(t, p)
	u := modelPrincipal()
	cases := []struct {
		name    string
		uses    map[string][]string
		req     map[string][]string
		allowed bool
		plants  []string
	}{
		{"count both", nil, nil, true, []string{"SH", "SZ"}},
		{"two-role quantity", map[string][]string{"qty": {"aggregate"}}, nil, true, []string{"SH", "SZ"}},
		{"cost scoped to finance", map[string][]string{"qty": {"select"}, "COST": {"aggregate"}}, nil, true, []string{"SZ"}},
		{"unknown column", map[string][]string{"secret": {"select"}}, nil, false, nil},
		{"missing use", map[string][]string{"qty": {}}, nil, false, nil},
		{"explicit unauthorized scope", map[string][]string{"Cost": {"select"}}, map[string][]string{"plant": {"SZ", "SH"}}, false, nil},
		{"explicit authorized scope", map[string][]string{"qty": {"aggregate"}}, map[string][]string{"Plant": {"SH"}}, true, []string{"SH"}},
		{"explicit own tenant lacks field filter", nil, map[string][]string{"Org": {"T1"}}, false, nil},
		{"other tenant request", nil, map[string][]string{"Org": {"T2"}}, false, nil},
		{"not a scope column", nil, map[string][]string{"id": {"guess"}}, false, nil},
		{"explicit prohibited department", nil, map[string][]string{"Dept": {"blocked"}}, false, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, err := s.Decide(u, "orders", c.uses, c.req)
			if !c.allowed {
				if !errors.Is(err, ErrDenied) {
					t.Fatalf("expected denial, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(d.Scope["Plant"], c.plants) || !slices.Equal(d.Scope["Org"], []string{"T1"}) {
				t.Fatalf("scope %v, want %v for T1", d.Scope, c.plants)
			}
			for _, row := range []map[string]string{{"Plant": c.plants[0], "Org": "T2", "Dept": "OK"}, {"Plant": c.plants[0], "Org": "T1", "Dept": "blocked"}, {"Plant": "OTH", "Org": "T1", "Dept": "OK"}} {
				if predicateState(d.Filter, "", row) != no {
					t.Fatalf("permitted row %#v", row)
				}
			}
			if predicateState(d.Filter, "", map[string]string{"Plant": c.plants[0], "Org": "T1", "Dept": "OK"}) != yes {
				t.Fatal("missing authorized row")
			}
		})
	}
}

func TestMaskObligationAndUseRestrictions(t *testing.T) {
	p := modelFixture()
	u := modelPrincipal()
	// Even a second raw grant for both plants cannot remove SH's masking obligation.
	g := &p.Grants[1]
	g.Rows[0].Values = []string{"SZ", "SH"}
	s := checkedCompile(t, p)
	d, err := s.Decide(u, "orders", map[string][]string{"phone": {"select"}}, nil)
	if err != nil || d.Masks["Phone"] != "last4" {
		t.Fatalf("missing mask: %v %v", d, err)
	}
	e := d.MaskFilters["Phone"]
	if predicateState(e, "", map[string]string{"Plant": "SH"}) != yes || predicateState(e, "", map[string]string{"Plant": "SZ"}) != no {
		t.Fatalf("wrong row mask: %+v", e)
	}
	for _, use := range []string{"aggregate", "filter", "group", "order", "join"} {
		d, err := s.Decide(u, "orders", map[string][]string{"Phone": {use}}, nil)
		if err != nil || !slices.Equal(d.Scope["Plant"], []string{"SZ"}) {
			t.Errorf("%s scope=%v err=%v", use, d.Scope, err)
		}
		if _, err := s.Decide(u, "orders", map[string][]string{"Phone": {use}}, map[string][]string{"Plant": {"SH"}}); !errors.Is(err, ErrDenied) {
			t.Errorf("%s exposed masked SH", use)
		}
	}
	u.Groups = []string{"production"}
	if _, err := s.Decide(u, "orders", map[string][]string{"Phone": {"filter"}}, nil); !errors.Is(err, ErrDenied) {
		t.Fatal("filter on exclusively masked field")
	}
}

func TestExplicitScopePreservesCorrelatedGrants(t *testing.T) {
	p := modelFixture()
	u := modelPrincipal()
	p.Grants[1].Columns["Dept"] = Field{Mode: "raw", Uses: []string{"filter"}}
	p.Grants[2].Columns["Dept"] = Field{Mode: "raw", Uses: []string{"filter"}}
	p.Grants[1].Rows = append(p.Grants[1].Rows, Condition{Column: "Dept", Values: []string{"B"}})
	p.Grants[2].Rows = append(p.Grants[2].Rows, Condition{Column: "Dept", Values: []string{"A"}})
	s := checkedCompile(t, p)
	if _, err := s.Decide(u, "orders", map[string][]string{"Qty": {"select"}}, map[string][]string{"Plant": {"SH"}, "Dept": {"B"}}); !errors.Is(err, ErrDenied) {
		t.Fatal("combined attributes from disjoint grants")
	}
	if _, err := s.Decide(u, "orders", nil, map[string][]string{"Plant": {"SH"}, "Dept": {"A"}}); err != nil {
		t.Fatal(err)
	}
	delete(u.Attributes, "plants")
	if _, err := s.Decide(u, "orders", nil, nil); !errors.Is(err, ErrDenied) {
		t.Fatal("missing trusted attribute accepted")
	}
}
func TestSourceTableActionAndFieldPrecedence(t *testing.T) {
	p := modelFixture()
	u := modelPrincipal()
	p.Grants[0].Actions = []string{"discover"}
	s := checkedCompile(t, p)
	if _, err := s.Decide(u, "orders", nil, nil); !errors.Is(err, ErrDenied) {
		t.Fatal("used discovery permission to query")
	}
	visible, err := s.Describe(u, "orders")
	if err != nil || visible["Qty"].Mode != "raw" || len(visible) != 4 {
		t.Fatalf("discovery=%v err=%v", visible, err)
	}
	p.Grants[0].Actions = nil
	p.Grants = append(p.Grants, Grant{ID: "restrict", Tenant: "T1", Subject: "user", Source: "mes", Table: "orders", Effect: "deny", Columns: map[string]Field{"Cost": {Mode: "deny"}}})
	s = checkedCompile(t, p)
	if _, err := s.Decide(u, "orders", map[string][]string{"Cost": {"select"}}, nil); !errors.Is(err, ErrDenied) {
		t.Fatal("explicit column deny ignored")
	}
	visible, err = s.Describe(u, "orders")
	if _, ok := visible["Cost"]; ok || err != nil {
		t.Error("metadata exposes forbidden field", visible, err)
	}
	p.Grants = append(p.Grants, Grant{ID: "disable", Tenant: "T1", Subject: "user", Source: "mes", Effect: "deny"})
	s = checkedCompile(t, p)
	if _, err := s.Decide(u, "orders", nil, nil); !errors.Is(err, ErrDenied) {
		t.Fatal("source deny ignored")
	}
	if _, err := s.Describe(u, "orders"); !errors.Is(err, ErrDenied) {
		t.Fatal("source deny ignored in metadata")
	}
	p = modelFixture()
	p.Grants = p.Grants[:1]
	s = checkedCompile(t, p)
	if _, err := s.Decide(u, "orders", nil, nil); !errors.Is(err, ErrDenied) {
		t.Fatal("source grant implies table grant")
	}
	p = modelFixture()
	p.Grants = p.Grants[1:]
	s = checkedCompile(t, p)
	if _, err := s.Decide(u, "orders", nil, nil); !errors.Is(err, ErrDenied) {
		t.Fatal("table grants lack source permission")
	}
}
func TestParentOwnershipAndSnapshotIsolation(t *testing.T) {
	p := modelFixture()
	p.Tables = append(p.Tables, Table{ID: "items", Source: "mes", Columns: []string{"OrderID", "Qty"}, Bindings: map[string]string{"oracle": "MES.ITEMS", "trino": "mes.prod.ITEMS"}})
	p.Grants = append(p.Grants, Grant{ID: "items", Tenant: "T1", Group: "production", Source: "mes", Table: "items", Effect: "allow", Rows: []Condition{
		{Column: "plant", Attribute: "plants", ParentTable: "orders", LocalKey: "OrderID", ParentKey: "id"},
		{Column: "Dept", Values: []string{"A"}, ParentTable: "orders", LocalKey: "OrderID", ParentKey: "id"},
	}, Columns: map[string]Field{"qty": {Mode: "raw"}}})
	s := checkedCompile(t, p)
	u := modelPrincipal()
	d, err := s.Decide(u, "items", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	e := d.Filter
	if e.Op != "exists" || e.ParentTable != "orders" || e.LocalKey != "OrderID" || e.ParentKey != "id" || len(e.Children) != 1 {
		t.Fatalf("incomplete parent predicate %+v", e)
	}
	want := map[string]string{"Plant": "SH", "Dept": "A", "Org": "T1"}
	if predicateState(e.Children[0], "", want) != yes {
		t.Fatal("missing authorized parent")
	}
	want["Org"] = "T2"
	if predicateState(e.Children[0], "", want) != no {
		t.Fatal("cross-tenant parent admitted")
	}
	pre := s.Digest()
	p.Tables[0].Columns[0] = "mutated"
	q := s.Policy()
	q.Tables[0].Columns[0] = "edited"
	q.Grants[0].Effect = "deny"
	table, _ := s.Resolve("TRINO", "MES.PROD.ORDERS")
	table.Bindings["oracle"] = "OTHER"
	table.Columns[0] = "edited"
	table, _ = s.Table("orders")
	if table.Columns[0] != "id" || table.Bindings["oracle"] != "MES.ORDERS" || s.Digest() != pre {
		t.Fatalf("externally mutable snapshot: %v", table)
	}
	if _, err := s.Decide(u, "orders", nil, nil); err != nil {
		t.Fatal(err)
	}
	another := checkedCompile(t, s.Policy())
	if another.Digest() != pre || len(pre) != 64 {
		t.Fatal("non-repeatable snapshot identity")
	}
}
func TestRejectAmbiguousPolicies(t *testing.T) {
	for _, modify := range []func(*Policy){
		func(p *Policy) { p.Tables[0].Columns = append(p.Tables[0].Columns, "QTY") },
		func(p *Policy) { p.Tables[0].Bindings["oracle"] = "MES.invalid table" },
		func(p *Policy) { p.Tables[0].TenantColumn = "nonexistent" },
		func(p *Policy) {
			p.Grants[1].Columns["Phone"] = Field{Mode: "mask", Mask: "last4", Uses: []string{"filter"}}
		},
		func(p *Policy) { p.Grants[1].Columns["ghost"] = Field{Mode: "raw"} },
		func(p *Policy) { p.Grants[1].Columns["Phone"] = Field{Mode: "mask", Mask: "arbitrary_sql"} },
		func(p *Policy) {
			p.Grants[1].Rows = append(p.Grants[1].Rows, Condition{Column: "Dept", Attribute: "depts", Values: []string{"A"}})
		},
		func(p *Policy) { x := p.Tables[0]; x.ID = "alias"; p.Tables = append(p.Tables, x) },
		func(p *Policy) { p.Grants[0].Rows = []Condition{{Column: "Plant", Values: []string{"SZ"}}} },
		func(p *Policy) { p.Grants[0].Subject = "user" },
		func(p *Policy) { p.Grants[1].Rows = []Condition{{Column: "Plant", Values: []string{""}}} },
	} {
		p := modelFixture()
		modify(&p)
		if _, err := Compile(p); err == nil {
			t.Error("accepted ambiguous or invalid policy", p)
		}
	}
}

// A policy editor sees the complete proof; the query receipt must not reveal
// hidden values when a different grant permits raw access to only some rows.
func TestVisibleScopeRespectsFieldAndDiscoveryPermissions(t *testing.T) {
	p := modelFixture()
	for i := range p.Grants {
		g := &p.Grants[i]
		if g.Table == "" {
			continue
		}
		g.Columns["Plant"] = Field{Mode: "raw"}
		g.Columns["Dept"] = Field{Mode: "raw", Uses: []string{"filter"}}
		g.Rows = append(g.Rows, Condition{Column: "Dept", Values: []string{"private-dept"}})
		if g.ID == "finance" {
			g.Rows = append(g.Rows, Condition{Column: "Phone", Values: []string{"123456"}})
		} else {
			g.Rows = append(g.Rows, Condition{Column: "Phone", Values: []string{"678901"}})
		}
	}
	s := checkedCompile(t, p)
	u := modelPrincipal()
	d, err := s.Decide(u, "orders", nil, nil)
	if err != nil || !slices.Equal(d.Scope["Org"], []string{"T1"}) || len(d.Scope["Phone"]) != 2 {
		t.Fatalf("administrative explanation lost its constraints: %#v %v", d, err)
	}
	v := s.VisibleScope(u, "orders", d)
	if len(v) != 1 || !slices.Equal(v["Plant"], []string{"SH", "SZ"}) {
		t.Fatalf("public receipt exposes private bounds: %v", v)
	}
	finance, err := s.Decide(u, "orders", nil, map[string][]string{"Plant": {"SZ"}})
	if err != nil {
		t.Fatal(err)
	}
	v = s.VisibleScope(u, "orders", finance)
	if !slices.Equal(v["Phone"], []string{"123456"}) {
		t.Fatalf("lost fully visible row-specific scope: %v", v)
	}
	p.Grants[0].Actions = []string{"read"}
	s = checkedCompile(t, p)
	d, err = s.Decide(u, "orders", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v := s.VisibleScope(u, "orders", d); len(v) != 0 {
		t.Fatalf("disclosed metadata without discovery permission: %v", v)
	}
}
