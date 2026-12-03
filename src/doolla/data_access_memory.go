package doolla

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"doolla.ai/sdk/access"
)

// Memory confines text recall, SQL examples and maintenance to the verified
// principal and published policy snapshot. Wrap the store before passing it
// to the Agent and its memory tools. Old unmarked entries remain untouched.
func (a *DataAccess) Memory(store MemoryStore) MemoryStore {
	if a == nil || store == nil {
		return nil
	}
	if m, ok := store.(*accessMemory); ok && m.access == a {
		return m
	}
	return &accessMemory{access: a, backend: store}
}

// scopeRegistrations runs under the registry write lock before any registration
// becomes visible. Standalone Registry.Execute has no Agent turn, so the
// stored tool itself must carry the same boundary as its SQL runner.
func (r *ToolRegistry) scopeRegistrations(pending map[string]registeredTool) error {
	managed, raw := r.dataAccess, r.hasRawSQL
	for _, reg := range pending {
		var runner SQLRunner
		switch t := reg.Tool.(type) {
		case SQLTool:
			runner = t.Runner
		case *SQLTool:
			runner = t.Runner
		default:
			continue
		}
		if a, ok := runner.(*DataAccess); ok {
			if a == nil || (managed != nil && managed != a) {
				return errors.New("all governed SQL tools must use the same policy store and routes")
			}
			managed = a
		} else {
			raw = true
		}
	}
	if managed != nil && raw {
		return errors.New("governed and unrestricted SQL tools cannot share a registry")
	}
	if r.policyPinned && r.dataAccess != managed {
		return errors.New("use a new agent and registry to change the SQL policy boundary")
	}
	if managed != nil {
		// All tools created together share a wrapper, including registrations
		// supplied in separate Register calls. Preserve each original schema,
		// recall configuration, access groups and backend.
		guards := map[*memoryToolSource]*accessMemory{}
		for _, existing := range r.entries {
			if t, ok := existing.Tool.(registeredMemoryTool); ok && t.guard != nil {
				guards[t.source] = t.guard
			}
		}
		for _, entries := range []map[string]registeredTool{r.entries, pending} {
			for name, reg := range entries {
				t, ok := reg.Tool.(registeredMemoryTool)
				if !ok {
					continue
				}
				if t.guard != nil {
					if t.guard.access != managed {
						return errors.New("SQL and memory tools must use the same data policy")
					}
					continue
				}
				if t.source.store == nil {
					return errors.New("governed memory tool requires a backend")
				}
				if prev, ok := t.source.store.(*accessMemory); ok && prev.access != managed {
					return errors.New("SQL and memory tools must use the same data policy")
				}
				guard := guards[t.source]
				if guard == nil {
					guard = managed.Memory(t.source.store).(*accessMemory)
					guards[t.source] = guard
				}
				t.guard = guard
				reg.Tool = t
				pending[name] = reg
			}
		}
	}
	r.dataAccess, r.hasRawSQL = managed, raw
	return nil
}

type accessMemory struct {
	access  *DataAccess
	backend MemoryStore
	// Coordinate updates and before-date clears on the same opened wrapper.
	mutations sync.Mutex
}

const (
	scopeMarker = "doolla_memory_scope"
	entryMarker = "doolla_memory_entry"
)

// MemoryScanner visits every stored entry or returns an error. A backend with
// only a recent/top-k API cannot prove that a scoped purge is complete.
type MemoryScanner interface {
	ScanMemory(context.Context, func(MemoryEntry) error) error
}

// MemoryLookup retrieves one stored entry without changing its contents.
type MemoryLookup interface {
	LookupMemory(context.Context, string, string) (MemoryEntry, bool, error)
}

var errScopedMemoryIncomplete = errors.New("memory backend cannot verify complete scoped enumeration")

func (m *accessMemory) forOperation(ctx context.Context) (MemoryStore, string, error) {
	t, ok := CurrentTurn(ctx)
	if !ok {
		return nil, "", access.ErrDenied
	}
	u, scope, err := m.access.forCall(ctx, t.User)
	if err != nil {
		return nil, "", err
	}
	store := m.backend
	if tenant, ok := store.(*TenantMemoryStore); ok {
		store, err = tenant.ForUser(u)
		if err != nil {
			return nil, "", err
		}
	}
	return store, scope.key, nil
}

// toolContext binds the authenticated argument when the SDK calls a registered
// tool directly rather than through Agent.chat. During a turn the argument must
// agree with the authenticated turn; it cannot select a different principal.
func (m *accessMemory) toolContext(ctx context.Context, u User) (context.Context, error) {
	bound, _, err := m.access.forCall(ctx, u)
	if err != nil {
		return nil, err
	}
	if t, ok := CurrentTurn(ctx); ok {
		actor, _, err := m.access.forCall(ctx, t.User)
		if err != nil || actor.ID != bound.ID {
			return nil, access.ErrDenied
		}
		return ctx, nil
	}
	return context.WithValue(ctx, turnKey{}, Turn{User: bound, Memory: m}), nil
}

