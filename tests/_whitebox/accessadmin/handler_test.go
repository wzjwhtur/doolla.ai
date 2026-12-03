package accessadmin_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	doolla "doolla.ai/sdk"
	"doolla.ai/sdk/access"
	"doolla.ai/sdk/accessadmin"
)

const api = "/api/doolla/v2/admin/"

var operator = doolla.User{ID: "policy-owner", Groups: []string{"policy-admin"}}

func fixturePolicy() access.Policy {
	return access.Policy{
		Sources: []access.Source{{ID: "mes"}},
		Tables:  []access.Table{{ID: "orders", Source: "mes", TenantColumn: "tenant", Bindings: map[string]string{"mssql": "dbo.orders"}, Columns: []string{"tenant", "plant", "quantity", "cost"}}},
		Grants: []access.Grant{
			{ID: "source", Tenant: "T1", Group: "planner", Source: "mes", Effect: "allow"},
			{ID: "orders-read", Tenant: "T1", Group: "planner", Source: "mes", Table: "orders", Effect: "allow",
				Rows:    []access.Condition{{Column: "plant", Attribute: "plants"}},
				Columns: map[string]access.Field{"quantity": {Mode: "raw", Uses: []string{"select", "aggregate"}}}},
		},
	}
}

func console(t *testing.T) (*access.Store, func(http.ResponseWriter, *http.Request, doolla.User)) {
	t.Helper()
	store, err := access.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return store, accessadmin.New(store)
}

func call(t *testing.T, h func(http.ResponseWriter, *http.Request, doolla.User), user doolla.User, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(data))
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	h(w, r, user)
	return w
}

func status(t *testing.T, w *httptest.ResponseRecorder, want int) {
	t.Helper()
	if w.Code != want {
		t.Fatalf("HTTP %d, want %d: %s", w.Code, want, w.Body.String())
	}
}
func unpack[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestConsoleRolesOriginInputAndTranslation(t *testing.T) {
	_, h := console(t)
	status(t, call(t, accessadmin.New(nil), operator, "GET", api+"policy", nil), 503)
	for _, path := range []string{"/admin/", "/admin/app.js", "/admin/style.css", api + "policy", api + "audit", api + "history"} {
		status(t, call(t, h, doolla.User{}, "GET", path, nil), 401)
		status(t, call(t, h, doolla.User{ID: "employee", Groups: []string{"user"}}, "GET", path, nil), 403)
	}
	for _, path := range []string{"preview", "validate", "publish", "rollback"} {
		status(t, call(t, h, doolla.User{ID: "employee", Groups: []string{"user"}}, "POST", api+path, map[string]string{}), 403)
	}
	for _, origin := range []string{"https://elsewhere.test", "http://sub.example.com", "https://example.com"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", api+"publish", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		h(w, req, operator)
		status(t, w, 403)
	}
	status(t, call(t, h, operator, "GET", api+"publish", nil), 405)
	status(t, call(t, h, operator, "POST", api+"publish", nil), 415)
	status(t, call(t, h, operator, "POST", api+"publish", map[string]any{"policy": access.Policy{}}), 400)
	status(t, call(t, h, operator, "POST", api+"publish", map[string]any{"expected_version": 0, "policy": map[string]any{"unknown": true}}), 400)
	status(t, call(t, h, operator, "POST", api+"validate", map[string]any{"policy": access.Policy{Sources: []access.Source{{ID: "mes"}, {ID: "mes"}}}}), 422)
	for _, tc := range []struct{ locale, title string }{{"zh-CN", "数据权限策略"}, {"en", "Data access policies"}} {
		r := call(t, h, operator, "GET", "/admin/?locale="+tc.locale, nil)
		status(t, r, 200)
		if !strings.Contains(r.Body.String(), "<h1>"+tc.title+"</h1>") ||
			r.Header().Get("Content-Language") != tc.locale || r.Header().Get("Cache-Control") != "no-store" || r.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("missing page localization or security headers for %s", tc.locale)
		}
	}
}

func TestValidateReturnsCanonicalFieldDenials(t *testing.T) {
	_, h := console(t)
	p := fixturePolicy()
	p.Grants = append(p.Grants, access.Grant{
		ID: "cost-filter", Tenant: "T1", Group: "planner", Source: "mes", Table: "orders", Effect: "deny",
		Columns: map[string]access.Field{"COST": {Uses: []string{"filter"}}},
	})
	w := call(t, h, operator, "POST", api+"validate", map[string]any{"policy": p})
	status(t, w, 200)
	out := unpack[struct {
		Valid  bool
		Policy access.Policy
	}](t, w)
	if !out.Valid || len(out.Policy.Grants) != len(p.Grants) {
		t.Fatal("validated grants missing from the draft")
	}
	field := out.Policy.Grants[len(out.Policy.Grants)-1].Columns["cost"]
	if field.Mode != "deny" || len(field.Uses) != 1 || field.Uses[0] != "filter" {
		t.Fatalf("normalized field lost selective denial: %#v", field)
	}
}

