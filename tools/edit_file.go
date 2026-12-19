package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
	MatchIndent bool   `json:"match_indent,omitempty"`
}

func (e *EditFileTool) Name() string {
	return "edit_file"
}

func (e *EditFileTool) Description() string {
	return `Replace one exact occurrence in an existing file. Copy a short, unique block of current file text verbatim into target. Put the desired new text in replacement. Retry with match_indent only when the tool suggests a uniform indentation correction.`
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
			"match_indent": map[string]any{
				"type":        "boolean",
				"description": "Default false. Retry a unique whole-line match missing the same leading spaces or tabs on every nonblank line. A replacement at the target's base indentation is shifted to the file's base. Use exact edits for indentation-sensitive text such as multiline literals.",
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
		case "path", "target", "replacement", "match_indent":
		default:
			return args, fmt.Errorf("bad arguments: unknown field %q. Use path, target, replacement, and optional match_indent", name)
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

	if raw, present := fields["match_indent"]; present {
		if string(raw) == "null" || json.Unmarshal(raw, &args.MatchIndent) != nil {
			return args, fmt.Errorf("bad arguments: match_indent must be a boolean")
		}
	}

	return args, nil
}

func (e *EditFileTool) Run(rawArgs string) (string, error) {
	return e.runEdit(rawArgs, "", false)
}

// runEdit finds a unique target, applies the edit, and reports the resulting text on trusted paths.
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

	start, end, replacement, recovered, err := locateEdit(content, label, args, preview)
	if err != nil {
		return "", err
	}

	// Write the replacement and describe the new contents.
	updated := content[:start] + replacement + content[end:]

	if err := atomicWriteFile(resolvedPath, []byte(updated), info.Mode().Perm(), nil); err != nil {
		return "", fmt.Errorf("failed to write file %q: %w", label, unwrapPathErr(err))
	}

	message := fmt.Sprintf("Successfully replaced 1 occurrence in %q.", label)
	if content == "" {
		message = fmt.Sprintf("Successfully wrote to empty file %q.", label)
	} else if recovered {
		message = fmt.Sprintf("Successfully replaced 1 occurrence in %q using a uniform indentation match.", label)
	}

	if preview && updated != "" {
		lines := strings.Split(updated, "\n")
		first := strings.Count(updated[:start], "\n")
		last := first + strings.Count(strings.TrimSuffix(replacement, "\n"), "\n")
		from := max(0, first-2)
		to := min(len(lines), last+3, from+config.EditPreviewLines)
		message += editExcerpt(lines, from, to, "Current file")
	}

	return message, nil
}

// locateEdit gives exact matches precedence and only recovers an opted-in indentation mismatch.
func locateEdit(content, label string, args editFileArgs, preview bool) (start, end int, replacement string, recovered bool, err error) {
	count := strings.Count(content, args.Target)
	if count == 1 {
		start := strings.Index(content, args.Target)
		return start, start + len(args.Target), args.Replacement, false, nil
	}

	if count > 1 {
		return 0, 0, "", false, fmt.Errorf("target text appears %d times in %q. Include an adjacent unchanged line in target to identify the intended occurrence", count, label)
	}

	var repair indentEditMatch

	matches := 0
	if preview || args.MatchIndent {
		repair, matches = findIndentEditMatch(content, args.Target)
	}

	if args.MatchIndent && matches == 1 {
		replacement, ok := indentEditReplacement(args.Replacement, args.Target, repair.prefix)
		if !ok {
			return 0, 0, "", false, fmt.Errorf("replacement indentation in %q differs from both the target and file base indentation. Align it with either before retrying", label)
		}

		return repair.start, repair.end, replacement, true, nil
	}

	detail := ""
	if preview {
		detail = editMismatchHint(content, args.Target)
	}

	if args.MatchIndent {
		if matches > 1 {
			return 0, 0, "", false, fmt.Errorf("match_indent found multiple matching blocks in %q. Include an adjacent unchanged line to make the target unique%s", label, detail)
		}

		return 0, 0, "", false, fmt.Errorf("match_indent found no whole-line block in %q with the same missing spaces or tabs on every nonblank line. Copy the exact current target%s", label, detail)
	}

	if matches == 1 {
		if _, usable := indentEditReplacement(args.Replacement, args.Target, repair.prefix); usable {
			return 0, 0, "", false, fmt.Errorf("target indentation differs in %q. Retry the same edit with match_indent: true if it is safe to adjust leading indentation%s", label, detail)
		}
	}

	normalized := strings.Join(strings.Fields(args.Target), " ")
	if detail == "" && len(normalized) >= 5 && strings.Contains(strings.Join(strings.Fields(content), " "), normalized) {
		return 0, 0, "", false, fmt.Errorf("target text exists in %q but indentation or whitespace differed. Copy the exact tabs, spaces, and newlines from the current file", label)
	}

	return 0, 0, "", false, fmt.Errorf("target text not found in %q. Copy a short, unique block verbatim from the latest read into target. Put proposed changes in replacement%s", label, detail)
}

