package doolla

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"doolla.ai/sdk/access"
	"doolla.ai/sdk/internal/i18n"
)

type dataTable struct {
	ID      string                  `json:"id"`
	Source  string                  `json:"source"`
	Route   string                  `json:"route"`
	Name    string                  `json:"name"`
	Columns map[string]access.Field `json:"columns"`
}

func (a *DataAccess) describe(ctx context.Context, u User, route, table string) ([]dataTable, error) {
	route = strings.ToLower(route)
	_, s, err := a.forCall(ctx, u)
	if err != nil {
		return nil, err
	}
	out := []dataTable{}
	var tables []string
	for _, t := range s.snap.Tables() {
		for _, r := range slices.Sorted(maps.Keys(t.Bindings)) {
			physical := t.Bindings[r]
			if _, registered := a.routes[r]; !registered || (route != "" && route != r) || (table != "" && table != t.ID && !strings.EqualFold(physical, table)) {
				continue
			}
			cols, err := s.snap.Describe(s.pr, t.ID)
			if errors.Is(err, access.ErrDenied) {
				continue
			}
			if err != nil {
				return nil, err
			}
			out = append(out, dataTable{t.ID, t.Source, r, physical, cols})
			if !slices.Contains(tables, t.ID) {
				tables = append(tables, t.ID)
			}
		}
	}
	allowed := len(out) > 0 || (table == "" && route == "")
	reason := "authorized"
	if !allowed {
		reason = "not_authorized"
	}
	if err := a.record(ctx, s, "discover", tables, nil, allowed, reason); err != nil {
		return nil, err
	}
	if !allowed {
		return nil, access.ErrDenied
	}
	return out, nil
}

// SchemaTool enumerates registered bindings and visible columns from the same
// policy snapshot as run_sql. It never queries an unrestricted system catalog.
func (a *DataAccess) SchemaTool() Tool {
	return functionTool{spec: ToolSpec{Name: "inspect_data_schema", Description: "List authorized data routes, schema-qualified tables, columns and permitted uses. Optionally pass a route or table.", Parameters: objectSchema(map[string]any{"route": strField("Optional route ID"), "table": strField("Optional table ID or fully-qualified name")})},
		run: func(ctx context.Context, u User, raw json.RawMessage) (ToolResult, error) {
			var input struct{ Route, Table string }
			if err := json.Unmarshal(raw, &input); err != nil {
				return ToolResult{}, err
			}
			out, err := a.describe(ctx, u, input.Route, input.Table)
			if err != nil {
				return ToolResult{}, toolDataAccessError(ctx, err)
			}
			return jsonResult(out)
		}}
}

// The legacy SQL Server tool name continues to accept a batch of qualified
// names on governed instances, with the same column visibility as discovery.
func (a *DataAccess) MSSQLSchemaTool() Tool {
	schemaTable := objectSchema(map[string]any{"schema": strField("Schema"), "name": strField("Table")}, "schema", "name")
	return functionTool{spec: ToolSpec{Name: "inspect_mssql_schema", Description: "Describe visible columns of authorized SQL Server tables.", Parameters: objectSchema(map[string]any{"route": strField("Optional SQL Server route"), "tables": map[string]any{"type": "array", "maxItems": 64, "items": schemaTable}}, "tables")}, run: func(ctx context.Context, u User, raw json.RawMessage) (ToolResult, error) {
		var in struct {
			Route  string
			Tables []struct{ Schema, Name string }
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return ToolResult{}, err
		}
		route, err := a.route(in.Route)
		if err != nil || route.Dialect != "mssql" || len(in.Tables) == 0 || len(in.Tables) > 64 {
			return ToolResult{}, access.ErrDenied
		}
		var out []dataTable
		for _, t := range in.Tables {
			rows, err := a.describe(ctx, u, route.ID, t.Schema+"."+t.Name)
			if err != nil {
				return ToolResult{}, toolDataAccessError(ctx, err)
			}
			out = append(out, rows...)
		}
		return jsonResult(map[string]any{"tables": out})
	}}
}

type UserHandler func(http.ResponseWriter, *http.Request, User)

// Admin routes use their own same-origin boundary (chat origins can be embedded
// by a different application). Never send a policy document to an embed origin.
func AdminSameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || !strings.EqualFold(r.Host, u.Host) || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if r.TLS != nil {
		return u.Scheme == "https"
	}
	return u.Scheme == "http" || (u.Scheme == "https" && r.Header.Get("Sec-Fetch-Site") == "same-origin")
}