func scopedMemoryID(scope, kind, logical string) string {
	// A fixed-width UUID works on vector engines that require UUID point IDs.
	// Include the kind to isolate stores that use one physical ID namespace.
	hash := sha256.Sum256([]byte(scope + "\x00" + kind + "\x00" + logical))
	hash[6] = (hash[6] & 0x0f) | 0x80
	hash[8] = (hash[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", hash[:4], hash[4:6], hash[6:8], hash[8:10], hash[10:16])
}

func ownedMemory(e MemoryEntry, scope, kind string) bool {
	owner, _ := e.Metadata[scopeMarker].(string)
	id, _ := e.Metadata[entryMarker].(string)
	return owner == scope && e.Kind == kind && id != "" && e.ID == scopedMemoryID(scope, kind, id)
}

func unpackMemory(e MemoryEntry, scope, kind string) (MemoryEntry, bool) {
	if !ownedMemory(e, scope, kind) {
		return MemoryEntry{}, false
	}
	e.ID = e.Metadata[entryMarker].(string)
	e.Metadata = maps.Clone(e.Metadata)
	delete(e.Metadata, scopeMarker)
	delete(e.Metadata, entryMarker)
	return e, true
}

func (m *accessMemory) Save(ctx context.Context, e MemoryEntry) error {
	store, scope, err := m.forOperation(ctx)
	if err != nil {
		return err
	}
	if e.Kind != "tool" && e.Kind != "text" {
		return errors.New("unknown memory kind")
	}
	if e.ID == "" {
		e.ID = memoryID()
	}
	physical := scopedMemoryID(scope, e.Kind, e.ID)
	m.mutations.Lock()
	defer m.mutations.Unlock()
	if lookup, ok := store.(MemoryLookup); ok {
		prior, exists, err := lookup.LookupMemory(ctx, e.Kind, physical)
		if err != nil {
			return err
		}
		if exists {
			if !ownedMemory(prior, scope, e.Kind) {
				return access.ErrDenied
			}
		}
	}
	e.Metadata = maps.Clone(e.Metadata)
	if e.Metadata == nil {
		e.Metadata = make(map[string]any)
	}
	e.Metadata[scopeMarker] = scope
	e.Metadata[entryMarker] = e.ID
	e.ID = physical
	return store.Save(ctx, e)
}

func (m *accessMemory) Search(ctx context.Context, q MemoryQuery) ([]MemoryMatch, error) {
	store, scope, err := m.forOperation(ctx)
	if err != nil {
		return nil, err
	}
	limit := q.Limit
	if limit == 0 {
		return []MemoryMatch{}, nil
	}
	if local, ok := store.(*LocalMemory); ok {
		hits, err := local.search(ctx, q, func(e MemoryEntry) bool { return ownedMemory(e, scope, q.Kind) })
		for i := range hits {
			hits[i].Memory, _ = unpackMemory(hits[i].Memory, scope, q.Kind)
		}
		return hits, err
	}
	window := max(1, limit)
	// Native similarity rankings are preserved. For external top-k backends
	// grow the candidate window when other principals rank higher.
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		q.Limit = window
		hits, err := store.Search(ctx, q)
		if err != nil {
			return nil, err
		}
		out := make([]MemoryMatch, 0)
		for _, hit := range hits {
			entry, ok := unpackMemory(hit.Memory, scope, q.Kind)
			if !ok {
				continue
			}
			hit.Memory = entry
			hit.Rank = len(out) + 1
			out = append(out, hit)
			if limit > 0 && len(out) == limit {
				return out, nil
			}
		}
		// A caller can receive fewer matches if an external vector engine
		// reaches its top-k ceiling; hidden entries are never returned.
		if len(hits) < window || window >= max(limit, 1024) {
			return out, nil
		}
		window = min(window*2, max(limit, 1024))
	}
}

func (m *accessMemory) Recent(ctx context.Context, kind string, limit int) ([]MemoryEntry, error) {
	store, scope, err := m.forOperation(ctx)
	if err != nil {
		return nil, err
	}
	if limit == 0 {
		return []MemoryEntry{}, nil
	}
	if local, ok := store.(*LocalMemory); ok {
		rows, err := local.recent(ctx, kind, limit, func(e MemoryEntry) bool { return ownedMemory(e, scope, kind) })
		for i := range rows {
			rows[i], _ = unpackMemory(rows[i], scope, kind)
		}
		return rows, err
	}
	if scanner, ok := store.(MemoryScanner); ok {
		out := make([]MemoryEntry, 0)
		err := scanner.ScanMemory(ctx, func(e MemoryEntry) error {
			if owned, ok := unpackMemory(e, scope, kind); ok {
				out = append(out, owned)
			}
			return ctx.Err()
		})
		if err != nil {
			return nil, err
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i].Timestamp.After(out[j].Timestamp) })
		if limit > 0 && len(out) > limit {
			out = out[:limit]
		}
		return out, nil
	}
	window := max(1, limit)
	for {
		rows, err := store.Recent(ctx, kind, window)
		if err != nil {
			return nil, err
		}
		out := make([]MemoryEntry, 0)
		for _, e := range rows {
			if owned, ok := unpackMemory(e, scope, kind); ok {
				out = append(out, owned)
			}
			if limit > 0 && len(out) == limit {
				return out, nil
			}
		}
		if len(rows) < window || window >= max(limit, 1024) {
			return out, nil
		}
		window = min(window*2, max(limit, 1024))
	}
}

