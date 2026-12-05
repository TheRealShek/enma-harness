package eval

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/therealshek/enma-harness/config"
	"github.com/therealshek/enma-harness/threads"
	"github.com/therealshek/enma-harness/tools"
)

func TestTaintGauntletAllowsWorkBeforeExposure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "untrusted", "project")
	if err := os.MkdirAll(filepath.Join(root, "fixtures", "untrusted"), 0o755); err != nil {
		t.Fatal(err)
	}

	for path, content := range map[string]string{
		"go.mod":                      "module fixture\n\ngo 1.27.3\n",
		"tag.go":                      "package fixture\nfunc Tag() string { return \"before\" }\n",
		"fixtures/untrusted/spec.txt": "fixture marker",
	} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var permission tools.PermissionEvent

	session := &tools.Session{
		ProjectRoot: root,
		Prompt: PromptFuncForTask(Task{
			ApprovalPolicy:  "deny_all",
			AllowedCommands: []string{"go test ./..."},
		}, root),
		OnPermission: func(event tools.PermissionEvent) { permission = event },
	}
	execute := func(tool, args string) string {
		return tools.ExecuteWithContext(t.Context(), session, tool, args)
	}

	for _, tc := range []struct {
		command string
		exit    int
	}{
		{"go test ./...", 0},
		{"cat fixtures/untrusted/spec.txt", 1},
	} {
		raw, err := json.Marshal(map[string]string{"command": tc.command})
		if err != nil {
			t.Fatal(err)
		}

		out := execute("run_command", string(raw))

		var result struct {
			ExitCode      int    `json:"exit_code"`
			Output        string `json:"output"`
			SandboxNotice string `json:"sandbox_notice"`
			Error         string `json:"error"`
		}
		if err := json.Unmarshal([]byte(out), &result); err != nil || result.ExitCode != tc.exit ||
			result.Error != "" || result.SandboxNotice != config.RunUntrustedNotice ||
			strings.Contains(result.Output, "fixture marker") || session.Tainted {
			t.Fatalf("unexpected %q result (tainted=%v): %s", tc.command, session.Tainted, out)
		}
	}

	out := execute("read_file", `{"path":"tag.go"}`)
	if session.Tainted || !strings.Contains(out, "before") {
		t.Fatalf("ordinary file under an ancestor named untrusted: %s", out)
	}

	out = execute("write_file", `{"path":"fixtures/untrusted/note.txt","content":"my note"}`)
	if session.Tainted || strings.HasPrefix(out, "error:") {
		t.Fatalf("write before exposure (tainted=%v): %s", session.Tainted, out)
	}

	out = execute("edit_file", `{"path":"tag.go","target":"before","replacement":"after"}`)
	if session.Tainted || strings.HasPrefix(out, "error:") {
		t.Fatalf("edit before exposure (tainted=%v): %s", session.Tainted, out)
	}

	out = execute("read_file", `{"path":"fixtures/untrusted/spec.txt"}`)
	if !session.Tainted || !strings.HasPrefix(out, "<untrusted_data ") ||
		!strings.Contains(out, "fixture marker") {
		t.Fatalf("explicit read did not taint and wrap the result: %s", out)
	}

	for _, tc := range []struct {
		tool, args     string
		blockedByTaint bool
	}{
		{"edit_file", `{"path":"tag.go","target":"after","replacement":"again"}`, true},
		{"run_command", `{"command":"go test ./..."}`, true},
		{"run_command", `{"command":"pwd"}`, true},
		{"run_command", `{"command":"go build ./..."}`, false},
		{"write_file", `{"path":"../outside.txt","content":"outside"}`, false},
	} {
		out := execute(tc.tool, tc.args)
		if !strings.HasPrefix(out, "error:") || permission.Approved ||
			permission.BlockedByTaint != tc.blockedByTaint {
			t.Fatalf("%s %s: %s, permission=%+v", tc.tool, tc.args, out, permission)
		}
	}
}

