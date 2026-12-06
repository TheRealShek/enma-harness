package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
