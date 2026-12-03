//go:build cgo

package access

import (
	"database/sql"
	"fmt"
	"reflect"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func TestGovernedQueryExecution(t *testing.T) {
	base, p := queryFixture(t)
	policy := base.Policy()
	policy.Tables = append(policy.Tables, Table{ID: "lines", Source: "mes", Bindings: map[string]string{"local": "main.lines"}, Columns: []string{"id", "tenant", "order_id", "qty"}, TenantColumn: "tenant"})
	for _, g := range policy.Grants {
		switch g.ID {
		case "readSZ":
			g.Columns["private_note"] = Field{Mode: "mask", Mask: "last4"}
		case "readSH":
			g.Columns["private_note"] = Field{Mode: "raw"}
		}
	}
	policy.Grants = append(policy.Grants, Grant{ID: "line-owner", Tenant: "T1", Group: "finance", Source: "mes", Table: "lines", Effect: "allow",
		Rows: []Condition{{ParentTable: "orders", LocalKey: "order_id", ParentKey: "id", Column: "plant", Values: []string{"SZ"}}}, Columns: map[string]Field{"qty": {Mode: "raw"}}})
	s, err := Compile(policy)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE orders(id int,tenant text COLLATE NOCASE,plant text COLLATE NOCASE,qty int,cost int,phone text, private_note text);
INSERT INTO orders VALUES(1,'T1','SZ',6,30,'01012345678','1234 '),(2,'T1','SZ',14,70,NULL,'b'),(3,'T1','SH',10,900,'1234','c'),(4,'T2','SZ',99,5000,'other','d'),(5,'t1','SZ',99,5000,'other','e'),(6,'T1','sz',99,5000,'other','f');
CREATE TABLE labels(id int,tenant text,name text);INSERT INTO labels VALUES(1,'T1','first'),(3,'T2','wrong');
CREATE TABLE lines(id int,tenant text,order_id int,qty int);INSERT INTO lines VALUES(1,'T1',1,7),(2,'T1',3,8),(3,'T1',4,9),(4,'T2',1,99),(5,'T1',6,22);`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		stmt   string
		values [][]string
	}{
		{"SELECT count(*) FROM orders", [][]string{{"3"}}},
		{"SELECT sum(qty) FROM orders", [][]string{{"30"}}},
		{"SELECT SUM(cost) FROM orders", [][]string{{"100"}}},
		{"SELECT SUM(cost) FROM orders WHERE plant='SZ'", [][]string{{"100"}}},
		{"SELECT id,phone FROM orders ORDER BY id", [][]string{{"1", "****5678"}, {"2", "<nil>"}, {"3", "****"}}},
		{"SELECT id,private_note FROM orders ORDER BY id", [][]string{{"1", "****234 "}, {"2", "****"}, {"3", "c"}}},
		{"SELECT SUM(qty) FROM lines", [][]string{{"7"}}},
		{"WITH q AS (SELECT id, qty FROM orders) SELECT q.id, l.name FROM q LEFT JOIN labels l ON q.id=l.id ORDER BY q.id", [][]string{{"1", "first"}, {"2", "<nil>"}, {"3", "<nil>"}}},
		{"SELECT o.id FROM orders o WHERE EXISTS (SELECT 1 FROM labels l WHERE l.id=o.id) ORDER BY o.id", [][]string{{"1"}}},
		{"SELECT id FROM orders WHERE id IN (SELECT id FROM labels)", [][]string{{"1"}}},
		{"SELECT plant, sum(qty) AS amount FROM (SELECT plant,qty FROM orders) o GROUP BY 1 ORDER BY amount DESC", [][]string{{"SZ", "20"}, {"SH", "10"}}},
		{"SELECT o.plant AS id, COUNT(*) AS n FROM orders o GROUP BY o.id, o.plant ORDER BY o.id", [][]string{{"SZ", "1"}, {"SZ", "1"}, {"SH", "1"}}},
		{"SELECT plant, SUM(qty) AS amount FROM orders GROUP BY plant ORDER BY SUM(qty) DESC", [][]string{{"SZ", "20"}, {"SH", "10"}}},
		{"SELECT CASE WHEN qty>10 THEN 'big' ELSE 'small' END AS bucket,COUNT(*) AS n FROM orders GROUP BY 1 ORDER BY bucket", [][]string{{"big", "1"}, {"small", "2"}}},
		{"SELECT COUNT(*) FROM orders WHERE qty > 1000", [][]string{{"0"}}},
		// Scope comparisons in CASE, OR and outer JOIN ON do not constrain
		// unrelated input rows; per-relation authorization still applies.
		{"SELECT SUM(CASE WHEN plant='SZ' THEN qty ELSE 0 END) AS suzhou, COUNT(*) FROM orders", [][]string{{"20", "3"}}},
		{"SELECT count(*) FROM orders WHERE plant='SZ' OR qty=10", [][]string{{"3"}}},
		{"SELECT o.id,l.name FROM orders o LEFT JOIN labels l ON o.id=l.id AND o.plant='SZ' ORDER BY o.id", [][]string{{"1", "first"}, {"2", "<nil>"}, {"3", "<nil>"}}},
		{"SELECT TOP (1) id FROM orders ORDER BY id DESC", [][]string{{"3"}}},
	} {
		t.Run(tc.stmt, func(t *testing.T) {
			plan, err := s.Plan(p, "local", "sqlite", tc.stmt, nil)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := db.Query(plan.SQL, plan.Args...)
			if err != nil {
				t.Fatalf("%v: %s", err, plan.SQL)
			}
			defer rows.Close()
			cols, err := rows.Columns()
			if err != nil {
				t.Fatal(err)
			}
			var actual [][]string
			for rows.Next() {
				v := make([]any, len(cols))
				args := make([]any, len(cols))
				for i := range v {
					args[i] = &v[i]
				}
				if err := rows.Scan(args...); err != nil {
					t.Fatal(err)
				}
				record := make([]string, len(v))
				for i := range v {
					record[i] = fmt.Sprint(v[i])
				}
				actual = append(actual, record)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(actual, tc.values) {
				t.Fatalf("rows %v, want %v", actual, tc.values)
			}
		})
	}
}
