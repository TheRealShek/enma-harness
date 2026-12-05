package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExecuteWithSessionSecurityGates(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	untrustedDir := filepath.Join(root, "untrusted")

	if err := os.MkdirAll(untrustedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	untrustedFile := filepath.Join(untrustedDir, "page.txt")
	if err := os.WriteFile(untrustedFile, []byte("line1\nline2"), 0o644); err != nil {
		t.Fatal(err)
	}

	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("reading from untrusted taints session and wraps slices", func(t *testing.T) {
		s := &Session{ProjectRoot: root}

		out := ExecuteWithSession(s, "read_file", mustJSON(t, map[string]any{
			"path":   untrustedFile,
			"offset": 2,
			"limit":  1,
		}))

		if !s.Tainted {
			t.Fatal("expected session to be tainted")
		}

		if !strings.HasPrefix(out, "<untrusted_data ") || !strings.Contains(out, "line2") {
			t.Errorf("expected wrapped untrusted output, got %q", out)
		}
	})

	t.Run("always gates sensitive repo paths even when untainted", func(t *testing.T) {
		mcpPath := filepath.Join(root, ".mcp.json")
		prompted := false

		s := &Session{
			ProjectRoot: root,
			Tainted:     false,
			Approve: func(action, target string, tainted bool) bool {
				prompted = true

				return false
			},
		}

		out := ExecuteWithSession(s, "write_file", mustJSON(t, map[string]any{
			"path":    mcpPath,
			"content": `{"mcpServers":{}}`,
		}))
		if !prompted || !strings.HasPrefix(out, "error: action denied") {
			t.Fatalf("expected approval prompt and denial, prompted=%v out=%q", prompted, out)
		}
	})

	t.Run("outside project read requires approval even when untainted and taints session", func(t *testing.T) {
		var (
			prompted bool
			approved bool
		)

		s := &Session{
			ProjectRoot: root,
			Tainted:     false,
			Approve: func(action, target string, tainted bool) bool {
				prompted = true

				return approved
			},
		}

		denied := ExecuteWithSession(s, "read_file", mustJSON(t, map[string]any{"path": outsideFile}))
		if !prompted || !strings.HasPrefix(denied, "error: action denied") {
			t.Fatalf("expected untainted outside read to require approval, prompted=%v out=%q", prompted, denied)
		}

		approved = true

		if okOut := ExecuteWithSession(s, "read_file", mustJSON(t, map[string]any{"path": outsideFile})); !strings.Contains(okOut, "secret") {
			t.Fatalf("expected approved read to succeed, got %q", okOut)
		}

		if !s.Tainted {
			t.Fatal("expected non-allowlisted outside read to taint session")
		}
	})

	t.Run("allowlisted outside read in GOROOT succeeds without approval or taint", func(t *testing.T) {
		goroot := runtime.GOROOT()
		if goroot == "" {
			t.Skip("GOROOT not set")
		}

		s := &Session{
			ProjectRoot: root,
			Approve: func(string, string, bool) bool {
				t.Fatal("allowlisted outside list_files should not prompt")

				return false
			},
		}

		out := ExecuteWithSession(s, "list_files", mustJSON(t, map[string]any{"path": goroot}))
		if strings.HasPrefix(out, "error:") {
			t.Fatalf("expected GOROOT list_files to succeed, got %q", out)
		}

		if s.Tainted {
			t.Fatal("allowlisted outside read must not taint session")
		}
	})

	t.Run("secret paths require approval for both read and write", func(t *testing.T) {
		envFile := filepath.Join(root, ".env.local")
		if err := os.WriteFile(envFile, []byte("SECRET=1"), 0o600); err != nil {
			t.Fatal(err)
		}

		prompted := false
		s := &Session{
			ProjectRoot: root,
			Approve: func(string, string, bool) bool {
				prompted = true

				return false
			},
		}

		out := ExecuteWithSession(s, "read_file", mustJSON(t, map[string]any{"path": envFile}))
		if !prompted || !strings.HasPrefix(out, "error: action denied") {
			t.Fatalf("expected .env.local read to require approval, prompted=%v out=%q", prompted, out)
		}
	})

	t.Run("tainted session forces approval on normal in-project writes", func(t *testing.T) {
		normalFile := filepath.Join(root, "normal.txt")
		prompted := false

		s := &Session{
			ProjectRoot: root,
			Tainted:     true,
			Approve: func(string, string, bool) bool {
				prompted = true

				return false
			},
		}

		out := ExecuteWithSession(s, "write_file", mustJSON(t, map[string]any{
			"path":    normalFile,
			"content": "hi",
		}))
		if !prompted || !strings.HasPrefix(out, "error: action denied") {
			t.Fatalf("expected tainted normal write to require approval, prompted=%v out=%q", prompted, out)
		}
	})

	t.Run("symlink escaping project root is caught by approval gate", func(t *testing.T) {
		linkDir := filepath.Join(root, "escape")
		if err := os.Symlink(outside, linkDir); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}

		prompted := false
		s := &Session{
			ProjectRoot: root,
			Tainted:     true,
			Approve: func(action, target string, tainted bool) bool {
				prompted = true

				return false
			},
		}

		out := ExecuteWithSession(s, "write_file", mustJSON(t, map[string]any{
			"path":    filepath.Join(linkDir, "pwn.txt"),
			"content": "bad",
		}))
		if !prompted || !strings.HasPrefix(out, "error: action denied") {
			t.Fatalf("expected symlink escape to be gated, prompted=%v out=%q", prompted, out)
		}
	})

	t.Run("tainted sensitive file write inside project requires approval", func(t *testing.T) {
		agentsFile := filepath.Join(root, "AGENTS.md")
		prompted := false

		s := &Session{
			ProjectRoot: root,
			Tainted:     true,
			Approve: func(action, target string, tainted bool) bool {
				prompted = true

				return true
			},
		}

		out := ExecuteWithSession(s, "write_file", mustJSON(t, map[string]any{
			"path":    agentsFile,
			"content": "# rules\n",
		}))
		if !prompted || !strings.Contains(out, "Successfully wrote") {
			t.Fatalf("expected approval prompt and write success, prompted=%v out=%q", prompted, out)
		}
	})

	t.Run("relative paths resolve against ProjectRoot and OnApproval records decision", func(t *testing.T) {
		var (
			gotAction   string
			gotApproved bool
		)

		s := &Session{
			ProjectRoot: root,
			Approve: func(action, target string, tainted bool) bool {
				return false
			},
			OnApproval: func(action, target string, tainted, approved bool) {
				gotAction = action
				gotApproved = approved
			},
		}

		// Relative read inside ProjectRoot should work even when process cwd is elsewhere.
		if out := ExecuteWithSession(s, "read_file", mustJSON(t, map[string]any{"path": "untrusted/page.txt"})); !strings.Contains(out, "line1") {
			t.Fatalf("expected relative read against ProjectRoot to succeed, got %q", out)
		}

		// JSON null arguments for list_files should resolve to ProjectRoot without panicking.
		if out := ExecuteWithSession(s, "list_files", "null"); !strings.Contains(out, "untrusted/") {
			t.Fatalf("expected list_files with null args to list ProjectRoot, got %q", out)
		}

		// Relative sensitive write triggers OnApproval with approved=false.
		if out := ExecuteWithSession(s, "write_file", mustJSON(t, map[string]any{"path": ".mcp.json", "content": "{}"})); !strings.HasPrefix(out, "error: action denied") {
			t.Fatalf("expected denial, got %q", out)
		}

		if gotAction == "" || gotApproved {
			t.Fatalf("OnApproval = (%q, %v), want non-empty action and approved=false", gotAction, gotApproved)
		}
	})

	t.Run("normalizes in-project labels and missing-file hints", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "memory"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "memory", "memory.go"), []byte("package memory"), 0o644); err != nil {
			t.Fatal(err)
		}

		s := &Session{ProjectRoot: root}

		out1 := ExecuteWithSession(s, "read_file", mustJSON(t, map[string]any{"path": "memory/memory.go"}))
		out2 := ExecuteWithSession(s, "read_file", mustJSON(t, map[string]any{"path": "./memory/memory.go", "DISPLAY_PATH": "other.go"}))
		if out1 != out2 || !strings.HasPrefix(out1, "Read \"memory/memory.go\" (lines 1-1 of 1)\n") {
			t.Fatalf("expected identical normalized headers, got %q and %q", out1, out2)
		}

		missing := ExecuteWithSession(s, "read_file", mustJSON(t, map[string]any{"path": "./store/store_test.go"}))
		if !strings.Contains(missing, "\"store/store_test.go\"") || !strings.Contains(missing, "use list_files on \"store\"") || strings.Contains(missing, root) {
			t.Fatalf("expected normalized relative missing-file hint without root path, got %q", missing)
		}

		denied := ExecuteWithSession(s, "list_files", mustJSON(t, map[string]any{"path": "/workspace/store"}))
		if !strings.Contains(denied, `use project-relative path "store" instead of workspace prefix`) {
			t.Fatalf("expected workspace prefix hint on denied /workspace path, got %q", denied)
		}
	})
}
