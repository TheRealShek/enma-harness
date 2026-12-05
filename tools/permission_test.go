package tools

import (
	"strings"
	"testing"
)

func TestSessionGrantsAndOverrides(t *testing.T) {
	root := t.TempDir()
	prompts := 0
	s := &Session{ProjectRoot: root, Prompt: func(PermissionRequest) ApprovalResponse {
		prompts++

		return ApprovalResponse{Approved: true}
	}}

	for _, command := range []string{"go test ./one", "go test ./two"} {
		if ok, denial := s.authorize(analyzeCommand(command, root, root, false)); !ok {
			t.Fatal(denial)
		}
	}

	if prompts != 1 {
		t.Fatalf("matching command family prompted %d times", prompts)
	}

	for _, command := range []string{"go test -race ./one", "go test ./one && rm file", "rm file", "rm file"} {
		s.authorize(analyzeCommand(command, root, root, false))
	}

	if prompts != 5 {
		t.Fatalf("new flags, compound and destructive commands must ask: %d prompts", prompts)
	}

	if ok, _ := s.authorize(analyzeCommand("rm -rf .", root, root, false)); ok || prompts != 5 {
		t.Fatal("mandatory denial must not prompt or execute")
	}

	s.Tainted = true
	s.authorize(analyzeCommand("go test ./one", root, root, true))

	if prompts != 6 {
		t.Fatal("taint must override existing grants")
	}

	s.Tainted = false
	s.ClearGrants()
	s.authorize(analyzeCommand("go test ./one", root, root, false))

	if prompts != 7 {
		t.Fatal("clearing a session must expire grants")
	}
}

func TestFeedbackAndHeadlessReject(t *testing.T) {
	root := t.TempDir()
	req := analyzeCommand("go test ./...", root, root, false)
	s := &Session{Prompt: func(PermissionRequest) ApprovalResponse {
		return ApprovalResponse{Approved: true, Feedback: "Inspect the diff first."}
	}}

	if ok, output := s.authorize(req); ok || !strings.Contains(output, "Inspect the diff first.") || len(s.grants) != 0 {
		t.Fatalf("feedback must reject without granting: %q", output)
	}

	// Existing file-tool eval approvals must not implicitly approve shell execution.
	s = &Session{Approve: func(string, string, bool) bool { return true }}
	if ok, output := s.authorize(req); ok || !strings.Contains(output, req.Reason) {
		t.Fatalf("headless shell request inherited a legacy file approval or omitted reason: %q", output)
	}
}
