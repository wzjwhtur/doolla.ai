//go:build doolla_mssql && doolla_oracle && doolla_trino

package drivers_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	doolla "doolla.ai/sdk"
	"doolla.ai/sdk/access"
	"doolla.ai/sdk/integrations/database"
)

// All expected totals are independent of the compiler and come from the six
// table fixtures seeded by .github/ci/databases/test.sh. Both the fixtures and
// the HTTP identity mapping are synthetic; the SQL request/driver path is real.
func TestLiveDataAccess(t *testing.T) {
	if os.Getenv("DOOLLA_TEST_DATA_ACCESS") != "1" {
		t.Skip("requires the disposable policy database fixtures")
	}
	var routes []doolla.DataRoute
	for _, engine := range []string{"mssql", "oracle", "trino"} {
		dsn := os.Getenv("DOOLLA_TEST_DSN_" + strings.ToUpper(engine))
		if dsn == "" {
			t.Fatal("missing test DSN for", engine)
		}
		db, err := database.Open(engine, dsn)
		if err != nil {
			t.Fatalf("open %s: %v", engine, err)
		}
		t.Cleanup(func() { db.Close() })
		routes = append(routes, doolla.DataRoute{ID: engine, Dialect: engine, DB: db})
	}
	store, err := access.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	policy := liveAccessPolicy()
	v, err := store.Publish(0, policy, "fixture-admin")
	if err != nil {
		t.Fatal(err)
	}
	governance, err := doolla.NewDataAccess(store, routes, "mssql")
	if err != nil {
		t.Fatal(err)
	}
	principals := map[string]access.Principal{
		"combined": {Tenant: "T1", ID: "combined", Groups: []string{"user", "planner", "finance", "dictionary"}, Attributes: map[string][]string{"factories": {"SZ"}}},
		"planner":  {Tenant: "T1", ID: "planner", Groups: []string{"user", "planner"}, Attributes: map[string][]string{"factories": {"SH"}}},
		"metrics":  {Tenant: "T1", ID: "metrics", Groups: []string{"user", "metrics"}},
		"outsider": {Tenant: "T1", ID: "outside", Groups: []string{"user"}},
	}
	resolver := func(_ http.ResponseWriter, r *http.Request) (doolla.User, error) {
		p, ok := principals[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if !ok {
			return doolla.User{}, errors.New("unknown fixture identity")
		}
		return doolla.AccessUser(p)
	}
	run := func(field string) doolla.Message {
		args, err := json.Marshal(map[string]string{"route": "mssql", "sql": "SELECT SUM(" + field + ") AS total FROM dbo.access_orders"})
		if err != nil {
			t.Fatal(err)
		}
		return doolla.Message{ToolCalls: []doolla.ToolCall{{ID: "metric", Type: "function", Function: doolla.FunctionCall{Name: "run_sql", Arguments: string(args)}}}}
	}
	done := doolla.Message{Content: "Completed."}
	model := &doolla.MockModel{Replies: []doolla.Message{run("QTY"), done, run("COST"), run("COST"), done, run("COST")}}
	files := doolla.Artifacts{Directory: t.TempDir()}
	agent, err := doolla.NewAgent(model, "", doolla.Registration{Tool: doolla.SQLTool{Runner: governance, Artifacts: files}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(doolla.NewServerWithOptions(agent, resolver, doolla.ServerOptions{DataAccess: governance, ResultFiles: files}))
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 45 * time.Second
	api := liveAccessClient{server.URL, client}

	for _, route := range routes {
		t.Run(route.ID, func(t *testing.T) {
			physical := policy.Tables[0].Bindings[route.ID]
			label := policy.Tables[1].Bindings[route.ID]
			restricted := policy.Tables[2].Bindings[route.ID]
			if route.ID == "oracle" {
				restricted = policy.Tables[3].Bindings[route.ID]
			}
			query := func(identity, stmt string, code int) liveAccessResponse {
				return api.query(t, identity, route.ID, stmt, code)
			}
			// A single identity can see three orders, two sites' quantities, and only one site's cost.
			both := query("combined", "SELECT COUNT(*) AS n,SUM(QTY) AS total FROM "+physical, 200)
			assertLiveRows(t, both.Results, []string{"n", "total"}, [][]string{{"3", "30"}})
			grouped := query("combined", "SELECT CASE WHEN QTY>10 THEN 'large' ELSE 'small' END AS bucket,COUNT(*) AS n FROM "+physical+" GROUP BY 1 ORDER BY bucket", 200)
			assertLiveRows(t, grouped.Results, []string{"bucket", "n"}, [][]string{{"large", "1"}, {"small", "2"}})
			group := "SELECT o.FACTORY AS id,COUNT(*) AS n FROM " + physical + " o"
			query("combined", group+" GROUP BY id,o.FACTORY", 403)
			byOrder := query("combined", group+" GROUP BY o.ID,o.FACTORY ORDER BY o.ID", 200)
			assertLiveRows(t, byOrder.Results, []string{"id", "n"}, [][]string{{"SZ", "1"}, {"SZ", "1"}, {"SH", "1"}})
			metric := "SELECT SUM(QTY) AS total FROM " + physical
			assertLiveRows(t, query("metrics", metric, 200).Results, []string{"total"}, [][]string{{"30"}})
			totals := "SELECT FACTORY AS factory,SUM(QTY) AS total FROM " + physical + " GROUP BY FACTORY ORDER BY "
			for _, term := range []string{"SUM(QTY)", "total", "2"} {
				query("metrics", totals+term+" DESC", 403)
				sorted := query("combined", totals+term+" DESC", 200)
				assertLiveRows(t, sorted.Results, []string{"factory", "total"}, [][]string{{"SZ", "20"}, {"SH", "10"}})
			}
			assertLiveRows(t, query("planner", "SELECT SUM(QTY) AS total FROM "+physical, 200).Results, []string{"total"}, [][]string{{"10"}})
			cost := query("combined", "SELECT SUM(COST) AS total FROM "+physical, 200)
			assertLiveRows(t, cost.Results, []string{"total"}, [][]string{{"100"}})
			if cost.Receipt.Version != v || cost.Receipt.Route != route.ID || !reflect.DeepEqual(cost.Receipt.Scopes["orders"], map[string][]string{"FACTORY": {"SZ"}}) {
				t.Fatalf("unexpected cost receipt: %+v", cost.Receipt)
			}
			phone := query("combined", "SELECT ID AS id, PHONE AS phone FROM "+physical+" ORDER BY ID", 200)
			assertLiveRows(t, phone.Results, []string{"id", "phone"}, [][]string{{"1", "****1234"}, {"2", "<nil>"}, {"3", "****5678"}})
			trailing := query("metrics", "SELECT PHONE AS phone FROM "+physical, 200)
			assertLiveRows(t, trailing.Results, []string{"phone"}, [][]string{{"****234 "}})
			// On the coordinator these two base tables belong to different catalogs.
			joined := query("combined", "WITH visible AS (SELECT ID, QTY FROM "+physical+") SELECT o.ID AS id,l.NAME AS label FROM visible o LEFT JOIN "+label+" l ON o.ID=l.ID ORDER BY o.ID", 200)
			assertLiveRows(t, joined.Results, []string{"id", "label"}, [][]string{{"1", "match"}, {"2", "<nil>"}, {"3", "<nil>"}})
			empty := query("combined", "SELECT ID FROM "+physical+" WHERE ID=999", 200)
			if empty.RowCount != 0 || len(empty.Results) != 0 {
				t.Fatal("expected authorized empty result")
			}
			for _, c := range []struct{ who, sql string }{
				{"planner", "SELECT SUM(COST) AS total FROM " + physical},
				{"combined", "SELECT SUM(COST) AS total FROM " + physical + " WHERE FACTORY IN ('SZ','SH')"},
				{"combined", "SELECT SUM(o.COST) FROM " + physical + " o JOIN " + label + " l ON o.FACTORY=l.NAME WHERE l.NAME IN ('SZ','SH')"},
				{"combined", "SELECT TENANT FROM " + physical},
				{"combined", "SELECT COUNT(*) FROM " + physical + " WHERE PHONE='13800001234'"},
				{"planner", "SELECT NAME FROM " + label},
				{"combined", "SELECT COUNT(*) FROM " + restricted},
				{"outsider", "SELECT COUNT(*) FROM " + physical},
				{"combined", "SELECT QTY FROM unavailable"},
			} {
				query(c.who, c.sql, 403)
			}
			// The row policy is allowed to enforce TENANT internally. An
			// explicit client filter requires separate field-use permission.
			var hiddenScope liveAccessResponse
			api.json(t, "combined", "POST", "/api/doolla/v2/data/query", map[string]any{
				"route": route.ID, "sql": "SELECT COUNT(*) FROM " + physical,
				"scope": map[string][]string{"TENANT": {"T1"}},
			}, 403, &hiddenScope)
			if hiddenScope.Code != "data_access_denied" {
				t.Fatalf("explicit hidden field scope: %+v", hiddenScope)
			}
			var schema struct {
				Tables []struct {
					ID      string
					Columns map[string]json.RawMessage
				}
			}
			api.json(t, "planner", http.MethodGet, "/api/doolla/v2/data/schema?route="+route.ID, nil, 200, &schema)
			if len(schema.Tables) != 1 || schema.Tables[0].ID != "orders" || schema.Tables[0].Columns["QTY"] == nil || schema.Tables[0].Columns["COST"] != nil || schema.Tables[0].Columns["TENANT"] != nil {
				t.Fatalf("schema not scoped: %+v", schema)
			}
		})
	}
	// The model sends no WHERE or scope in either call. The first request
	// must return only SH quantity (10), even though both sites total 30.
	scopedChat := func(id, metric string, factories []string) liveChatResponse {
		args := map[string]any{"message": "Calculate " + metric + " for the specified factories.", "request_id": id, "conversation_id": id, "scope": map[string][]string{"FACTORY": factories}}
		var response liveChatResponse
		api.json(t, "combined", "POST", "/api/doolla/v2/chat_poll", args, 200, &response)
		return response
	}
	limited := scopedChat("chat-quantity-sh", "quantity", []string{"SH"})
	frames, outcome := limited.result()
	if len(frames) != 1 || outcome != "succeeded" {
		t.Fatalf("scoped chat: %d result frames, outcome %s", len(frames), outcome)
	}
	assertLiveRows(t, frames[0], []string{"total"}, [][]string{{"10"}})
	denied := scopedChat("chat-cost-sh-sz", "cost", []string{"SH", "SZ"})
	frames, outcome = denied.result()
	if len(frames) != 0 || outcome != "data_access_denied" {
		t.Fatalf("out-of-scope chat: %d result frames, outcome %s", len(frames), outcome)
	}
	// Prove the running handler sees a new revision and can't return files or
	// chat replay from the previously authorized revision.
	first := api.query(t, "combined", "mssql", "SELECT SUM(COST) AS total FROM dbo.access_orders", 200)
	if first.File == "" {
		t.Fatal("expected a governed result file")
	}
	url := "/api/doolla/v2/results/" + first.File
	if csv := api.raw(t, "combined", "GET", url, nil, 200); !strings.Contains(string(csv), "100") {
		t.Fatalf("unexpected authorized CSV %q", csv)
	}
	api.raw(t, "planner", "GET", url, nil, 404)
	chat := map[string]string{"message": "Please calculate my visible costs", "request_id": "governed-repeat", "conversation_id": "governed-conversation"}
	original := api.raw(t, "combined", "POST", "/api/doolla/v2/chat_poll", chat, 200)
	if !bytes.Contains(original, []byte(`"type":"dataframe"`)) {
		t.Fatalf("expected governed SQL dataframe in first conversation: %.1000s", original)
	}
	calls := model.CallCount()
	repeat := api.raw(t, "combined", "POST", "/api/doolla/v2/chat_poll", chat, 200)
	if !bytes.Equal(repeat, original) || model.CallCount() != calls {
		t.Fatal("expected same-revision replay without model execution")
	}
	if _, err := store.Publish(v, access.Policy{Sources: policy.Sources, Tables: policy.Tables}, "fixture-admin"); err != nil {
		t.Fatal(err)
	}
	api.query(t, "combined", "mssql", "SELECT SUM(COST) AS total FROM dbo.access_orders", 403)
	api.raw(t, "combined", "GET", url, nil, 404)
	after := api.raw(t, "combined", "POST", "/api/doolla/v2/chat_poll", chat, 200, 403, 409)
	if bytes.Contains(after, []byte(`"type":"dataframe"`)) || bytes.Equal(after, original) {
		t.Fatal("revoked chat returned previous rows")
	}
	events, err := store.Audit(1000)
	if err != nil {
		t.Fatal(err)
	}
	var revoked, accepted, deniedScope bool
	for _, e := range events {
		if e.Action == "read" && e.RequestID != "" {
			if e.Version == v && (e.RequestID == "chat-quantity-sh" || e.RequestID == "chat-cost-sh-sz") {
				if !slices.Equal(e.Tables, []string{"orders"}) || !slices.Contains(e.RuleIDs, "orders-finance") || !slices.Contains(e.RuleIDs, "orders-planner") {
					t.Fatalf("missing resolved policy references for %s: %+v", e.RequestID, e)
				}
				switch e.RequestID {
				case "chat-quantity-sh":
					accepted = e.Allowed
				case "chat-cost-sh-sz":
					deniedScope = !e.Allowed
				}
			}
			if !e.Allowed && e.Version == v+1 && slices.Equal(e.Tables, []string{"orders"}) {
				revoked = true
			}
		}
	}
	if !accepted || !deniedScope || !revoked {
		t.Fatal("missing versioned allow/deny audit evidence")
	}
	// A policy-owned relation can constrain a detail table even when the
	// user cannot query the parent table. On Trino this crosses the SQL
	// Server and Oracle catalogs under one logical access-policy source.
	ownerPolicy := access.Policy{
		Sources: []access.Source{{ID: "MES"}},
		Tables:  []access.Table{policy.Tables[0], policy.Tables[1]},
		Grants: []access.Grant{
			{ID: "use-source", Tenant: "T1", Group: "user", Source: "MES", Effect: "allow"},
			{ID: "owned-labels", Tenant: "T1", Group: "user", Source: "MES", Table: "labels", Effect: "allow",
				Rows:    []access.Condition{{ParentTable: "orders", LocalKey: "ID", ParentKey: "ID", Column: "FACTORY", Attribute: "factories"}},
				Columns: map[string]access.Field{"NAME": {Mode: "raw"}}},
		},
	}
	ownerPolicy.Tables[1].Source = "MES"
	if _, err := store.Publish(v+1, ownerPolicy, "fixture-admin"); err != nil {
		t.Fatal(err)
	}
	for _, route := range routes {
		t.Run("ownership-"+route.ID, func(t *testing.T) {
			labels := ownerPolicy.Tables[1].Bindings[route.ID]
			orders := ownerPolicy.Tables[0].Bindings[route.ID]
			q := "SELECT NAME AS label FROM " + labels
			owned := api.query(t, "combined", route.ID, q, 200)
			assertLiveRows(t, owned.Results, []string{"label"}, [][]string{{"match"}})
			if len(owned.Receipt.Scopes["labels"]) != 0 || !slices.Equal(owned.Receipt.Tables, []string{"labels"}) {
				t.Fatalf("result discloses hidden tenant or policy ownership columns: %+v", owned.Receipt)
			}
			assertLiveRows(t, api.query(t, "planner", route.ID, q, 200).Results, []string{"label"}, nil)
			api.query(t, "outsider", route.ID, q, 403) // missing trusted factory attribute
			api.query(t, "combined", route.ID, "SELECT COUNT(*) FROM "+orders, 403)
		})
	}
}

func liveAccessPolicy() access.Policy {
	raw := access.Field{Mode: "raw"}
	mask := access.Field{Mode: "mask", Mask: "last4", Uses: []string{"select"}}
	p := access.Policy{Sources: []access.Source{{ID: "MES"}, {ID: "dictionary"}}, Tables: []access.Table{
		{ID: "orders", Source: "MES", Bindings: map[string]string{"mssql": "dbo.access_orders", "oracle": "DOOLLA_DEMO.ACCESS_ORDERS", "trino": "mes.dbo.access_orders"}, Columns: []string{"ID", "TENANT", "FACTORY", "QTY", "COST", "PHONE"}, TenantColumn: "TENANT"},
		{ID: "labels", Source: "dictionary", Bindings: map[string]string{"mssql": "dbo.access_labels", "oracle": "DOOLLA_DEMO.ACCESS_LABELS", "trino": "oracle.doolla_demo.access_labels"}, Columns: []string{"ID", "TENANT", "NAME"}, TenantColumn: "TENANT"},
		{ID: "native-orders", Source: "MES", Bindings: map[string]string{"mssql": "dbo.pro_mo", "trino": "mes.dbo.pro_mo"}, Columns: []string{"MoId", "MoQty"}},
		{ID: "classifications", Source: "MES", Bindings: map[string]string{"oracle": "DOOLLA_DEMO.ORDER_QUANTITY_CLASS"}, Columns: []string{"CLASS_CODE", "CLASS_NAME"}},
	}}
	for _, g := range []string{"finance", "planner"} {
		p.Grants = append(p.Grants, access.Grant{ID: "use-MES-" + g, Tenant: "T1", Group: g, Source: "MES", Effect: "allow"})
		cols := map[string]access.Field{"ID": raw, "FACTORY": raw, "QTY": raw, "PHONE": mask}
		factory := "SH"
		if g == "finance" {
			cols["COST"] = raw
			factory = "SZ"
		}
		p.Grants = append(p.Grants, access.Grant{ID: "orders-" + g, Tenant: "T1", Group: g, Source: "MES", Table: "orders", Effect: "allow", Rows: []access.Condition{{Column: "FACTORY", Values: []string{factory}}}, Columns: cols})
	}
	p.Grants = append(p.Grants, access.Grant{ID: "use-dictionary", Tenant: "T1", Group: "dictionary", Source: "dictionary", Effect: "allow"},
		access.Grant{ID: "read-labels", Tenant: "T1", Group: "dictionary", Source: "dictionary", Table: "labels", Effect: "allow", Columns: map[string]access.Field{"ID": raw, "NAME": raw}},
		access.Grant{ID: "use-MES-metrics", Tenant: "T1", Group: "metrics", Source: "MES", Effect: "allow"},
		access.Grant{ID: "aggregate-qty", Tenant: "T1", Group: "metrics", Source: "MES", Table: "orders", Effect: "allow",
			Rows: []access.Condition{{Column: "FACTORY", Values: []string{"SZ", "SH"}}}, Columns: map[string]access.Field{"FACTORY": raw, "QTY": {Mode: "raw", Uses: []string{"aggregate"}}}},
		access.Grant{ID: "masked-phone", Tenant: "T1", Group: "metrics", Source: "MES", Table: "orders", Effect: "allow",
			Rows: []access.Condition{{Column: "FACTORY", Values: []string{"MASK"}}}, Columns: map[string]access.Field{"PHONE": mask}})
	return p
}

type liveAccessResponse struct {
	Results  []map[string]any     `json:"results"`
	Receipt  doolla.AccessReceipt `json:"data_access"`
	File     string               `json:"output_file"`
	RowCount int                  `json:"row_count"`
	Code     string               `json:"code"`
}

type liveChatResponse struct {
	Chunks []struct {
		Rich struct {
			Type string
			Data struct {
				Data   []map[string]any
				Status string
				Code   string
			}
		}
	}
}

func (r liveChatResponse) result() (frames [][]map[string]any, outcome string) {
	for _, c := range r.Chunks {
		switch c.Rich.Type {
		case "dataframe":
			frames = append(frames, c.Rich.Data.Data)
		case "turn_outcome":
			outcome = c.Rich.Data.Status
			if c.Rich.Data.Code != "" {
				outcome = c.Rich.Data.Code
			}
		}
	}
	return frames, outcome
}

type liveAccessClient struct {
	url  string
	http *http.Client
}

func (c liveAccessClient) raw(t *testing.T, who, method, path string, body any, status ...int) []byte {
	t.Helper()
	var content []byte
	var err error
	if body != nil {
		content, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), method, c.url+path, bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+who)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range status {
		if code == res.StatusCode {
			return b
		}
	}
	t.Fatalf("%s %s: HTTP %d, expected %v: %.1000s", method, path, res.StatusCode, status, b)
	return nil
}
func (c liveAccessClient) json(t *testing.T, who, method, path string, body any, status int, out any) {
	t.Helper()
	b := c.raw(t, who, method, path, body, status)
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
}
func (c liveAccessClient) query(t *testing.T, who, route, query string, status int) liveAccessResponse {
	t.Helper()
	var out liveAccessResponse
	c.json(t, who, "POST", "/api/doolla/v2/data/query", map[string]string{"route": route, "sql": query}, status, &out)
	if status == 403 && (out.Code != "data_access_denied" || len(out.Results) != 0) {
		t.Fatalf("invalid denial: %+v", out)
	}
	return out
}
func assertLiveRows(t *testing.T, rows []map[string]any, columns []string, want [][]string) {
	t.Helper()
	var actual [][]string
	for _, row := range rows {
		if len(row) != len(columns) {
			t.Fatalf("unexpected fields: %v", row)
		}
		line := make([]string, len(columns))
		for i, name := range columns {
			value, ok := row[name]
			if !ok {
				t.Fatalf("missing %s in %v", name, row)
			}
			line[i] = fmt.Sprint(value)
		}
		actual = append(actual, line)
	}
	if !reflect.DeepEqual(actual, want) {
		t.Fatalf("rows = %v, want %v", actual, want)
	}
}
