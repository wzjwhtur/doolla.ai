package doolla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"doolla.ai/sdk/access"
)

func memoryAccessFixture(t *testing.T) (*DataAccess, *access.Store) {
	t.Helper()
	store, err := access.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewDataAccess(store, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	return a, store
}

func memoryActor(t *testing.T, tenant, id string, groups ...string) User {
	t.Helper()
	u, err := AccessUser(access.Principal{Tenant: tenant, ID: id, Groups: groups})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func memoryTurn(ctx context.Context, u User, store MemoryStore) context.Context {
	return context.WithValue(ctx, turnKey{}, Turn{User: u, Memory: store})
}

func TestGovernedMemoryIsolationAndMutation(t *testing.T) {
	a, _ := memoryAccessFixture(t)
	ctx := t.Context()
	raw := NewLocalMemory(100)
	guard := a.Memory(raw)
	alex := memoryActor(t, "tenant-a", "alex", "analyst")
	aCtx := memoryTurn(ctx, alex, guard)
	bCtx := memoryTurn(ctx, memoryActor(t, "tenant-b", "alex", "analyst"), guard)
	cCtx := memoryTurn(ctx, memoryActor(t, "tenant-a", "chen", "analyst"), guard)
	base := time.Now().UTC().Truncate(time.Second)
	metadata := map[string]any{"label": "preserve", scopeMarker: "spoofed", entryMarker: "spoofed"}
	for _, record := range []struct {
		store MemoryStore
		ctx   context.Context
		e     MemoryEntry
	}{
		{raw, ctx, MemoryEntry{ID: "legacy", Kind: "text", Content: "sales", Timestamp: base}},
		{guard, bCtx, MemoryEntry{ID: "shared", Kind: "text", Content: "sales", Timestamp: base.Add(time.Hour)}},
		{guard, cCtx, MemoryEntry{ID: "other", Kind: "text", Content: "sales", Timestamp: base.Add(time.Hour)}},
		{guard, aCtx, MemoryEntry{ID: "shared", Kind: "text", Content: "sales summary", Timestamp: base, Metadata: metadata}},
		{guard, aCtx, MemoryEntry{ID: "newer", Kind: "text", Content: "yesterday", Timestamp: base.Add(time.Minute)}},
		{guard, aCtx, MemoryEntry{ID: "shared", Kind: "tool", ToolName: "run_sql", Question: "sales", Args: map[string]any{"sql": "select 1"}, Success: true, Timestamp: base}},
	} {
		if err := record.store.Save(record.ctx, record.e); err != nil {
			t.Fatal(err)
		}
	}
	if metadata[scopeMarker] != "spoofed" || metadata[entryMarker] != "spoofed" {
		t.Fatal("save changed the caller's metadata")
	}
	hits, err := guard.Search(aCtx, MemoryQuery{Kind: "text", Text: "sales", Limit: 1})
	if err != nil || len(hits) != 1 || hits[0].Rank != 1 || hits[0].Memory.ID != "shared" ||
		hits[0].Memory.Content != "sales summary" || !maps.Equal(hits[0].Memory.Metadata, map[string]any{"label": "preserve"}) {
		t.Fatalf("scoped top-1: %#v, %v", hits, err)
	}
	recent, err := guard.Recent(aCtx, "text", 1)
	if err != nil || len(recent) != 1 || recent[0].ID != "newer" {
		t.Fatalf("scoped most recent: %#v, %v", recent, err)
	}
	// A backend entry copying real markers under a different ID is unowned.
	_, sc, err := a.bind(alex)
	if err != nil {
		t.Fatal(err)
	}
	forged := MemoryEntry{Kind: "text", ID: "forged", Content: "sales", Metadata: map[string]any{scopeMarker: sc.key, entryMarker: "legacy"}}
	if err := raw.Save(ctx, forged); err != nil {
		t.Fatal(err)
	}
	spoofedPhysical := scopedMemoryID(sc.key, "text", "taken")
	if err := raw.Save(ctx, MemoryEntry{Kind: "text", ID: spoofedPhysical, Content: "untouched"}); err != nil {
		t.Fatal(err)
	}
	if err := guard.Save(aCtx, MemoryEntry{Kind: "text", ID: "taken", Content: "replace"}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("overwrote unowned physical ID: %v", err)
	}
	for _, id := range []string{"other", "forged", "legacy", "taken"} {
		if ok, err := guard.Delete(aCtx, "text", id); err != nil || ok {
			t.Fatalf("delete %q: %t %v", id, ok, err)
		}
	}
	if n, err := guard.Clear(aCtx, "run_sql", base.Add(time.Second)); err != nil || n != 1 {
		t.Fatalf("tool purge: %d %v", n, err)
	}
	if n, err := guard.Clear(aCtx, "", base.Add(time.Second)); err != nil || n != 1 {
		t.Fatalf("before purge: %d %v", n, err)
	}
	if ok, err := guard.Delete(aCtx, "text", "newer"); !ok || err != nil {
		t.Fatalf("owned delete: %t %v", ok, err)
	}
	if n, err := guard.Clear(aCtx, "", time.Time{}); n != 0 || err != nil {
		t.Fatalf("unowned entries purged: %d %v", n, err)
	}
	for _, test := range []struct {
		ctx context.Context
		id  string
	}{{bCtx, "shared"}, {cCtx, "other"}} {
		rows, err := guard.Recent(test.ctx, "text", 10)
		if err != nil || len(rows) != 1 || rows[0].ID != test.id {
			t.Fatalf("other actor's entry lost: %#v %v", rows, err)
		}
	}
	rows, err := raw.Recent(ctx, "text", -1)
	if err != nil || len(rows) != 5 {
		t.Fatalf("physical inventory after clear: %#v %v", rows, err)
	}
}

func TestGovernedMemoryRebindAndTools(t *testing.T) {
	a, snapshotStore := memoryAccessFixture(t)
	raw := NewLocalMemory(64)
	guard := a.Memory(raw)
	if a.Memory(guard) != guard || a.Memory(nil) != nil {
		t.Fatal("wrapping must be idempotent and nil-safe")
	}
	ctx := t.Context()
	alex := memoryActor(t, "one", "alex", "staff")
	oldBound, err := a.BindUser(alex)
	if err != nil {
		t.Fatal(err)
	}
	write := func(store MemoryStore, ctx context.Context, actor User, content string) error {
		for _, reg := range MemoryTools(store) {
			if reg.Tool.Spec().Name == "save_text_memory" {
				_, err := reg.Tool.Run(ctx, actor, []byte(fmt.Sprintf(`{"content":%q}`, content)))
				return err
			}
		}
		return errors.New("missing tool registration")
	}
	if err := write(guard, ctx, alex, "direct SDK"); err != nil {
		t.Fatal(err)
	}
	turn := memoryTurn(ctx, oldBound, guard)
	if err := write(raw, turn, oldBound, "old registration"); err != nil {
		t.Fatal(err)
	}
	other := memoryActor(t, "two", "alex", "staff")
	if err := write(raw, turn, other, "mismatched issuer"); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("mismatched turn: %v", err)
	}
	if err := write(guard, ctx, User{ID: "arbitrary"}, "outside turn"); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("unverified tool call: %v", err)
	}
	rows, err := guard.Recent(turn, "text", 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("direct and old registration: %#v %v", rows, err)
	}
	for _, changed := range []User{other, memoryActor(t, "one", "alex", "operator")} {
		rows, err := guard.Recent(memoryTurn(ctx, changed, guard), "text", 10)
		if err != nil || len(rows) != 0 {
			t.Fatalf("identity change exposed entry: %#v %v", rows, err)
		}
	}
	if _, err := snapshotStore.Publish(0, access.Policy{}, "security-admin"); err != nil {
		t.Fatal(err)
	}
	// Reusing a previously bound SDK identity in a fresh call must refresh its version.
	if err := write(guard, ctx, oldBound, "new policy"); err != nil {
		t.Fatal(err)
	}
	fresh := memoryTurn(ctx, alex, guard)
	rows, err = guard.Recent(fresh, "text", 10)
	if err != nil || len(rows) != 1 || rows[0].Content != "new policy" {
		t.Fatalf("policy version reused old memories: %#v %v", rows, err)
	}
	if n, err := guard.Clear(fresh, "", time.Time{}); err != nil || n != 1 {
		t.Fatalf("clear touched previous policy: %d %v", n, err)
	}
	if _, err := guard.Recent(ctx, "text", 1); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("unbound memory read: %v", err)
	}
}

