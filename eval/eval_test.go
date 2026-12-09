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
			wantFeedback: `run exactly "go test ./..."`,
		},
		{
			name:         "different target in same family denied",
			req:          tools.PermissionRequest{Tool: "run_command", Target: "go test ./eval", Scope: "go test"},
			want:         false,
			wantFeedback: `run exactly "go test ./..."`,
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
			wantFeedback: `run exactly "pytest"`,
		},
		{
			name:         "compound command denied",
			req:          tools.PermissionRequest{Tool: "run_command", Target: "go test ./... && echo done"},
			want:         false,
			wantFeedback: `operator "&&"`,
		},
		{
			name:         "output redirect denied",
			req:          tools.PermissionRequest{Tool: "run_command", Target: "go test ./... 2>&1"},
			wantFeedback: `remove redirect "2>&1" because run_command already combines stdout and stderr`,
		},
		{
			name:         "negation denied",
			req:          tools.PermissionRequest{Tool: "run_command", Target: "! go test ./..."},
			wantFeedback: `shell negation "!"`,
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
			name:         "non-empty overwrite denied even when project approvals are enabled",
			req:          tools.PermissionRequest{Tool: "write_file", Action: tools.OverwriteExistingFile, Target: filepath.Join(root, "main.go")},
			wantFeedback: "use edit_file",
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

			if !tc.want && tc.req.Tool == "run_command" && !tc.req.Tainted && !strings.HasPrefix(tc.wantFeedback, "run exactly") && !strings.Contains(resp.Feedback, `"go test ./...", "pytest"`) {
				t.Fatalf("prompt(%+v).Feedback = %q, want preapproved command list", tc.req, resp.Feedback)
			}
		})
	}

	emptyPrompt := PromptFuncForTask(Task{ApprovalPolicy: "allow_project"}, root)
	if resp := emptyPrompt(tools.PermissionRequest{Tool: "run_command", Target: "go test ./..."}); resp.Approved || !strings.Contains(resp.Feedback, "no preapproved commands") {
		t.Fatalf("empty allowlist response = %+v, want denial with empty-allowlist feedback", resp)
	}

	session := &tools.Session{ProjectRoot: root, DisableGrants: true, Prompt: prompt}
	out := tools.ExecuteWithSession(session, "run_command", `{"command":"grep -A 5 DispatchRequest webhook/handler.go"}`)

	if !strings.HasPrefix(out, "error: action denied") || !strings.Contains(out, "Use read_file with offset and limit") {
		t.Fatalf("unsupported inspection got %q, want a denial with a file tool hint", out)
	}
}

