//go:build doolla_mssql && doolla_oracle && doolla_trino

package drivers_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"doolla.ai/sdk/access"
)

// Exercise the shipped command, startup configuration, loopback login and
// credential reload, using the same three real connections as TestLiveDataAccess.
func TestLiveDataAccessCommand(t *testing.T) {
	if os.Getenv("DOOLLA_TEST_DATA_ACCESS") != "1" {
		t.Skip("requires disposable policy database fixtures")
	}
	binary := os.Getenv("DOOLLA_TEST_CLI_BIN")
	if binary == "" {
		t.Skip("set DOOLLA_TEST_CLI_BIN to the built doolla-db command")
	}
	dir := t.TempDir()
	write := func(name string, value any) string {
		t.Helper()
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	token := rand.Text()
	hash := sha256.Sum256([]byte(token))
	identity := map[string]any{"token_sha256": hex.EncodeToString(hash[:]), "id": "account", "tenant": "T1", "groups": []string{"user", "finance"}}
	ids := write("identities.json", []any{identity})
	var routes []map[string]string
	for _, driver := range []string{"mssql", "oracle", "trino"} {
		routes = append(routes, map[string]string{"id": driver, "database": driver, "dsn_env": "DOOLLA_TEST_DSN_" + strings.ToUpper(driver)})
	}
	policyDir := filepath.Join(dir, "policies")
	config := write("config.json", map[string]string{"listen": "127.0.0.1:0", "workdir": dir, "access-store": policyDir, "access-routes": write("routes.json", routes), "access-identities": ids, "access-route": "trino"})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	cmd := exec.CommandContext(ctx, binary, "-config", config)
	// Keep the invocation independent of any developer's configured production service.
	cmd.Env = []string{"HOME=" + dir, "PATH=" + os.Getenv("PATH"), "DOOLLA_LOCALE=en"}
	for _, cfg := range routes {
		v := cfg["dsn_env"]
		cmd.Env = append(cmd.Env, v+"="+os.Getenv(v))
	}
	logs, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop(); _ = cmd.Wait() })
	addr := make(chan string, 1)
	go func() {
		defer close(addr)
		s := bufio.NewScanner(logs)
		for s.Scan() {
			if u, ok := strings.CutPrefix(s.Text(), "Doolla listening on "); ok {
				addr <- u
				_, _ = io.Copy(io.Discard, logs)
				return
			}
		}
	}()
	var base string
	select {
	case base = <-addr:
		if !strings.HasPrefix(base, "http://127.0.0.1:") {
			t.Fatal("CLI did not bind a loopback port")
		}
	case <-time.After(55 * time.Second):
		t.Fatal("CLI did not start its HTTP listener")
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	admin := &http.Client{Jar: jar, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	codes, err := filepath.Glob(filepath.Join(policyDir, "local-admin-*.code"))
	if err != nil || len(codes) != 1 {
		t.Fatal("missing local bootstrap code")
	}
	code, err := os.ReadFile(codes[0])
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{"code": {strings.TrimSpace(string(code))}}
	for _, want := range []int{303, 403} {
		res, err := admin.PostForm(base+"/admin/login", form)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("one-time login: HTTP %d, want %d", res.StatusCode, want)
		}
	}
	// The admin client uses only its HttpOnly session. Business requests use
	// a separate bearer identity; the bootstrap session gets no data permissions.
	adminPost := func(path string, doc any, want int) {
		t.Helper()
		b, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		r, err := admin.Post(base+"/api/doolla/v2/admin/"+path, "application/json", strings.NewReader(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		if r.StatusCode != want {
			t.Fatalf("admin %s: HTTP %d, want %d", path, r.StatusCode, want)
		}
	}
	policy := liveAccessPolicy()
	api := liveAccessClient{base, &http.Client{Timeout: 40 * time.Second}}
	api.query(t, token, "trino", "SELECT COUNT(*) FROM "+policy.Tables[0].Bindings["trino"], 403)
	publish := map[string]any{"expected_version": 0, "policy": policy}
	adminPost("publish", publish, 200)
	adminPost("publish", publish, 200)
	adminPost("publish", map[string]any{"expected_version": 0, "policy": access.Policy{}}, 409)
	var csvPath string
	for _, route := range routes {
		id := route["id"]
		stmt := "SELECT SUM(COST) AS total FROM " + policy.Tables[0].Bindings[id]
		got := api.query(t, token, id, stmt, 200)
		assertLiveRows(t, got.Results, []string{"total"}, [][]string{{"100"}})
		if got.Receipt.Version != 1 || got.Receipt.Route != id || got.File == "" {
			t.Fatalf("route %s receipt", id)
		}
		csvPath = "/api/doolla/v2/results/" + got.File
		api.raw(t, token, "GET", csvPath, nil, 200)
	}
	api.raw(t, token, "GET", "/api/doolla/v2/admin/policy", nil, 403)
	api.raw(t, "unknown", "GET", "/api/doolla/v2/data/schema", nil, 401)
	identity["groups"] = []string{"user", "planner"}
	write("identities.json", []any{identity})
	api.query(t, token, "trino", "SELECT SUM(COST) AS total FROM "+policy.Tables[0].Bindings["trino"], 403)
	api.raw(t, token, "GET", csvPath, nil, 404)
	adminPost("rollback", map[string]int{"expected_version": 1, "target": 0}, 200)
	api.query(t, token, "oracle", "SELECT SUM(QTY) AS total FROM "+policy.Tables[0].Bindings["oracle"], 403)
	res, err := admin.Get(base + "/api/doolla/v2/admin/audit")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var events []access.AuditRecord
	if err := json.NewDecoder(res.Body).Decode(&events); err != nil {
		t.Fatal(err)
	}
	var download, denied bool
	for _, e := range events {
		if e.Action == "download" && e.Allowed && len(e.Tables) > 0 && len(e.RuleIDs) > 0 {
			download = true
		}
		if e.Action == "read" && !e.Allowed && e.Version == 2 {
			denied = true
		}
	}
	if !download || !denied {
		t.Fatalf("missing decision audit; download=%v, denial=%v", download, denied)
	}
}