func TestPublishedAPIDescribesOptionalPolicyAndScope(t *testing.T) {
	agent, err := doolla.NewAgent(&doolla.MockModel{Response: "ok"}, "")
	if err != nil {
		t.Fatal(err)
	}
	server := doolla.NewServer(agent, nil)
	type operation struct{ Summary, Description string }
	for _, tc := range []struct{ locale, summary, optional, scope string }{
		{"en", "Publish a policy against the expected version", "Available when", "requested business scope"},
		{"zh-CN", "按预期版本发布策略", "启用策略管理后可用", "本轮问数的业务范围"},
	} {
		w := httptest.NewRecorder()
		server.ServeHTTP(w, httptest.NewRequest("GET", "/openapi.json?locale="+tc.locale, nil))
		status(t, w, 200)
		var spec struct {
			Paths      map[string]map[string]operation
			Components struct {
				Schemas map[string]struct{ Properties map[string]operation }
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &spec); err != nil {
			t.Fatal(err)
		}
		published := spec.Paths[api+"publish"]["post"]
		if published.Summary != tc.summary || !strings.Contains(published.Description, tc.optional) ||
			!strings.Contains(spec.Components.Schemas["ChatRequest"].Properties["scope"].Description, tc.scope) {
			t.Errorf("%s misses the published authorization contract", tc.locale)
		}
		for _, endpoint := range []string{"policy", "validate", "preview", "publish", "rollback", "history", "audit"} {
			if spec.Paths[api+endpoint] == nil {
				t.Errorf("missing policy endpoint %s", endpoint)
			}
		}
	}
}

func TestDraftPreviewPublishConflictRollbackAndAudit(t *testing.T) {
	store, h := console(t)
	p := fixturePolicy()
	type result struct {
		Version        uint64
		Draft, Allowed bool
		Reason         string
		Decision       access.Decision
	}
	form := map[string]any{
		"principal": access.Principal{Tenant: "T1", ID: "sue", Groups: []string{"planner"}, Attributes: map[string][]string{"plants": {"SZ"}}},
		"table":     "orders", "uses": map[string][]string{"quantity": {"aggregate"}}, "policy": p,
	}
	w := call(t, h, operator, "POST", api+"preview", form)
	status(t, w, 200)
	d := unpack[result](t, w)
	if !d.Allowed || !d.Draft || d.Version != 0 || len(d.Decision.RuleIDs) == 0 {
		t.Fatalf("preview %#v", d)
	}
	delete(form, "policy")
	if d = unpack[result](t, call(t, h, operator, "POST", api+"preview", form)); d.Allowed {
		t.Fatal("unpublished draft affected active permissions")
	}
	publish := func(ver uint64, policy access.Policy) *httptest.ResponseRecorder {
		return call(t, h, operator, "POST", api+"publish", map[string]any{"expected_version": ver, "policy": policy})
	}
	if r := unpack[result](t, publish(0, p)); r.Version != 1 {
		t.Fatalf("version %#v", r)
	}
	if retry := unpack[result](t, publish(0, p)); retry.Version != 1 {
		t.Fatal(retry)
	}
	status(t, publish(0, access.Policy{}), 409)
	if d = unpack[result](t, call(t, h, operator, "POST", api+"preview", form)); !d.Allowed || d.Draft {
		t.Errorf("active permission %#v", d)
	}
	form["requested"] = map[string][]string{"plant": {"SH"}}
	if d = unpack[result](t, call(t, h, operator, "POST", api+"preview", form)); d.Allowed || d.Reason == "" {
		t.Errorf("unexpected other-site preview %#v", d)
	}
	delete(form, "requested")
	form["uses"] = map[string][]string{"cost": {"aggregate"}}
	if d = unpack[result](t, call(t, h, operator, "POST", api+"preview", form)); d.Allowed {
		t.Fatal("preview allowed an ungranted column")
	}
	form["action"] = "discover"
	meta := unpack[struct {
		Allowed  bool
		Decision map[string]access.Field
	}](t, call(t, h, operator, "POST", api+"preview", form))
	if !meta.Allowed || meta.Decision["quantity"].Mode != "raw" || meta.Decision["cost"].Mode != "" {
		t.Fatalf("metadata %#v", meta)
	}
	if r := unpack[result](t, publish(1, access.Policy{})); r.Version != 2 {
		t.Fatal(r)
	}
	if r := unpack[result](t, call(t, h, operator, "POST", api+"rollback", map[string]int{"expected_version": 2, "target": 1})); r.Version != 3 {
		t.Fatal(r)
	}
	revisions := unpack[[]access.Revision](t, call(t, h, operator, "GET", api+"history", nil))
	if len(revisions) != 3 || revisions[0].Actor != operator.ID || revisions[0].RestoredFrom != 1 {
		t.Fatalf("history %#v", revisions)
	}
	if err := store.Record(access.AuditRecord{Version: 3, Tenant: "T1", Subject: "sue", RequestID: "test-query", Action: "read", Allowed: true, Tables: []string{"orders"}}); err != nil {
		t.Fatal(err)
	}
	events := unpack[[]access.AuditRecord](t, call(t, h, operator, "GET", api+"audit", nil))
	if len(events) != 1 || events[0].RequestID != "test-query" || !events[0].Allowed {
		t.Fatalf("audit %#v", events)
	}
}