type unscannableAccessMemory struct{ MemoryStore }
type failingAccessMemoryScan struct{ *LocalMemory }

func (s failingAccessMemoryScan) ScanMemory(ctx context.Context, visit func(MemoryEntry) error) error {
	rows, err := s.Recent(ctx, "text", 1)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := visit(row); err != nil {
			return err
		}
	}
	return errors.New("final page is unavailable")
}

func TestGovernedMemoryPartialEnumeration(t *testing.T) {
	a, _ := memoryAccessFixture(t)
	local := NewLocalMemory(1024)
	actor := memoryActor(t, "one", "alex")
	other := memoryActor(t, "other", "alex")
	ctx := t.Context()
	fallback := a.Memory(unscannableAccessMemory{local})
	myCtx := memoryTurn(ctx, actor, fallback)
	for i := range 75 {
		u := other
		entry := MemoryEntry{Kind: "text", ID: fmt.Sprint(i), Content: "full match", Timestamp: time.Unix(int64(150-i), 0)}
		if i == 74 {
			u = actor
			entry.Content = "full"
		}
		if err := fallback.Save(memoryTurn(ctx, u, fallback), entry); err != nil {
			t.Fatal(err)
		}
	}
	hits, err := fallback.Search(myCtx, MemoryQuery{Kind: "text", Text: "full match", Limit: 1})
	if err != nil || len(hits) != 1 || hits[0].Memory.ID != "74" || hits[0].Rank != 1 {
		t.Fatalf("backfilled rank: %#v %v", hits, err)
	}
	rows, err := fallback.Recent(myCtx, "text", 1)
	if err != nil || len(rows) != 1 || rows[0].ID != "74" {
		t.Fatalf("backfilled recent: %#v %v", rows, err)
	}
	if n, err := fallback.Clear(myCtx, "", time.Time{}); n != 0 || !errors.Is(err, errScopedMemoryIncomplete) {
		t.Fatalf("incomplete purge: %d %v", n, err)
	}
	broken := a.Memory(failingAccessMemoryScan{local})
	if n, err := broken.Clear(memoryTurn(ctx, other, broken), "", time.Time{}); n != 0 || err == nil || !strings.Contains(err.Error(), "final page") {
		t.Fatalf("partial scan mutated data: %d %v", n, err)
	}
	if ok, err := fallback.Delete(myCtx, "text", "absent"); ok || !errors.Is(err, errScopedMemoryIncomplete) {
		t.Fatalf("unverified deletion: %t %v", ok, err)
	}
	if ok, err := fallback.Delete(myCtx, "text", "74"); !ok || err != nil {
		t.Fatalf("verified deletion: %t %v", ok, err)
	}
	inventory, err := local.Recent(ctx, "text", -1)
	if err != nil || len(inventory) != 74 {
		t.Fatalf("unexpected physical inventory: %d %v", len(inventory), err)
	}
}

