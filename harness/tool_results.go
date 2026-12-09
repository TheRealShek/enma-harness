package harness

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/therealshek/enma-harness/config"
)

type commandOutput struct {
	Output        *string `json:"output"`
	ExitCode      *int    `json:"exit_code"`
	Error         string  `json:"error"`
	Truncated     bool    `json:"truncated"`
	SandboxNotice string  `json:"sandbox_notice"`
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
func (r *Runner) readToolResult(rawArgs string) string {
	var args struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  *int   `json:"limit"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		return "error: invalid read_tool_result arguments: " + err.Error()
	}

	if args.Path == "" || args.Offset < 0 {
		return "error: supply a saved result path and a nonnegative byte offset"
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

		page := resultPage(body, args.Offset, limit)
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
func resultPage(body string, offset, limit int) string {
	if offset > len(body) {
		return fmt.Sprintf("error: offset %d exceeds the %d saved bytes", offset, len(body))
	}

	if offset < len(body) && !utf8.RuneStart(body[offset]) {
		return "error: offset is inside a UTF-8 character; use the previous next_offset"
	}

	end := min(offset+limit, len(body))
	for end > offset && end < len(body) && !utf8.RuneStart(body[end]) {
		end--
	}

	if end == offset && end < len(body) {
		return "error: limit is too small for the next character; increase limit"
	}

	if end == len(body) {
		return body[offset:end]
	}

	return fmt.Sprintf("%s\n[More output in this saved result. next_offset: %d]", body[offset:end], end)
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

		return header, *command.Output, "", *command.ExitCode != 0 || command.Error != ""
	}

	return "", output, "", false
}
