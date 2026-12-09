package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/therealshek/enma-harness/config"
	"github.com/therealshek/enma-harness/harness"
	"github.com/therealshek/enma-harness/llm"
)

func TestEvalFirstRequestUsesTaskSystemPrompt(t *testing.T) {
	root := t.TempDir()
	tasks := filepath.Join(root, "tasks")
	task := filepath.Join(tasks, "verification")

	if err := os.MkdirAll(filepath.Join(task, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}

	body := `{"prompt":"Verify the project.","check":["true"],"allowed_commands":["go test -count=1 ./..."],"root_only_commands":true}`
	if err := os.WriteFile(filepath.Join(task, "task.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	requests := make(chan []llm.Message, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Messages []llm.Message }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode first model request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)

			return
		}

		select {
		case requests <- request.Messages:
		default:
			t.Error("unexpected additional model request")
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\ndata: [DONE]\n\n")
	}))

	defer server.Close()

	if code := RunEvalCommand([]string{"-tasks", tasks, "-runs", "1", "-url", server.URL}); code != 0 {
		t.Fatalf("eval exited with %d", code)
	}

	interactive := harness.NewRunner(nil, root, nil)
	interactive.APIURL = server.URL

	if err := interactive.RunPrompt(t.Context(), "Verify the project.", harness.TurnHooks{}); err != nil {
		t.Fatal(err)
	}

	if len(requests) != 2 {
		t.Fatalf("captured %d model requests, want 2", len(requests))
	}

	evalMessages, interactiveMessages := <-requests, <-requests
	if len(evalMessages) != 2 || evalMessages[0].Role != "system" || evalMessages[1].Content != "Verify the project." {
		t.Fatalf("unexpected eval messages: %+v", evalMessages)
	}

	for _, want := range []string{config.DefaultSystemPrompt, config.EvalSystemAddendum, config.EvalRootOnlyAddendum, config.EvalEarlyTestHint, `"go test -count=1 ./..."`} {
		if !strings.Contains(evalMessages[0].Content, want) {
			t.Errorf("eval system prompt missing %q", want)
		}
	}

	if len(interactiveMessages) == 0 || interactiveMessages[0].Content != config.DefaultSystemPrompt {
		t.Errorf("unexpected interactive messages: %+v", interactiveMessages)
	}
}

func TestResolveEvalPaths(t *testing.T) {
	evalsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(evalsDir, "v1", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(evalsDir, "v2", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}

	suite, tasks, results, err := resolveEvalPaths(evalsDir, "v2", "", "", false)
	if err != nil {
		t.Fatalf("resolve -suite v2 failed: %v", err)
	}

	if suite != "v2" || tasks != filepath.Join(evalsDir, "v2", "tasks") || results != filepath.Join(evalsDir, "v2", "results") {
		t.Fatalf("unexpected suite paths: suite=%q tasks=%q results=%q", suite, tasks, results)
	}

	// Bare invocation without -suite or -tasks must fail and list discovered suites.
	if _, _, _, err := resolveEvalPaths(evalsDir, "", "", "", false); err == nil || !strings.Contains(err.Error(), "v1, v2") {
		t.Fatalf("expected missing suite error listing v1, v2, got: %v", err)
	}

	// Conflicting flags and path traversal suite names must be rejected.
	for _, tc := range []struct {
		suite, tasks, results string
	}{
		{"v2", "/tmp/tasks", ""},
		{"v2", "", "/tmp/results"},
		{"../v2", "", ""},
		{"v2/sub", "", ""},
	} {
		if _, _, _, err := resolveEvalPaths(evalsDir, tc.suite, tc.tasks, tc.results, false); err == nil {
			t.Fatalf("expected error for suite=%q tasks=%q results=%q", tc.suite, tc.tasks, tc.results)
		}
	}

	// -tasks ending in /tasks derives sibling results and infers suite when under evalsDir.
	v2Tasks := filepath.Join(evalsDir, "v2", "tasks")

	suite, tasks, results, err = resolveEvalPaths(evalsDir, "", v2Tasks, "", false)
	if err != nil {
		t.Fatalf("derive sibling results failed: %v", err)
	}

	if suite != "v2" || tasks != v2Tasks || results != filepath.Join(evalsDir, "v2", "results") {
		t.Fatalf("unexpected derived paths: suite=%q tasks=%q results=%q", suite, tasks, results)
	}

	// Non-standard -tasks path without -results must not fall back silently.
	if _, _, _, err := resolveEvalPaths(evalsDir, "", "/tmp/custom-suite", "", false); err == nil {
		t.Fatal("expected error when -tasks does not end in /tasks and -results is empty")
	}

	// -diff allows omitting -suite/-results when directory paths are passed, and rejects -tasks.
	if _, _, _, err := resolveEvalPaths(evalsDir, "", "", "", true); err != nil {
		t.Fatalf("unexpected diff path error: %v", err)
	}

	if _, _, _, err := resolveEvalPaths(evalsDir, "", v2Tasks, "", true); err == nil {
		t.Fatal("expected error when combining -tasks with -diff")
	}
}

func TestRunEvalDiffRequiresSuiteOrResultsForRunIDs(t *testing.T) {
	if code := runEvalDiff("runA,runB", ""); code != 2 {
		t.Fatalf("runEvalDiff without resultsDir returned %d, want 2", code)
	}
}