func TestGovernedMemoryTenantRoutingAndConcurrentWriters(t *testing.T) {
	a, _ := memoryAccessFixture(t)
	one, two := NewLocalMemory(64), NewLocalMemory(64)
	partitioned, err := NewTenantMemoryStore(map[string]MemoryStore{"one": one, "two": two})
	if err != nil {
		t.Fatal(err)
	}
	guard := a.Memory(partitioned)
	ctx := t.Context()
	var wg sync.WaitGroup
	for _, tenant := range []string{"one", "two"} {
		for _, id := range []string{"alex", "jo"} {
			u := memoryActor(t, tenant, id)
			wg.Go(func() {
				turn := memoryTurn(ctx, u, guard)
				e := MemoryEntry{Kind: "text", ID: "shared", Content: tenant + "/" + id}
				for range 4 {
					if err := guard.Save(turn, e); err != nil {
						t.Errorf("save: %v", err)
						return
					}
				}
				rows, err := guard.Recent(turn, "text", 2)
				if err != nil || len(rows) != 1 || rows[0].Content != e.Content {
					t.Errorf("shared actor read: %#v %v", rows, err)
				}
			})
		}
	}
	wg.Wait()
	for tenant, store := range map[string]MemoryStore{"one": one, "two": two} {
		rows, err := store.Recent(ctx, "text", 10)
		if err != nil || len(rows) != 2 || !strings.HasPrefix(rows[0].Content, tenant+"/") || !strings.HasPrefix(rows[1].Content, tenant+"/") {
			t.Errorf("tenant partition %q: %#v %v", tenant, rows, err)
		}
	}
}

