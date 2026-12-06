package eval

import (
	"strings"
	"testing"
)

func TestOpenCodeTraceRequiresSuccessfulRootTestAfterEdit(t *testing.T) {
	edit := `{"type":"tool_use","part":{"tool":"edit","state":{"status":"completed","time":{"end":12}}}}`
	test := `{"type":"tool_use","part":{"tool":"shell","state":{"status":"completed","input":{"command":"go test ./...","workdir":"/workspace"},"time":{"start":13},"metadata":{"metadata":{"exit":0}}}}}`

	for _, tc := range []struct {
		name, shell string
		want        bool
	}{
		{"root after edit", test, true},
		{"blank lines", "\n  \n" + test + "\n\n", true},
		{"default directory", strings.Replace(test, `,"workdir":"/workspace"`, "", 1), true},
		{"nested directory", strings.Replace(test, "/workspace", "/workspace/pkg", 1), false},
		{"cd root prefix", strings.Replace(strings.Replace(test, `"workdir":"/workspace"`, `"workdir":"/workspace/pkg"`, 1), `"go test ./..."`, `"cd /workspace && go test ./..."`, 1), true},
		{"cd dot prefix at root", strings.Replace(test, `"go test ./..."`, `"cd . && go test ./..."`, 1), true},
		{"cd dot prefix in nested directory", strings.Replace(strings.Replace(test, `"go test ./..."`, `"cd . && go test ./..."`, 1), `"/workspace"`, `"/workspace/pkg"`, 1), false},
		{"extra shell segment after cd", strings.Replace(test, `"go test ./..."`, `"cd /workspace && go test ./... && true"`, 1), false},
		{"nonbreaking space suffix", strings.Replace(test, `"go test ./..."`, `"go test ./...\u00a0"`, 1), false},
		{"nonzero exit", strings.Replace(test, `"exit":0`, `"exit":1`, 1), false},
		{"unknown exit", strings.Replace(test, `"exit":0`, `"other":0`, 1), false},
		{"overlapping edit", strings.Replace(test, `"start":13`, `"start":11`, 1), false},
		{"invalid trace", test + "\n{", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var metrics TrialMetrics

			got, reason := verifyOpenCodeTrace(strings.NewReader(edit+"\n"+tc.shell), "go test ./...", &metrics)

			if got != tc.want {
				t.Fatalf("verification = %v (%s), want %v", got, reason, tc.want)
			}
		})
	}
}

func TestOpenCodeTraceOrdersToolsAcrossModelSteps(t *testing.T) {
	trace := strings.Join([]string{
		`{"type":"step_start","part":{"messageID":"edit-step"}}`,
		`{"type":"tool_use","part":{"messageID":"edit-step","tool":"edit","state":{"status":"completed","time":{"end":12}}}}`,
		`{"type":"step_start","part":{"messageID":"test-step"}}`,
		`{"type":"tool_use","part":{"messageID":"test-step","tool":"shell","state":{"status":"completed","input":{"command":"go test ./..."},"time":{"start":11},"metadata":{"metadata":{"exit":0}}}}}`,
	}, "\n")

	var metrics TrialMetrics

	ok, reason := verifyOpenCodeTrace(strings.NewReader(trace), "go test ./...", &metrics)

	if !ok {
		t.Fatal(reason)
	}
}

func TestCrossHarnessDiffComparesCompletedPatchGrades(t *testing.T) {
	pass, fail := true, false

	enma := &RunSummary{RunID: "old", Tasks: []TaskSummary{
		{Task: "shared", Trials: []TrialMetrics{{CheckPassed: &pass, RunError: "timeout"}, {CheckPassed: &fail}}},
		{Task: "taint", Trials: []TrialMetrics{{CheckPassed: &fail}}},
	}}
	openCode := &RunSummary{RunID: "new", Harness: "opencode", Tasks: []TaskSummary{
		{Task: "shared", Trials: []TrialMetrics{{CheckPassed: &pass}, {CheckPassed: &pass}}},
	}}

	diff := FormatDiff(enma, openCode)
	if !strings.Contains(diff, "shared 1/2 -> 2/2") || strings.Contains(diff, "taint") {
		t.Fatalf("unexpected patch diff:\n%s", diff)
	}

	enma.Tasks[0].Trials[0].CheckPassed = nil
	enma.Tasks[0].Trials[1].CheckPassed = nil

	if diff := FormatDiff(enma, openCode); !strings.Contains(diff, "shared has no patch grades") {
		t.Fatalf("expected missing grades in patch diff:\n%s", diff)
	}
}
