package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/build"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/therealshek/enma-harness/config"
)

// Tool defines the contract for any executable tool exposed to the model.
type Tool interface {
	Name() string
	Description() string
	Parameters() map[string]any
	Run(rawArgs string) (string, error)
}

// Session tracks the project root, taint state, and approval callbacks for tool calls.
type Session struct {
	ProjectRoot   string
	Tainted       bool
	DisableGrants bool
	Approve       func(action, target string, tainted bool) bool
	OnApproval    func(action, target string, tainted, approved bool)
	Prompt        func(PermissionRequest) ApprovalResponse
	OnPermission  func(PermissionEvent)
	grants        map[string]bool
}

// All lists every active tool available in the harness.
var All = []Tool{
	&ReadFileTool{},
	&ListFilesTool{},
	&EditFileTool{},
	&WriteFileTool{},
	&RunCommandTool{},
	&ReadToolResultTool{},
}

// Specs formats registered tools into the OpenAI function schema expected by the API.
func Specs() []any {
	var out []any

	for _, t := range All {
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name(),
				"description": t.Description(),
				"parameters":  t.Parameters(),
			},
		})
	}

	return out
}

// Execute runs a tool with a default session rooted at the current working directory.
func Execute(name, rawArgs string) string {
	wd, _ := os.Getwd()

	return ExecuteWithSession(&Session{ProjectRoot: wd}, name, rawArgs)
}

// ExecuteWithSession enforces path, symlink, and taint approval gates before running a tool.
func ExecuteWithSession(s *Session, name, rawArgs string) string {
	return ExecuteWithContext(context.Background(), s, name, rawArgs)
}

// ExecuteWithContext enforces tool policy and propagates cancellation into commands.
func ExecuteWithContext(ctx context.Context, s *Session, name, rawArgs string) string {
	if err := ctx.Err(); err != nil {
		return "error: " + err.Error()
	}

	t := findTool(name)
	if t == nil {
		return "error: unknown tool " + name
	}

	if s == nil {
		wd, _ := os.Getwd()
		s = &Session{ProjectRoot: wd}
	}

	if name == "run_command" {
		return s.runCommand(ctx, rawArgs)
	}

	realRoot, err := resolveRealPath(s.ProjectRoot)
	if err != nil {
		realRoot = filepath.Clean(s.ProjectRoot)
	}

	realTarget, displayLabel, normalizedArgs, hasPath := prepareToolPath(s.ProjectRoot, name, rawArgs)

	if hasPath {
		if action, needsApproval := requiredApproval(s.Tainted, name, realRoot, realTarget); needsApproval {
			req := PermissionRequest{Tool: name, Action: action, Target: realTarget,
				Decision: Ask, Reason: action, Scope: "this action on this exact path"}
			if s.Tainted {
				if _, cleanNeedsApproval := requiredApproval(false, name, realRoot, realTarget); !cleanNeedsApproval {
					req.CleanDecision = Allow
				}
			}

			if approved, denial := s.authorize(req); !approved {
				if isReadTool(name) {
					if stripped, ok := stripWorkspacePrefix(displayLabel); ok {
						return fmt.Sprintf("%s (use project-relative path %q instead of workspace prefix)", denial, stripped)
					}
				}

				return denial
			}
		}
	}

	var out string

	switch tool := t.(type) {
	case *EditFileTool:
		preview := hasPath && !filepath.IsAbs(displayLabel) && trustedPreviewPath(realRoot, realTarget) &&
			trustedPreviewPath(realRoot, filepath.Join(realRoot, displayLabel))
		out, err = tool.runEdit(normalizedArgs, displayLabel, preview)
	case *WriteFileTool:
		if !hasPath {
			out, err = tool.Run(normalizedArgs)
			break
		}

		out, err = tool.runWrite(normalizedArgs, displayLabel, func() string {
			approved, denial := s.authorize(PermissionRequest{
				Tool: name, Action: OverwriteExistingFile, Target: realTarget, Decision: Ask,
				Reason: "replacing a non-empty file requires fresh approval",
			})
			if !approved {
				return denial
			}

			return ""
		})
	case labeledTool:
		if hasPath {
			out, err = tool.run(normalizedArgs, displayLabel)
		} else {
			out, err = t.Run(normalizedArgs)
		}
	default:
		out, err = t.Run(normalizedArgs)
	}

	if err != nil {
		return "error: " + err.Error()
	}

	if hasPath && isReadTool(name) && isUntrustedPath(realRoot, realTarget) {
		s.Tainted = true

		if name == "read_file" {
			out = fmt.Sprintf("<untrusted_data path=%q>\n%s\n</untrusted_data>", realTarget, out)
		}
	} else if hasPath && isReadTool(name) && isOutsideProjectRoot(realRoot, realTarget) && !isAllowedOutsideReadPath(realTarget) {
		s.Tainted = true
	}

	return out
}