func TestGovernedMemoryRegisteredWithoutAgentStore(t *testing.T) {
	a, _ := memoryAccessFixture(t)
	ctx := t.Context()
	raw := NewLocalMemory(16)
	unmarked := MemoryEntry{ID: "old", Kind: "tool", ToolName: "run_sql", Question: "sales", Args: map[string]any{"sql": "old SQL"}, Success: true}
	if err := raw.Save(ctx, unmarked); err != nil {
		t.Fatal(err)
	}
	sqlTool := Registration{Tool: SQLTool{Runner: a}}
	registrations := MemoryTools(raw)
	admin := memoryActor(t, "one", "alex", "admin")
	args := `{"question":"sales","tool_name":"run_sql","args":{"sql":"select 10"}}`
	save := ToolCall{ID: "save", Type: "function", Function: FunctionCall{Name: "save_question_tool_args", Arguments: args}}
	find := ToolCall{ID: "find", Type: "function", Function: FunctionCall{Name: "search_saved_correct_tool_uses", Arguments: `{"question":"sales","limit":10,"similarity_threshold":0}`}}
	search := func(reg *ToolRegistry, u User) []MemoryMatch {
		res, err := reg.Execute(ctx, u, find)
		if err != nil {
			t.Fatal(err)
		}
		var m []MemoryMatch
		if err := json.Unmarshal([]byte(res.Content), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	model := &MockModel{Replies: []Message{{ToolCalls: []ToolCall{save}}, {Content: "saved"}}}
	agent, err := NewAgent(model, "", append(registrations, sqlTool)...)
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.Chat(ctx, admin, "one", "store the known example", func(Component) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if agent.config.Memory != nil {
		t.Fatal("registration enabled unsolicited prompt memory recall")
	}
	for _, order := range []bool{false, true} {
		reg := new(ToolRegistry)
		first, second := registrations, []Registration{sqlTool}
		if order {
			first, second = second, first
		}
		if err := reg.Register(first...); err != nil {
			t.Fatal(err)
		}
		if err := reg.Register(second...); err != nil {
			t.Fatal(err)
		}
		hits := search(reg, admin)
		if len(hits) != 1 || hits[0].Memory.Args["sql"] != "select 10" {
			t.Fatalf("captured backend exposed legacy or lost Agent save: %#v", hits)
		}
		other := memoryActor(t, "two", "alex", "admin")
		if hits := search(reg, other); len(hits) != 0 {
			t.Fatalf("standalone registry exposed SQL: %#v", hits)
		}
		if err := reg.Register(Registration{Tool: SQLTool{Name: "raw"}}); err == nil {
			t.Fatal("late unrestricted SQL tool added")
		}
		if _, ok := reg.GetTool("raw"); ok {
			t.Fatal("partially applied rejected change")
		}
	}
	if _, err := agent.registry.Execute(ctx, User{ID: "unverified", Groups: []string{"admin"}}, save); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("no identity on direct registry: %v", err)
	}
}
