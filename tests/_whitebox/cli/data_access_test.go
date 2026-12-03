package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	doolla "doolla.ai/sdk"
)

// This test runs in the ordinary Go checks, even without database containers.
func TestLoopbackPolicyAdminSession(t *testing.T) {
	for _, listen := range []string{"0.0.0.0:8000", ":8000", "[::]:8000"} {
		var opts doolla.ServerOptions
		_, closeLogin, err := (accessOptions{dir: t.TempDir()}).userResolver(nil, listen, io.Discard, &opts)
		if err != nil {
			t.Fatal(err)
		}
		closeLogin()
		if opts.AdminLogin != nil {
			t.Fatalf("unexpected bootstrap on %s", listen)
		}
	}
	l, err := newLocalAdmin(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.close)
	readCode := func() string {
		t.Helper()
		b, err := os.ReadFile(l.file)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	st, err := os.Stat(l.file)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("bootstrap file is not private")
	}
	code := readCode()
	var session *http.Cookie
	for _, test := range []struct {
		host, peer, forward string
		status              int
	}{
		{"example.test", "127.0.0.1:19999", "", 403},
		{"localhost", "192.0.2.2:10000", "", 403},
		{"localhost", "[::1]:19999", "198.51.100.1", 403},
		{"localhost", "[::1]:19999", "", 303},
		{"localhost", "127.0.0.1:19999", "", 403},
	} {
		form := url.Values{"code": {code}}
		req := httptest.NewRequest("POST", "http://"+test.host+"/admin/login", strings.NewReader(form.Encode()))
		req.RemoteAddr = test.peer
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Forwarded-For", test.forward)
		rec := httptest.NewRecorder()
		l.ServeHTTP(rec, req)
		if rec.Code != test.status {
			t.Fatalf("%s, %s: HTTP %d", test.host, test.peer, rec.Code)
		}
		if rec.Code == 303 {
			cs := rec.Result().Cookies()
			if len(cs) != 1 || !cs[0].HttpOnly || cs[0].SameSite != http.SameSiteStrictMode {
				t.Fatal("expected a strict server-side session")
			}
			session = cs[0]
		}
	}
	if session == nil || readCode() == code {
		t.Fatal("expected a rotated login code")
	}
	req := httptest.NewRequest("GET", "http://localhost/admin/", nil)
	req.RemoteAddr = "127.0.0.1:19999"
	req.AddCookie(session)
	if !l.authenticated(req) {
		t.Fatal("valid session rejected")
	}
	l.sessions[session.Value] = time.Now().Add(-time.Minute)
	if l.authenticated(req) {
		t.Fatal("expired session accepted")
	}
}
