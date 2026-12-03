//go:build doolla_trino

package drivers_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	doolla "doolla.ai/sdk"
	"doolla.ai/sdk/cli"
	"doolla.ai/sdk/integrations/database"
	_ "doolla.ai/sdk/integrations/database/drivers"
)

// Exercise the actual HTTP driver through the same opener and SQL tool as
// doolla-db. A query can fail after its first page has already been received.
func TestTrinoSQLTool(t *testing.T) {
	const columns = `"columns":[{"name":"id","type":"bigint","typeSignature":{"rawType":"bigint"}},{"name":"amount","type":"decimal(20,4)","typeSignature":{"rawType":"decimal","arguments":[{"kind":"LONG","value":20},{"kind":"LONG","value":4}]}}]`
	for _, scenario := range []string{"paged", "empty", "denied"} {
		t.Run(scenario, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/v1/statement":
					if user, pass, ok := r.BasicAuth(); !ok || user != "analyst" || pass != "fixture" {
						t.Error("missing HTTPS basic authentication")
					}
					query, err := io.ReadAll(r.Body)
					if r.Method != http.MethodPost || err != nil || string(query) != "SELECT id, amount FROM items" ||
						r.Header.Get("X-Trino-Catalog") != "mes" || r.Header.Get("X-Trino-Schema") != "dbo" {
						t.Errorf("unexpected Trino statement: %s %q (%v)", r.Method, query, err)
					}
					fmt.Fprintf(w, `{"id":"test","nextUri":"https://%s/page1"}`, r.Host)
				case "/page1":
					if scenario == "empty" {
						fmt.Fprintf(w, `{"id":"test",%s,"data":[]}`, columns)
						return
					}
					fmt.Fprintf(w, `{"id":"test",%s,"data":[[9007199254740993,"1234567890123456.1234"]],"nextUri":"https://%s/page2"}`, columns, r.Host)
				case "/page2":
					if scenario == "denied" {
						fmt.Fprint(w, `{"id":"test","error":{"message":"Access Denied","errorName":"PERMISSION_DENIED","errorType":"USER_ERROR"}}`)
						return
					}
					fmt.Fprintf(w, `{"id":"test",%s,"data":[[42,null]]}`, columns)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			u, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			u.User = url.UserPassword("analyst", "fixture")
			cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
			u.RawQuery = url.Values{"catalog": {"mes"}, "schema": {"dbo"}, "SSLCert": {string(cert)}}.Encode()
			db, err := database.Open(" Trino ", u.String())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			result, err := (doolla.SQLTool{DB: db, DisableArtifacts: true}).Run(t.Context(), doolla.User{}, json.RawMessage(`{"sql":"SELECT id, amount FROM items; "}`))
			if scenario == "denied" {
				if err == nil || !strings.Contains(err.Error(), "Access Denied") || result.Component != nil {
					t.Fatalf("partial result on denied query: %+v, %v", result, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			rows := result.Metadata["results"].([]map[string]any)
			if scenario == "empty" {
				if len(rows) != 0 {
					t.Fatalf("empty query returned %v", rows)
				}
				return
			}
			want := []map[string]any{{"id": "9007199254740993", "amount": "1234567890123456.1234"}, {"id": int64(42), "amount": nil}}
			if !reflect.DeepEqual(result.Component.Data["data"], want) {
				t.Fatalf("browser rows = %#v", result.Component.Data["data"])
			}
		})
	}
}

func TestTrinoStartupAndCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/info":
			fmt.Fprint(w, `{"coordinator":true,"nodeVersion":{"version":"484"}}`)
		case "HEAD /v1/statement":
			w.WriteHeader(http.StatusUnauthorized)
		case "POST /v1/statement":
			// Consume the request before waiting for the client disconnect.
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
				t.Error("timed out query did not disconnect")
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	db, err := database.Open("trino", strings.Replace(server.URL, "://", "://analyst@", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.PingContext(t.Context()); err == nil {
		t.Fatal("startup accepted rejected credentials")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if _, err := db.QueryContext(ctx, "SELECT 42"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("query timeout = %v", err)
	}

	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("untrusted TLS request reached application") }))
	defer tlsServer.Close()
	u, _ := url.Parse(tlsServer.URL)
	u.User = url.UserPassword("analyst", "sensitive-fixture")
	secure, err := database.Open("trino", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer secure.Close()
	if err := secure.PingContext(t.Context()); err == nil || strings.Contains(err.Error(), "sensitive-fixture") {
		t.Fatalf("expected redacted TLS failure")
	}
	if _, err := database.Open("trino", "http://analyst:sensitive-fixture%xx@localhost"); err == nil || strings.Contains(err.Error(), "sensitive-fixture") {
		t.Fatal("malformed URL must fail without leaking DSN")
	}
}

func TestTrinoCLIMissingDSN(t *testing.T) {
	t.Setenv("DOOLLA_DSN", "")
	err := cli.Run(t.Context(), []string{"-provider", "mock", "-database", "trino", "-workdir", t.TempDir()}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "DOOLLA_DSN") {
		t.Fatalf("expected missing coordinator DSN before serving, got %v", err)
	}
}

// Once the coordinator has accepted a query, cancelling its context must
// also cancel the remote query rather than merely dropping the result.
func TestTrinoCancelsAcceptedQuery(t *testing.T) {
	fetching, deleted := make(chan struct{}), make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/statement":
			fmt.Fprintf(w, `{"id":"accepted","nextUri":"http://%s/wait"}`, r.Host)
		case "GET /wait":
			close(fetching)
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				t.Error("cancelled result request is still connected")
			}
		case "DELETE /v1/query/accepted":
			deleted <- struct{}{}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	db, err := database.Open("trino", strings.Replace(server.URL, "://", "://qa@", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { var n int; done <- db.QueryRowContext(ctx, "SELECT 42").Scan(&n) }()
	select {
	case <-fetching:
	case <-time.After(5 * time.Second):
		t.Fatal("no result page requested")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled query = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("query hung after cancellation")
	}
	select {
	case <-deleted:
	case <-time.After(time.Second):
		t.Fatal("missing remote query cancellation")
	}
}