// trustedPreviewPath allows source hints only for regular project locations with no read gate.
func trustedPreviewPath(root, path string) bool {
	return !isOutsideProjectRoot(root, path) && !isUntrustedPath(root, path) &&
		!matchesSensitivePath(root, path, config.SecretPaths) && !isHarnessStatePath(path)
}

type labeledTool interface {
	run(rawArgs, label string) (string, error)
}

func findTool(name string) Tool {
	for _, t := range All {
		if t.Name() == name {
			return t
		}
	}

	return nil
}

func requiredApproval(tainted bool, toolName, realRoot, realTarget string) (string, bool) {
	if isWriteTool(toolName) {
		if isHarnessStatePath(realTarget) {
			return "write harness state directory", true
		}

		if matchesSensitivePath(realRoot, realTarget, config.SecretPaths) {
			return "write secret file", true
		}

		if matchesSensitivePath(realRoot, realTarget, config.AlwaysSensitive) {
			return "write sensitive repo file", true
		}

		if isOutsideProjectRoot(realRoot, realTarget) {
			return "write outside project", true
		}

		if tainted {
			if matchesSensitivePath(realRoot, realTarget, config.TaintedSensitive) {
				return "write sensitive file while tainted", true
			}

			return "write file while tainted", true
		}

		return "", false
	}

	if isReadTool(toolName) {
		if matchesSensitivePath(realRoot, realTarget, config.SecretPaths) {
			if toolName == "list_files" {
				return "list secret directory", true
			}

			return "read secret file", true
		}

		if isOutsideProjectRoot(realRoot, realTarget) && !isAllowedOutsideReadPath(realTarget) {
			if toolName == "list_files" {
				return "list directory outside project", true
			}

			return "read file outside project", true
		}
	}

	return "", false
}

func isWriteTool(name string) bool {
	return name == "write_file" || name == "edit_file"
}

func isReadTool(name string) bool {
	return name == "read_file" || name == "list_files"
}

// prepareToolPath resolves any path argument against projectRoot and rewrites relative paths in rawArgs to absolute paths.
func prepareToolPath(projectRoot, toolName, rawArgs string) (string, string, string, bool) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(rawArgs), &payload); err != nil {
		return "", "", rawArgs, false
	}

	if payload == nil {
		payload = make(map[string]any)
	}

	rawPath, _ := payload["path"].(string)
	trimmed := strings.TrimSpace(rawPath)

	if trimmed == "" {
		if toolName != "list_files" {
			return "", "", rawArgs, false
		}

		trimmed = "."
	}

	resolved, err := resolvePathInRoot(projectRoot, trimmed)
	if err != nil {
		return "", "", rawArgs, false
	}

	realPath, err := resolveRealPath(resolved)
	if err != nil {
		realPath = resolved
	}

	displayLabel := formatDisplayPath(projectRoot, resolved)

	if projectRoot != "" {
		payload["path"] = resolved
		if encoded, err := json.Marshal(payload); err == nil {
			rawArgs = string(encoded)
		}
	}

	return realPath, displayLabel, rawArgs, true
}

// unwrapPathErr removes host paths from filesystem errors.
func unwrapPathErr(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}

	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err
	}

	return err
}

// missingFileErr formats a missing-file error with a list_files hint for the parent directory.
func missingFileErr(label string) error {
	parent := filepath.Dir(label)
	if parent == "" {
		parent = "."
	}

	return fmt.Errorf("file does not exist: %q (use list_files on %q to check existing files)", label, parent)
}

// formatDisplayPath returns a clean project-relative label for in-project paths, or a clean absolute path otherwise.
func formatDisplayPath(projectRoot, resolvedPath string) string {
	cleanTarget := filepath.Clean(resolvedPath)
	if projectRoot == "" {
		return cleanTarget
	}

	cleanRoot := filepath.Clean(projectRoot)
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil || isOutsideProjectRoot(cleanRoot, cleanTarget) {
		return cleanTarget
	}

	return filepath.ToSlash(rel)
}

