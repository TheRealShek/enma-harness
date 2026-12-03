package harness

import (
	"context"
	"strings"
	"testing"

	"github.com/therealshek/enma-harness/llm"
	"github.com/therealshek/enma-harness/threads"
	"github.com/therealshek/enma-harness/tools"
)

func TestRunCommandFeedbackReachesNextModelTurn(t *testing.T) {
	root := t.TempDir()
	store := &threads.Store{BaseDir: t.TempDir()}
	s := &tools.Session{ProjectRoot: root, Prompt: func(tools.PermissionRequest) tools.ApprovalResponse {
		return tools.ApprovalResponse{Feedback: "Inspect the diff first."}
	}}
	r := NewRunner(store, root, s)
	calls := 0
	r.chatFn = func(_ context.Context, messages []llm.Message, _ func(string, bool)) (llm.Message, llm.Usage, error) {
		calls++
		if calls == 1 {
			return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
				ID: "run1", Type: "function", Function: llm.Function{Name: "run_command", Arguments: `{"command":"touch marker"}`},
			}}}, llm.Usage{}, nil
		}

		last := messages[len(messages)-1]
		if last.Role != "tool" || last.ToolCallID != "run1" || !strings.Contains(last.Content, "Inspect the diff first.") {
			t.Fatalf("model did not receive rejection and correction: %+v", last)
		}

		return llm.Message{Role: "assistant", Content: "I will inspect the diff."}, llm.Usage{}, nil
	}

	if err := r.RunPrompt(context.Background(), "make a change", TurnHooks{}); err != nil {
		t.Fatal(err)
	}

	_, events, err := store.Load(r.ActiveThread.ID)
	if err != nil {
		t.Fatal(err)
	}

	found := false

	for _, event := range events {
		if event.Type == threads.EventToolPermission && strings.Contains(string(event.Data), "Inspect the diff first.") {
			found = true
		}
	}

	if !found || calls != 2 {
		t.Fatalf("permission feedback was not persisted: found=%v calls=%d", found, calls)
	}
}
