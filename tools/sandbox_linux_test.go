package tools

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/therealshek/enma-harness/config"
)

func TestRunCommandSandbox(t *testing.T) {
	root := t.TempDir()

	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("OUTSIDE_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	for path, data := range map[string]string{".env": "PROJECT_SECRET", ".git/config": "metadata", "note.txt": "hello"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("ENMA_TEST_SECRET", "ENV_SECRET")

	s := &Session{ProjectRoot: root, Prompt: func(PermissionRequest) ApprovalResponse {
		return ApprovalResponse{Approved: true}
	}}

	run := func(command string) commandResult {
		t.Helper()

		raw, _ := json.Marshal(runCommandArgs{Command: command})
		output := ExecuteWithContext(context.Background(), s, "run_command", string(raw))

		var result commandResult
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatalf("command %q did not execute: %s", command, output)
		}

		return result
	}

	result := run("cat note.txt")
	if result.ExitCode != 0 || result.Output != "hello" || result.Error != "" {
		t.Fatalf("real sandbox execution failed: %+v", result)
	}

	result = run(`printf '%s' changed > result.txt; printf '%s' "$ENMA_TEST_SECRET"; cat escape; name=.env; cat "$name"; printf x > .git/config`)
	if strings.Contains(result.Output, "SECRET") {
		t.Fatalf("sandbox exposed credentials: %+v", result)
	}

	data, err := os.ReadFile(filepath.Join(root, "result.txt"))
	if err != nil || string(data) != "changed" {
		t.Fatalf("sandbox did not preserve ordinary project writes: %q %v", data, err)
	}

	data, err = os.ReadFile(filepath.Join(root, ".git/config"))
	if err != nil || string(data) != "metadata" {
		t.Fatalf("protected metadata changed: %q %v", data, err)
	}

	result = run("printf err >&2; exit 7")
	if result.ExitCode != 7 || result.Output != "err" {
		t.Fatalf("stderr/exit status lost: %+v", result)
	}

	result = run("head -c 40000 /dev/zero; printf end-of-output")
	if !result.Truncated || len(result.Output) != config.RunOutputMaxBytes || !strings.HasSuffix(result.Output, "end-of-output") {
		t.Fatalf("output limit not enforced: bytes=%d truncated=%v", len(result.Output), result.Truncated)
	}
}

func TestSandboxNetworkAndProcessCleanup(t *testing.T) {
	root := t.TempDir()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	port := strings.Split(listener.Addr().String(), ":")[1]

	result := runSandbox(context.Background(), root, root, "echo hi > /dev/tcp/127.0.0.1/"+port)
	if result.ExitCode == 0 || result.Error != "" {
		t.Fatalf("network isolation check failed: %+v", result)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()

	result = runSandbox(ctx, root, root, "(sleep 1; echo leaked > leaked) & wait")
	if result.Error != context.DeadlineExceeded.Error() || time.Since(start) > 2*time.Second {
		t.Fatalf("cancellation failed: %+v", result)
	}

	// Wait past the child's scheduled write to verify it died with the sandbox.
	time.Sleep(1100 * time.Millisecond)

	if _, err := os.Stat(filepath.Join(root, "leaked")); !os.IsNotExist(err) {
		t.Fatalf("background child survived cancellation: %v", err)
	}

	result = runSandbox(context.Background(), root, root, "(sleep 1; echo leaked > leaked) & exit 0")
	if result.ExitCode != 0 || result.Error != "" {
		t.Fatalf("background-exit check failed: %+v", result)
	}

	time.Sleep(1100 * time.Millisecond)

	if _, err := os.Stat(filepath.Join(root, "leaked")); !os.IsNotExist(err) {
		t.Fatalf("background child survived shell exit: %v", err)
	}
}

func TestSandboxRejectsHostReferences(t *testing.T) {
	root := t.TempDir()

	outside := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Link(outside, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}

	result := runSandbox(context.Background(), root, root, "cat alias")
	if result.Error == "" || result.ExitCode != -1 {
		t.Fatalf("hard link must prevent execution: %+v", result)
	}

	root = t.TempDir()

	listener, err := net.Listen("unix", filepath.Join(root, "host.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	result = runSandbox(context.Background(), root, root, "true")
	if result.Error == "" || result.ExitCode != -1 {
		t.Fatalf("host socket must prevent execution: %+v", result)
	}
}

func TestRunCommandReusesSessionGrantDuringRealExecution(t *testing.T) {
	root := t.TempDir()
	for path, data := range map[string]string{
		"go.mod":  "module fixture\n\ngo 1.27.3\n",
		"main.go": "package fixture\nfunc Answer() int { return 42 }\n",
	} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	prompts := 0
	s := &Session{ProjectRoot: root, Prompt: func(PermissionRequest) ApprovalResponse {
		prompts++

		return ApprovalResponse{Approved: true}
	}}

	for _, command := range []string{"go test ./...", "go test ."} {
		raw, _ := json.Marshal(runCommandArgs{Command: command})
		output := ExecuteWithContext(context.Background(), s, "run_command", string(raw))

		var result commandResult
		if err := json.Unmarshal([]byte(output), &result); err != nil || result.ExitCode != 0 || result.Error != "" {
			t.Fatalf("sandboxed %s failed: %s", command, output)
		}
	}

	if prompts != 1 {
		t.Fatalf("matching commands prompted %d times", prompts)
	}
}

func TestRunCommandDeletionTargets(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "normal.txt"), []byte("disposable"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(root, "build"), 0o755); err != nil {
		t.Fatal(err)
	}

	prompts := 0
	s := &Session{ProjectRoot: root, Prompt: func(PermissionRequest) ApprovalResponse {
		prompts++

		return ApprovalResponse{Approved: true}
	}}

	for _, command := range []string{"rm normal.txt", "rm -rf build"} {
		raw, _ := json.Marshal(runCommandArgs{Command: command})
		output := ExecuteWithContext(context.Background(), s, "run_command", string(raw))

		var result commandResult
		if err := json.Unmarshal([]byte(output), &result); err != nil || result.ExitCode != 0 {
			t.Fatalf("approved deletion failed: %s", output)
		}
	}

	output := ExecuteWithContext(context.Background(), s, "run_command", `{"command":"rm -rf ."}`)
	if !strings.Contains(output, "denied by policy") || prompts != 2 {
		t.Fatalf("root deletion must be blocked without prompting: prompts=%d output=%s", prompts, output)
	}

	if _, err := os.Stat(root); err != nil {
		t.Fatalf("project root was removed: %v", err)
	}

	for _, name := range []string{"normal.txt", "build"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("approved target %s was not removed: %v", name, err)
		}
	}
}

func TestGoDiagnosticHintSkipsProtectedPaths(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "untrusted"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"plain.go", "untrusted/private.go"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte("package demo\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink(filepath.Join(root, "untrusted/private.go"), filepath.Join(root, "alias.go")); err != nil {
		t.Fatal(err)
	}

	output := "/workspace/untrusted/private.go:2:1: synthetic\nalias.go:2:1: synthetic\n./plain.go:1:1: error"

	hint := goDiagnosticHint(root, root, output)
	if !strings.Contains(hint, `"path":"plain.go","offset":1`) || strings.Contains(hint, root) {
		t.Fatalf("unexpected diagnostic hint: %q", hint)
	}
}
