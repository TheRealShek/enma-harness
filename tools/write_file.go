package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// OverwriteExistingFile identifies whole-file replacements that need a human decision.
const OverwriteExistingFile = "overwrite existing file"

type WriteFileTool struct{}

type writeFileArgs struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Overwrite bool   `json:"overwrite"`
}

func (w *WriteFileTool) Name() string {
	return "write_file"
}

func (w *WriteFileTool) Description() string {
	return "Create a UTF-8 file and any missing parent directories. Use edit_file to change existing files. Replacing a non-empty file requires overwrite: true and fresh human approval."
}

func (w *WriteFileTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "File path to write.",
			},
			"content": map[string]any{
				"type":        "string",
				"description": "UTF-8 text to write.",
			},
			"overwrite": map[string]any{
				"type":        "boolean",
				"description": "Request whole-file replacement. Replacing a non-empty file needs fresh human approval. Default is false.",
			},
		},
		"required": []string{"path", "content"},
	}
}

// Run creates a new UTF-8 file (and any missing parent directories), or overwrites an existing one when overwrite is true.
func (w *WriteFileTool) Run(rawArgs string) (string, error) {
	return w.runWrite(rawArgs, "", nil)
}

// runWrite checks the existing file before asking for a whole-file replacement.
func (w *WriteFileTool) runWrite(rawArgs, label string, approve func(string) string) (string, error) {
	var args writeFileArgs

	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		return "", fmt.Errorf("bad arguments: %w", err)
	}

	rawPath := strings.TrimSpace(args.Path)
	if rawPath == "" {
		return "", fmt.Errorf("path cannot be empty")
	}

	resolvedPath, err := resolvePath(rawPath)
	if err != nil {
		return "", err
	}

	if label == "" {
		label = cleanInputLabel(rawPath)
	}

	if !utf8.ValidString(args.Content) {
		return "", fmt.Errorf("content is not valid UTF-8")
	}

	perm := os.FileMode(0o644)

	info, err := os.Lstat(resolvedPath)
	if err == nil {
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("path %q is not a regular file", label)
		}

		if !args.Overwrite {
			return "", fmt.Errorf("file %q already exists; use edit_file to change it", label)
		}

		if info.Size() > 0 {
			if approve == nil {
				return "", fmt.Errorf("replacing non-empty file %q requires human approval; use edit_file", label)
			}

			if denial := approve(resolvedPath); denial != "" {
				return "", fmt.Errorf("%s; use edit_file to change %q", strings.TrimPrefix(denial, "error: "), label)
			}
		}

		perm = info.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("failed to access file %q: %w", label, unwrapPathErr(err))
	}

	if err := os.MkdirAll(filepath.Dir(resolvedPath), 0o755); err != nil {
		return "", fmt.Errorf("failed to create parent directory for %q: %w", label, unwrapPathErr(err))
	}

	if err := atomicWriteFile(resolvedPath, []byte(args.Content), perm, func(tempPath string) error {
		if info == nil {
			return os.Link(tempPath, resolvedPath)
		}

		current, err := os.Lstat(resolvedPath)
		if err != nil || !os.SameFile(info, current) || info.Size() != current.Size() ||
			!info.ModTime().Equal(current.ModTime()) {
			return fmt.Errorf("file changed while preparing the write; reread it before trying again")
		}

		return os.Rename(tempPath, resolvedPath)
	}); err != nil {
		return "", fmt.Errorf("failed to write file %q: %w", label, unwrapPathErr(err))
	}

	return fmt.Sprintf("Successfully wrote %q (%d bytes).", label, len(args.Content)), nil
}
