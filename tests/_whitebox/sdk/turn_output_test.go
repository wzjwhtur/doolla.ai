package doolla

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Exercise the published bytes, including the independent simple payload, on
// three real loopback transports. Each request is replayed with its original ID.
func TestFinalAnswerOnlyTransports(t *testing.T) {
	db, err := OpenWritableSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const statement = "SELECT 'engineering' AS schema_marker"
	model := replyFunc(func(_ context.Context, messages []Message, _ []ToolSpec) (Message, error) {
		last := messages[len(messages)-1]
		if last.Role == "tool" {
			if !strings.Contains(last.Content, "engineering") {
				return Message{}, fmt.Errorf("model lost query evidence")
			}
			return Message{Content: "Finished"}, nil
		}
		return Message{Content: "Preparing query", ToolCalls: []ToolCall{wireCall("read", "run_sql", fmt.Sprintf(`{"sql":%q}`, statement))}}, nil
	})
	var finals []AuditEvent
	a, err := NewConfiguredAgent(model, AgentConfig{
		UIFeatures: map[string][]string{"intermediate_results": {"analyst", "operator"}, "sql_query": {"analyst"}, "tool_arguments": {"operator", "viewer"}},
		Audit: &AuditConfig{IncludeFullAIResponses: true, Sink: func(_ context.Context, e AuditEvent) error {
			if e.Type == AuditFinalAnswer {
				finals = append(finals, e)
			}
			return nil
		}},
	}, Registration{Tool: SQLTool{DB: db, DisableArtifacts: true}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(NewServer(a, func(http.ResponseWriter, *http.Request) (User, error) {
		return User{ID: "viewer", Groups: []string{"viewer"}}, nil
	}))
	defer server.Close()

	for _, mode := range []string{"poll", "sse", "websocket"} {
		t.Run(mode, func(t *testing.T) {
			request := fmt.Sprintf(`{"message":"report","conversation_id":"report","request_id":%q,"metadata":{"intermediate_results":true,"answer_deltas":true}}`, mode)
			for range 2 {
				raw := readOutputWire(t, server, mode, request)
				if !strings.Contains(raw, `"text":"Finished"`) || !strings.Contains(raw, `"content":"Finished"`) || !strings.Contains(raw, `"type":"turn_outcome"`) {
					t.Fatalf("missing final answer or outcome: %s", raw)
				}
				for _, s := range []string{"engineering", "schema_marker", "Preparing query", "status_card", "dataframe", "sql_statement", "task_tracker", "answer_delta"} {
					if strings.Contains(raw, s) {
						t.Fatalf("unexpected intermediate payload %q on %s", s, mode)
					}
				}
			}
			finalsForRequest := 0
			for _, e := range finals {
				if e.RequestID == mode && e.ConversationID == "report" && e.UserID == "viewer" && e.ResponseText != nil && *e.ResponseText == "Finished" {
					finalsForRequest++
				}
			}
			if finalsForRequest != 1 {
				t.Fatalf("audited %d final answers after replay", finalsForRequest)
			}
		})
	}
	for _, group := range []string{"analyst", "operator"} {
		var raw strings.Builder
		err := a.Chat(t.Context(), User{ID: group, Groups: []string{group}}, "report", "report", func(c Component) error { b, err := json.Marshal(c); raw.Write(b); return err })
		if err != nil || !strings.Contains(raw.String(), "dataframe") || !strings.Contains(raw.String(), "engineering") || strings.Contains(raw.String(), statement) != (group == "analyst") {
			t.Fatalf("unexpected authorized output for %s: %s, %v", group, raw.String(), err)
		}
	}
}

func readOutputWire(t *testing.T, s *httptest.Server, mode, request string) string {
	t.Helper()
	path := "/api/doolla/v2/chat_" + mode
	if mode != "websocket" {
		res, err := s.Client().Post(s.URL+path, "application/json", strings.NewReader(request))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("read HTTP %d: %v", res.StatusCode, err)
		}
		return string(raw)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(s.URL, "http")+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if err := ws.Write(ctx, websocket.MessageText, []byte(request)); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for {
		_, raw, err := ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(raw)
		if strings.Contains(string(raw), `"type":"completion"`) {
			return out.String()
		}
	}
}

func TestAuditsVerifiedAndWorkflowAnswers(t *testing.T) {
	const statement = "SELECT COUNT(*) AS total FROM orders"
	db, err := OpenWritableSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE orders(id INTEGER); INSERT INTO orders VALUES (1),(2)"); err != nil {
		t.Fatal(err)
	}
	store := NewLocalMemory(8)
	if err := store.Save(t.Context(), MemoryEntry{ID: "item", Kind: "text", Content: "质检代码是蓝色"}); err != nil {
		t.Fatal(err)
	}
	model := &MockModel{Replies: []Message{{ToolCalls: []ToolCall{wireCall("count", "run_sql", fmt.Sprintf(`{"sql":%q}`, statement))}}}}
	var finals []AuditEvent
	a, err := NewConfiguredAgent(model, AgentConfig{VerifyToolAnswers: true, DirectSQLResult: true, DirectTextRecall: true, Memory: store, UIFeatures: map[string][]string{"intermediate_results": {"analyst"}},
		Audit: &AuditConfig{IncludeFullAIResponses: true, Sink: func(_ context.Context, e AuditEvent) error {
			if e.Type == AuditFinalAnswer {
				finals = append(finals, e)
			}
			return nil
		}},
	}, append(MemoryTools(store), Registration{Tool: SQLTool{DB: db, DisableArtifacts: true}})...)
	if err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct{ question, expected string }{{"Please only run this read-only SQL: " + statement + "; Please return the actual result.", "2"}, {"记住的质检代码是什么？", "质检代码是蓝色"}} {
		var texts []string
		err := a.Chat(t.Context(), User{ID: "viewer", Groups: []string{"user"}}, "room", tc.question, func(c Component) error {
			if c.Type == "text" {
				texts = append(texts, c.Data["content"].(string))
			}
			return nil
		})
		if err != nil || len(texts) != 1 || !strings.Contains(texts[0], tc.expected) || len(finals) != i+1 {
			t.Fatalf("question=%q text=%q audit=%v err=%v", tc.question, texts, finals, err)
		}
		sum := sha256.Sum256([]byte(texts[0]))
		e := finals[i]
		if e.ResponseText == nil || *e.ResponseText != texts[0] || e.ResponseHash != hex.EncodeToString(sum[:]) || e.ModelName != "" || e.ResponseLengthTokens != nil {
			t.Fatalf("final audit mismatch: %+v", e)
		}
	}
	if model.CallCount() != 1 {
		t.Fatalf("expected direct answer paths, model calls=%d", model.CallCount())
	}
	a.config.Workflow = func(_ context.Context, _ Turn, _ string, emit func(Component) error) (bool, error) {
		for _, c := range []Component{{Type: "card", Data: map[string]any{"content": "tool detail"}}, {Type: "text", Data: map[string]any{"content": "preamble", "chat_section": "activity"}}, {Type: "text", Data: map[string]any{"content": "first", "private": "field"}, Simple: map[string]any{"text": "other text"}}, textComponent("second")} {
			if err := emit(c); err != nil {
				return true, err
			}
		}
		return true, nil
	}
	var texts []string
	err = a.Chat(t.Context(), User{ID: "viewer"}, "workflow", "hello", func(c Component) error {
		if c.Type != "text" || c.Data["private"] != nil || c.Simple != nil {
			t.Fatalf("unfiltered component: %+v", c)
		}
		texts = append(texts, c.Data["content"].(string))
		return nil
	})
	if err != nil || !slices.Equal(texts, []string{"first", "second"}) || len(finals) != 3 || *finals[2].ResponseText != "first\nsecond" {
		t.Fatalf("texts=%q audit=%v err=%v", texts, finals, err)
	}
}

func TestFinalAnswerOnlySQLConfirmation(t *testing.T) {
	db, err := OpenWritableSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := NewLocalMemory(4)
	var finals []string
	cfg := AgentConfig{
		Memory: store, ConfirmSQLMemory: true,
		UIFeatures: map[string][]string{"intermediate_results": {"analyst"}},
		Audit: &AuditConfig{IncludeFullAIResponses: true, Sink: func(_ context.Context, e AuditEvent) error {
			if e.Type == AuditFinalAnswer {
				finals = append(finals, *e.ResponseText)
			}
			return nil
		}},
	}
	model := &MockModel{Replies: []Message{
		{ToolCalls: []ToolCall{wireCall("read", "run_sql", `{"sql":"SELECT 42 AS verified"}`)}},
		{Content: "Done"},
	}}
	tools := append(MemoryTools(store), Registration{Tool: SQLTool{DB: db, DisableArtifacts: true}})
	a, err := NewConfiguredAgent(model, cfg, tools...)
	if err != nil {
		t.Fatal(err)
	}
	user := User{ID: "approver", Groups: []string{"admin"}}
	var action string
	err = a.Chat(t.Context(), user, "room", "count", func(c Component) error {
		switch c.Type {
		case "card":
			raw, err := json.Marshal(c)
			if err != nil || strings.Contains(string(raw), "SELECT") || strings.Contains(string(raw), "verified") {
				t.Fatalf("unexpected confirmation card %s, err=%v", raw, err)
			}
			action = c.Data["actions"].([]map[string]string)[0]["action"]
		case "text":
		default:
			t.Fatalf("unexpected %s", c.Type)
		}
		return nil
	})
	if err != nil || !strings.HasPrefix(action, "/confirm-sql ") {
		t.Fatalf("action=%q err=%v", action, err)
	}
	var ack string
	err = a.Chat(t.Context(), user, "room", action, func(c Component) error {
		if c.Type != "text" {
			t.Fatalf("unexpected component %s", c.Type)
		}
		ack = c.Data["content"].(string)
		return nil
	})
	entries, readErr := store.Recent(t.Context(), "tool", 10)
	if err != nil || readErr != nil || len(entries) != 1 || entries[0].Args["sql"] != "SELECT 42 AS verified" || ack == "" || !slices.Equal(finals, []string{"Done", ack}) {
		t.Fatalf("ack=%q finals=%q entries=%v err=%v readErr=%v", ack, finals, entries, err, readErr)
	}
}

// The HTTP transport itself produces these terminal frames after the agent
// returns. Its fallback must use the turn's original visibility and audit sink.
func TestHTTPFallbackFinalAnswerAndReplay(t *testing.T) {
	for _, tc := range []struct {
		name, role, code, contains string
	}{
		{"budget", "viewer", "model_input_limit", "configured limit"},
		{"tool limit", "viewer", "tool_iteration_limit", "tool rounds"},
		{"workflow failure", "viewer", "processing_error", "could not be completed"},
		{"rich error card", "analyst", "processing_error", "could not be completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := AgentConfig{UIFeatures: map[string][]string{"intermediate_results": {"analyst"}}}
			var models, finals []AuditEvent
			cfg.Audit = &AuditConfig{IncludeFullAIResponses: true, Sink: func(_ context.Context, e AuditEvent) error {
				switch e.Type {
				case AuditAIResponse:
					models = append(models, e)
				case AuditFinalAnswer:
					finals = append(finals, e)
				}
				return nil
			}}
			m := &MockModel{}
			switch tc.name {
			case "budget":
				cfg.MaxInputBytes = 1
			case "tool limit":
				cfg.MaxToolIterations = 1
				m.Replies = []Message{{ToolCalls: []ToolCall{wireCall("call", "absent", "{}")}}}
			default:
				cfg.Workflow = func(_ context.Context, _ Turn, _ string, emit func(Component) error) (bool, error) {
					if err := emit(textComponent("Earlier reply segment.")); err != nil {
						return true, err
					}
					return true, fmt.Errorf("internal diagnostic")
				}
			}
			a, err := NewConfiguredAgent(m, cfg)
			if err != nil {
				t.Fatal(err)
			}
			s := httptest.NewServer(NewServer(a, func(http.ResponseWriter, *http.Request) (User, error) {
				return User{ID: "u", Groups: []string{tc.role}}, nil
			}))
			defer s.Close()
			request := `{"message":"hello","conversation_id":"c","request_id":"req","locale":"en"}`
			first := readOutputWire(t, s, "poll", request)
			if replay := readOutputWire(t, s, "poll", request); replay != first {
				t.Fatal("replayed payload changed")
			}
			var poll struct{ Chunks []Chunk }
			if err := json.Unmarshal([]byte(first), &poll); err != nil {
				t.Fatal(err)
			}
			var texts []string
			for _, chunk := range poll.Chunks {
				typ := chunk.Rich["type"]
				data := chunk.Rich["data"].(map[string]any)
				switch typ {
				case "text":
					if chunk.Simple["text"] != data["content"] {
						t.Fatalf("inconsistent fallback representations: %+v", chunk)
					}
					texts = append(texts, data["content"].(string))
				case "turn_outcome":
					if data["status"] != "failed" || data["code"] != tc.code {
						t.Fatalf("unexpected outcome: %+v", data)
					}
				case "status_card":
					if tc.role == "viewer" {
						t.Fatal("internal card shown to final-only role")
					}
					texts = append(texts, chunk.Simple["text"].(string))
				default:
					if tc.role == "viewer" {
						t.Fatalf("unexpected component %s", typ)
					}
				}
			}
			if len(poll.Chunks) == 0 || poll.Chunks[len(poll.Chunks)-1].Rich["type"] != "turn_outcome" || strings.Contains(first, "internal diagnostic") {
				t.Fatal(first)
			}
			if len(texts) == 0 || !strings.Contains(texts[len(texts)-1], tc.contains) {
				t.Fatalf("missing fallback, texts=%q", texts)
			}
			if tc.code == "processing_error" && (len(texts) != 2 || texts[0] != "Earlier reply segment.") {
				t.Fatalf("lost preceding workflow text: %q", texts)
			}
			if len(finals) != 1 || finals[0].RequestID != "req" || finals[0].ConversationID != "c" || finals[0].ResponseText == nil || *finals[0].ResponseText != strings.Join(texts, "\n") {
				t.Fatalf("finals=%+v texts=%q", finals, texts)
			}
			if len(models) != int(m.CallCount()) {
				t.Fatalf("fallback counted as a model response")
			}
		})
	}
}
