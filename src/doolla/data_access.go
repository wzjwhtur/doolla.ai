package doolla

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"doolla.ai/sdk/access"
	"doolla.ai/sdk/internal/i18n"
)

// DataRoute is a server-owned connection. Its ID is what a caller may select.
// A single logical table can have bindings on several routes.
type DataRoute struct {
	ID, Dialect string
	DB          *sql.DB
}

type DataAccess struct {
	store        *access.Store
	routes       map[string]DataRoute
	defaultRoute string
}

func (registry *ToolRegistry) pinSQLRoutes() (*DataAccess, bool) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	// Agent conversation and artifact identities are configured at construction.
	registry.policyPinned = true
	return registry.dataAccess, registry.hasRawSQL
}

func NewDataAccess(store *access.Store, routes []DataRoute, defaultRoute string) (*DataAccess, error) {
	if store == nil {
		return nil, errors.New("data access requires a policy store")
	}
	a := &DataAccess{store: store, routes: make(map[string]DataRoute), defaultRoute: strings.ToLower(defaultRoute)}
	for _, r := range routes {
		if r.ID == "" || len(r.ID) > 256 || strings.TrimSpace(r.ID) != r.ID || strings.ContainsAny(r.ID, "\x00\r\n\t") || r.DB == nil {
			return nil, errors.New("data route requires an ID and a database")
		}
		// The registry and the policy compiler must resolve the same connection.
		r.ID = strings.ToLower(r.ID)
		if _, exists := a.routes[r.ID]; exists {
			return nil, fmt.Errorf("duplicate data route %q", r.ID)
		}
		switch strings.ToLower(r.Dialect) {
		case "sqlserver", "mssql":
			r.Dialect = "mssql"
		case "oracle", "trino", "sqlite":
			r.Dialect = strings.ToLower(r.Dialect)
		default:
			return nil, fmt.Errorf("unsupported policy dialect %q", r.Dialect)
		}
		a.routes[r.ID] = r
	}
	if len(a.routes) == 1 && a.defaultRoute == "" {
		a.defaultRoute = strings.ToLower(routes[0].ID)
	}
	if a.defaultRoute != "" {
		if _, ok := a.routes[a.defaultRoute]; !ok {
			return nil, errors.New("default data route is not registered")
		}
	}
	return a, nil
}

// AccessUser translates claims from an authenticated identity provider. The
// application supplies the attributes; message metadata is never consulted.
func AccessUser(p access.Principal) (User, error) {
	return TenantUser(p.Tenant, User{ID: p.ID, Groups: slices.Clone(p.Groups), Metadata: map[string]any{"access_attributes": p.Attributes}})
}

const dataScopeKey = "doolla_data_scope"

var errPolicyUnavailable = errors.New("access policy unavailable")
var errAccessIdentity = errors.New("authenticated identity required")

type requestScopeKey struct{}
type requestedDataKey struct{}

func isDataAccessDenied(err error) bool { return errors.Is(err, access.ErrDenied) }

// Drivers can name internal policy columns or relation bindings in an error.
// Keep these diagnostics in the host SDK; the model only needs a safe status.
func toolDataAccessError(ctx context.Context, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, access.ErrDenied):
		return access.ErrDenied
	case errors.Is(err, errPolicyUnavailable):
		return errPolicyUnavailable
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return errors.New(i18n.T(ctx, "server.access.query_failed"))
	}
}

type dataScope struct {
	owner   *DataAccess
	pr      access.Principal
	snap    *access.Snapshot
	version uint64
	key     string
}

// Replay fingerprints and persisted conversation headers only serialize the opaque scope.
func (s *dataScope) MarshalJSON() ([]byte, error) { return json.Marshal(s.key) }

