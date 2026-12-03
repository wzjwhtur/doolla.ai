package access

import (
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func queryFixture(t *testing.T) (*Snapshot, Principal) {
	t.Helper()
	columns := []string{"id", "tenant", "plant", "qty", "cost", "phone", "private_note"}
	orderBindings := map[string]string{"local": "main.orders", "sql": "dbo.orders", "ora": "DEMO.ORDERS", "cluster": "mes.dbo.orders"}
	dictBindings := map[string]string{"local": "main.labels", "sql": "dbo.labels", "ora": "DEMO.LABELS", "cluster": "ora.demo.labels"}
	raw := Field{Mode: "raw"}
	orderFields := func(cost bool) map[string]Field {
		f := map[string]Field{"id": raw, "plant": raw, "qty": raw, "phone": {Mode: "mask", Mask: "last4", Uses: []string{"select"}}}
		if cost {
			f["cost"] = raw
		}
		return f
	}
	p := Policy{
		Sources: []Source{{ID: "mes"}, {ID: "ref"}},
		Tables: []Table{
			{ID: "orders", Source: "mes", Bindings: orderBindings, Columns: columns, TenantColumn: "tenant"},
			{ID: "labels", Source: "ref", Bindings: dictBindings, Columns: []string{"id", "tenant", "name"}, TenantColumn: "tenant"},
		},
		Grants: []Grant{
			{ID: "use1", Tenant: "T1", Group: "*", Source: "mes", Effect: "allow"},
			{ID: "use2", Tenant: "T1", Group: "*", Source: "ref", Effect: "allow"},
			{ID: "readSZ", Tenant: "T1", Group: "finance", Source: "mes", Table: "orders", Effect: "allow", Rows: []Condition{{Column: "plant", Values: []string{"SZ"}}}, Columns: orderFields(true)},
			{ID: "readSH", Tenant: "T1", Group: "planner", Source: "mes", Table: "orders", Effect: "allow", Rows: []Condition{{Column: "plant", Values: []string{"SH"}}}, Columns: orderFields(false)},
			{ID: "names", Tenant: "T1", Group: "planner", Source: "ref", Table: "labels", Effect: "allow", Columns: map[string]Field{"id": raw, "name": raw}},
		},
	}
	s, err := Compile(p)
	if err != nil {
		t.Fatal(err)
	}
	return s, Principal{ID: "user", Tenant: "T1", Groups: []string{"finance", "planner"}}
}
func TestGovernedQueryDialects(t *testing.T) {
	s, p := queryFixture(t)
	for _, tc := range []struct{ dialect, route, source, physical, marker string }{
		{"mssql", "sql", "dbo.orders", "[dbo].[orders]", "@p1"},
		{"oracle", "ora", "demo.orders", `"DEMO"."ORDERS"`, ":p1"},
		{"trino", "cluster", "mes.dbo.orders", `"mes"."dbo"."orders"`, "?"},
		{"sqlite", "local", "main.orders", `"main"."orders"`, "?"},
	} {
		t.Run(tc.dialect, func(t *testing.T) {
			plan, err := s.Plan(p, tc.route, tc.dialect, `SELECT SUM(cost) AS total FROM `+tc.source+` WHERE plant = 'SZ'`, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(plan.SQL, tc.physical) || !strings.Contains(plan.SQL, tc.marker) || strings.Contains(plan.SQL, "T1") || strings.Contains(plan.SQL, "SZ") {
				t.Fatalf("unexpected compiled SQL: %s", plan.SQL)
			}
			var bound []string
			for _, a := range plan.Args {
				if named, ok := a.(sql.NamedArg); ok {
					a = named.Value
				}
				switch value := a.(type) {
				case string:
					bound = append(bound, value)
				case []byte:
					bound = append(bound, string(value))
				default:
					t.Fatalf("unexpected argument type %T", value)
				}
			}
			if !strings.Contains(strings.Join(bound, "|"), "T1") || !strings.Contains(strings.Join(bound, "|"), "SZ") {
				t.Fatalf("parameters %v", bound)
			}
			if !reflect.DeepEqual(plan.Tables, []string{"orders"}) || !reflect.DeepEqual(plan.Scopes["orders"]["plant"], []string{"SZ"}) {
				t.Fatalf("missing scope receipt: %#v", plan)
			}
		})
	}
}
func TestGovernedQueryDenials(t *testing.T) {
	s, p := queryFixture(t)
	for _, stmt := range []string{
		"SELECT private_note FROM orders",
		"SELECT COUNT(*) FROM unregistered",
		"SELECT COUNT(*) FROM orders JOIN unregistered x ON orders.id=x.id",
		"SELECT COUNT(*) FROM orders WHERE EXISTS(SELECT 1 FROM unregistered)",
		"WITH hidden AS (SELECT private_note FROM orders) SELECT id FROM orders",
		"SELECT SUM(cost) FROM orders WHERE plant IN ('SZ','SH')",
		"SELECT SUM(cost) FROM orders WHERE 'SH'=plant",
		"SELECT SUM(cost) FROM orders WHERE plant LIKE 'S%'",
		"SELECT SUM(cost) FROM orders WHERE NOT plant='SZ'",
		"SELECT SUM(cost) FROM orders WHERE LOWER(plant)='sh'",
		"SELECT SUM(o.cost) FROM (SELECT plant, cost FROM orders) o WHERE o.plant IN ('SH','SZ')",
		"SELECT SUM(o.cost) FROM orders o JOIN labels l ON o.plant=l.name WHERE l.name IN ('SZ','SH')",
		"SELECT SUM(o.cost) FROM orders o JOIN labels l ON o.plant=l.name WHERE UPPER(l.name)='SH'",
		"SELECT SUM(a.cost) FROM orders a JOIN orders b ON a.plant=b.plant WHERE b.plant IN ('SZ','SH')",
		"SELECT SUM(o.cost) FROM orders o JOIN labels l ON o.plant=l.name JOIN labels k ON k.name=l.name WHERE k.name='SH'",
		"SELECT phone FROM orders ORDER BY phone",
		"SELECT DISTINCT phone FROM orders",
		"SELECT CASE WHEN phone='****5678' THEN 1 ELSE 0 END FROM orders",
		"WITH c AS (SELECT phone AS value FROM orders) SELECT COUNT(value) FROM c",
		"SELECT o.id FROM orders o JOIN labels l ON o.phone=l.name",
		"SELECT id FROM orders o JOIN labels l ON o.id=l.id",
		"SELECT * FROM orders; SELECT * FROM labels",
		"SELECT private_function(qty) FROM orders",
		"DELETE FROM orders",
		"SELECT qty INTO copied FROM orders",
		"SELECT * FROM orders UNION SELECT * FROM labels",
		"SELECT COUNT(DISTINCT *) FROM orders",
		"SELECT COUNT(orders.*) FROM orders",
	} {
		t.Run(stmt, func(t *testing.T) {
			_, err := s.Plan(p, "local", "sqlite", stmt, nil)
			if !errors.Is(err, ErrDenied) {
				t.Fatalf("expected access denial, got %v", err)
			}
		})
	}
	if _, err := s.Plan(p, "local", "sqlite", "SELECT qty FROM orders", map[string][]string{"unexpected": {"x"}}); !errors.Is(err, ErrDenied) {
		t.Fatalf("unapplied requested scope: %v", err)
	}
}

func TestGovernedQueryScopeOnEveryMatchingSource(t *testing.T) {
	base, p := queryFixture(t)
	policy := base.Policy()
	policy.Tables[1].Columns = append(policy.Tables[1].Columns, "plant")
	s, err := Compile(policy)
	if err != nil {
		t.Fatal(err)
	}
	sql := "SELECT o.qty FROM orders o JOIN labels l ON o.id=l.id"
	if _, err := s.Plan(p, "local", "sqlite", sql, map[string][]string{"plant": {"SZ"}}); !errors.Is(err, ErrDenied) {
		t.Fatalf("ambiguous unqualified scope applied only to orders: %v", err)
	}
	if _, err := s.Plan(p, "local", "sqlite", sql, map[string][]string{"orders.plant": {"SZ"}}); err != nil {
		t.Fatal(err)
	}
	// Checking a literal through a dictionary join must still admit an
	// exactly authorized scope, including aliases of the joined column.
	stmt := "WITH d AS (SELECT name AS factory FROM labels) SELECT SUM(o.cost) FROM orders o JOIN d ON d.factory=o.plant WHERE d.factory='SZ'"
	if _, err := s.Plan(p, "local", "sqlite", stmt, nil); err != nil {
		t.Fatal(err)
	}
}

func TestGovernedGroupByNameResolution(t *testing.T) {
	s, p := queryFixture(t)
	if _, err := s.Plan(p, "local", "sqlite", "SELECT plant AS id, COUNT(*) FROM orders GROUP BY id, plant", nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("GROUP BY silently rebound a physical column to a different output alias: %v", err)
	}
	for _, query := range []string{
		"SELECT plant AS id, COUNT(*) FROM orders o GROUP BY o.id, o.plant",
		"SELECT plant AS plant, COUNT(*) FROM orders o GROUP BY plant",
		"SELECT plant AS site, COUNT(*) FROM orders o GROUP BY site",
	} {
		if _, err := s.Plan(p, "local", "sqlite", query, nil); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
}

func TestGovernedAggregateOrderUses(t *testing.T) {
	base, p := queryFixture(t)
	for _, permitOrder := range []bool{false, true} {
		policy := base.Policy()
		uses := []string{"aggregate"}
		if permitOrder {
			uses = append(uses, "order")
		}
		for _, g := range policy.Grants {
			if g.ID == "readSZ" {
				g.Columns["cost"] = Field{Mode: "raw", Uses: uses}
			}
		}
		s, err := Compile(policy)
		if err != nil {
			t.Fatal(err)
		}
		stmt := "SELECT SUM(cost) AS total FROM orders"
		if _, err := s.Plan(p, "local", "sqlite", stmt, nil); err != nil {
			t.Fatal(err)
		}
		for _, term := range []string{"SUM(cost)", "total", "1", "COALESCE(SUM(cost),0)"} {
			_, err := s.Plan(p, "local", "sqlite", stmt+" ORDER BY "+term, nil)
			if permitOrder && err != nil || !permitOrder && !errors.Is(err, ErrDenied) {
				t.Errorf("order=%v, term %s: %v", permitOrder, term, err)
			}
		}
	}
}

func TestGovernedQueryDeniedAuditReferences(t *testing.T) {
	s, p := queryFixture(t)
	plan, err := s.Plan(p, "local", "sqlite", "select private_note from orders", nil)
	if !errors.Is(err, ErrDenied) || plan.SQL != "" || len(plan.Args) != 0 || !reflect.DeepEqual(plan.Tables, []string{"orders"}) || len(plan.RuleIDs) == 0 {
		t.Fatalf("denial audit metadata = %#v, error %v", plan, err)
	}
	policy := s.Policy()
	policy.Grants = append(policy.Grants, Grant{ID: "blocked-source", Tenant: "T1", Group: "finance", Source: "mes", Effect: "deny"})
	restricted, err := Compile(policy)
	if err != nil {
		t.Fatal(err)
	}
	plan, err = restricted.Plan(p, "local", "sqlite", "select count(*) from orders", nil)
	if !errors.Is(err, ErrDenied) || plan.SQL != "" || !slices.Equal(plan.Tables, []string{"orders"}) || !slices.Contains(plan.RuleIDs, "blocked-source") {
		t.Fatalf("source denial lacks the denying rule: %#v, %v", plan, err)
	}
}

func FuzzGovernedSQLGrammar(f *testing.F) {
	for _, text := range []string{"SELECT qty FROM orders", "SELECT [a.b] FROM orders", "WITH q AS (SELECT id FROM a) SELECT id FROM q", "SELECT CASE WHEN a > 1 THEN 'x' END AS v FROM t", "SELECT * FROM x WHERE id IN (SELECT id FROM y)"} {
		f.Add(text)
	}
	f.Fuzz(func(t *testing.T, q string) {
		// Invalid, empty or unsupported text is an ordinary permission error.
		_, err := parseReadQuery(q)
		if err != nil && !errors.Is(err, ErrDenied) {
			t.Fatalf("unexpected grammar error: %v", err)
		}
	})
}
