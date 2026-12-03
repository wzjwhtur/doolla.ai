// Package accessadmin serves the opt-in policy console for a Doolla instance.
package accessadmin

import (
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"

	doolla "doolla.ai/sdk"
	"doolla.ai/sdk/access"
	"doolla.ai/sdk/internal/i18n"
)

//go:embed assets/index.html assets/app.js assets/style.css
var files embed.FS

var page = template.Must(template.ParseFS(files, "assets/index.html"))

const apiPrefix = "/api/doolla/v2/admin/"

// New expects an authenticated user from the host's resolver. A policy
// administrator manages the instance-wide registry; preview never executes SQL.
func New(store *access.Store) func(http.ResponseWriter, *http.Request, doolla.User) {
	return func(w http.ResponseWriter, r *http.Request, user doolla.User) {
		locale := i18n.Resolve(r.URL.Query().Get("locale"), r.Header.Get("Accept-Language"), i18n.Requested(r.Context()))
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Language", locale)
		w.Header().Add("Vary", "Accept-Language")
		if user.ID == "" {
			writeError(w, http.StatusUnauthorized, "identity_required", locale)
			return
		}
		if !slices.Contains(user.Groups, "admin") && !slices.Contains(user.Groups, "policy-admin") {
			writeError(w, http.StatusForbidden, "admin_required", locale)
			return
		}
		if !doolla.AdminSameOrigin(r) {
			writeError(w, http.StatusForbidden, "origin_denied", locale)
			return
		}
		if strings.HasPrefix(r.URL.Path, apiPrefix) {
			if store == nil {
				writeError(w, http.StatusServiceUnavailable, "unavailable", locale)
				return
			}
			serveAPI(store, w, r, user.ID, locale)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, "method", locale)
			return
		}
		switch r.URL.Path {
		case "/admin/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
			actor := user.Username
			if actor == "" {
				actor = user.ID
			}
			_ = page.Execute(w, struct {
				Locale, Actor string
				Labels        map[string]string
			}{locale, actor, i18n.MessagesWithPrefix(locale, "admin.")})
		case "/admin/app.js", "/admin/style.css":
			name := strings.TrimPrefix(r.URL.Path, "/admin/")
			body, err := files.ReadFile("assets/" + name)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "unavailable", locale)
				return
			}
			kind := "text/javascript; charset=utf-8"
			if name == "style.css" {
				kind = "text/css; charset=utf-8"
			}
			w.Header().Set("Content-Type", kind)
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code, locale string) {
	writeJSON(w, status, map[string]string{"code": code, "error": i18n.Format(locale, "admin.error_"+code)})
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any, locale string) bool {
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if kind != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "content_type", locale)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(dst)
	if err == nil {
		err = decoder.Decode(new(json.RawMessage))
		if errors.Is(err, io.EOF) {
			return true
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", locale)
	} else {
		writeError(w, http.StatusBadRequest, "invalid_json", locale)
	}
	return false
}

type stateResponse struct {
	Version uint64        `json:"version"`
	Policy  access.Policy `json:"policy"`
}

type publishRequest struct {
	ExpectedVersion *uint64        `json:"expected_version"`
	Policy          *access.Policy `json:"policy"`
}

type previewRequest struct {
	Policy    *access.Policy      `json:"policy"`
	Action    string              `json:"action"`
	Principal access.Principal    `json:"principal"`
	Table     string              `json:"table"`
	Uses      map[string][]string `json:"uses"`
	Requested map[string][]string `json:"requested"`
}

func serveAPI(store *access.Store, w http.ResponseWriter, r *http.Request, actor, locale string) {
	op := strings.TrimPrefix(r.URL.Path, apiPrefix)
	var method string
	switch op {
	case "policy", "history", "audit":
		method = http.MethodGet
	case "validate", "preview", "publish", "rollback":
		method = http.MethodPost
	default:
		http.NotFound(w, r)
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		writeError(w, http.StatusMethodNotAllowed, "method", locale)
		return
	}
	switch op {
	case "policy":
		version, snapshot, err := store.Read()
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "unavailable", locale)
			return
		}
		writeJSON(w, http.StatusOK, stateResponse{version, snapshot.Policy()})
	case "history":
		history, err := store.History()
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "unavailable", locale)
			return
		}
		writeJSON(w, http.StatusOK, history)
	case "audit":
		events, err := store.Audit(100)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "unavailable", locale)
			return
		}
		writeJSON(w, http.StatusOK, events)
	case "preview":
		var in previewRequest
		if !readJSON(w, r, &in, locale) {
			return
		}
		if in.Table == "" || in.Principal.Tenant == "" || in.Principal.ID == "" {
			writeError(w, http.StatusBadRequest, "preview_fields", locale)
			return
		}
		version, snapshot, err := store.Read()
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "unavailable", locale)
			return
		}
		if in.Policy != nil {
			draft, err := access.Compile(*in.Policy)
			if err != nil {
				policyError(w, err, locale)
				return
			}
			snapshot = draft
		}
		var decision any
		switch in.Action {
		case "", "read":
			decision, err = snapshot.Decide(in.Principal, in.Table, in.Uses, in.Requested)
		case "discover":
			decision, err = snapshot.Describe(in.Principal, in.Table)
		default:
			writeError(w, http.StatusBadRequest, "preview_fields", locale)
			return
		}
		if err != nil {
			if errors.Is(err, access.ErrDenied) {
				writeJSON(w, http.StatusOK, map[string]any{"version": version, "draft": in.Policy != nil, "allowed": false, "reason": err.Error()})
			} else {
				policyError(w, err, locale)
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"version": version, "draft": in.Policy != nil, "allowed": true, "decision": decision})
	case "validate":
		var in struct {
			Policy *access.Policy `json:"policy"`
		}
		if !readJSON(w, r, &in, locale) {
			return
		}
		if in.Policy == nil {
			writeError(w, http.StatusBadRequest, "publish_fields", locale)
			return
		}
		snapshot, err := access.Compile(*in.Policy)
		if err != nil {
			policyError(w, err, locale)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"valid": true, "policy": snapshot.Policy()})
	case "publish":
		var in publishRequest
		if !readJSON(w, r, &in, locale) {
			return
		}
		if in.ExpectedVersion == nil || in.Policy == nil {
			writeError(w, http.StatusBadRequest, "publish_fields", locale)
			return
		}
		if _, err := access.Compile(*in.Policy); err != nil {
			policyError(w, err, locale)
			return
		}
		version, err := store.Publish(*in.ExpectedVersion, *in.Policy, actor)
		writeCommit(w, version, err, locale)
	case "rollback":
		var in struct {
			ExpectedVersion *uint64 `json:"expected_version"`
			Target          *uint64 `json:"target"`
		}
		if !readJSON(w, r, &in, locale) {
			return
		}
		if in.ExpectedVersion == nil || in.Target == nil || *in.Target > *in.ExpectedVersion {
			writeError(w, http.StatusBadRequest, "rollback_fields", locale)
			return
		}
		version, err := store.Rollback(*in.ExpectedVersion, *in.Target, actor)
		writeCommit(w, version, err, locale)
	}
}

func policyError(w http.ResponseWriter, err error, locale string) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
		"code": "invalid_policy", "error": i18n.Format(locale, "admin.error_invalid_policy") + " " + err.Error(),
	})
}

func writeCommit(w http.ResponseWriter, version uint64, err error, locale string) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]uint64{"version": version})
	case errors.Is(err, access.ErrConflict):
		writeError(w, http.StatusConflict, "conflict", locale)
	default:
		writeError(w, http.StatusInternalServerError, "unavailable", locale)
	}
}
