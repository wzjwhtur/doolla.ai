package doolla

import (
	"encoding/json"
	"fmt"
	"reflect"
)

// InputBudgetError means that sending the protected input would exceed the
// host's configured byte budget. It is safe to report the sizes to the caller.
type InputBudgetError struct {
	RequiredBytes int
	LimitBytes    int
}

func (e *InputBudgetError) Error() string {
	return fmt.Sprintf("model input requires %d bytes after trimming; configured limit is %d bytes", e.RequiredBytes, e.LimitBytes)
}

type systemPromptParts struct {
	text string
	// Byte offsets at which removing a lowest-ranked suffix of recalled memories
	// leaves the original prompt intact. The first offset precedes its heading.
	recallStarts []int
}

type modelInputBudget struct {
	limit   int
	history []Message
	prompt  systemPromptParts
}

// apply runs after model middleware. Keep all current-turn evidence, tool
// schemas and instructions. Only trim data we can identify as optional.
func (b modelInputBudget) apply(r ModelRequest) (ModelRequest, error) {
	if b.limit == 0 {
		return r, nil
	}
	tools, err := json.Marshal(r.Tools)
	if err != nil {
		return r, err
	}
	used := len(tools)
	if r.SystemPrompt != nil {
		used += len(*r.SystemPrompt)
	}
	sizes := make([]int, len(r.Messages))
	for i, m := range r.Messages {
		data, err := json.Marshal(m)
		if err != nil {
			return r, err
		}
		sizes[i] = len(data)
		used += len(data)
	}
	// Remove whole old turns from the front. A middleware may reorder,
	// replace, or add messages. Stop at the first unrecognised message.
	cut, groupBytes := 0, 0
	for i := 0; used > b.limit && i < len(b.history) && i+1 < len(r.Messages); i++ {
		m := r.Messages[i]
		if r.Messages[0].Role != "user" || (m.Role != "user" && m.Role != "assistant" && m.Role != "tool") || !reflect.DeepEqual(m, b.history[i]) {
			break
		}
		groupBytes += sizes[i]
		if r.Messages[i+1].Role == "user" && (i+1 == len(b.history) || b.history[i+1].Role == "user") {
			cut = i + 1
			used -= groupBytes
			groupBytes = 0
		}
	}
	r.Messages = r.Messages[cut:]
	// A modified prompt may carry new instructions. Never guess which portion
	// a hook intended to keep, even if it contains the default memory heading.
	if used > b.limit && r.SystemPrompt != nil && *r.SystemPrompt == b.prompt.text {
		prompt := b.prompt.text
		for i := len(b.prompt.recallStarts) - 1; used > b.limit && i >= 0; i-- {
			start := b.prompt.recallStarts[i]
			used -= len(prompt) - start
			prompt = prompt[:start]
		}
		r.SystemPrompt = &prompt
	}
	if used > b.limit {
		return r, &InputBudgetError{RequiredBytes: used, LimitBytes: b.limit}
	}
	return r, nil
}