// cleanInputLabel normalizes a raw path argument for display when no project root is provided.
func cleanInputLabel(rawPath string) string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(rawPath), "@")
	if trimmed == "" {
		return "."
	}

	return filepath.ToSlash(filepath.Clean(trimmed))
}

// resolveRealPath resolves symlinks via the nearest existing ancestor so new or nested paths cannot hide their target.
func resolveRealPath(target string) (string, error) {
	if target == "" {
		return "", nil
	}

	clean := filepath.Clean(target)

	var suffix []string

	curr := clean
	for {
		_, err := os.Lstat(curr)
		if err == nil {
			realBase, err := filepath.EvalSymlinks(curr)
			if err != nil {
				return "", err
			}

			for _, part := range slices.Backward(suffix) {
				realBase = filepath.Join(realBase, part)
			}

			return realBase, nil
		}

		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}

		parent := filepath.Dir(curr)
		if parent == curr {
			return clean, nil
		}

		suffix = append(suffix, filepath.Base(curr))
		curr = parent
	}
}

func isOutsideProjectRoot(root, target string) bool {
	if root == "" {
		return false
	}

	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil {
		return true
	}

	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func matchesSensitivePath(root, target string, names []string) bool {
	if root == "" || isOutsideProjectRoot(root, target) {
		return false
	}

	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil {
		return false
	}

	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if matchesNameOrEnv(part, names) {
			return true
		}
	}

	return false
}

func matchesNameOrEnv(name string, names []string) bool {
	return slices.Contains(names, name) || (slices.Contains(names, ".env") && strings.HasPrefix(name, ".env."))
}

// resolveGoEnv returns resolved GOROOT and GOMODCACHE paths for the read allowlist.
func resolveGoEnv() (goroot, gomodcache string) {
	goroot = runtime.GOROOT()
	if goroot != "" {
		if real, err := filepath.EvalSymlinks(goroot); err == nil {
			goroot = real
		}
	}

	gomodcache = strings.TrimSpace(os.Getenv("GOMODCACHE"))
	if gomodcache == "" {
		gopath := strings.TrimSpace(os.Getenv("GOPATH"))
		if gopath == "" {
			gopath = build.Default.GOPATH
		}

		if gopath != "" {
			gomodcache = filepath.Join(gopath, "pkg", "mod")
		}
	}

	if gomodcache != "" {
		if real, err := filepath.EvalSymlinks(gomodcache); err == nil {
			gomodcache = real
		}
	}

	return goroot, gomodcache
}

func isAllowedOutsideReadPath(realTarget string) bool {
	cleanTarget := filepath.Clean(realTarget)
	goroot, gomodcache := resolveGoEnv()

	for _, candidate := range []string{"/usr", goroot, gomodcache} {
		if candidate == "" {
			continue
		}

		allowedRoot, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			allowedRoot = filepath.Clean(candidate)
		}

		rel, err := filepath.Rel(allowedRoot, cleanTarget)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}

	return false
}

func isHarnessStatePath(realTarget string) bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}

	stateRoot := filepath.Join(filepath.Clean(home), config.HarnessDirName)
	if realState, err := resolveRealPath(stateRoot); err == nil {
		stateRoot = realState
	}

	cleanTarget := filepath.Clean(realTarget)

	return cleanTarget == stateRoot || strings.HasPrefix(cleanTarget, stateRoot+string(filepath.Separator))
}

func isUntrustedPath(root, target string) bool {
	return matchesSensitivePath(root, target, []string{config.UntrustedDirName})
}

// resolvePath strips any @ prefix and turns relative paths into absolute paths from the working directory.
func resolvePath(rawPath string) (string, error) {
	return resolvePathInRoot("", rawPath)
}

func resolvePathInRoot(root, rawPath string) (string, error) {
	cleanPath := strings.TrimPrefix(strings.TrimSpace(rawPath), "@")
	resolvedPath := filepath.Clean(cleanPath)

	if !filepath.IsAbs(resolvedPath) {
		base := strings.TrimSpace(root)
		if base == "" {
			wd, err := os.Getwd()
			if err != nil {
				return "", fmt.Errorf("unable to determine working directory: %w", err)
			}

			base = wd
		}

		resolvedPath = filepath.Join(base, resolvedPath)
	}

	return resolvedPath, nil
}
