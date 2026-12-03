package doolla

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"doolla.ai/sdk/access"
)

func TestDataAccessRoutesAndServerComposition(t *testing.T) {
	s, err := access.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The registry is inspected before any database operation.
	r := DataRoute{ID: "MES", Dialect: "mssql", DB: new(sql.DB)}
	d, err := NewDataAccess(s, []DataRoute{r}, "mEs")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"", "Mes", "MES", "mes"} {
		got, err := d.route(key)
		if err != nil || got.ID != "mes" || got.DB != r.DB {
			t.Fatalf("unresolved route %q", key)
		}
	}
	second := r
	second.ID = "mes"
	if _, err = NewDataAccess(s, []DataRoute{r, second}, "mes"); err == nil {
		t.Fatal("case-insensitive duplicate routes accepted")
	}
	model := new(MockModel)
	raw, err := NewAgent(model, "")
	if err != nil {
		t.Fatal(err)
	}
	h := NewServerWithOptions(raw, nil, ServerOptions{DataAccess: d})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))
	if rec.Code != 503 {
		t.Fatal("server accepted mismatched chat and query policies")
	}
}

func TestGovernedScopeUsesSelectedCodesWithoutMutatingCaller(t *testing.T) {
	client := map[string][]string{"Orders.SITE": {"SZ", "SH"}}
	ctx := WithRequestedDataScope(t.Context(), client)
	client["Orders.SITE"][0] = "replacement"
	trusted := ctx.Value(requestedDataKey{}).(map[string][]string)
	tool := map[string][]string{"Orders.site": {"SH", "SZ"}}
	merged, err := mergeQueryScope(tool, trusted)
	if err != nil || strings.Join(merged["Orders.site"], ",") != "SH,SZ" || len(merged) != 1 || tool["Orders.site"][0] != "SH" {
		t.Fatalf("merged %+v: %v", merged, err)
	}
	if _, err := mergeQueryScope(map[string][]string{"Orders.site": {"SZ"}}, trusted); !errors.Is(err, access.ErrDenied) {
		t.Fatal("model silently narrowed the requested scope")
	}
	dir := t.TempDir()
	s, err := access.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDataAccess(s, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var sawScope bool
	model := &callbackScopeModel{fn: func(messages []Message) {
		for _, m := range messages {
			if m.Role == "user" && strings.Contains(m.Content, `"Orders.SITE":["SZ","SH"]`) {
				sawScope = true
			}
			if m.Role == "system" && strings.Contains(m.Content, "Orders.SITE") {
				t.Fatal("client-provided scope in system instructions")
			}
		}
	}}
	agent, err := NewAgent(model, "", Registration{Tool: SQLTool{Runner: d}})
	if err != nil {
		t.Fatal(err)
	}
	u, err := AccessUser(access.Principal{Tenant: "fixture", ID: "reader"})
	if err != nil {
		t.Fatal(err)
	}
	if err = agent.Chat(ctx, u, "demo", "Please confirm my selection", func(Component) error { return nil }); err != nil || !sawScope {
		t.Fatalf("model scope missing: %v", err)
	}

	// Storage failure is distinct from missing credentials and a denied grant.
	resolver := func(_ http.ResponseWriter, r *http.Request) (User, error) {
		switch r.Header.Get("Authorization") {
		case "known":
			return u, nil
		case "anonymous":
			return User{ID: "browser"}, nil
		default:
			return User{}, errors.New("unrecognized")
		}
	}
	h := NewServer(agent, resolver)
	check := func(auth string, status int, code string) {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/doolla/v2/data/schema", nil)
		req.Header.Set("Authorization", auth)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != status || !strings.Contains(rec.Body.String(), code) {
			t.Fatalf("HTTP %d %s", rec.Code, rec.Body.String())
		}
	}
	check("unknown", 401, "identity_required")
	check("anonymous", 403, "data_access_denied")
	if err := os.Rename(filepath.Join(dir, "versions"), filepath.Join(dir, "unavailable")); err != nil {
		t.Fatal(err)
	}
	check("known", 503, "policy_unavailable")
}

type callbackScopeModel struct{ fn func([]Message) }

func (m *callbackScopeModel) Reply(_ context.Context, msgs []Message, _ []ToolSpec) (Message, error) {
	m.fn(msgs)
	return Message{Content: "Selected"}, nil
}

// Some SDK hosts store all files in a single bucket. The originating decision
// must still be verified before the CSV contents are read.
type commonResultBucket struct {
	files map[string][]byte
	reads int
}

func (b *commonResultBucket) Write(_ User, name string, data []byte) error {
	b.files[name] = data
	return nil
}

func (b *commonResultBucket) Read(_ User, name string) ([]byte, error) {
	if strings.HasSuffix(name, ".csv") {
		b.reads++
	}
	data, ok := b.files[name]
	if !ok {
		return nil, os.ErrNotExist
	}
	return data, nil
}

func TestGovernedCSVChecksDecisionBeforeReadingSharedBucket(t *testing.T) {
	store, err := access.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDataAccess(store, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	agent, err := NewAgent(new(MockModel), "", Registration{Tool: SQLTool{Runner: d}})
	if err != nil {
		t.Fatal(err)
	}
	principal := func(id string) User {
		u, err := AccessUser(access.Principal{ID: id, Tenant: "example"})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	files := &commonResultBucket{files: map[string][]byte{}}
	h := NewServerWithOptions(agent, func(_ http.ResponseWriter, r *http.Request) (User, error) {
		return principal(r.Header.Get("Authorization")), nil
	}, ServerOptions{ResultFiles: files})
	owner, err := d.BindUser(principal("alice"))
	if err != nil {
		t.Fatal(err)
	}
	name := "query_results_" + newID() + ".csv"
	receipt := AccessReceipt{Version: 0, Tables: []string{"orders"}, ruleIDs: []string{"read-orders"}}
	if err := receipt.saveFileDecision(files, owner, name); err != nil {
		t.Fatal(err)
	}
	files.files[name] = []byte("total\n100\n")
	get := func(id string, want int) {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/doolla/v2/results/"+name, nil)
		req.Header.Set("Authorization", id)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want || (rec.Code == 200) != strings.Contains(rec.Body.String(), "100") {
			t.Fatalf("download by %s: HTTP %d", id, rec.Code)
		}
	}
	get("bob", 404)
	get("alice", 200)
	if _, err := store.Publish(0, access.Policy{}, "admin"); err != nil {
		t.Fatal(err)
	}
	get("alice", 404)
	if files.reads != 1 {
		t.Fatalf("read CSV %d times, want one authorized read", files.reads)
	}
}
