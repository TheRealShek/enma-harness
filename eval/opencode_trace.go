package eval

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/therealshek/enma-harness/config"
	"github.com/therealshek/enma-harness/threads"
)

const runMetadataName = "run.json"

type openCodeRunMetadata struct {
	Harness string `json:"harness"`
	Version string `json:"harness_version"`
	Model   string `json:"model"`
	APIURL  string `json:"api_url"`
}

func (r *OpenCodeRunner) writeRunMetadata(dir string) error {
	data, err := json.MarshalIndent(openCodeRunMetadata{"opencode", r.version, r.model, r.endpoint.String()}, "", "  ")
	if err != nil {
		return err
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	return os.WriteFile(filepath.Join(dir, runMetadataName), data, 0o600)
}

func readRunHarness(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, runMetadataName))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("read eval run metadata: %w", err)
	}

	var metadata openCodeRunMetadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		return "", fmt.Errorf("parse eval run metadata: %w", err)
	}

	return metadata.Harness, nil
}

func readOpenCodeTrace(store *threads.Store, id, command string, metrics *TrialMetrics) (bool, string) {
	if id == "" {
		return false, "missing OpenCode trial"
	}

	log, err := os.Open(filepath.Join(store.BaseDir, id, openCodeTrace))
	if err != nil {
		return false, fmt.Sprintf("open OpenCode trace: %v", err)
	}

	defer log.Close()

	return verifyOpenCodeTrace(log, command, metrics)
}

type openCodeEvent struct {
	Type string
	Part struct {
		Tool      string
		MessageID string
		Tokens    struct {
			Input, Output, Reasoning int
			Cache                    struct{ Read int }
		}
		State struct {
			Status   string
			Input    struct{ Command, Workdir string }
			Time     struct{ Start, End int64 }
			Metadata struct {
				Metadata struct{ Exit *int }
			}
		}
	}
}

// verifyOpenCodeTrace checks completed tool events, including the ordering of overlapping calls.
func verifyOpenCodeTrace(trace io.Reader, command string, metrics *TrialMetrics) (bool, string) {
	scanner := bufio.NewScanner(trace)
	scanner.Buffer(make([]byte, 64*1024), config.OpenCodeTraceBytes)

	var (
		lastEdit, testStart      int64
		step, editStep, testStep int
	)

	steps := make(map[string]int)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		var event openCodeEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return false, fmt.Sprintf("invalid OpenCode trace event: %v", err)
		}

		if event.Type == "step_start" && event.Part.MessageID != "" {
			step++
			steps[event.Part.MessageID] = step
		}

		if event.Type == "step_finish" {
			tokens := event.Part.Tokens
			metrics.PromptTokens += tokens.Input + tokens.Cache.Read
			metrics.CompletionTokens += tokens.Output
			metrics.ReasoningTokens += tokens.Reasoning
		}

		if event.Type != "tool_use" {
			continue
		}

		metrics.ToolCalls++
		state := event.Part.State
		toolStep := steps[event.Part.MessageID]

		if state.Status != "completed" {
			metrics.ToolErrors++

			continue
		}

		switch event.Part.Tool {
		case "edit", "write", "patch":
			if state.Time.End <= 0 {
				return false, "OpenCode edit event has no completion time"
			}

			if toolStep > editStep || (toolStep == editStep && state.Time.End > lastEdit) {
				lastEdit = state.Time.End
				editStep = toolStep
			}
		case "shell":
			exit := state.Metadata.Metadata.Exit
			workDir := cmp.Or(state.Input.Workdir, config.RunSandboxRoot)
			cmd, effectiveDir := normalizeOpenCodeShellCommand(state.Input.Command, workDir)

			if exit != nil && *exit != 0 {
				metrics.ToolErrors++
			}

			if exit != nil && *exit == 0 && cmd == command &&
				(effectiveDir == "." || filepath.Clean(effectiveDir) == config.RunSandboxRoot) {
				if toolStep > testStep || (toolStep == testStep && state.Time.Start > testStart) {
					testStart = state.Time.Start
					testStep = toolStep
				}
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return false, fmt.Sprintf("read OpenCode trace: %v", err)
	}

	// OpenCode starts bookkeeping for the next model step before the previous
	// tool's completion timestamp. Steps order calls across that boundary.
	if command != "" && (lastEdit == 0 || testStart == 0 || testStep < editStep ||
		(testStep == editStep && testStart < lastEdit)) {
		return false, fmt.Sprintf("missing passing root run of %q after final workspace edit", command)
	}

	return true, ""
}

// normalizeOpenCodeShellCommand unwraps a single leading root cd wrapper so trace checks match OpenCode's permission matcher.
func normalizeOpenCodeShellCommand(rawCommand, workDir string) (string, string) {
	cmd := strings.Trim(rawCommand, " \t\n\r")

	if rest, ok := strings.CutPrefix(cmd, "cd "+config.RunSandboxRoot+" && "); ok {
		return strings.Trim(rest, " \t\n\r"), config.RunSandboxRoot
	}

	if rest, ok := strings.CutPrefix(cmd, "cd . && "); ok {
		return strings.Trim(rest, " \t\n\r"), workDir
	}

	return cmd, workDir
}

func patchCounts(task TaskSummary) (passed, graded int) {
	for _, trial := range task.Trials {
		if trial.CheckPassed != nil {
			graded++

			if *trial.CheckPassed {
				passed++
			}
		}
	}

	return passed, graded
}

func formatPatchDiff(a, b *RunSummary) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Patch diff %s (%s) -> %s (%s)\n",
		a.RunID, cmp.Or(a.Harness, "enma"), b.RunID, cmp.Or(b.Harness, "enma"))

	if a.Suite != "" && b.Suite != "" && a.Suite != b.Suite {
		fmt.Fprintf(&out, "Warning: comparing different suites (%s vs %s)\n", a.Suite, b.Suite)
	}

	if a.Model != b.Model {
		fmt.Fprintf(&out, "Warning: comparing different models (%s vs %s)\n", a.Model, b.Model)
	}

	matches := 0

	for _, left := range a.Tasks {
		for _, right := range b.Tasks {
			if left.Task != right.Task {
				continue
			}

			matches++
			x, nx := patchCounts(left)

			y, ny := patchCounts(right)
			if nx == 0 || ny == 0 {
				fmt.Fprintf(&out, "  %s has no patch grades on one side of the comparison\n", left.Task)

				continue
			}

			fmt.Fprintf(&out, "  %s %d/%d -> %d/%d (completed grades)\n", left.Task, x, nx, y, ny)
		}
	}

	if matches == 0 {
		out.WriteString("No shared tasks to compare.\n")
	}

	return out.String()
}