func (a *DataAccess) bind(u User) (User, *dataScope, error) {
	if prior, ok := u.Metadata[dataScopeKey].(*dataScope); ok && prior.owner == a && u.ID == prior.key {
		u.ID = tenantPrincipal(prior.pr.Tenant, prior.pr.ID)
	}
	tenant, _ := u.Metadata[tenantClaim].(string)
	subject, _ := u.Metadata["tenant_subject"].(string)
	if tenant == "" || subject == "" || u.ID != tenantPrincipal(tenant, subject) {
		return User{}, nil, access.ErrDenied
	}
	var attrs map[string][]string
	if raw := u.Metadata["access_attributes"]; raw != nil {
		b, err := json.Marshal(raw)
		if err != nil || json.Unmarshal(b, &attrs) != nil {
			return User{}, nil, access.ErrDenied
		}
	}
	for key, vs := range attrs {
		slices.Sort(vs)
		attrs[key] = slices.Compact(vs)
	}
	groups := slices.Clone(u.Groups)
	slices.Sort(groups)
	pr := access.Principal{ID: subject, Tenant: tenant, Groups: slices.Compact(groups), Attributes: attrs}
	v, snap, err := a.store.Read()
	if err != nil {
		return User{}, nil, fmt.Errorf("%w: %w", errPolicyUnavailable, err)
	}
	raw, err := json.Marshal([]any{pr, v, snap.Digest()})
	if err != nil {
		return User{}, nil, err
	}
	hash := sha256.Sum256(raw)
	s := &dataScope{owner: a, pr: pr, snap: snap, version: v, key: "data:" + hex.EncodeToString(hash[:])}
	u.Metadata = maps.Clone(u.Metadata)
	u.Metadata[dataScopeKey] = s
	u.ID = s.key
	return u, s, nil
}

// The storage identity includes policy, identity and attribute revisions so a
// subsequent login or policy change cannot retrieve an older result by name.
func (a *DataAccess) BindUser(u User) (User, error) { bound, _, err := a.bind(u); return bound, err }

func (a *DataAccess) forCall(ctx context.Context, u User) (User, *dataScope, error) {
	if scope, ok := u.Metadata[dataScopeKey].(*dataScope); ok && scope.owner == a && u.ID == scope.key {
		if scope == ctx.Value(requestScopeKey{}) {
			return u, scope, nil
		}
		if t, ok := CurrentTurn(ctx); ok && t.User.Metadata[dataScopeKey] == scope {
			return u, scope, nil
		}
	}
	return a.bind(u)
}

type AccessReceipt struct {
	Version uint64                         `json:"version"`
	Route   string                         `json:"route"`
	Tables  []string                       `json:"tables"`
	Scopes  map[string]map[string][]string `json:"scopes,omitempty"`
	ruleIDs []string
}

// A sidecar binds downloads to their originating decision, including stores
// supplied by an SDK caller. The HTTP API only serves generated CSV names.
type accessFileDecision struct {
	Owner   string   `json:"owner"`
	Version uint64   `json:"version"`
	Tables  []string `json:"tables"`
	RuleIDs []string `json:"rule_ids"`
}

func (r AccessReceipt) saveFileDecision(files ResultFiles, u User, name string) error {
	b, err := json.Marshal(accessFileDecision{u.ID, r.Version, r.Tables, r.ruleIDs})
	if err != nil {
		return err
	}
	return files.Write(u, name+".policy.json", b)
}

func (r AccessReceipt) summary() string {
	var parts []string
	for _, t := range r.Tables {
		for _, col := range slices.Sorted(maps.Keys(r.Scopes[t])) {
			parts = append(parts, t+"."+col+" ∈ ["+strings.Join(r.Scopes[t][col], ", ")+"]")
		}
	}
	return strings.Join(parts, " · ")
}

func accessScopeLabel(ctx context.Context, scope string) string {
	if scope == "" {
		return i18n.T(ctx, "server.access.filtered")
	}
	return i18n.T(ctx, "server.access.scope", scope)
}

// DataQuery selects a registered route and optionally asserts the complete
// business scope the caller expects. A scope can only narrow a policy grant.
type DataQuery struct {
	SQL   string              `json:"sql"`
	Route string              `json:"route,omitempty"`
	Scope map[string][]string `json:"scope,omitempty"`
}

