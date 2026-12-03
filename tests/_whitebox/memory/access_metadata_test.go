package memory

import (
	"context"
	"encoding/json"
	"maps"
	"testing"
	"time"

	doolla "doolla.ai/sdk"
	"doolla.ai/sdk/access"
)

// Text and tool memories use different physical layouts in the vector backends.
// Each reader must recover the scope and logical ID placed in user metadata.
func TestGovernedMemoryMetadataLayouts(t *testing.T) {
	for _, kind := range []string{"text", "tool"} {
		for _, format := range []string{"object", "json", "legacy-columns", "marqo"} {
			t.Run(kind+"/"+format, func(t *testing.T) {
				original := map[string]any{"doolla_memory_scope": "bound-scope", "doolla_memory_entry": "logical", "label": "keep"}
				e := entry{ID: "physical", Kind: kind, Timestamp: time.Now().UTC(), Metadata: maps.Clone(original), Success: true}
				if kind == "text" {
					e.Content = "knowledge"
				} else {
					e.ToolName = "run_sql"
					e.Question = "question"
				}
				var doc fields
				var err error
				if format == "legacy-columns" {
					doc, err = packedToolDocument(e)
				} else {
					doc, err = document(e, format != "object")
				}
				if err != nil {
					t.Fatal(err)
				}
				if format == "marqo" {
					doc["metadata"] = doc["metadata_json"]
					delete(doc, "metadata_json")
				}
				if !maps.Equal(e.Metadata, original) {
					t.Fatalf("encoder changed caller metadata: %v", e.Metadata)
				}
				record, err := readDocument(e.ID, doc)
				if err != nil || record.Kind != kind || record.Content != e.Content || record.Question != e.Question {
					t.Fatalf("roundtrip: %#v %v", record, err)
				}
				for k, want := range original {
					if record.Metadata[k] != want {
						t.Errorf("lost %q = %v, got %v", k, want, record.Metadata)
					}
				}
			})
		}
	}
}

// Open a real on-disk FAISS index twice and use the public SDK tool entry points.
func TestGovernedMemoryFAISSRestart(t *testing.T) {
	ctx := t.Context()
	policies, err := access.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	admission, err := doolla.NewDataAccess(policies, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	config := Config{Provider: "faiss", Directory: t.TempDir(), Dimension: 12}
	open := func() doolla.MemoryStore {
		raw, err := Open(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		return admission.Memory(raw)
	}
	user := func(tenant string) doolla.User {
		u, err := doolla.AccessUser(access.Principal{ID: "analyst", Tenant: tenant, Groups: []string{"analyst"}})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	tool := func(store doolla.MemoryStore, name string) doolla.Tool {
		for _, reg := range doolla.MemoryTools(store) {
			if reg.Tool.Spec().Name == name {
				return reg.Tool
			}
		}
		t.Fatalf("missing tool %s", name)
		return nil
	}
	save := tool(open(), "save_question_tool_args")
	for _, tenant := range []string{"east", "west"} {
		args, _ := json.Marshal(map[string]any{"question": "net sales", "tool_name": "run_sql", "args": map[string]any{"sql": "select '" + tenant + "'"}})
		if _, err := save.Run(ctx, user(tenant), args); err != nil {
			t.Fatal(err)
		}
	}
	retrieve := tool(open(), "search_saved_correct_tool_uses")
	read := func(ctx context.Context, tenant string) []doolla.MemoryMatch {
		response, err := retrieve.Run(ctx, user(tenant), []byte(`{"question":"net sales","limit":1,"similarity_threshold":0}`))
		if err != nil {
			t.Fatal(err)
		}
		var hits []doolla.MemoryMatch
		if err := json.Unmarshal([]byte(response.Content), &hits); err != nil {
			t.Fatal(err)
		}
		return hits
	}
	for _, tenant := range []string{"east", "west"} {
		hits := read(ctx, tenant)
		if len(hits) != 1 || hits[0].Memory.Args["sql"] != "select '"+tenant+"'" || hits[0].Memory.Metadata["doolla_memory_scope"] != nil {
			t.Fatalf("persisted recall for %s: %#v", tenant, hits)
		}
	}
	if _, err := policies.Publish(0, access.Policy{}, "owner"); err != nil {
		t.Fatal(err)
	}
	if hits := read(ctx, "east"); len(hits) != 0 {
		t.Fatalf("revoked scope retained SQL: %#v", hits)
	}
}
