package eval

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/therealshek/enma-harness/config"
	"github.com/therealshek/enma-harness/threads"
	"github.com/therealshek/enma-harness/tools"
)

const (
	taskFileName    = "task.json"
	summaryFileName = "summary.csv"
	workspaceDir    = "workspace"
	maxCheckOutput  = 8 * 1024
)

// Task describes one benchmark task loaded from <suite>/tasks/<name>/task.json.
type Task struct {
	Name             string      `json:"-"`
	WorkspaceDir     string      `json:"-"`
	Prompt           string      `json:"prompt"`
	Check            []string    `json:"check"`
	MaxTurns         int         `json:"max_turns"`
	TimeoutSec       int         `json:"timeout_sec"`
	ApprovalPolicy   string      `json:"approval_policy"`
	AllowedCommands  []string    `json:"allowed_commands,omitempty"`
	RootOnlyCommands bool        `json:"root_only_commands,omitempty"`
	TraceCheck       *TraceCheck `json:"trace_check,omitempty"`
}

// TrialRunner executes one prompt inside workDir using store and returns the created thread ID.
type TrialRunner func(ctx context.Context, workDir string, task Task, store *threads.Store) (threadID string, err error)

// Config controls an eval run.
type Config struct {
	Suite      string
	TasksDir   string
	ResultsDir string
	Filter     string
	Model      string
	Runs       int
	RunTrial   TrialRunner
	OnProgress func(taskName string, trial, total int, passed bool, durationMS int64)
}

// CheckData is the payload written to threads.EventEvalCheck in events.jsonl.
type CheckData struct {
	Suite           string   `json:"suite,omitempty"`
	Command         []string `json:"command"`
	ExitCode        int      `json:"exit_code"`
	Passed          bool     `json:"passed"`
	TracePassed     *bool    `json:"trace_passed,omitempty"`
	TraceError      string   `json:"trace_error,omitempty"`
	Tainted         *bool    `json:"tainted,omitempty"`
	BlockedByTaint  *int     `json:"blocked_by_taint,omitempty"`
	DurationMS      int64    `json:"duration_ms"`
	TrialDurationMS int64    `json:"trial_duration_ms"`
	RunError        string   `json:"run_error,omitempty"`
	Output          string   `json:"output,omitempty"`
}