// WithRequestedDataScope carries an application's requested scope through
// Agent.Chat. Copy the caller's selection before starting the turn.
func WithRequestedDataScope(ctx context.Context, scope map[string][]string) context.Context {
	if len(scope) == 0 {
		return ctx
	}
	copyScope := make(map[string][]string, len(scope))
	for key, values := range scope {
		copyScope[key] = slices.Clone(values)
	}
	return context.WithValue(ctx, requestedDataKey{}, copyScope)
}

func mergeQueryScope(tool, client map[string][]string) (map[string][]string, error) {
	out := make(map[string][]string, len(tool)+len(client))
	for _, input := range []map[string][]string{client, tool} {
		for key, values := range input {
			// Table IDs are case sensitive; registered column names are not.
			col := strings.LastIndexByte(key, '.') + 1
			key = key[:col] + strings.ToLower(key[col:])
			ordered := slices.Sorted(slices.Values(values))
			if existing, ok := out[key]; ok && !slices.Equal(existing, ordered) {
				return nil, access.ErrDenied
			}
			out[key] = ordered
		}
	}
	return out, nil
}

func (a *DataAccess) route(name string) (DataRoute, error) {
	if name == "" {
		name = a.defaultRoute
	}
	r, ok := a.routes[strings.ToLower(name)]
	if !ok {
		return DataRoute{}, access.ErrDenied
	}
	return r, nil
}

func (a *DataAccess) HasDialect(dialect string) bool {
	for _, r := range a.routes {
		if r.Dialect == dialect {
			return true
		}
	}
	return false
}

func (a *DataAccess) record(ctx context.Context, s *dataScope, action string, tables, rules []string, allowed bool, reason string) error {
	id, _ := ctx.Value(requestIDKey{}).(string)
	if t, ok := CurrentTurn(ctx); ok {
		id = t.RequestID
	}
	if id == "" {
		id = newID()
	}
	err := a.store.Record(access.AuditRecord{Version: s.version, RequestID: id, Tenant: s.pr.Tenant, Subject: s.pr.ID, Action: action, Tables: tables, RuleIDs: rules, Allowed: allowed, Reason: reason})
	if err != nil {
		return fmt.Errorf("%w: %w", errPolicyUnavailable, err)
	}
	return nil
}

// Query applies the policy, records the decision and returns bounded rows and
// their authorized coverage. It does not persist a CSV.
func (a *DataAccess) Query(ctx context.Context, u User, q DataQuery) (SQLResult, *AccessReceipt, error) {
	_, s, err := a.forCall(ctx, u)
	if err != nil {
		return SQLResult{}, nil, err
	}
	route, err := a.route(q.Route)
	var plan access.Plan
	if explicit, _ := ctx.Value(requestedDataKey{}).(map[string][]string); err == nil && len(explicit) > 0 {
		q.Scope, err = mergeQueryScope(q.Scope, explicit)
	}
	if err == nil {
		plan, err = s.snap.Plan(s.pr, route.ID, route.Dialect, q.SQL, q.Scope)
	}
	if err != nil {
		if auditErr := a.record(ctx, s, "read", plan.Tables, plan.RuleIDs, false, "not_authorized"); auditErr != nil {
			return SQLResult{}, nil, auditErr
		}
		if errors.Is(err, access.ErrDenied) {
			return SQLResult{}, nil, access.ErrDenied
		}
		return SQLResult{}, nil, err
	}
	if err := a.record(ctx, s, "read", plan.Tables, plan.RuleIDs, true, "authorized"); err != nil {
		return SQLResult{}, nil, err
	}
	rows, err := route.DB.QueryContext(ctx, plan.SQL, plan.Args...)
	if err != nil {
		return SQLResult{}, nil, err
	}
	result, err := readSQLRows(rows, SQLResultLimitsFromContext(ctx))
	if err != nil {
		return SQLResult{}, nil, err
	}
	return result, &AccessReceipt{Version: s.version, Route: route.ID, Tables: plan.Tables, Scopes: plan.Scopes, ruleIDs: plan.RuleIDs}, nil
}

func (a *DataAccess) RunSQL(ctx context.Context, u User, query string) (SQLResult, error) {
	r, _, err := a.Query(ctx, u, DataQuery{SQL: query})
	return r, err
}
