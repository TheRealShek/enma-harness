package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/therealshek/enma-harness/config"
)

type EditFileTool struct{}

type editFileArgs struct {
	Path        string `json:"path"`
	Target      string `json:"target"`
	Replacement string `json:"replacement"`
}

func (e *EditFileTool) Name() string {
	return "edit_file"
}

func (e *EditFileTool) Description() string {
	return `Replace one exact occurrence in an existing file. Copy a short, unique block of current file text verbatim into target. Put the desired new text in replacement.`
}

func (e *EditFileTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "File path to edit.",
			},
			"target": map[string]any{
				"type":        "string",
				"description": `Copy the smallest unique block from the current read_file result, including tabs and newlines. If the block changed, reread that range. For empty files, use "".`,
			},
			"replacement": map[string]any{
				"type":        "string",
				"description": `Complete text that should take the target's place. Use "" to delete it.`,
			},
		},
		"required":             []string{"path", "target", "replacement"},
		"additionalProperties": false,
	}
}

// parseEditFileArgs distinguishes an explicit deletion from a missing replacement.
func parseEditFileArgs(rawArgs string) (editFileArgs, error) {
	var (
		args   editFileArgs
		fields map[string]json.RawMessage
	)

	if err := json.Unmarshal([]byte(rawArgs), &fields); err != nil {
		return args, fmt.Errorf("bad arguments: %w", err)
	}

	for name := range fields {
		switch name {
		case "path", "target", "replacement":
		default:
			return args, fmt.Errorf("bad arguments: unknown field %q. Use path, target, and replacement", name)
		}
	}

	for _, field := range []struct {
		name string
		dest *string
	}{
		{"path", &args.Path},
		{"target", &args.Target},
		{"replacement", &args.Replacement},
	} {
		raw, ok := fields[field.name]
		if !ok || string(raw) == "null" {
			return args, fmt.Errorf("bad arguments: %s is required and must be a string", field.name)
		}

		if err := json.Unmarshal(raw, field.dest); err != nil {
			return args, fmt.Errorf("bad arguments: %s must be a string: %w", field.name, err)
		}
	}

	return args, nil
}

func (e *EditFileTool) Run(rawArgs string) (string, error) {
	return e.runEdit(rawArgs, "", false)
}

// runEdit replaces exact text and reports a bounded excerpt on trusted paths.
func (e *EditFileTool) runEdit(rawArgs, label string, preview bool) (string, error) {
	args, err := parseEditFileArgs(rawArgs)
	if err != nil {
		return "", err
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

	info, err := os.Stat(resolvedPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("file %q does not exist", label)
		}

		return "", fmt.Errorf("failed to access file %q: %w", label, unwrapPathErr(err))
	}

	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("path %q is not a regular file", label)
	}

	data, err := os.ReadFile(resolvedPath)
	if err != nil {
		return "", fmt.Errorf("failed to read file %q: %w", label, unwrapPathErr(err))
	}

	if !utf8.Valid(data) {
		return "", fmt.Errorf("file %q is not valid UTF-8", label)
	}

	content := string(data)

	// Locate the target in the current file before writing.
	if content == "" && args.Target != "" {
		return "", fmt.Errorf("file %q is empty", label)
	}

	if content != "" && args.Target == "" {
		return "", fmt.Errorf("file %q is not empty; target must match existing text", label)
	}

	count := strings.Count(content, args.Target)
	switch {
	case count == 0:
		detail := ""
		if preview {
			detail = editMismatchHint(content, args.Target)
		}

		normalized := strings.Join(strings.Fields(args.Target), " ")
		if detail == "" && len(normalized) >= 5 && strings.Contains(strings.Join(strings.Fields(content), " "), normalized) {
			return "", fmt.Errorf("target text exists in %q but indentation or whitespace differed. Copy the exact tabs, spaces, and newlines from the current file", label)
		}

		return "", fmt.Errorf("target text not found in %q. Copy a short, unique block verbatim from the latest read into target. Put proposed changes in replacement%s", label, detail)
	case count > 1:
		return "", fmt.Errorf("target text appears %d times in %q. Include an adjacent unchanged line in target to identify the intended occurrence", count, label)
	}

	// Write the replacement and describe the new contents.
	start := strings.Index(content, args.Target)
	updated := content[:start] + args.Replacement + content[start+len(args.Target):]

	if err := atomicWriteFile(resolvedPath, []byte(updated), info.Mode().Perm(), nil); err != nil {
		return "", fmt.Errorf("failed to write file %q: %w", label, unwrapPathErr(err))
	}

	message := fmt.Sprintf("Successfully replaced 1 occurrence in %q.", label)
	if content == "" {
		message = fmt.Sprintf("Successfully wrote to empty file %q.", label)
	}

	if preview && updated != "" {
		lines := strings.Split(updated, "\n")
		first := strings.Count(updated[:start], "\n")
		last := first + strings.Count(strings.TrimSuffix(args.Replacement, "\n"), "\n")
		from := max(0, first-2)
		to := min(len(lines), last+3, from+config.EditPreviewLines)
		message += editExcerpt(lines, from, to, "Current file")
	}

	return message, nil
}

