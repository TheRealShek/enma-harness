package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/therealshek/enma-harness/config"
)

// RunCommandTool executes Bash commands through session policy and a fixed sandbox.
type RunCommandTool struct{}

type runCommandArgs struct {
	Command string `json:"command"`
	Cwd     string `json:"cwd"`
}

type commandResult struct {
	Output         string `json:"output"`
	ExitCode       int    `json:"exit_code"`
	Truncated      bool   `json:"truncated,omitempty"`
	Error          string `json:"error,omitempty"`
	SandboxNotice  string `json:"sandbox_notice,omitempty"`
	DiagnosticHint string `json:"diagnostic_hint,omitempty"`
}

func (*RunCommandTool) Name() string { return "run_command" }

func (*RunCommandTool) Description() string {
	return "Run a single literal Bash command inside a Linux sandbox with no network, a clean environment, and a timeout. Inside this sandbox, the project root is mounted at /workspace (use project-relative paths for other tools); host paths are not mounted. cwd defaults to the project root and relative arguments resolve from cwd, so do not prepend cd /workspace && or repeat the cwd prefix. Send one simple command per call without &&, ;, |, >, or 2>&1 (stdout and stderr are already combined and output is bounded). Prefer read_file, list_files, edit_file, and write_file for reading and editing files. Quote globs like rg --files -g '*_test.go' so the shell passes them literally. Sensitive paths are restricted, and destructive or uncertain commands require approval. " + config.RunUntrustedNotice + "."
}

func (*RunCommandTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{"type": "string", "description": "Bash command to execute."},
			"cwd":     map[string]any{"type": "string", "description": "Working directory inside the project, relative to its root."},
		},
		"required":             []string{"command"},
		"additionalProperties": false,
	}
}

// Run uses the same policy boundary as model-originated calls, even for direct callers.
func (*RunCommandTool) Run(rawArgs string) (string, error) {
	root, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get project directory: %w", err)
	}

	return (&Session{ProjectRoot: root}).runCommand(context.Background(), rawArgs), nil
}

// runCommand validates and authorizes an immutable request before launching a subprocess.
func (s *Session) runCommand(ctx context.Context, rawArgs string) string {
	var args runCommandArgs

	decoder := json.NewDecoder(strings.NewReader(rawArgs))
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(&args); err != nil {
		return "error: bad arguments: " + err.Error()
	}

	if err := decoder.Decode(new(any)); err != io.EOF {
		return "error: expected exactly one argument object"
	}

	if strings.TrimSpace(args.Command) == "" || len(args.Command) > config.RunCommandMaxBytes || strings.ContainsRune(args.Command, 0) {
		return "error: command is empty, contains NUL, or exceeds the configured size limit"
	}

	root, dir, err := commandDirectory(s.ProjectRoot, args.Cwd)
	if err != nil {
		return "error: " + err.Error()
	}

	request := analyzeCommand(args.Command, root, dir, s.Tainted)
	if approved, denial := s.authorize(request); !approved {
		return denial
	}

	if err := ctx.Err(); err != nil {
		return "error: " + err.Error()
	}

	result := runSandbox(ctx, root, dir, args.Command)
	if result.ExitCode != 0 && result.Error == "" {
		if words, ok := ParseSimpleCommandArgs(args.Command); ok && len(words) >= 2 && words[0] == "go" &&
			(words[1] == "test" || words[1] == "build" || words[1] == "vet") {
			result.DiagnosticHint = goDiagnosticHint(root, dir, result.Output)
		}
	}

	encoded, _ := json.Marshal(result)

	return string(encoded)
}

var goDiagnostic = regexp.MustCompile(`^([^:\r\n]+[.]go):([1-9][0-9]*):[1-9][0-9]*: `)

// goDiagnosticHint turns one compiler location into a normal, permission-checked read.
func goDiagnosticHint(root, dir, output string) string {
	for line := range strings.SplitSeq(output, "\n") {
		match := goDiagnostic.FindStringSubmatch(line)
		if match == nil {
			continue
		}

		path := match[1]
		switch {
		case strings.HasPrefix(path, config.RunSandboxRoot+"/"):
			path = filepath.Join(root, strings.TrimPrefix(path, config.RunSandboxRoot+"/"))
		case !filepath.IsAbs(path):
			path = filepath.Join(dir, path)
		default:
			continue
		}

		target, err := resolveRealPath(path)
		if err != nil || !trustedPreviewPath(root, path) || !trustedPreviewPath(root, target) {
			continue
		}

		info, err := os.Stat(target)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}

		number, err := strconv.Atoi(match[2])
		if err != nil {
			continue
		}

		label, _ := json.Marshal(formatDisplayPath(root, path))

		return fmt.Sprintf(`Inspect line %d with read_file {"path":%s,"offset":%d,"limit":%d}`,
			number, label, max(1, number-config.CommandDiagnosticLeadLines), config.CommandDiagnosticReadLines)
	}

	return ""
}

// commandOutput drains both streams while preserving the last bytes within the capture cap.
type commandOutput struct {
	mu        sync.Mutex
	data      []byte
	truncated bool
}

func (o *commandOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	written := len(p)

	excess := len(o.data) + len(p) - config.RunOutputMaxBytes
	if excess > 0 {
		o.truncated = true
		dropped := min(excess, len(o.data))
		o.data = o.data[:copy(o.data, o.data[dropped:])]
		p = p[excess-dropped:]
	}

	o.data = append(o.data, p...)

	return written, nil
}