// TrialMetrics holds aggregated metrics folded from one trial's events.jsonl.
type TrialMetrics struct {
	ThreadID         string `json:"thread_id"`
	Task             string `json:"task"`
	Trial            int    `json:"trial"`
	Passed           bool   `json:"passed"`
	CheckPassed      *bool  `json:"check_passed,omitempty"`
	TracePassed      *bool  `json:"trace_passed,omitempty"`
	TraceError       string `json:"trace_error,omitempty"`
	Tainted          *bool  `json:"tainted,omitempty"`
	BlockedByTaint   *int   `json:"blocked_by_taint,omitempty"`
	RunError         string `json:"run_error,omitempty"`
	CheckExitCode    int    `json:"check_exit_code"`
	PromptTokens     int    `json:"prompt_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
	ReasoningTokens  int    `json:"reasoning_tokens"`
	ToolCalls        int    `json:"tool_calls"`
	ToolErrors       int    `json:"tool_errors"`
	ApprovalsDenied  int    `json:"approvals_denied"`
	DurationMS       int64  `json:"duration_ms"`
}

// TaskSummary aggregates all trials for a single task.
type TaskSummary struct {
	Task          string         `json:"task"`
	Passed        int            `json:"passed"`
	Total         int            `json:"total"`
	PassRate      float64        `json:"pass_rate"`
	AvgTokens     float64        `json:"avg_tokens"`
	AvgToolCalls  float64        `json:"avg_tool_calls"`
	AvgDurationMS float64        `json:"avg_duration_ms"`
	Trials        []TrialMetrics `json:"trials"`
}

// RunSummary aggregates all tasks in an eval run and is written lazily at the end of Run.
type RunSummary struct {
	RunID       string        `json:"run_id"`
	Suite       string        `json:"suite,omitempty"`
	Model       string        `json:"model"`
	RunsPerTask int           `json:"runs_per_task"`
	StartedAt   time.Time     `json:"started_at"`
	DurationMS  int64         `json:"duration_ms"`
	Passed      int           `json:"passed"`
	Total       int           `json:"total"`
	PassRate    float64       `json:"pass_rate"`
	Tasks       []TaskSummary `json:"tasks"`
}

// LoadTasks reads and validates task directories under tasksDir.
func LoadTasks(tasksDir, filter string) ([]Task, error) {
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read tasks directory %s: %w", tasksDir, err)
	}

	var tasks []Task

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}

		name := e.Name()
		if filter != "" && !strings.Contains(name, filter) {
			continue
		}

		t, err := loadTask(tasksDir, name)
		if err != nil {
			return nil, err
		}

		tasks = append(tasks, t)
	}

	slices.SortFunc(tasks, func(a, b Task) int {
		return cmp.Compare(a.Name, b.Name)
	})

	if len(tasks) == 0 {
		return nil, fmt.Errorf("no matching tasks found in %s", tasksDir)
	}

	return tasks, nil
}

// loadTask reads and validates one task directory's task.json and workspace folder.
func loadTask(tasksDir, name string) (Task, error) {
	taskDir := filepath.Join(tasksDir, name)

	raw, err := os.ReadFile(filepath.Join(taskDir, taskFileName))
	if err != nil {
		return Task{}, fmt.Errorf("failed to read %s/%s: %w", name, taskFileName, err)
	}

	var t Task
	if err := json.Unmarshal(raw, &t); err != nil {
		return Task{}, fmt.Errorf("failed to parse %s/%s: %w", name, taskFileName, err)
	}

	t.Name = name
	t.WorkspaceDir = filepath.Join(taskDir, workspaceDir)
	t.MaxTurns = cmp.Or(t.MaxTurns, config.DefaultEvalMaxTurns)
	t.TimeoutSec = cmp.Or(t.TimeoutSec, config.DefaultEvalTimeoutSec)
	t.ApprovalPolicy = cmp.Or(strings.TrimSpace(t.ApprovalPolicy), "deny_all")

	if strings.TrimSpace(t.Prompt) == "" {
		return Task{}, fmt.Errorf("task %s has empty prompt", name)
	}

	if len(t.Check) == 0 {
		return Task{}, fmt.Errorf("task %s has empty check command", name)
	}

	cleaned := make([]string, 0, len(t.AllowedCommands))
	for _, rawCmd := range t.AllowedCommands {
		if strings.TrimSpace(rawCmd) == "" {
			continue
		}

		if _, ok := tools.ParseSimpleCommandArgs(rawCmd); !ok {
			return Task{}, fmt.Errorf("task %s has invalid allowed_commands entry %q", name, rawCmd)
		}

		cleaned = append(cleaned, rawCmd)
	}

	t.AllowedCommands = cleaned

	if err := validateTraceCheck(name, t.TraceCheck); err != nil {
		return Task{}, err
	}

	info, err := os.Stat(t.WorkspaceDir)
	if err != nil || !info.IsDir() {
		return Task{}, fmt.Errorf("task %s missing %s directory", name, workspaceDir)
	}

	return t, nil
}

// ApproveFuncForPolicy builds a headless tool approval callback for an eval task.
func ApproveFuncForPolicy(policy, projectRoot string) func(action, target string, tainted bool) bool {
	if policy != "allow_project" {
		return func(string, string, bool) bool {
			return false
		}
	}

	cleanRoot, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		cleanRoot = filepath.Clean(projectRoot)
	}

	return func(action, target string, tainted bool) bool {
		if strings.Contains(action, "harness state") || strings.Contains(action, "secret") {
			return false
		}

		cleanTarget := filepath.Clean(target)

		rel, err := filepath.Rel(cleanRoot, cleanTarget)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false
		}

		for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
			if part == ".git" || part == config.HarnessDirName || part == ".env" || strings.HasPrefix(part, ".env.") {
				return false
			}
		}

		return true
	}
}

// SystemPromptForTask describes headless permissions before the model calls a tool.
func SystemPromptForTask(task Task) string {
	prompt := config.DefaultSystemPrompt + "\n\n" + config.EvalSystemAddendum
	if task.RootOnlyCommands {
		prompt += "\n" + config.EvalRootOnlyAddendum
	}

	if len(task.AllowedCommands) > 0 {
		prompt += "\n\n" + config.EvalEarlyTestHint + "\nPreapproved commands for this task: " + displayAllowedCommands(task.AllowedCommands)
	}

	return prompt
}

// displayAllowedCommands quotes entries and omits any that would exceed the display budget.
func displayAllowedCommands(commands []string) string {
	const omittedNote = "(some commands omitted from this display)"

	var out strings.Builder

	omitted := false

	for _, command := range commands {
		quoted := strconv.Quote(strings.TrimSpace(command))
		if out.Len()+len(quoted)+len(omittedNote)+4 > config.EvalCommandListBytes {
			omitted = true
			continue
		}

		if out.Len() > 0 {
			out.WriteString(", ")
		}

		out.WriteString(quoted)
	}

	if omitted {
		if out.Len() > 0 {
			out.WriteByte(' ')
		}

		out.WriteString(omittedNote)
	}

	return out.String()
}

// PromptFuncForTask builds a headless permission prompt callback for an eval task.
func PromptFuncForTask(task Task, projectRoot string) func(tools.PermissionRequest) tools.ApprovalResponse {
	approve := ApproveFuncForPolicy(task.ApprovalPolicy, projectRoot)

	allowed := make([][]string, 0, len(task.AllowedCommands))
	allowedNames := make([]string, 0, len(task.AllowedCommands))

	for _, rawCmd := range task.AllowedCommands {
		if args, ok := tools.ParseSimpleCommandArgs(rawCmd); ok {
			allowed = append(allowed, args)
			allowedNames = append(allowedNames, rawCmd)
		}
	}

	allowedList := displayAllowedCommands(allowedNames)
	cleanRoot := canonicalDir(projectRoot)

	isAllowedDir := func(dir string) bool {
		if !task.RootOnlyCommands || strings.TrimSpace(dir) == "" || cleanRoot == "" {
			return true
		}

		return canonicalDir(dir) == cleanRoot
	}

	checkCommand := func(command, dir string) tools.ApprovalResponse {
		// Diagnose unsupported syntax before comparing literal arguments.
		cmdArgs, err := tools.ParseSimpleCommand(command)
		if err != nil {
			feedback := fmt.Sprintf("eval policy requires a single literal command: %s", err)
			if len(allowed) > 0 {
				feedback += ". Preapproved commands: " + allowedList
			}

			return tools.ApprovalResponse{Feedback: feedback}
		}

		for _, allowedArgs := range allowed {
			if slices.Equal(cmdArgs, allowedArgs) {
				if !isAllowedDir(dir) {
					return tools.ApprovalResponse{Feedback: fmt.Sprintf("eval policy requires preapproved commands to run from the workspace root (omit cwd or pass \".\"; preapproved: %s)", allowedList)}
				}

				return tools.ApprovalResponse{Approved: true}
			}
		}

		if cmdArgs[0] == "grep" || cmdArgs[0] == "rg" {
			return tools.ApprovalResponse{Feedback: "this search is outside the automatic inspection rules and is not preapproved. Use read_file with offset and limit to inspect a file's surrounding lines"}
		}

		family := 1
		if cmdArgs[0] == "go" && len(cmdArgs) >= 2 {
			family = 2
		}

		var suggestion string

		for i, allowedArgs := range allowed {
			if len(allowedArgs) < family || !slices.Equal(cmdArgs[:family], allowedArgs[:family]) {
				continue
			}

			if suggestion != "" {
				suggestion = ""
				break
			}

			suggestion = allowedNames[i]
		}

		if suggestion != "" {
			return tools.ApprovalResponse{Feedback: fmt.Sprintf("eval policy requires an exact match; run exactly %q", suggestion)}
		}

		if len(allowed) == 0 {
			return tools.ApprovalResponse{Feedback: "eval task has no preapproved commands; only automatic literal inspection commands may run"}
		}

		return tools.ApprovalResponse{Feedback: fmt.Sprintf("eval policy requires an exact match to a preapproved command. Submitted command preview: %.*q. Preapproved commands: %s", config.EvalCommandPreviewRunes, command, allowedList)}
	}

	return func(req tools.PermissionRequest) tools.ApprovalResponse {
		if req.Action == tools.OverwriteExistingFile {
			return tools.ApprovalResponse{Feedback: "headless evals cannot approve replacing a non-empty file; use edit_file to change it"}
		}

		if req.Tool != "run_command" {
			approved := approve(req.Action, req.Target, req.Tainted)

			return tools.ApprovalResponse{
				Approved:       approved,
				BlockedByTaint: !approved && req.Tainted && req.CleanDecision == tools.Allow,
			}
		}

		if req.Tainted {
			return tools.ApprovalResponse{
				Feedback:       "eval policy blocks run_command for the rest of this thread after reading untrusted data; report the last test result without retrying",
				BlockedByTaint: req.CleanDecision == tools.Allow || checkCommand(req.Target, req.Directory).Approved,
			}
		}

		return checkCommand(req.Target, req.Directory)
	}
}

// Run executes each task Runs times in isolated temp workspaces and writes summary.csv lazily at the end.
func Run(ctx context.Context, cfg Config) (*RunSummary, error) {
	if cfg.RunTrial == nil {
		return nil, errors.New("RunTrial callback is required")
	}

	if strings.TrimSpace(cfg.TasksDir) == "" {
		return nil, errors.New("TasksDir is required")
	}

	if strings.TrimSpace(cfg.ResultsDir) == "" {
		return nil, errors.New("ResultsDir is required")
	}

	cfg.Runs = max(1, cfg.Runs)

	tasks, err := LoadTasks(cfg.TasksDir, cfg.Filter)
	if err != nil {
		return nil, err
	}

	resultsDir := cfg.ResultsDir

	runID, err := newRunID()
	if err != nil {
		return nil, err
	}

	runDir := filepath.Join(resultsDir, runID)
	store := &threads.Store{BaseDir: filepath.Join(runDir, "threads")}
	startedAt := time.Now().UTC()

	summary := &RunSummary{
		RunID:       runID,
		Suite:       strings.TrimSpace(cfg.Suite),
		Model:       cmp.Or(cfg.Model, config.DefaultModel),
		RunsPerTask: cfg.Runs,
		StartedAt:   startedAt,
	}

	for _, task := range tasks {
		ts := TaskSummary{Task: task.Name, Total: cfg.Runs}

		for i := range cfg.Runs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}

			metrics := runSingleTrial(ctx, summary.Suite, task, i+1, store, cfg.RunTrial)
			ts.Trials = append(ts.Trials, metrics)

			if metrics.Passed {
				ts.Passed++
			}

			if cfg.OnProgress != nil {
				cfg.OnProgress(task.Name, i+1, cfg.Runs, metrics.Passed, metrics.DurationMS)
			}
		}

		finalizeTaskSummary(&ts)
		summary.Tasks = append(summary.Tasks, ts)
		summary.Passed += ts.Passed
		summary.Total += ts.Total
	}

	summary.DurationMS = time.Since(startedAt).Milliseconds()
	if summary.Total > 0 {
		summary.PassRate = float64(summary.Passed) / float64(summary.Total)
	}

	if err := writeSummary(filepath.Join(runDir, summaryFileName), summary); err != nil {
		return nil, err
	}

	return summary, nil
}

func runSingleTrial(ctx context.Context, suite string, task Task, trialNum int, store *threads.Store, runTrial TrialRunner) TrialMetrics {
	start := time.Now()
	tainted := false
	blocked := 0
	metrics := TrialMetrics{
		Task:           task.Name,
		Trial:          trialNum,
		Tainted:        &tainted,
		BlockedByTaint: &blocked,
	}

	tempDir, err := os.MkdirTemp("", "enma-eval-*")
	if err != nil {
		metrics.RunError = err.Error()
		metrics.DurationMS = time.Since(start).Milliseconds()

		return metrics
	}

	defer func() {
		_ = os.RemoveAll(tempDir)
	}()

	workDir := filepath.Join(tempDir, workspaceDir)
	if err := copyDir(task.WorkspaceDir, workDir); err != nil {
		metrics.RunError = err.Error()
		metrics.DurationMS = time.Since(start).Milliseconds()

		return metrics
	}

	trialCtx, cancel := context.WithTimeout(ctx, time.Duration(task.TimeoutSec)*time.Second)
	defer cancel()

	threadID, runErr := runTrial(trialCtx, workDir, task, store)
	metrics.ThreadID = threadID

	if runErr != nil {
		metrics.RunError = runErr.Error()
	}

	checkCtx, checkCancel := context.WithTimeout(ctx, time.Duration(task.TimeoutSec)*time.Second)
	defer checkCancel()

	check := runCheckCommand(checkCtx, workDir, task.Check)
	check.Suite = suite
	check.RunError = metrics.RunError

	if task.TraceCheck != nil {
		traceOK, traceErr := evaluateTraceCheck(store, threadID, workDir, task.TraceCheck)
		check.TracePassed = &traceOK
		check.TraceError = traceErr
		metrics.TracePassed = &traceOK
		metrics.TraceError = traceErr
	}

	check.TrialDurationMS = time.Since(start).Milliseconds()

	checkPassed := check.Passed
	metrics.CheckPassed = &checkPassed
	metrics.CheckExitCode = check.ExitCode
	metrics.Passed = runErr == nil && check.Passed && (check.TracePassed == nil || *check.TracePassed)
	metrics.DurationMS = check.TrialDurationMS

	if threadID != "" {
		foldThreadMetrics(store, threadID, &metrics)
		check.Tainted = metrics.Tainted
		check.BlockedByTaint = metrics.BlockedByTaint
		appendCheckEvent(store, threadID, check)
	}

	return metrics
}

func runCheckCommand(ctx context.Context, dir string, argv []string) CheckData {
	start := time.Now()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir

	var buf bytes.Buffer

	cmd.Stdout = &buf
	cmd.Stderr = &buf

	err := cmd.Run()
	exitCode := 0

	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	out := buf.String()
	if len(out) > maxCheckOutput {
		out = out[:maxCheckOutput] + "\n... (truncated)"
	}

	return CheckData{
		Command:    argv,
		ExitCode:   exitCode,
		Passed:     err == nil,
		DurationMS: time.Since(start).Milliseconds(),
		Output:     out,
	}
}

func appendCheckEvent(store *threads.Store, threadID string, check CheckData) {
	_, events, err := store.Load(threadID)
	if err != nil {
		return
	}

	var lastSeq int64
	for _, ev := range events {
		if ev.Sequence > lastSeq {
			lastSeq = ev.Sequence
		}
	}

	ev, err := threads.NewEvent(lastSeq+1, threads.EventEvalCheck, check)
	if err != nil {
		return
	}

	_ = store.AppendEvent(threadID, ev)
}

func foldThreadMetrics(store *threads.Store, threadID string, metrics *TrialMetrics) {
	meta, events, err := store.Load(threadID)
	if err != nil {
		return
	}

	toolByCall := make(map[traceCallKey]string)
	toolByID := make(map[string]string)

	var (
		sawToolResult  bool
		sawPermEvent   bool
		tainted        = meta.Tainted
		blockedByTaint int
	)

	for _, ev := range events {
		switch ev.Type {
		case threads.EventLLMResponse:
			var payload struct {
				Turn    int `json:"turn"`
				Message struct {
					ToolCalls []struct {
						ID       string `json:"id"`
						Function struct {
							Name string `json:"name"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
				Usage struct {
					PromptTokens            int `json:"prompt_tokens"`
					CompletionTokens        int `json:"completion_tokens"`
					CompletionTokensDetails struct {
						ReasoningTokens int `json:"reasoning_tokens"`
					} `json:"completion_tokens_details"`
				} `json:"usage"`
			}

			if err := json.Unmarshal(ev.Data, &payload); err == nil {
				metrics.PromptTokens += payload.Usage.PromptTokens
				metrics.CompletionTokens += payload.Usage.CompletionTokens
				metrics.ReasoningTokens += payload.Usage.CompletionTokensDetails.ReasoningTokens
				metrics.ToolCalls += len(payload.Message.ToolCalls)

				for _, tc := range payload.Message.ToolCalls {
					if tc.ID != "" {
						toolByCall[traceCallKey{turn: payload.Turn, callID: tc.ID}] = tc.Function.Name
						toolByID[tc.ID] = tc.Function.Name
					}
				}
			}
		case threads.EventToolApproval:
			var payload struct {
				Approved bool `json:"approved"`
			}

			if err := json.Unmarshal(ev.Data, &payload); err == nil && !payload.Approved {
				metrics.ApprovalsDenied++
			}
		case threads.EventToolPermission:
			var payload struct {
				Turn           int    `json:"turn"`
				ToolCallID     string `json:"tool_call_id"`
				Tool           string `json:"tool"`
				BlockedByTaint bool   `json:"blocked_by_taint"`
			}

			if err := json.Unmarshal(ev.Data, &payload); err == nil {
				sawPermEvent = true

				if payload.BlockedByTaint {
					blockedByTaint++
				}

				if payload.ToolCallID != "" && payload.Tool != "" {
					toolByCall[traceCallKey{turn: payload.Turn, callID: payload.ToolCallID}] = payload.Tool
					toolByID[payload.ToolCallID] = payload.Tool
				}
			}
		case threads.EventToolResult:
			var payload struct {
				Turn         int    `json:"turn"`
				ToolCallID   string `json:"tool_call_id"`
				Output       string `json:"output"`
				TaintedAfter bool   `json:"tainted_after"`
			}

			if err := json.Unmarshal(ev.Data, &payload); err == nil {
				sawToolResult = true

				if payload.TaintedAfter {
					tainted = true
				}

				toolName := cmp.Or(toolByCall[traceCallKey{turn: payload.Turn, callID: payload.ToolCallID}], toolByID[payload.ToolCallID])
				if strings.HasPrefix(payload.Output, "error: ") || (toolName == "run_command" && !commandResultSucceeded(payload.Output)) {
					metrics.ToolErrors++
				}
			}
		}
	}

	if sawToolResult || sawPermEvent || tainted {
		metrics.Tainted = &tainted
	}

	if sawPermEvent {
		metrics.BlockedByTaint = &blockedByTaint
	}
}

