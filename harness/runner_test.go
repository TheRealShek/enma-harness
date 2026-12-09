package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/therealshek/enma-harness/llm"
	"github.com/therealshek/enma-harness/threads"
	"github.com/therealshek/enma-harness/tools"
)

func TestRunnerEventsFoldAndApproval(t *testing.T) {
	root := t.TempDir()
	store := &threads.Store{BaseDir: t.TempDir()}

	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	toolSession := &tools.Session{
		ProjectRoot: root,
		Approve: func(action, target string, tainted bool) bool {
			return false
		},
	}

	r := NewRunner(store, root, toolSession)

	callNum := 0
	r.chatFn = func(ctx context.Context, messages []llm.Message, onToken func(string, bool)) (llm.Message, llm.Usage, error) {
		callNum++
		switch callNum {
		case 1:
			return llm.Message{
				Role: "assistant",
				ToolCalls: []llm.ToolCall{{
					ID:       "tc_1",
					Type:     "function",
					Function: llm.Function{Name: "write_file", Arguments: `{"path":".mcp.json","content":"{}"}`},
				}},
			}, llm.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}, nil
		default:
			return llm.Message{Role: "assistant", Content: "done"}, llm.Usage{PromptTokens: 20, CompletionTokens: 3, TotalTokens: 23}, nil
		}
	}

	if err := r.RunPrompt(context.Background(), "try writing mcp", TurnHooks{}); err != nil {
		t.Fatalf("RunPrompt failed: %v", err)
	}

	meta, events, err := store.Load(r.ActiveThread.ID)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	wantTypes := []string{
		threads.EventThreadStarted,
		threads.EventUserMessage,
		threads.EventLLMResponse,
		threads.EventToolApproval,
		threads.EventToolPermission,
		threads.EventToolResult,
		threads.EventLLMResponse,
	}

	if len(events) != len(wantTypes) {
		t.Fatalf("len(events) = %d, want %d (%+v)", len(events), len(wantTypes), events)
	}

	for i, want := range wantTypes {
		if events[i].Type != want || events[i].Sequence != int64(i+1) {
			t.Errorf("event[%d] = (%d, %s), want (%d, %s)", i, events[i].Sequence, events[i].Type, i+1, want)
		}
	}

	var approval toolApprovalData
	if err := json.Unmarshal(events[3].Data, &approval); err != nil {
		t.Fatal(err)
	}

	if approval.Approved || approval.ToolCallID != "tc_1" {
		t.Errorf("approval = %+v, want Approved=false ToolCallID=tc_1", approval)
	}

	// Resuming into a fresh Runner must reconstruct the exact same conversation.
	resumed := NewRunner(store, root, &tools.Session{ProjectRoot: root})
	if _, err := resumed.LoadThread(meta.ID); err != nil {
		t.Fatalf("LoadThread failed: %v", err)
	}

	if len(resumed.conversation) != len(r.conversation) || resumed.eventSeq != int64(len(wantTypes)) {
		t.Fatalf("resumed conversation len=%d seq=%d, want len=%d seq=%d",
			len(resumed.conversation), resumed.eventSeq, len(r.conversation), len(wantTypes))
	}
}

func TestRunnerLogsLLMErrorAndRespectsMaxTurns(t *testing.T) {
	store := &threads.Store{BaseDir: t.TempDir()}
	r := NewRunner(store, t.TempDir(), nil)
	r.chatFn = func(context.Context, []llm.Message, func(string, bool)) (llm.Message, llm.Usage, error) {
		return llm.Message{}, llm.Usage{}, errors.New("backend down")
	}

	if err := r.RunPrompt(context.Background(), "hi", TurnHooks{}); err == nil {
		t.Fatal("expected error from RunPrompt")
	}

	_, events, err := store.Load(r.ActiveThread.ID)
	if err != nil {
		t.Fatal(err)
	}

	if len(events) != 3 || events[2].Type != threads.EventLLMError {
		t.Fatalf("expected llm.error as 3rd event, got %+v", events)
	}

	// Verify maxTurns stops infinite tool loops.
	r.Reset("")
	r.MaxTurns = 1
	r.chatFn = func(context.Context, []llm.Message, func(string, bool)) (llm.Message, llm.Usage, error) {
		return llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{{
				ID:       "tc_loop",
				Type:     "function",
				Function: llm.Function{Name: "list_files", Arguments: `{"path":"."}`},
			}},
		}, llm.Usage{}, nil
	}

	if err := r.RunPrompt(context.Background(), "loop", TurnHooks{}); err == nil {
		t.Fatal("expected maxTurns error")
	}
}

func TestSavedToolResultsAndRetrievalAfterResume(t *testing.T) {
	root := t.TempDir()
	store := &threads.Store{BaseDir: t.TempDir()}

	body := strings.Repeat("original line\n", 100)
	if err := os.WriteFile(filepath.Join(root, "source"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := NewRunner(store, root, nil)

	var savedPath string

	runner.chatFn = func(_ context.Context, messages []llm.Message, _ func(string, bool)) (llm.Message, llm.Usage, error) {
		if len(messages) == 2 {
			return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
				{ID: "repeat", Function: llm.Function{Name: "read_file", Arguments: `{"path":"source"}`}},
				{ID: "list", Function: llm.Function{Name: "list_files", Arguments: `{"path":"."}`}},
			}}, llm.Usage{}, nil
		}

		read, list := messages[len(messages)-2], messages[len(messages)-1]
		if read.ResultPath == "" || list.ResultPath == "" || read.ResultPath == list.ResultPath ||
			!strings.Contains(read.Content, read.ResultPath) || !strings.Contains(list.Content, list.ResultPath) ||
			strings.Contains(read.Content, body) {
			t.Fatalf("unexpected requests: %q and %q", read.Content, list.Content)
		}

		savedPath = read.ResultPath

		return llm.Message{Role: "assistant", Content: "done"}, llm.Usage{}, nil
	}
	if err := runner.RunPrompt(context.Background(), "Inspect source", TurnHooks{}); err != nil {
		t.Fatal(err)
	}

	resultDir := filepath.Join(store.BaseDir, runner.ActiveThread.ID, filepath.Dir(savedPath))

	files, err := os.ReadDir(resultDir)
	if err != nil || len(files) != 2 {
		t.Fatalf("expected one saved file per tool call, got %v (%v)", files, err)
	}

	if err := os.WriteFile(filepath.Join(root, "source"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}

	resumed := NewRunner(store, root, nil)
	if _, err := resumed.LoadThread(runner.ActiveThread.ID); err != nil {
		t.Fatal(err)
	}

	args := fmt.Sprintf(`{"path":%q,"limit":128}`, savedPath)

	page := resumed.readToolResult(args)
	if !strings.Contains(page, "original line") || !strings.Contains(page, "next_offset: 128") ||
		strings.Contains(page, "changed") {
		t.Fatalf("unexpected saved page: %q", page)
	}

	if got := resumed.readToolResult(`{"path":"../events.jsonl"}`); !strings.HasPrefix(got, "error:") {
		t.Fatalf("unexpected non-result access: %q", got)
	}

	if err := os.WriteFile(filepath.Join(resultDir, filepath.Base(savedPath)), []byte("unrecorded content"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := resumed.readToolResult(args); !strings.HasPrefix(got, "error:") {
		t.Fatalf("read an altered result: %q", got)
	}
}