type indentEditLine struct {
	start  int
	text   string
	ending string
}

type indentEditMatch struct {
	start, end int
	prefix     string
}

// fileEditLines separates line endings without losing their original byte positions.
func fileEditLines(text string) []indentEditLine {
	var lines []indentEditLine

	for start := 0; start < len(text); {
		line, rest, newline := strings.Cut(text[start:], "\n")

		ending := ""
		if newline {
			ending = "\n"

			if strings.HasSuffix(line, "\r") {
				line = strings.TrimSuffix(line, "\r")
				ending = "\r\n"
			}
		}

		lines = append(lines, indentEditLine{start: start, text: line, ending: ending})
		start = len(text) - len(rest)
	}

	return lines
}

// findIndentEditMatch scans for one full-line match with the same missing prefix on every nonblank line.
func findIndentEditMatch(content, target string) (indentEditMatch, int) {
	wanted := fileEditLines(target)

	anchor := slices.IndexFunc(wanted, func(line indentEditLine) bool {
		return strings.Trim(line.text, " \t") != ""
	})
	if anchor < 0 {
		return indentEditMatch{}, 0
	}

	lines := fileEditLines(content)

	var match indentEditMatch

	count := 0

	for i := 0; i+len(wanted) <= len(lines); i++ {
		prefix, ok := strings.CutSuffix(lines[i+anchor].text, wanted[anchor].text)
		if !ok || prefix == "" || strings.Trim(prefix, " \t") != "" {
			continue
		}

		candidate := lines[i : i+len(wanted)]
		if !hasUniformIndent(candidate, wanted, prefix) {
			continue
		}

		count++
		last := candidate[len(candidate)-1]
		match = indentEditMatch{
			start:  candidate[0].start,
			end:    last.start + len(last.text) + len(wanted[len(wanted)-1].ending),
			prefix: prefix,
		}

		if count == 2 {
			break
		}
	}

	return match, count
}

// hasUniformIndent compares content and line endings without normalizing inline whitespace.
func hasUniformIndent(lines, wanted []indentEditLine, prefix string) bool {
	for i, line := range wanted {
		actual := lines[i]
		if line.ending != "" && line.ending != actual.ending {
			return false
		}

		if line.text == "" && actual.text == "" {
			continue
		}

		if text, ok := strings.CutPrefix(actual.text, prefix); !ok || text != line.text {
			return false
		}
	}

	return true
}

// baseEditIndent finds the shared ASCII indentation of the nonblank lines.
func baseEditIndent(lines []indentEditLine) (string, bool) {
	var base string

	found := false

	for _, line := range lines {
		rest := strings.TrimLeft(line.text, " \t")
		if rest == "" {
			continue
		}

		indent := line.text[:len(line.text)-len(rest)]
		if !found {
			base, found = indent, true
			continue
		}

		base = base[:min(len(base), len(indent))]
		for !strings.HasPrefix(indent, base) {
			base = base[:len(base)-1]
		}
	}

	return base, found
}

// indentEditReplacement shifts only replacements expressed at the target's base indentation.
func indentEditReplacement(replacement, target, prefix string) (string, bool) {
	lines := fileEditLines(replacement)
	base, nonblank := baseEditIndent(lines)

	targetBase, _ := baseEditIndent(fileEditLines(target))
	if !nonblank || base == prefix+targetBase {
		return replacement, true
	}

	if base != targetBase {
		return "", false
	}

	var shifted strings.Builder

	for _, line := range lines {
		if strings.Trim(line.text, " \t") != "" {
			shifted.WriteString(prefix)
		}

		shifted.WriteString(line.text)
		shifted.WriteString(line.ending)
	}

	return shifted.String(), true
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