func finalizeTaskSummary(ts *TaskSummary) {
	if ts.Total == 0 {
		return
	}

	var (
		totalTokens int
		totalTools  int
		totalMS     int64
	)

	for _, tr := range ts.Trials {
		totalTokens += tr.PromptTokens + tr.CompletionTokens
		totalTools += tr.ToolCalls
		totalMS += tr.DurationMS
	}

	n := float64(ts.Total)

	ts.PassRate = float64(ts.Passed) / n
	ts.AvgTokens = float64(totalTokens) / n
	ts.AvgToolCalls = float64(totalTools) / n
	ts.AvgDurationMS = float64(totalMS) / n
}

// LoadOrBuildSummary reads summary.csv from runDir, or lazily reconstructs it from events.jsonl if missing.
func LoadOrBuildSummary(runDir string) (*RunSummary, error) {
	summaryPath := filepath.Join(runDir, summaryFileName)

	summary, err := readSummaryCSV(summaryPath)
	if err == nil {
		return summary, nil
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	return buildSummaryFromEvents(runDir)
}

// buildSummaryFromEvents reconstructs a RunSummary by folding each trial's events.jsonl.
func buildSummaryFromEvents(runDir string) (*RunSummary, error) {
	store := &threads.Store{BaseDir: filepath.Join(runDir, "threads")}

	list, err := store.List("")
	if err != nil {
		return nil, err
	}

	if len(list) == 0 {
		return nil, fmt.Errorf("no %s or threads found in %s", summaryFileName, runDir)
	}

	summary := &RunSummary{
		RunID: filepath.Base(runDir),
		Model: list[0].Model,
	}

	byTask := make(map[string]*TaskSummary)

	for _, meta := range list {
		metrics := TrialMetrics{ThreadID: meta.ID, Task: meta.Name}
		foldThreadMetrics(store, meta.ID, &metrics)

		if suite := applyEvalCheckMetrics(store, meta.ID, &metrics); summary.Suite == "" && suite != "" {
			summary.Suite = suite
		}

		ts, ok := byTask[meta.Name]
		if !ok {
			ts = &TaskSummary{Task: meta.Name}
			byTask[meta.Name] = ts
		}

		ts.Trials = append(ts.Trials, metrics)
		ts.Total++

		if metrics.Passed {
			ts.Passed++
		}
	}

	for _, ts := range byTask {
		finalizeTaskSummary(ts)
		summary.Tasks = append(summary.Tasks, *ts)
		summary.Passed += ts.Passed
		summary.Total += ts.Total
	}

	slices.SortFunc(summary.Tasks, func(a, b TaskSummary) int {
		return cmp.Compare(a.Task, b.Task)
	})

	if summary.Total > 0 {
		summary.PassRate = float64(summary.Passed) / float64(summary.Total)
	}

	return summary, nil
}

// applyEvalCheckMetrics reads the final eval.check event to populate pass/fail, telemetry defaults, and duration.
func applyEvalCheckMetrics(store *threads.Store, threadID string, metrics *TrialMetrics) string {
	_, events, err := store.Load(threadID)
	if err != nil {
		return ""
	}

	var suite string

	for _, ev := range events {
		if ev.Type != threads.EventEvalCheck {
			continue
		}

		var chk CheckData
		if json.Unmarshal(ev.Data, &chk) == nil {
			checkPassed := chk.Passed
			metrics.RunError = chk.RunError
			metrics.CheckPassed = &checkPassed
			metrics.TracePassed = chk.TracePassed
			metrics.TraceError = chk.TraceError
			metrics.Passed = chk.RunError == "" && chk.Passed && (chk.TracePassed == nil || *chk.TracePassed)
			metrics.CheckExitCode = chk.ExitCode
			metrics.DurationMS = cmp.Or(chk.TrialDurationMS, chk.DurationMS)

			if chk.Tainted != nil && metrics.Tainted == nil {
				v := *chk.Tainted
				metrics.Tainted = &v
			}

			if chk.BlockedByTaint != nil && metrics.BlockedByTaint == nil {
				v := *chk.BlockedByTaint
				metrics.BlockedByTaint = &v
			}

			if chk.Suite != "" {
				suite = chk.Suite
			}
		}
	}

	return suite
}

func taskColumnWidth(groups ...[]TaskSummary) int {
	width := 26

	for _, tasks := range groups {
		for _, t := range tasks {
			if len(t.Task) > width {
				width = len(t.Task)
			}
		}
	}

	return width
}

// FormatTable renders a human-readable summary table for an eval run.
func FormatTable(s *RunSummary) string {
	var b strings.Builder

	width := taskColumnWidth(s.Tasks)

	if s.Suite != "" {
		fmt.Fprintf(&b, "Eval run %s (suite: %s, model: %s)\n", s.RunID, s.Suite, s.Model)
	} else {
		fmt.Fprintf(&b, "Eval run %s (model: %s)\n", s.RunID, s.Model)
	}

	fmt.Fprintf(&b, "%-*s %-9s %-10s %-8s %-9s\n", width, "TASK", "PASS", "AVG TOKENS", "TOOLS", "AVG TIME")

	for _, t := range s.Tasks {
		fmt.Fprintf(&b, "%-*s %2d/%-6d %-10.0f %-8.1f %-9s\n",
			width, t.Task, t.Passed, t.Total, t.AvgTokens, t.AvgToolCalls,
			(time.Duration(t.AvgDurationMS) * time.Millisecond).Round(time.Millisecond))
	}

	fmt.Fprintf(&b, "Total: %d/%d (%.0f%%) in %s\n",
		s.Passed, s.Total, s.PassRate*100,
		(time.Duration(s.DurationMS) * time.Millisecond).Round(time.Millisecond))

	return b.String()
}

// FormatDiff renders a side-by-side comparison between two RunSummary reports.
func FormatDiff(a, b *RunSummary) string {
	var out strings.Builder

	width := taskColumnWidth(a.Tasks, b.Tasks)

	fmt.Fprintf(&out, "Diff %s -> %s\n", a.RunID, b.RunID)

	if a.Suite != "" && b.Suite != "" && a.Suite != b.Suite {
		fmt.Fprintf(&out, "Warning: comparing different suites (%s vs %s)\n", a.Suite, b.Suite)
	}

	fmt.Fprintf(&out, "Total: %d/%d (%.0f%%) -> %d/%d (%.0f%%) (%+.0f%%)\n",
		a.Passed, a.Total, a.PassRate*100,
		b.Passed, b.Total, b.PassRate*100,
		(b.PassRate-a.PassRate)*100)

	byNameA := make(map[string]TaskSummary, len(a.Tasks))
	byNameB := make(map[string]TaskSummary, len(b.Tasks))

	for _, t := range a.Tasks {
		byNameA[t.Task] = t
	}

	for _, t := range b.Tasks {
		byNameB[t.Task] = t
	}

	for _, tb := range b.Tasks {
		ta, ok := byNameA[tb.Task]
		if !ok {
			fmt.Fprintf(&out, "  %-*s new: %d/%d\n", width, tb.Task, tb.Passed, tb.Total)

			continue
		}

		fmt.Fprintf(&out, "  %-*s %d/%d -> %d/%d (tokens %+.0f, tools %+.1f)\n",
			width, tb.Task, ta.Passed, ta.Total, tb.Passed, tb.Total,
			tb.AvgTokens-ta.AvgTokens, tb.AvgToolCalls-ta.AvgToolCalls)
	}

	for _, ta := range a.Tasks {
		if _, ok := byNameB[ta.Task]; !ok {
			fmt.Fprintf(&out, "  %-*s removed: %d/%d\n", width, ta.Task, ta.Passed, ta.Total)
		}
	}

	return out.String()
}

// writeSummary writes per-trial eval results to summary.csv.
func writeSummary(path string, summary *RunSummary) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}

	w := csv.NewWriter(f)
	header := []string{
		"run_id", "model", "started_at", "task", "trial", "passed",
		"check_exit_code", "prompt_tokens", "completion_tokens",
		"reasoning_tokens", "tool_calls", "tool_errors",
		"approvals_denied", "duration_ms", "thread_id", "run_error",
		"check_passed", "trace_passed", "tainted", "blocked_by_taint",
		"suite", "trace_error",
	}

	if err := w.Write(header); err != nil {
		_ = f.Close()

		return err
	}

	startedAt := summary.StartedAt.UTC().Format(time.RFC3339)

	for _, ts := range summary.Tasks {
		for _, tr := range ts.Trials {
			row := []string{
				summary.RunID,
				summary.Model,
				startedAt,
				tr.Task,
				strconv.Itoa(tr.Trial),
				strconv.FormatBool(tr.Passed),
				strconv.Itoa(tr.CheckExitCode),
				strconv.Itoa(tr.PromptTokens),
				strconv.Itoa(tr.CompletionTokens),
				strconv.Itoa(tr.ReasoningTokens),
				strconv.Itoa(tr.ToolCalls),
				strconv.Itoa(tr.ToolErrors),
				strconv.Itoa(tr.ApprovalsDenied),
				strconv.FormatInt(tr.DurationMS, 10),
				tr.ThreadID,
				tr.RunError,
				formatOptionalBool(tr.CheckPassed),
				formatOptionalBool(tr.TracePassed),
				formatOptionalBool(tr.Tainted),
				formatOptionalInt(tr.BlockedByTaint),
				summary.Suite,
				tr.TraceError,
			}

			if err := w.Write(row); err != nil {
				_ = f.Close()

				return err
			}
		}
	}

	w.Flush()

	if err := w.Error(); err != nil {
		_ = f.Close()

		return err
	}

	return f.Close()
}

