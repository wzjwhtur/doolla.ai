package cli

import (
	"crypto/rand"
	"crypto/subtle"
	"html/template"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"doolla.ai/sdk/internal/i18n"
)

// Local bootstrap credentials are only issued on an explicit loopback listener.
// The file is unique per process; no shared long-lived API token enters the browser.
type localAdmin struct {
	mu          sync.Mutex
	file, code  string
	codeExpires time.Time
	sessions    map[string]time.Time
}

func newLocalAdmin(dir string) (*localAdmin, error) {
	f, err := os.CreateTemp(dir, "local-admin-*.code")
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		os.Remove(f.Name())
		return nil, err
	}
	l := &localAdmin{file: f.Name(), sessions: map[string]time.Time{}}
	if err := l.rotate(); err != nil {
		l.close()
		return nil, err
	}
	return l, nil
}

func (l *localAdmin) rotate() error {
	code := rand.Text()
	if err := os.WriteFile(l.file, []byte(code+"\n"), 0600); err != nil {
		return err
	}
	l.code = code
	l.codeExpires = time.Now().Add(10 * time.Minute)
	return nil
}
func (l *localAdmin) close() { _ = os.Remove(l.file) }
func localClient(r *http.Request) bool {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(peer).IsLoopback() {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host != "localhost" && !net.ParseIP(host).IsLoopback() {
		return false
	}
	return r.Header.Get("Forwarded") == "" && r.Header.Get("X-Forwarded-For") == "" && r.Header.Get("X-Forwarded-Host") == ""
}
func (l *localAdmin) authenticated(r *http.Request) bool {
	if !localClient(r) {
		return false
	}
	c, err := r.Cookie("doolla_local_admin")
	if err != nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	until, ok := l.sessions[c.Value]
	if ok && time.Now().Before(until) {
		return true
	}
	delete(l.sessions, c.Value)
	return false
}

var localLoginPage = template.Must(template.New("login").Parse(`<!doctype html><html lang="{{.Lang}}"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>{{.Title}} · doolla.ai</title><main><h1>{{.Title}}</h1><p>{{.Hint}}</p><form method="post"><label>{{.Code}} <input name="code" type="password" autocomplete="one-time-code" required></label> <button>{{.Submit}}</button></form></main></html>`))

func (l *localAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !localClient(r) {
		http.Error(w, "Forbidden", 403)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Now().After(l.codeExpires) {
		if err := l.rotate(); err != nil {
			http.Error(w, "Login unavailable", 503)
			return
		}
	}
	switch r.Method {
	case http.MethodGet:
		locale := i18n.Resolve(r.URL.Query().Get("locale"), r.Header.Get("Accept-Language"), "en")
		labels := map[string]string{"Lang": locale, "Title": i18n.Format(locale, "admin.login_title"), "Hint": i18n.Format(locale, "admin.login_hint"), "Code": i18n.Format(locale, "admin.login_code"), "Submit": i18n.Format(locale, "admin.login_submit")}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = localLoginPage.Execute(w, labels)
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		if err := r.ParseForm(); err != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("code")), []byte(l.code)) != 1 {
			http.Error(w, i18n.Format(i18n.Resolve("", r.Header.Get("Accept-Language"), "en"), "admin.login_invalid"), 403)
			return
		}
		if err := l.rotate(); err != nil {
			http.Error(w, "Login unavailable", 503)
			return
		}
		now := time.Now()
		for k, v := range l.sessions {
			if !now.Before(v) {
				delete(l.sessions, k)
			}
		}
		sid := rand.Text()
		l.sessions[sid] = now.Add(20 * time.Minute)
		http.SetCookie(w, &http.Cookie{Name: "doolla_local_admin", Value: sid, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil, MaxAge: 1200})
		w.Header().Set("Location", "./")
		w.WriteHeader(http.StatusSeeOther)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", 405)
	}
}
