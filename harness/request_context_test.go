package harness

import (
	"fmt"
	"strings"
	"testing"

	"github.com/therealshek/enma-harness/config"
	"github.com/therealshek/enma-harness/llm"
)

func TestPrepareRequestPreservesRecentBatchesUnderSoftPressure(t *testing.T) {
	conversation := []llm.Message{{Role: "system", Content: strings.Repeat("system ", 7200)}}
	body := strings.Repeat(strings.Repeat("data ", 40)+"\n", 50)

	for batch := range 6 {
		calls := []llm.ToolCall{{ID: "first", Function: llm.Function{Name: "read_file"}}}
		if batch == 5 {
			calls = append(calls, llm.ToolCall{ID: "second", Function: llm.Function{Name: "read_tool_result"}})
		}

		conversation = append(conversation, llm.Message{Role: "assistant", ToolCalls: calls})
		for _, call := range calls {
			conversation = append(conversation, llm.Message{
				Role: "tool", ToolCallID: call.ID, Content: body,
				ResultPath: fmt.Sprintf("tool-results/%d-%s.log", batch, call.ID),
			})
		}
	}

	conversation[len(conversation)-1].Content = strings.Repeat("retrieved line\n", 100) + "[next_offset: 1500]"

	request, err := prepareRequest(conversation)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(request[2].Content, "data ") || !strings.Contains(request[2].Content, conversation[2].ResultPath) {
		t.Fatal("old tool result was not tombstoned with its path")
	}

	last := len(request) - 1
	if !strings.Contains(request[last-1].Content, "data ") ||
		!strings.Contains(request[last].Content, conversation[last].Content) {
		t.Fatal("latest tool batch did not retain its preview and complete retrieval page")
	}

	for i := range request {
		if request[i].ToolCallID != conversation[i].ToolCallID {
			t.Fatal("tool call pairing changed")
		}
	}

	if conversation[2].Content != body {
		t.Fatal("the original result was modified")
	}
}

func TestPrepareRequestRejectsOversizedUserInput(t *testing.T) {
	message := llm.Message{Role: "user", Content: strings.Repeat("x", config.MaxContextTokens*config.ContextBytesPerToken)}
	if _, err := prepareRequest([]llm.Message{message}); err == nil || !strings.Contains(err.Error(), "input budget") {
		t.Fatalf("expected actionable context error, got %v", err)
	}
}

func TestPrepareRequestKeepsFailureDiagnosisAtHardLimit(t *testing.T) {
	command := `{"output":` + fmt.Sprintf("%q", strings.Repeat("compiling dependencies\n", 80)+"failed: expected 3 jobs, got 2\n") + `,"exit_code":1}`
	conversation := []llm.Message{
		{Role: "user"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "test", Function: llm.Function{Name: "run_command", Arguments: `{"command":"go test ./..."}`}}}},
		{Role: "tool", ToolCallID: "test", ResultPath: "tool-results/000004.log", Content: command},
	}

	hard := config.MaxContextTokens - config.ContextReplyTokens
	room := hard - llm.EstimatePromptTokens(conversation[:2]) - 125
	conversation[0].Content = strings.Repeat("x", room*config.ContextBytesPerToken)

	request, err := prepareRequest(conversation)
	if err != nil {
		t.Fatal(err)
	}

	content := request[2].Content
	if !strings.Contains(content, "Exit code: 1") || !strings.Contains(content, "failed: expected 3 jobs, got 2") ||
		strings.Count(content, "compiling dependencies") > config.ToolResultDiagnosticLines ||
		llm.EstimatePromptTokens(request) > hard {
		t.Fatalf("expected bounded failure diagnosis, got %q", content)
	}
}
