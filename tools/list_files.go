package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/therealshek/enma-harness/config"
)

type ListFilesTool struct{}

type listFilesArgs struct {
	Path   string `json:"path"`
	Offset int    `json:"offset"`
	Limit  int    `json:"limit"`
}

func (l *ListFilesTool) Name() string {
	return "list_files"
}

func (l *ListFilesTool) Description() string {
	return "List one directory (folders end with /). '.' is the project root. Use project-relative paths such as 'store' (not '/workspace' or 'workspace/'). Trailing '/' is optional in input. Returns a complete listing or a paginated range; use offset and limit to paginate."
}

func (l *ListFilesTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "Project-relative folder path (for example '.' or 'store'). Default is '.'.",
			},
			"offset": map[string]any{
				"type":        "integer",
				"description": "Start item number. First item is 1.",
			},
			"limit": map[string]any{
				"type":        "integer",
				"description": fmt.Sprintf("Limit on how many items to list (max %d items).", config.ListFilesMaxEntries),
			},
		},
	}
}

// Run lists directory contents, adding a trailing slash to subdirectories.
func (l *ListFilesTool) Run(rawArgs string) (string, error) {
	return l.run(rawArgs, "")
}

func (l *ListFilesTool) run(rawArgs, label string) (string, error) {
	var args listFilesArgs

	args.Offset = 1

	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		return "", fmt.Errorf("bad arguments: %w", err)
	}

	rawPath := strings.TrimSpace(args.Path)
	if rawPath == "" {
		rawPath = "."
	}

	if label == "" {
		label = cleanInputLabel(rawPath)
	}

	resolvedPath, err := resolvePath(rawPath)
	if err != nil {
		return "", err
	}

	info, err := os.Stat(resolvedPath)
	if err != nil {
		if os.IsNotExist(err) {
			if stripped, ok := stripWorkspacePrefix(label); ok {
				return "", fmt.Errorf("directory does not exist: %q (use project-relative path %q instead of workspace prefix)", label, stripped)
			}

			if label == "..." {
				return "", fmt.Errorf("directory does not exist: %q (pass one existing directory path; use %q for the project root)", label, ".")
			}

			return "", fmt.Errorf("directory does not exist: %q", label)
		}

		return "", fmt.Errorf("failed to access directory %q: %w", label, unwrapPathErr(err))
	}

	if !info.IsDir() {
		return "", fmt.Errorf("path is a file, not a directory: %q", label)
	}

	entries, err := os.ReadDir(resolvedPath)
	if err != nil {
		return "", fmt.Errorf("failed to read directory %q: %w", label, unwrapPathErr(err))
	}

	total := len(entries)

	if args.Offset < 1 {
		return "", fmt.Errorf("invalid offset %d: must be an integer >= 1", args.Offset)
	}

	if total == 0 {
		if args.Offset > 1 {
			return "", fmt.Errorf("offset %d is past end of directory %q (has 0 entries)", args.Offset, label)
		}

		return fmt.Sprintf("List %q (empty)", label), nil
	}

	if args.Offset > total {
		return "", fmt.Errorf("offset %d is past end of directory %q (has %d entries)", args.Offset, label, total)
	}

	firstIdx := args.Offset - 1
	hasLimit := args.Limit > 0
	stoppedByLimit := false
	stoppedBySizeCap := false

	var (
		selected  []string
		bytesUsed int
	)

	for _, e := range entries[firstIdx:] {
		if hasLimit && len(selected) >= args.Limit {
			stoppedByLimit = true

			break
		}

		if len(selected) >= config.ListFilesMaxEntries {
			stoppedBySizeCap = true

			break
		}

		name := filepath.ToSlash(filepath.Join(label, e.Name()))

		if e.IsDir() {
			name += "/"
		}

		if bytesUsed+len(name)+1 > config.ListFilesMaxBytes {
			if len(selected) == 0 {
				return "", fmt.Errorf("entry %d in %q exceeds the %d-byte cap (use offset=%d to skip it)", args.Offset, label, config.ListFilesMaxBytes, args.Offset+1)
			}

			stoppedBySizeCap = true

			break
		}

		selected = append(selected, name)
		bytesUsed += len(name) + 1
	}

	entryA := args.Offset
	entryB := args.Offset + len(selected) - 1

	header := fmt.Sprintf("List %q (entries %d-%d of %d)", label, entryA, entryB, total)

	if !stoppedBySizeCap && !stoppedByLimit && args.Offset == 1 {
		entryWord := "entries"
		if total == 1 {
			entryWord = "entry"
		}

		header = fmt.Sprintf("List %q (complete, %d %s)", label, total, entryWord)
	}

	out := header + "\n" + strings.Join(selected, "\n")

	if stoppedBySizeCap || stoppedByLimit {
		remaining := total - entryB
		out += fmt.Sprintf("\n[Showing entries %d-%d of %d; %d more, use offset=%d for next page]", entryA, entryB, total, remaining, entryB+1)
	}

	return out, nil
}

// stripWorkspacePrefix suggests a project-relative path when a model prefixes workspace/.
func stripWorkspacePrefix(label string) (string, bool) {
	trimmed := strings.TrimPrefix(label, "/")
	if trimmed == "workspace" {
		return ".", true
	}

	if rest, ok := strings.CutPrefix(trimmed, "workspace/"); ok {
		if rest == "" {
			return ".", true
		}

		return rest, true
	}

	return "", false
}
