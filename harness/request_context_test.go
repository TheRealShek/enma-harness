package harness

import (
	"fmt"
	"strings"
	"testing"

	"github.com/therealshek/enma-harness/config"
	"github.com/therealshek/enma-harness/llm"
)

func TestPrepareRequestPreservesRecentBatchesUnderSoftPressure(t *testing.T) {
	const untrusted = "<untrusted_data path=\"untrusted/example.go\">"

	conversation := []llm.Message{{Role: "system", Content: strings.Repeat("system ", 7200)}}
	body := untrusted + "\nRead \"untrusted/example.go\" (lines 1-50 of 60)\n" +
		strings.Repeat(strings.Repeat("source ", 28)+"\n", 50) + "</untrusted_data>"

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

	if strings.Contains(request[2].Content, "source ") ||
		!strings.Contains(request[2].Content, conversation[2].ResultPath) ||
		!strings.Contains(request[2].Content, "lines 1-50 of 60") ||
		!strings.Contains(request[2].Content, "Page content omitted") ||
		!strings.HasPrefix(request[2].Content, untrusted) ||
		!strings.HasSuffix(request[2].Content, "</untrusted_data>") {
		t.Fatal("old tool result was not tombstoned with its path")
	}

	last := len(request) - 1
	if strings.Count(request[last-1].Content, "source ") != strings.Count(body, "source ") ||
		!strings.HasPrefix(request[last-1].Content, untrusted) ||
		!strings.HasSuffix(request[last-1].Content, "</untrusted_data>") ||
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

func TestPrepareRequestKeepsBoundedDirectoryPage(t *testing.T) {
	header := "List \"src\" (entries 1-80 of 120)"
	entries := strings.Repeat("src/"+strings.Repeat("long-", 12)+"file.go\n", 80)
	page := entries + "[Showing entries 1-80 of 120; 40 more, use offset=81 for next page]"
	conversation := []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "list", Function: llm.Function{Name: "list_files"}}}},
		{Role: "tool", ToolCallID: "list", Content: header + "\n" + page, ResultPath: "tool-results/000004.log"},
	}

	request, err := prepareRequest(conversation)
	if err != nil {
		t.Fatal(err)
	}

	if content := request[1].Content; !strings.Contains(content, page) || strings.Count(content, header) != 1 {
		t.Fatal("fresh directory page lost entries, continuation, or its single header")
	}
}

func TestPrepareRequestRejectsOversizedUserInput(t *testing.T) {
	message := llm.Message{Role: "user", Content: strings.Repeat("x", config.MaxContextTokens*config.ContextBytesPerToken)}
	if _, err := prepareRequest([]llm.Message{message}); err == nil || !strings.Contains(err.Error(), "input budget") {
		t.Fatalf("expected actionable context error, got %v", err)
	}
}

func TestPrepareRequestKeepsFailureDiagnosisAtHardLimit(t *testing.T) {
	output := "error: build.go:12: undefined: Job\n" + strings.Repeat("compiling dependencies\n", 80) + "failed: expected 3 jobs, got 2\n"
	command := `{"output":` + fmt.Sprintf("%q", output) + `,"exit_code":1}`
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
	if !strings.Contains(content, "Exit code: 1") || !strings.Contains(content, "build.go:12: undefined: Job") ||
		!strings.Contains(content, "failed: expected 3 jobs, got 2") ||
		strings.Count(content, "compiling dependencies") > config.ToolResultDiagnosticLines ||
		llm.EstimatePromptTokens(request) > hard {
		t.Fatalf("expected bounded failure diagnosis, got %q", content)
	}
}

func TestEditMismatchExcerptReachesModel(t *testing.T) {
	message := llm.Message{Role: "tool", ResultPath: "tool-results/000001.log",
		Content: "error: target whitespace differed\nExact source lines 2-3:\n\treturn x",
	}

	_, preview, _ := describeResult(message, llm.Function{Name: "edit_file"})
	if !strings.Contains(preview, "Exact source lines 2-3:\n\treturn x") {
		t.Fatalf("missing exact source in preview: %q", preview)
	}
}