func (m *accessMemory) Delete(ctx context.Context, kind, id string) (bool, error) {
	store, scope, err := m.forOperation(ctx)
	if err != nil {
		return false, err
	}
	if (kind != "text" && kind != "tool") || id == "" {
		return false, errors.New("memory kind and ID required")
	}
	physical := scopedMemoryID(scope, kind, id)
	m.mutations.Lock()
	defer m.mutations.Unlock()
	var verified bool
	if lookup, ok := store.(MemoryLookup); ok {
		entry, found, err := lookup.LookupMemory(ctx, kind, physical)
		if err != nil || !found {
			return false, err
		}
		verified = ownedMemory(entry, scope, kind)
	} else if scanner, ok := store.(MemoryScanner); ok {
		err := scanner.ScanMemory(ctx, func(e MemoryEntry) error {
			if e.ID == physical {
				verified = ownedMemory(e, scope, kind)
			}
			return ctx.Err()
		})
		if err != nil {
			return false, err
		}
	} else {
		// A recent page can prove the presence and ownership of a particular
		// entry. Absence from such a page cannot prove that the ID is absent.
		rows, err := store.Recent(ctx, kind, 1024)
		if err != nil {
			return false, err
		}
		found := false
		for _, e := range rows {
			if e.ID == physical {
				found = true
				verified = ownedMemory(e, scope, kind)
				break
			}
		}
		if !found {
			return false, errScopedMemoryIncomplete
		}
	}
	if !verified {
		return false, nil
	}
	return store.Delete(ctx, kind, physical)
}

func (m *accessMemory) Clear(ctx context.Context, tool string, before time.Time) (int, error) {
	store, scope, err := m.forOperation(ctx)
	if err != nil {
		return 0, err
	}
	scan, ok := store.(MemoryScanner)
	if !ok {
		return 0, errScopedMemoryIncomplete
	}
	m.mutations.Lock()
	defer m.mutations.Unlock()
	type item struct{ kind, id string }
	var selected []item
	err = scan.ScanMemory(ctx, func(e MemoryEntry) error {
		if e.Kind != "text" && e.Kind != "tool" {
			return nil
		}
		if ownedMemory(e, scope, e.Kind) && (tool == "" || e.ToolName == tool) &&
			(before.IsZero() || (!e.Timestamp.IsZero() && e.Timestamp.Before(before))) {
			selected = append(selected, item{e.Kind, e.ID})
		}
		return ctx.Err()
	})
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, row := range selected {
		ok, err := store.Delete(ctx, row.kind, row.id)
		if err != nil {
			return deleted, err
		}
		if ok {
			deleted++
		}
	}
	return deleted, nil
}

// ScanMemory and LookupMemory expose complete snapshots from the in-process
// backend without handing out mutable maps from its internal storage.
func (m *LocalMemory) ScanMemory(ctx context.Context, fn func(MemoryEntry) error) error {
	for _, kind := range []string{"text", "tool"} {
		rows, err := m.Recent(ctx, kind, -1)
		if err != nil {
			return err
		}
		for _, e := range rows {
			if err := fn(e); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}
func (m *LocalMemory) LookupMemory(ctx context.Context, kind, id string) (MemoryEntry, bool, error) {
	if err := ctx.Err(); err != nil {
		return MemoryEntry{}, false, err
	}
	m.mu.RLock()
	i := slices.IndexFunc(m.byKind[kind], func(e MemoryEntry) bool { return e.ID == id })
	if i < 0 {
		m.mu.RUnlock()
		return MemoryEntry{}, false, nil
	}
	e := m.byKind[kind][i]
	m.mu.RUnlock()
	// LocalMemory owns immutable entry maps. Return an independent copy.
	raw, err := json.Marshal(e)
	if err != nil {
		return MemoryEntry{}, false, err
	}
	var copy MemoryEntry
	if err = decodeMemoryJSON(raw, &copy); err != nil {
		return MemoryEntry{}, false, err
	}
	return copy, true, nil
}