// atomicWriteFile syncs a temporary file before publishing it in the same directory.
func atomicWriteFile(path string, data []byte, perm os.FileMode, publish func(string) error) error {
	dir := filepath.Dir(path)

	tempFile, err := os.CreateTemp(dir, ".edit_file-*")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}

	tempPath := tempFile.Name()

	defer func() {
		_ = os.Remove(tempPath)
	}()

	if _, err := tempFile.Write(data); err != nil {
		_ = tempFile.Close()

		return fmt.Errorf("failed to write temp file: %w", err)
	}

	if err := tempFile.Sync(); err != nil {
		_ = tempFile.Close()

		return fmt.Errorf("failed to sync temp file: %w", err)
	}

	if err := tempFile.Close(); err != nil {
		return fmt.Errorf("failed to close temp file: %w", err)
	}

	if err := os.Chmod(tempPath, perm); err != nil {
		return fmt.Errorf("failed to set permissions: %w", err)
	}

	if publish != nil {
		return publish(tempPath)
	}

	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("failed to rename temp file: %w", err)
	}

	return nil
}

// editMismatchHint offers exact source or a location supported by unchanged lines.
func editMismatchHint(content, target string) string {
	lines := strings.Split(content, "\n")
	wanted := strings.Split(strings.TrimSuffix(target, "\n"), "\n")
	matches := editLineMatches(lines, wanted)

	if len(matches) == 1 {
		return editExcerpt(lines, matches[0], matches[0]+len(wanted), "Whitespace differed. Copy exact text from")
	}

	counts := make(map[string]int)
	positions := make(map[string]int)

	for i, line := range lines {
		line = strings.TrimSpace(line)
		counts[line]++
		positions[line] = i
	}

	votes := make(map[int]int)
	seen := make(map[string]bool)

	for i, line := range wanted {
		line = strings.TrimSpace(line)
		if len(line) >= config.EditAnchorMinBytes && counts[line] == 1 && !seen[line] && positions[line] >= i {
			votes[positions[line]-i]++
			seen[line] = true
		}
	}

	best, support := 0, 1
	for line, count := range votes {
		if count > support {
			best, support = line, count
		} else if count == support {
			best = -1
		}
	}

	if support > 1 && best >= 0 {
		return "\nLikely location. Call read_file with offset " + strconv.Itoa(best+1) + "."
	}

	return ""
}

// editLineMatches compares whole lines without whitespace differences.
func editLineMatches(lines, wanted []string) []int {
	key := func(line string) string { return strings.Join(strings.Fields(line), " ") }

	query := make([]string, len(wanted))
	for i, line := range wanted {
		query[i] = key(line)
	}

	if len(query) == 1 && len(query[0]) < config.EditAnchorMinBytes {
		return nil
	}

	var matches []int

	for i := range lines {
		if i+len(query) > len(lines) {
			break
		}

		match := true

		for j, line := range query {
			if key(lines[i+j]) != line {
				match = false
				break
			}
		}

		if match {
			matches = append(matches, i)
			if len(matches) > 1 {
				break
			}
		}
	}

	return matches
}

// editExcerpt puts line labels outside the verbatim source.
func editExcerpt(lines []string, from, to int, label string) string {
	if to-from > config.EditPreviewLines {
		return fmt.Sprintf("\n%s lines %d-%d. Use read_file with offset %d.", label, from+1, to, from+1)
	}

	body := strings.Join(lines[from:to], "\n")
	if len(body) > config.EditPreviewBytes {
		return fmt.Sprintf("\n%s lines %d-%d. Use read_file with offset %d.", label, from+1, to, from+1)
	}

	return fmt.Sprintf("\n%s lines %d-%d:\n%s", label, from+1, to, body)
}