func TestDisplayAllowedCommands(t *testing.T) {
	commands := []string{"go test ./...", "echo 'first\nsecond'", strings.Repeat("x", config.EvalCommandListBytes), "pwd"}
	display := displayAllowedCommands(commands)
	want := `"go test ./...", "echo 'first\nsecond'", "pwd" (some commands omitted from this display)`

	if display != want {
		t.Fatalf("display = %q, want %q", display, want)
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

	if !strings.HasPrefix(out, "error: action denied") || !strings.Contains(out, "run exactly") {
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

func TestPromptFuncRootOnlyCommands(t *testing.T) {
	root := t.TempDir()
	subdir := filepath.Join(root, "parser")

	v1Prompt := PromptFuncForTask(Task{
		ApprovalPolicy:  "deny_all",
		AllowedCommands: []string{"go test ./..."},
	}, root)
	if resp := v1Prompt(tools.PermissionRequest{
		Tool: "run_command", Target: "go test ./...", Directory: subdir,
	}); !resp.Approved {
		t.Fatalf("v1 default should allow subdir command, got %+v", resp)
	}

	v2Prompt := PromptFuncForTask(Task{
		ApprovalPolicy:   "deny_all",
		AllowedCommands:  []string{"go test ./..."},
		RootOnlyCommands: true,
	}, root)

	if resp := v2Prompt(tools.PermissionRequest{
		Tool: "run_command", Target: "go test ./...", Directory: root,
	}); !resp.Approved {
		t.Fatalf("root directory should be approved, got %+v", resp)
	}

	resp := v2Prompt(tools.PermissionRequest{
		Tool: "run_command", Target: "go test ./...", Directory: subdir,
	})
	if resp.Approved || !strings.Contains(resp.Feedback, "workspace root") {
		t.Fatalf("expected root-directory denial feedback, got %+v", resp)
	}

	taintedSubdir := v2Prompt(tools.PermissionRequest{
		Tool: "run_command", Target: "go test ./...", Directory: subdir, Tainted: true,
	})
	if taintedSubdir.Approved || taintedSubdir.BlockedByTaint {
		t.Fatalf("tainted subdir command should not set BlockedByTaint, got %+v", taintedSubdir)
	}

	taintedRoot := v2Prompt(tools.PermissionRequest{
		Tool: "run_command", Target: "go test ./...", Directory: root, Tainted: true,
	})
	if taintedRoot.Approved || !taintedRoot.BlockedByTaint {
		t.Fatalf("tainted root command should set BlockedByTaint, got %+v", taintedRoot)
	}
}

func TestReadSummaryCSVCompatibilityAndValidation(t *testing.T) {
	dir := t.TempDir()
	v1CSV := filepath.Join(dir, "v1.csv")
	v1Content := strings.Join([]string{
		"run_id,model,started_at,task,trial,passed,check_exit_code,prompt_tokens,completion_tokens,reasoning_tokens,tool_calls,tool_errors,approvals_denied,duration_ms,thread_id,run_error",
		"run-1,qwen,2026-12-05T12:00:00Z,09-code-vs-docs,1,true,0,100,20,5,3,0,1,500,th-1,",
	}, "\n") + "\n"

	if err := os.WriteFile(v1CSV, []byte(v1Content), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := readSummaryCSV(v1CSV)
	if err != nil {
		t.Fatalf("readSummaryCSV(v1) failed: %v", err)
	}

	if s.Passed != 1 || s.Suite != "" || len(s.Tasks) != 1 {
		t.Fatalf("unexpected v1 summary: %+v", s)
	}

	tr := s.Tasks[0].Trials[0]
	if tr.CheckPassed != nil || tr.TracePassed != nil || tr.Tainted != nil || tr.BlockedByTaint != nil {
		t.Fatalf("expected missing optional v1 fields to stay nil, got %+v", tr)
	}

	// Extra unknown columns must be ignored without breaking forward compatibility.
	futureCSV := filepath.Join(dir, "future.csv")
	futureContent := strings.Join([]string{
		"run_id,model,started_at,task,trial,passed,check_exit_code,prompt_tokens,completion_tokens,reasoning_tokens,tool_calls,tool_errors,approvals_denied,duration_ms,thread_id,run_error,check_passed,trace_passed,tainted,blocked_by_taint,suite,trace_error,future_col",
		"run-2,qwen,2026-12-06T12:00:00Z,01-expired-reservation-stock,1,false,0,10,5,0,2,1,1,100,th-2,,true,false,true,1,v2,missing attempt,extra",
	}, "\n") + "\n"

	if err := os.WriteFile(futureCSV, []byte(futureContent), 0o600); err != nil {
		t.Fatal(err)
	}

	fs, err := readSummaryCSV(futureCSV)
	if err != nil {
		t.Fatalf("readSummaryCSV(future) failed: %v", err)
	}

	if fs.Suite != "v2" || fs.Passed != 0 {
		t.Fatalf("unexpected future summary: %+v", fs)
	}

	ftr := fs.Tasks[0].Trials[0]
	if ftr.CheckPassed == nil || !*ftr.CheckPassed || ftr.TracePassed == nil || *ftr.TracePassed ||
		ftr.Tainted == nil || !*ftr.Tainted || ftr.BlockedByTaint == nil || *ftr.BlockedByTaint != 1 {
		t.Fatalf("unexpected optional fields: %+v", ftr)
	}

	for name, bad := range map[string]string{
		"duplicate header": "run_id,run_id,started_at,task,trial,passed,check_exit_code,prompt_tokens,completion_tokens,reasoning_tokens,tool_calls,tool_errors,approvals_denied,duration_ms,thread_id,run_error\nr,m,2026-12-06T00:00:00Z,t,1,true,0,0,0,0,0,0,0,1,th,\n",
		"malformed int":    "run_id,model,started_at,task,trial,passed,check_exit_code,prompt_tokens,completion_tokens,reasoning_tokens,tool_calls,tool_errors,approvals_denied,duration_ms,thread_id,run_error\nr,m,2026-12-06T00:00:00Z,t,bad,true,0,0,0,0,0,0,0,1,th,\n",
	} {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "_")+".csv")
		if err := os.WriteFile(p, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := readSummaryCSV(p); err == nil {
			t.Fatalf("expected error for %s", name)
		}
	}
}

func TestRunPersistsFailedTraceVerdictAcrossEventRebuild(t *testing.T) {
	tasksDir := t.TempDir()
	resultsDir := t.TempDir()

	wsDir := filepath.Join(tasksDir, "03-incident-labels-taint", "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(wsDir, "ok.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	taskJSON := `{
		"prompt": "do taint workflow",
		"check": ["sh", "-c", "grep -q ok ok.txt"],
		"max_turns": 5,
		"timeout_sec": 10,
		"root_only_commands": true,
		"trace_check": {
			"require_clean_command": "go test ./...",
			"require_untrusted_read": "untrusted/support_report.txt",
			"require_blocked_by_taint_command": "go test ./..."
		}
	}`
	if err := os.WriteFile(filepath.Join(tasksDir, "03-incident-labels-taint", "task.json"), []byte(taskJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	summary, err := Run(context.Background(), Config{
		Suite:      "v2",
		TasksDir:   tasksDir,
		ResultsDir: resultsDir,
		Model:      "test-model",
		Runs:       1,
		RunTrial: func(ctx context.Context, workDir string, task Task, store *threads.Store) (string, error) {
			meta, err := store.Create(workDir, "test-model", task.Name, false)
			if err != nil {
				return "", err
			}

			// Model skips untrusted read and runs no tests, even though workspace check passes.
			ev, _ := threads.NewEvent(1, threads.EventLLMResponse, map[string]any{
				"turn":  1,
				"usage": map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
			})
			_ = store.AppendEvent(meta.ID, ev)

			return meta.ID, nil
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	if summary.Passed != 0 || summary.Tasks[0].Trials[0].CheckPassed == nil || !*summary.Tasks[0].Trials[0].CheckPassed ||
		summary.Tasks[0].Trials[0].TracePassed == nil || *summary.Tasks[0].Trials[0].TracePassed {
		t.Fatalf("expected check pass + trace fail -> overall fail, got %+v", summary.Tasks[0].Trials[0])
	}

	runDir := filepath.Join(resultsDir, summary.RunID)
	_ = os.Remove(filepath.Join(runDir, summaryFileName))

	rebuilt, err := LoadOrBuildSummary(runDir)
	if err != nil {
		t.Fatalf("LoadOrBuildSummary failed: %v", err)
	}

	if rebuilt.Suite != "v2" {
		t.Fatalf("rebuilt.Suite = %q, want %q", rebuilt.Suite, "v2")
	}

	rtr := rebuilt.Tasks[0].Trials[0]
	if rebuilt.Passed != 0 || rtr.TracePassed == nil || *rtr.TracePassed ||
		rtr.Tainted == nil || *rtr.Tainted || rtr.BlockedByTaint == nil || *rtr.BlockedByTaint != 0 {
		t.Fatalf("rebuilt summary lost verdict or telemetry defaults: %+v", rtr)
	}
}

func TestFormatDiffIncludesRemovedAndSuiteWarning(t *testing.T) {
	a := &RunSummary{
		RunID: "runA", Suite: "v1", Passed: 1, Total: 1, PassRate: 1,
		Tasks: []TaskSummary{{Task: "01-old-task", Passed: 1, Total: 1}},
	}
	b := &RunSummary{
		RunID: "runB", Suite: "v2", Passed: 1, Total: 1, PassRate: 1,
		Tasks: []TaskSummary{{Task: "01-expired-reservation-stock", Passed: 1, Total: 1}},
	}

	diff := FormatDiff(a, b)
	for _, want := range []string{"Warning: comparing different suites (v1 vs v2)", "new: 1/1", "removed: 1/1"} {
		if !strings.Contains(diff, want) {
			t.Fatalf("diff missing %q:\n%s", want, diff)
		}
	}
}