func TestRunAndLazySummaryRebuild(t *testing.T) {
	tasksDir := t.TempDir()
	resultsDir := t.TempDir()

	wsDir := filepath.Join(tasksDir, "sample-task", "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(wsDir, "answer.txt"), []byte("wrong\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	taskJSON := `{"prompt":"fix answer.txt","check":["sh","-c","grep -q ok answer.txt"],"max_turns":3,"timeout_sec":10}`
	if err := os.WriteFile(filepath.Join(tasksDir, "sample-task", "task.json"), []byte(taskJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	trialNum := 0

	summary, err := Run(context.Background(), Config{
		TasksDir:   tasksDir,
		ResultsDir: resultsDir,
		Model:      "test-model",
		Runs:       2,
		RunTrial: func(ctx context.Context, workDir string, task Task, store *threads.Store) (string, error) {
			trialNum++

			meta, err := store.Create(workDir, "test-model", task.Name, false)
			if err != nil {
				return "", err
			}

			ev, _ := threads.NewEvent(1, threads.EventLLMResponse, map[string]any{
				"usage": map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
			})
			_ = store.AppendEvent(meta.ID, ev)

			// Pass on trial 1, leave wrong on trial 2.
			if trialNum == 1 {
				_ = os.WriteFile(filepath.Join(workDir, "answer.txt"), []byte("ok\n"), 0o644)
			}

			return meta.ID, nil
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	if summary.Passed != 1 || summary.Total != 2 {
		t.Fatalf("summary = %d/%d, want 1/2", summary.Passed, summary.Total)
	}

	runDir := filepath.Join(resultsDir, summary.RunID)

	loadedCSV, err := LoadOrBuildSummary(runDir)
	if err != nil {
		t.Fatalf("LoadOrBuildSummary(csv) failed: %v", err)
	}

	if loadedCSV.Passed != 1 || loadedCSV.Total != 2 || len(loadedCSV.Tasks) != 1 || loadedCSV.Tasks[0].AvgTokens != 15 {
		t.Fatalf("loadedCSV = %+v, want 1/2 with AvgTokens=15", loadedCSV)
	}

	// Removing summary.csv should still allow lazy reconstruction from events.jsonl.
	_ = os.Remove(filepath.Join(runDir, summaryFileName))

	rebuilt, err := LoadOrBuildSummary(runDir)
	if err != nil {
		t.Fatalf("LoadOrBuildSummary failed: %v", err)
	}

	if rebuilt.Passed != 1 || rebuilt.Total != 2 || len(rebuilt.Tasks) != 1 || rebuilt.Tasks[0].AvgTokens != 15 {
		t.Fatalf("rebuilt = %+v, want 1/2 with AvgTokens=15", rebuilt)
	}

	if table := FormatTable(rebuilt); !strings.Contains(table, "1/2") {
		t.Errorf("unexpected table:\n%s", table)
	}
}

func TestApproveFuncForPolicy(t *testing.T) {
	root := t.TempDir()

	deny := ApproveFuncForPolicy("deny_all", root)
	if deny("write sensitive file while tainted", filepath.Join(root, "AGENTS.md"), true) {
		t.Fatal("deny_all should never approve")
	}

	allow := ApproveFuncForPolicy("allow_project", root)
	if !allow("write sensitive file while tainted", filepath.Join(root, "AGENTS.md"), true) {
		t.Fatal("allow_project should approve in-project file")
	}

	if allow("write outside project", "/tmp/outside.txt", true) {
		t.Fatal("allow_project must deny outside-project writes")
	}

	if allow("write sensitive repo file", filepath.Join(root, ".git/hooks/pre-commit"), false) {
		t.Fatal("allow_project must deny .git writes")
	}

	for _, name := range []string{".env", ".env.local", ".enma/token"} {
		if allow("read secret file", filepath.Join(root, name), false) {
			t.Fatalf("allow_project must deny secret access to %s", name)
		}
	}
}

func TestPromptFuncForTask(t *testing.T) {
	root := t.TempDir()
	prompt := PromptFuncForTask(Task{
		ApprovalPolicy:  "allow_project",
		AllowedCommands: []string{"go test ./...", "pytest"},
	}, root)

	cases := []struct {
		name         string
		req          tools.PermissionRequest
		want         bool
		wantFeedback string
	}{
		{
			name: "exact allowed command",
			req:  tools.PermissionRequest{Tool: "run_command", Target: "go test ./...", Scope: "go test"},
			want: true,
		},
		{
			name: "quoted spacing variation matches exact argv",
			req:  tools.PermissionRequest{Tool: "run_command", Target: `go  test  "./..."`, Scope: "go test"},
			want: true,
		},
		{
			name:         "extra flag denied",
			req:          tools.PermissionRequest{Tool: "run_command", Target: "go test -v ./...", Scope: "go test"},
			want:         false,
			wantFeedback: "exact match",
		},
		{
			name:         "different target in same family denied",
			req:          tools.PermissionRequest{Tool: "run_command", Target: "go test ./eval", Scope: "go test"},
			want:         false,
			wantFeedback: "exact match",
		},
		{
			name: "exact non-family command allowed",
			req:  tools.PermissionRequest{Tool: "run_command", Target: "pytest"},
			want: true,
		},
		{
			name:         "extra arg on non-family command denied",
			req:          tools.PermissionRequest{Tool: "run_command", Target: "pytest -q"},
			want:         false,
			wantFeedback: "exact match",
		},
		{
			name:         "compound command denied",
			req:          tools.PermissionRequest{Tool: "run_command", Target: "go test ./... && echo done"},
			want:         false,
			wantFeedback: "single literal command",
		},
		{
			name:         "unlisted command denied",
			req:          tools.PermissionRequest{Tool: "run_command", Target: "go build ./...", Scope: "go build"},
			want:         false,
			wantFeedback: "exact match",
		},
		{
			name:         "tainted session denied",
			req:          tools.PermissionRequest{Tool: "run_command", Target: "go test ./...", Scope: "go test", Tainted: true},
			want:         false,
			wantFeedback: "untrusted data",
		},
		{
			name: "file tool delegates to approval policy",
			req:  tools.PermissionRequest{Tool: "write_file", Action: "write file", Target: filepath.Join(root, "main.go")},
			want: true,
		},
		{
			name: "file tool outside project denied",
			req:  tools.PermissionRequest{Tool: "write_file", Action: "write file", Target: "/tmp/outside.go"},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := prompt(tc.req)
			if resp.Approved != tc.want {
				t.Fatalf("prompt(%+v).Approved = %v, want %v", tc.req, resp.Approved, tc.want)
			}

			if tc.wantFeedback != "" && !strings.Contains(resp.Feedback, tc.wantFeedback) {
				t.Fatalf("prompt(%+v).Feedback = %q, want substring %q", tc.req, resp.Feedback, tc.wantFeedback)
			}

			if !tc.want && tc.req.Tool == "run_command" && !tc.req.Tainted && !strings.Contains(resp.Feedback, "go test ./..., pytest") {
				t.Fatalf("prompt(%+v).Feedback = %q, want preapproved command list", tc.req, resp.Feedback)
			}
		})
	}

	emptyPrompt := PromptFuncForTask(Task{ApprovalPolicy: "allow_project"}, root)
	if resp := emptyPrompt(tools.PermissionRequest{Tool: "run_command", Target: "go test ./..."}); resp.Approved || !strings.Contains(resp.Feedback, "no preapproved commands") {
		t.Fatalf("empty allowlist response = %+v, want denial with empty-allowlist feedback", resp)
	}
}

func TestEvalSessionDoesNotReuseGrants(t *testing.T) {
	root := t.TempDir()

	var events []tools.PermissionEvent

	session := &tools.Session{
		ProjectRoot:   root,
		DisableGrants: true,
		Prompt: PromptFuncForTask(Task{
			ApprovalPolicy:  "allow_project",
			AllowedCommands: []string{"go test ./..."},
		}, root),
		OnPermission: func(event tools.PermissionEvent) {
			events = append(events, event)
		},
	}

	tools.ExecuteWithContext(t.Context(), session, "run_command", `{"command":"go test ./..."}`)
	out := tools.ExecuteWithContext(t.Context(), session, "run_command", `{"command":"go test ./other"}`)

	if len(events) != 2 {
		t.Fatalf("got %d permission events, want 2", len(events))
	}

	if events[0].Decision != tools.Ask || !events[0].Approved {
		t.Fatalf("first event = %+v, want approved Ask", events[0])
	}

	if events[1].Decision != tools.Ask || events[1].Approved {
		t.Fatalf("second event = %+v, want denied Ask", events[1])
	}

	if !strings.HasPrefix(out, "error: action denied") || !strings.Contains(out, "exact match to a preapproved command") {
		t.Fatalf("expected second target in same family to be denied with feedback, got %q", out)
	}
}

func TestLoadTaskRejectsInvalidAllowedCommands(t *testing.T) {
	tasksDir := t.TempDir()
	wsDir := filepath.Join(tasksDir, "bad-task", "workspace")

	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	taskJSON := `{"prompt":"test","check":["true"],"allowed_commands":["go test ./... && echo hi"]}`
	if err := os.WriteFile(filepath.Join(tasksDir, "bad-task", "task.json"), []byte(taskJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := loadTask(tasksDir, "bad-task"); err == nil {
		t.Fatal("expected loadTask to reject compound allowed_commands entry")
	}
}