func (s *Server) accessRoutes(mux *http.ServeMux) {
	if s.options.Admin != nil {
		admin := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Frame-Options", "DENY")
			if !AdminSameOrigin(r) {
				http.Error(w, "Forbidden", 403)
				return
			}
			u, err := s.resolve(w, r)
			if err != nil || u.ID == "" {
				http.Error(w, "Unauthorized", 401)
				return
			}
			if !slices.Contains(u.Groups, "admin") && !slices.Contains(u.Groups, "policy-admin") {
				if s.options.AdminLogin != nil && r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/admin/") && strings.Contains(r.Header.Get("Accept"), "text/html") {
					http.Redirect(w, r, "login", http.StatusSeeOther)
					return
				}
				http.Error(w, "Forbidden", 403)
				return
			}
			s.options.Admin(w, r, u)
		}
		mux.HandleFunc("/admin/", admin)
		mux.HandleFunc("/api/doolla/v2/admin/", admin)
		if login := s.options.AdminLogin; login != nil {
			mux.HandleFunc("/admin/login", func(w http.ResponseWriter, r *http.Request) {
				if !AdminSameOrigin(r) {
					http.Error(w, "Forbidden", 403)
					return
				}
				login.ServeHTTP(w, r)
			})
		}
	}
	if s.options.DataAccess == nil {
		return
	}
	guard := func(handler UserHandler) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")
			u, err := s.resolveUser(w, r)
			if err != nil || u.ID == "" {
				s.accessError(w, r, err)
				return
			}
			id := newID()
			w.Header().Set("X-Request-ID", id)
			ctx := context.WithValue(r.Context(), requestIDKey{}, id)
			ctx = context.WithValue(ctx, requestScopeKey{}, u.Metadata[dataScopeKey])
			handler(w, r.WithContext(ctx), u)
		}
	}
	mux.HandleFunc("GET /api/doolla/v2/data/schema", guard(func(w http.ResponseWriter, r *http.Request, u User) {
		tables, err := s.options.DataAccess.describe(r.Context(), u, r.URL.Query().Get("route"), r.URL.Query().Get("table"))
		if err != nil {
			s.accessError(w, r, err)
			return
		}
		writeJSON(w, map[string]any{"tables": tables})
	}))
	mux.HandleFunc("POST /api/doolla/v2/data/query", guard(func(w http.ResponseWriter, r *http.Request, u User) {
		var q DataQuery
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); typ != "application/json" || dec.Decode(&q) != nil || strings.TrimSpace(q.SQL) == "" || dec.Decode(&json.RawMessage{}) != io.EOF {
			http.Error(w, "Expected a JSON query", 400)
			return
		}
		tool := SQLTool{Runner: s.options.DataAccess, Limits: s.options.QueryLimits, Artifacts: s.options.ResultFiles, DisableArtifacts: s.options.ResultFiles == nil}
		args, _ := json.Marshal(q)
		res, err := tool.Run(r.Context(), u, args)
		if err != nil {
			s.accessError(w, r, err)
			return
		}
		writeJSON(w, res.Metadata)
	}))
	if s.options.ResultFiles != nil {
		mux.HandleFunc("GET /api/doolla/v2/results/{filename}", guard(func(w http.ResponseWriter, r *http.Request, u User) {
			name := r.PathValue("filename")
			if path.Base(name) != name || !managedCSVName.MatchString(name) {
				http.NotFound(w, r)
				return
			}
			scope, _ := u.Metadata[dataScopeKey].(*dataScope)
			if scope == nil {
				http.Error(w, "Forbidden", 403)
				return
			}
			var decision accessFileDecision
			var data []byte
			files := s.options.ResultFiles
			meta, err := files.Read(u, name+".policy.json")
			owner := err == nil && json.Unmarshal(meta, &decision) == nil && decision.Owner == u.ID && decision.Version == scope.version
			reason := "unavailable"
			if owner {
				data, err = files.Read(u, name)
				if err == nil {
					reason = "authorized"
				}
			} else {
				decision = accessFileDecision{}
			}
			if auditErr := s.options.DataAccess.record(r.Context(), scope, "download", decision.Tables, decision.RuleIDs, owner && err == nil, reason); auditErr != nil {
				s.accessError(w, r, auditErr)
				return
			}
			if !owner || err != nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
			w.Write(data)
		}))
	}
}

var managedCSVName = regexp.MustCompile(`^query_results_(preview_)?[A-Z2-7]{26,}\.csv$`)

func (s *Server) accessError(w http.ResponseWriter, r *http.Request, err error) {
	status, code := http.StatusInternalServerError, "data_query_failed"
	switch {
	case errors.Is(err, errAccessIdentity):
		status, code = http.StatusUnauthorized, "identity_required"
	case errors.Is(err, access.ErrDenied):
		status, code = http.StatusForbidden, "data_access_denied"
	case errors.Is(err, errPolicyUnavailable):
		status, code = http.StatusServiceUnavailable, "policy_unavailable"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	text := code
	if status == http.StatusForbidden {
		text = i18n.Format(s.locale(r, ""), "server.access.denied")
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "error": text})
}