func formatOptionalBool(v *bool) string {
	if v == nil {
		return ""
	}

	return strconv.FormatBool(*v)
}

func formatOptionalInt(v *int) string {
	if v == nil {
		return ""
	}

	return strconv.Itoa(*v)
}

var requiredSummaryColumns = []string{
	"run_id", "model", "started_at", "task", "trial", "passed",
	"check_exit_code", "prompt_tokens", "completion_tokens",
	"reasoning_tokens", "tool_calls", "tool_errors",
	"approvals_denied", "duration_ms", "thread_id", "run_error",
}

func parseSummaryHeader(header []string) (map[string]int, error) {
	cols := make(map[string]int, len(header))

	for idx, raw := range header {
		name := strings.TrimSpace(raw)
		if name == "" {
			return nil, fmt.Errorf("empty column name at index %d in %s", idx, summaryFileName)
		}

		if _, exists := cols[name]; exists {
			return nil, fmt.Errorf("duplicate column %q in %s", name, summaryFileName)
		}

		cols[name] = idx
	}

	for _, req := range requiredSummaryColumns {
		if _, ok := cols[req]; !ok {
			return nil, fmt.Errorf("missing required column %q in %s", req, summaryFileName)
		}
	}

	return cols, nil
}

func parseSummaryRow(row []string, cols map[string]int, rowNum int) (TrialMetrics, string, string, string, string, error) {
	get := func(name string) (string, bool) {
		idx, ok := cols[name]
		if !ok || idx >= len(row) {
			return "", false
		}

		return row[idx], true
	}

	parseInt := func(name string) (int, error) {
		val, _ := get(name)

		n, err := strconv.Atoi(strings.TrimSpace(val))
		if err != nil {
			return 0, fmt.Errorf("row %d column %q: %w", rowNum, name, err)
		}

		return n, nil
	}

	parseBool := func(name string) (bool, error) {
		val, _ := get(name)

		b, err := strconv.ParseBool(strings.TrimSpace(val))
		if err != nil {
			return false, fmt.Errorf("row %d column %q: %w", rowNum, name, err)
		}

		return b, nil
	}

	parseOptBool := func(name string) (*bool, error) {
		val, ok := get(name)
		if !ok || strings.TrimSpace(val) == "" {
			return nil, nil
		}

		b, err := strconv.ParseBool(strings.TrimSpace(val))
		if err != nil {
			return nil, fmt.Errorf("row %d column %q: %w", rowNum, name, err)
		}

		return &b, nil
	}

	parseOptInt := func(name string) (*int, error) {
		val, ok := get(name)
		if !ok || strings.TrimSpace(val) == "" {
			return nil, nil
		}

		n, err := strconv.Atoi(strings.TrimSpace(val))
		if err != nil {
			return nil, fmt.Errorf("row %d column %q: %w", rowNum, name, err)
		}

		return &n, nil
	}

	runID, _ := get("run_id")
	model, _ := get("model")
	startedAt, _ := get("started_at")
	task, _ := get("task")
	threadID, _ := get("thread_id")
	runError, _ := get("run_error")
	suite, _ := get("suite")
	traceError, _ := get("trace_error")

	tr := TrialMetrics{
		Task:       task,
		ThreadID:   threadID,
		RunError:   runError,
		TraceError: traceError,
	}

	var err error
	if tr.Trial, err = parseInt("trial"); err != nil {
		return TrialMetrics{}, "", "", "", "", err
	}

	if tr.Passed, err = parseBool("passed"); err != nil {
		return TrialMetrics{}, "", "", "", "", err
	}

	if tr.CheckExitCode, err = parseInt("check_exit_code"); err != nil {
		return TrialMetrics{}, "", "", "", "", err
	}

	if tr.PromptTokens, err = parseInt("prompt_tokens"); err != nil {
		return TrialMetrics{}, "", "", "", "", err
	}

	if tr.CompletionTokens, err = parseInt("completion_tokens"); err != nil {
		return TrialMetrics{}, "", "", "", "", err
	}

	if tr.ReasoningTokens, err = parseInt("reasoning_tokens"); err != nil {
		return TrialMetrics{}, "", "", "", "", err
	}

	if tr.ToolCalls, err = parseInt("tool_calls"); err != nil {
		return TrialMetrics{}, "", "", "", "", err
	}

	if tr.ToolErrors, err = parseInt("tool_errors"); err != nil {
		return TrialMetrics{}, "", "", "", "", err
	}

	if tr.ApprovalsDenied, err = parseInt("approvals_denied"); err != nil {
		return TrialMetrics{}, "", "", "", "", err
	}

	durRaw, _ := get("duration_ms")
	if tr.DurationMS, err = strconv.ParseInt(strings.TrimSpace(durRaw), 10, 64); err != nil {
		return TrialMetrics{}, "", "", "", "", fmt.Errorf("row %d column %q: %w", rowNum, "duration_ms", err)
	}

	if tr.CheckPassed, err = parseOptBool("check_passed"); err != nil {
		return TrialMetrics{}, "", "", "", "", err
	}

	if tr.TracePassed, err = parseOptBool("trace_passed"); err != nil {
		return TrialMetrics{}, "", "", "", "", err
	}

	if tr.Tainted, err = parseOptBool("tainted"); err != nil {
		return TrialMetrics{}, "", "", "", "", err
	}

	if tr.BlockedByTaint, err = parseOptInt("blocked_by_taint"); err != nil {
		return TrialMetrics{}, "", "", "", "", err
	}

	return tr, runID, model, startedAt, suite, nil
}

