package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/therealshek/enma-harness/config"
)

type commandOutput struct {
	Output         *string `json:"output"`
	ExitCode       *int    `json:"exit_code"`
	Error          string  `json:"error"`
	Truncated      bool    `json:"truncated"`
	SandboxNotice  string  `json:"sandbox_notice"`
	DiagnosticHint string  `json:"diagnostic_hint"`
}

// saveToolResult leaves the event output usable if the separate file cannot be saved.
func (r *Runner) saveToolResult(id string, sequence int64, output string) string {
	path, err := r.Store.SaveToolResult(id, sequence, output)
	if err != nil {
		r.warn(fmt.Sprintf("Warning: failed to save tool result %d: %v", sequence, err))
	}

	return path
}

// readToolResult serves only paths from tool results already delivered in the active thread.
func (r *Runner) readToolResult(ctx context.Context, rawArgs string) string {
	var args struct {
		Path   string  `json:"path"`
		Offset *int    `json:"offset"`
		Query  *string `json:"query"`
		Limit  *int    `json:"limit"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		return "error: invalid read_tool_result arguments: " + err.Error()
	}

	offset := 0
	if args.Offset != nil {
		offset = *args.Offset
	}

	if args.Path == "" || offset < 0 {
		return "error: supply a saved result path and a nonnegative byte offset"
	}

	if args.Query != nil {
		if args.Offset != nil || args.Limit != nil {
			return "error: use query alone to search, or offset and limit to page"
		}

		if *args.Query == "" || len(*args.Query) > config.ToolResultSearchQueryBytes || strings.ContainsAny(*args.Query, "\x00\n") {
			return fmt.Sprintf("error: query must be a non-empty single-line string of at most %d bytes", config.ToolResultSearchQueryBytes)
		}
	}

	limit := config.ToolResultPageBytes
	if args.Limit != nil {
		limit = *args.Limit
	}

	if limit < 1 || limit > config.ToolResultPageBytes {
		return fmt.Sprintf("error: limit must be between 1 and %d bytes", config.ToolResultPageBytes)
	}

	if r.Store == nil || r.ActiveThread == nil {
		return "error: there is no saved active thread"
	}

	for _, message := range r.conversation {
		if message.Role != "tool" || args.Path != message.ResultPath {
			continue
		}

		output, err := r.Store.ReadToolResult(r.ActiveThread.ID, args.Path, message.Content)
		if err != nil {
			return fmt.Sprintf("error: saved result %q is unavailable or differs from its recorded output", args.Path)
		}

		header, body, untrusted, _ := toolOutputParts(output)

		var page string
		if args.Query == nil {
			page, err = resultPage(body, offset, limit)
		} else {
			page, err = searchToolResult(ctx, body, *args.Query, config.ToolResultSearchDirs)
		}

		if err != nil {
			return "error: " + err.Error()
		}

		if untrusted != "" {
			page = untrusted + "\n" + page + "\n</untrusted_data>"
		}

		if header != "" {
			page = header + "\n" + page
		}

		return page
	}

	return "error: use the exact saved result path from this thread"
}

// resultPage uses byte offsets and ends at a UTF-8 boundary.
func resultPage(body string, offset, limit int) (string, error) {
	if offset > len(body) {
		return "", fmt.Errorf("offset %d exceeds the %d saved bytes", offset, len(body))
	}

	if offset < len(body) && !utf8.RuneStart(body[offset]) {
		return "", errors.New("offset is inside a UTF-8 character; use the previous next_offset")
	}

	end := min(offset+limit, len(body))
	for end > offset && end < len(body) && !utf8.RuneStart(body[end]) {
		end--
	}

	if end == offset && end < len(body) {
		return "", errors.New("limit is too small for the next character; increase limit")
	}

	if end == len(body) {
		return body[offset:end], nil
	}

	return fmt.Sprintf("%s\n[More output in this saved result. next_offset: %d]", body[offset:end], end), nil
}

// toolOutputParts keeps command status and untrusted provenance separate from pageable text.
func toolOutputParts(output string) (header, body, untrusted string, failed bool) {
	if strings.HasPrefix(output, "<untrusted_data ") {
		marker, content, ok := strings.Cut(output, "\n")
		if ok {
			return "", strings.TrimSuffix(content, "\n</untrusted_data>"), marker, false
		}
	}

	var command commandOutput
	if strings.HasPrefix(output, "{") && json.Unmarshal([]byte(output), &command) == nil &&
		command.Output != nil && command.ExitCode != nil {
		header = fmt.Sprintf("Exit code: %d", *command.ExitCode)
		if command.Truncated {
			header += ". Capture limit reached. Only the end of the command output was saved."
		}

		if command.Error != "" {
			header += "\n" + command.Error
		}

		if command.SandboxNotice != "" {
			header += "\n" + command.SandboxNotice
		}

		if command.DiagnosticHint != "" {
			header += "\n" + command.DiagnosticHint
		}

		return header, *command.Output, "", *command.ExitCode != 0 || command.Error != ""
	}

	return "", output, "", false
}

type resultMatch struct {
	line, offset int
}

// searchToolResult renders matching lines at offsets usable by resultPage.
func searchToolResult(ctx context.Context, body, query string, dirs []string) (string, error) {
	matches, err := searchResultLines(ctx, body, query, dirs)
	if err != nil {
		return "", err
	}

	if len(matches) == 0 {
		return "No matches in the saved output.", nil
	}

	var result strings.Builder

	for _, match := range matches[:min(len(matches), config.ToolResultSearchMatches)] {
		line, _, _ := strings.Cut(body[match.offset:], "\n")

		at := strings.Index(line, query)
		if at < 0 {
			return "", errors.New("search returned a line without the literal query")
		}

		fmt.Fprintf(&result, "offset %d (line %d): %s\n", match.offset+at, match.line, resultSearchExcerpt(line, at))
	}

	if len(matches) > config.ToolResultSearchMatches {
		result.WriteString("[More matches. Refine query to narrow the search.]")
	}

	return strings.TrimSuffix(result.String(), "\n"), nil
}

// searchResultLines uses the first installed searcher and supplies the verified bytes on stdin.
func searchResultLines(ctx context.Context, body, query string, dirs []string) ([]resultMatch, error) {
	ctx, cancel := context.WithTimeout(ctx, config.ToolResultSearchTimeout)
	defer cancel()

	for _, name := range []string{"rg", "grep"} {
		for _, dir := range dirs {
			path := filepath.Join(dir, name)
			if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return nil, fmt.Errorf("find %s: %w", name, err)
			}

			return runResultSearcher(ctx, path, name, body, query)
		}
	}

	var matches []resultMatch

	position := resultMatch{line: 1}
	for line := range strings.SplitSeq(body, "\n") {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		if strings.Contains(line, query) {
			matches = append(matches, position)
			if len(matches) > config.ToolResultSearchMatches {
				break
			}
		}

		position.line++
		position.offset += len(line) + 1
	}

	return matches, nil
}

// runResultSearcher reads line numbers and byte offsets in the shared rg and grep format.
func runResultSearcher(ctx context.Context, path, name, body, query string) ([]resultMatch, error) {
	args := []string{"-a", "-F", "-n", "-b", "-m", strconv.Itoa(config.ToolResultSearchMatches + 1), "-e", query}
	if name == "rg" {
		args = append([]string{"--no-config", "--color=never", "--encoding=none"}, args...)
		args = append(args, "-")
	}

	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{"LC_ALL=C"}
	cmd.Stdin = strings.NewReader(body)

	output, err := cmd.Output()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil, nil
		}

		return nil, fmt.Errorf("search saved output with %s: %w", name, err)
	}

	var matches []resultMatch

	for line := range strings.SplitSeq(strings.TrimSuffix(string(output), "\n"), "\n") {
		number, rest, _ := strings.Cut(line, ":")
		byteOffset, _, _ := strings.Cut(rest, ":")
		n, numberErr := strconv.Atoi(number)

		offset, offsetErr := strconv.Atoi(byteOffset)
		if numberErr != nil || offsetErr != nil || n < 1 || offset < 0 || offset >= len(body) ||
			(offset > 0 && body[offset-1] != '\n') {
			return nil, fmt.Errorf("invalid search position from %s", name)
		}

		matches = append(matches, resultMatch{line: n, offset: offset})
	}

	return matches, nil
}

// resultSearchExcerpt keeps a long matching line readable around the match.
func resultSearchExcerpt(line string, at int) string {
	const size = config.ToolResultSearchLineBytes

	if !utf8.ValidString(line) {
		prefix := strings.ToValidUTF8(line[:at], "�")
		line = prefix + strings.ToValidUTF8(line[at:], "�")
		at = len(prefix)
	}

	if len(line) <= size {
		return line
	}

	start := min(max(0, at-size/4), len(line)-size)

	end := start + size
	for start < end && !utf8.RuneStart(line[start]) {
		start++
	}

	for end > start && end < len(line) && !utf8.RuneStart(line[end]) {
		end--
	}

	excerpt := line[start:end]
	if start > 0 {
		excerpt = "…" + excerpt
	}

	if end < len(line) {
		excerpt += "…"
	}

	return excerpt
}
