package doolla

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// Keep the tool's model-facing receipt intact. Apply visibility only on the
// outbound path, before serialization to either rich/simple or the replay cache.
type turnOutput struct {
	send                    func(Component) error
	finalOnly, captureFinal bool
	audit                   *AuditConfig
	mu                      sync.Mutex
	texts                   []string
}

func (o *turnOutput) activity(c Component) error {
	if o.finalOnly {
		return nil
	}
	return o.send(c)
}

func (o *turnOutput) answer(c Component) error {
	text, isText := c.Data["content"].(string)
	if c.Type != "text" || !isText || c.Data["chat_section"] == "activity" {
		return o.activity(c)
	}
	return o.deliverText(c, text)
}

// A terminal error card also has a canonical plain-text representation.
// Keep the rich card for authorized clients and audit the same fallback text
// consumed by simple clients.
func (o *turnOutput) deliverText(c Component, text string) error {
	if o.finalOnly {
		// Build a fresh text payload: a custom workflow can attach independent
		// metadata or a different simple representation to a final text component.
		markdown, _ := c.Data["markdown"].(bool)
		c = Component{Type: "text", Data: map[string]any{"content": text, "markdown": markdown}}
	}
	if err := o.send(c); err != nil {
		return err
	}
	if o.captureFinal && text != "" {
		o.mu.Lock()
		o.texts = append(o.texts, text)
		o.mu.Unlock()
	}
	return nil
}

func (o *turnOutput) auditFinal(ctx context.Context, t Turn) {
	if !o.captureFinal {
		return
	}
	o.mu.Lock()
	content := strings.Join(o.texts, "\n")
	o.mu.Unlock()
	if content == "" {
		return
	}
	sum := sha256.Sum256([]byte(content))
	size := utf8.RuneCountInString(content)
	o.audit.emit(ctx, t, AuditEvent{Type: AuditFinalAnswer, ResponseText: &content, ResponseHash: hex.EncodeToString(sum[:]), ResponseLengthChars: &size})
}

func (t Turn) canShowMemoryArguments(m MemoryEntry) bool {
	_, hasSQL := m.Args["sql"]
	return (!strings.EqualFold(strings.TrimSpace(m.ToolName), "run_sql") && !hasSQL) || slices.Contains(t.UIFeatures, "sql_query")
}