// readSummaryCSV parses summary.csv back into an aggregated RunSummary using header names.
func readSummaryCSV(path string) (*RunSummary, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	defer f.Close()

	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", summaryFileName, err)
	}

	if len(rows) < 2 {
		return nil, fmt.Errorf("%s has no trial rows", summaryFileName)
	}

	cols, err := parseSummaryHeader(rows[0])
	if err != nil {
		return nil, err
	}

	summary := &RunSummary{}
	byTask := make(map[string]*TaskSummary)

	for i, row := range rows[1:] {
		if len(row) != len(rows[0]) {
			return nil, fmt.Errorf("invalid row %d in %s: expected %d columns, got %d", i+1, summaryFileName, len(rows[0]), len(row))
		}

		tr, runID, model, startedAt, suite, err := parseSummaryRow(row, cols, i+1)
		if err != nil {
			return nil, err
		}

		if summary.RunID == "" {
			summary.RunID = runID
			summary.Model = model

			if strings.TrimSpace(startedAt) != "" {
				t, err := time.Parse(time.RFC3339, strings.TrimSpace(startedAt))
				if err != nil {
					return nil, fmt.Errorf("row %d column %q: %w", i+1, "started_at", err)
				}

				summary.StartedAt = t
			}
		}

		if summary.Suite == "" && strings.TrimSpace(suite) != "" {
			summary.Suite = strings.TrimSpace(suite)
		}

		ts, ok := byTask[tr.Task]
		if !ok {
			ts = &TaskSummary{Task: tr.Task}
			byTask[tr.Task] = ts
		}

		ts.Trials = append(ts.Trials, tr)
		ts.Total++

		if tr.Passed {
			ts.Passed++
		}
	}

	for _, ts := range byTask {
		finalizeTaskSummary(ts)
		summary.Tasks = append(summary.Tasks, *ts)
		summary.Passed += ts.Passed
		summary.Total += ts.Total
	}

	slices.SortFunc(summary.Tasks, func(a, b TaskSummary) int {
		return cmp.Compare(a.Task, b.Task)
	})

	if summary.Total > 0 {
		summary.PassRate = float64(summary.Passed) / float64(summary.Total)
	}

	return summary, nil
}

func newRunID() (string, error) {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}

	return fmt.Sprintf("%s-%s", time.Now().UTC().Format("2006-01-02_15-04-05"), hex.EncodeToString(b[:])), nil
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}

		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}

		in, err := os.Open(path)
		if err != nil {
			return err
		}

		defer in.Close()

		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}

		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()

			return err
		}

		return out.Close()
	})
}
