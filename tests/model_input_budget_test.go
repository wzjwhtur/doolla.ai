package tests

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"doolla.ai/sdk"
)

func TestInputBudgetPrunesOldToolTurnsAndKeepsHistory(t *testing.T) {
	ctx := t.Context()
	user := doolla.User{ID: "analyst"}
	history := doolla.NewMemoryConversations()
	old := []doolla.Message{
		{Role: "user", Content: "oldest question"},
		{Role: "assistant", ToolCalls: []doolla.ToolCall{{ID: "old-call", Type: "function", Function: doolla.FunctionCall{Name: "echo", Arguments: "{}"}}}},
		{Role: "tool", ToolCallID: "old-call", Content: strings.Repeat("界", 1500)},
		{Role: "assistant", Content: "oldest answer"},
		{Role: "user", Content: "recent question"},
		{Role: "assistant", Content: "recent answer"},
	}
	if err := history.Save(ctx, user, "room", old); err != nil {
		t.Fatal(err)
	}
	model := testModel(func(_ context.Context, messages []doolla.Message, _ []doolla.ToolSpec) (doolla.Message, error) {
		if len(messages) != 4 || messages[0].Content != "mandatory" || messages[1].Content != "recent question" || messages[2].Content != "recent answer" || messages[3].Content != "current question" {
			t.Fatalf("unexpected trimmed messages: %+v", messages)
		}
		return doolla.Message{Content: "answer"}, nil
	})
	agent, err := doolla.NewConfiguredAgent(model, doolla.AgentConfig{MaxInputBytes: 512, Conversations: history, PromptBuilder: func(context.Context, doolla.Turn, []doolla.ToolSpec) (string, error) { return "mandatory", nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err = agent.Chat(ctx, user, "room", "current question", func(doolla.Component) error { return nil }); err != nil {
		t.Fatal(err)
	}
	saved, err := history.Load(ctx, user, "room")
	if err != nil || len(saved) != len(old)+2 || saved[2].ToolCallID != "old-call" || saved[2].Content != old[2].Content {
		t.Fatal("stored tool history changed", err)
	}
}

func TestInputBudgetRetainsHigherRankedRecall(t *testing.T) {
	memory := &recordedTextSearch{matches: []doolla.MemoryMatch{
		{Memory: doolla.MemoryEntry{Kind: "text", Content: "keep this context"}, Score: 1},
		{Memory: doolla.MemoryEntry{Kind: "text", Content: strings.Repeat("drop this context", 400)}, Score: .8},
	}}
	model := testModel(func(_ context.Context, messages []doolla.Message, _ []doolla.ToolSpec) (doolla.Message, error) {
		if got := messages[0].Content; got != "required\n\n## Relevant Context from Memory\n\n• keep this context" {
			t.Fatalf("unexpected system prompt: %q", got)
		}
		return doolla.Message{Content: "ok"}, nil
	})
	a, err := doolla.NewConfiguredAgent(model, doolla.AgentConfig{MaxInputBytes: 300, Memory: memory, PromptBuilder: func(context.Context, doolla.Turn, []doolla.ToolSpec) (string, error) { return "required", nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Chat(t.Context(), doolla.User{ID: "u"}, "room", "hello", func(doolla.Component) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestInputBudgetRejectsMandatoryInputAfterMiddleware(t *testing.T) {
	for _, tc := range []string{"schema", "system", "tool result"} {
		t.Run(tc, func(t *testing.T) {
			large := strings.Repeat("必", 300)
			attempts := 0
			model := testModel(func(_ context.Context, _ []doolla.Message, _ []doolla.ToolSpec) (doolla.Message, error) {
				attempts++
				if tc != "tool result" || attempts != 1 {
					t.Fatal("over-budget request reached model")
				}
				return doolla.Message{ToolCalls: []doolla.ToolCall{{ID: "echo-id", Type: "function", Function: doolla.FunctionCall{Name: "echo", Arguments: "{}"}}}}, nil
			})
			cfg := doolla.AgentConfig{MaxInputBytes: 650,
				Recover: func(context.Context, doolla.Event, int) (time.Duration, bool) {
					t.Fatal("deterministic input limit retried")
					return 0, false
				},
				LLMMiddlewares: []doolla.LLMMiddleware{{BeforeRequest: func(_ context.Context, r doolla.ModelRequest) (doolla.ModelRequest, error) {
					if tc == "schema" {
						r.Tools = []doolla.ToolSpec{{Name: "echo", Description: large}}
					}
					return r, nil
				}}},
				Middleware: []doolla.Middleware{func(ctx context.Context, r doolla.ModelRequest, next func(context.Context, doolla.ModelRequest) (doolla.Message, error)) (doolla.Message, error) {
					if tc == "system" {
						r.Messages[0].Content = large
					}
					if tc == "tool result" && r.Messages[len(r.Messages)-1].Role == "tool" {
						// Evidence and a subsequent instruction both belong to the active turn.
						r.Messages[len(r.Messages)-1].Content = large
						r.Messages = append(r.Messages, doolla.Message{Role: "user", Content: "summarize"})
					}
					return next(ctx, r)
				}},
			}
			agent, err := doolla.NewConfiguredAgent(model, cfg, doolla.Registration{Tool: echoTool("echo")})
			if err != nil {
				t.Fatal(err)
			}
			err = agent.Chat(t.Context(), doolla.User{ID: "u"}, "chat", "hello", func(doolla.Component) error { return nil })
			var limit *doolla.InputBudgetError
			if !errors.As(err, &limit) || limit.LimitBytes != 650 || limit.RequiredBytes < len(large) {
				t.Fatalf("unexpected budget error: %v", err)
			}
		})
	}
}

func TestInputBudgetBilingualHTTPOutcome(t *testing.T) {
	model := &doolla.MockModel{}
	a, err := doolla.NewConfiguredAgent(model, doolla.AgentConfig{MaxInputBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(doolla.NewServer(a, nil))
	defer server.Close()
	for _, locale := range []string{"en", "zh-CN"} {
		payload := `{"message":"hello","locale":"` + locale + `"}`
		resp, err := server.Client().Post(server.URL+"/api/doolla/v2/chat_poll", "application/json", strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		want := "configured limit"
		if locale == "zh-CN" {
			want = "字节上限"
		}
		if !json.Valid(body) || !strings.Contains(string(body), want) || !strings.Contains(string(body), "model_input_limit") {
			t.Fatalf("response: %s", body)
		}
	}
	if model.CallCount() != 0 {
		t.Fatal("rejected requests were sent to the model")
	}
}

func TestInputBudgetExactByteBoundary(t *testing.T) {
	// "S", one JSON message with a three-byte Unicode character, and [] tool definitions.
	exact := 1 + len(`{"role":"user","content":"雪"}`) + 2
	for _, budget := range []int{0, exact, exact - 1} {
		model := &doolla.MockModel{Response: "ok"}
		cfg := doolla.AgentConfig{
			MaxInputBytes: budget,
			PromptBuilder: func(context.Context, doolla.Turn, []doolla.ToolSpec) (string, error) { return "S", nil },
			LLMMiddlewares: []doolla.LLMMiddleware{{BeforeRequest: func(_ context.Context, r doolla.ModelRequest) (doolla.ModelRequest, error) {
				// Normalize away the generated timestamp so the serialized input has a fixed size.
				r.Messages = []doolla.Message{{Role: "user", Content: "雪"}}
				return r, nil
			}}},
		}
		a, err := doolla.NewConfiguredAgent(model, cfg)
		if err != nil {
			t.Fatal(err)
		}
		err = a.Chat(t.Context(), doolla.User{ID: "user"}, "room", "雪", func(doolla.Component) error { return nil })
		if budget == exact-1 {
			var limit *doolla.InputBudgetError
			if !errors.As(err, &limit) || limit.RequiredBytes != exact || model.CallCount() != 0 {
				t.Fatalf("below boundary: bytes=%d, err=%v, calls=%d", budget, err, model.CallCount())
			}
		} else if err != nil || model.CallCount() != 1 {
			t.Fatalf("allowed: bytes=%d, err=%v, calls=%d", budget, err, model.CallCount())
		}
	}
}
