package harness

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/therealshek/enma-harness/config"
	"github.com/therealshek/enma-harness/llm"
)

type resultPreview struct {
	index    int
	batch    int
	note     string
	priority int
}

// prepareRequest projects the saved conversation into the next model request.
func prepareRequest(conversation []llm.Message) ([]llm.Message, error) {
	request := slices.Clone(conversation)
	batch := 0
	calls := map[string]llm.Function{}

	var previews []resultPreview

	// Give each saved result a path, status and bounded preview.
	for index, message := range conversation {
		if message.Role == "assistant" {
			clear(calls)

			if len(message.ToolCalls) > 0 {
				batch++

				for _, call := range message.ToolCalls {
					calls[call.ID] = call.Function
				}
			}
		}

		if message.Role != "tool" || message.ResultPath == "" {
			continue
		}

		note, preview, priority := describeResult(message, calls[message.ToolCallID])

		request[index].Content = preview
		tombstone := message

		tombstone.Content = note
		if llm.EstimateMessageTokens(request[index]) > llm.EstimateMessageTokens(tombstone) {
			previews = append(previews, resultPreview{index, batch, note, priority})
		}
	}

	// Shorten old reads and listings before removing command evidence.
	total := llm.EstimatePromptTokens(request)
	soft := config.MaxContextTokens * config.ContextTrimPercent / 100
	hard := config.MaxContextTokens - config.ContextReplyTokens

	slices.SortStableFunc(previews, func(a, b resultPreview) int {
		return cmp.Or(
			cmp.Compare(max(0, a.batch-batch+config.ContextProtectedBatches), max(0, b.batch-batch+config.ContextProtectedBatches)),
			cmp.Compare(a.priority, b.priority),
		)
	})

	for _, preview := range previews {
		if total <= soft || (preview.batch > batch-config.ContextProtectedBatches && total <= hard) {
			break
		}

		message := &request[preview.index]
		total -= llm.EstimateMessageTokens(*message)
		message.Content = preview.note
		total += llm.EstimateMessageTokens(*message)
	}

	if total > hard {
		return nil, fmt.Errorf("estimated input is %d tokens, over the %d-token input budget with %d reserved for the reply; start a new thread or shorten the prompt", total, hard, config.ContextReplyTokens)
	}

	return request, nil
}

// describeResult keeps paths, exit status and actionable short errors visible after compaction.
func describeResult(message llm.Message, fn llm.Function) (note, preview string, priority int) {
	var target struct {
		Path    string `json:"path"`
		Command string `json:"command"`
	}

	_ = json.Unmarshal([]byte(fn.Arguments), &target)

	header, body, untrusted, failed := toolOutputParts(message.Content)

	first, _, _ := strings.Cut(body, "\n")
	toolError := header == "" && strings.HasPrefix(first, "error:")
	priority = 1

	switch {
	case toolError:
		header = tailPreview(first, config.ToolResultPreviewBytes, config.ToolResultPreviewLines)
	case fn.Name == "read_file" && strings.HasPrefix(first, "Read "):
		header = first
		priority = 0
	case fn.Name == "list_files" && strings.HasPrefix(first, "List "):
		header = first
		priority = 0
	case fn.Name == "edit_file" || fn.Name == "write_file":
		header = first
	}

	label := fn.Name
	if target.Command != "" {
		label = tailPreview(target.Command, config.ToolResultDiagnosticBytes, config.ToolResultDiagnosticLines)
	} else if header == "" && target.Path != "" {
		label += " " + target.Path
	}

	if label == "" {
		label = "Tool output"
	}

	note = fmt.Sprintf("%s\nSaved output: %s", label, message.ResultPath)
	if header != "" {
		note += "\n" + tailPreview(header, config.ToolResultPreviewBytes, config.ToolResultPreviewLines)
	}

	// Preserve bounded file and directory pages until compaction actually needs space.
	filePage := priority == 0 && body != header
	preview = note

	switch {
	case toolError && fn.Name == "edit_file" && body != first:
		preview += "\n" + failurePreview(strings.TrimPrefix(body, first+"\n"), config.ToolResultPreviewBytes, config.ToolResultPreviewLines)
	case filePage:
		preview += strings.TrimPrefix(body, header)
		note += "\nPage content omitted to fit the prompt. Use read_tool_result with the saved output path and query to search."
	case fn.Name == "read_tool_result" && !toolError:
		preview += "\n" + body
	case failed && body != "":
		shortened := failurePreview(body, config.ToolResultPreviewBytes, config.ToolResultPreviewLines)

		preview += "\n" + shortened
		if shortened != strings.TrimRight(body, "\n") {
			preview += "\nUse read_tool_result with query to search the saved output."
		}

		note += "\n" + failurePreview(body, config.ToolResultDiagnosticBytes, config.ToolResultDiagnosticLines)
		priority = 2
	case body != "" && body != header && !toolError:
		if fn.Name == "edit_file" || fn.Name == "write_file" {
			body = strings.TrimPrefix(body, header+"\n")
		}

		tail := tailPreview(body, config.ToolResultPreviewBytes, config.ToolResultPreviewLines)
		if tail != strings.TrimRight(body, "\n") {
			preview += "\nShowing the end of the saved output. Use read_tool_result with query to search."
		}

		preview += "\n" + tail
	}

	if untrusted != "" {
		note = untrusted + "\n" + note + "\n</untrusted_data>"
		preview = untrusted + "\n" + preview + "\n</untrusted_data>"
	}

	return note, preview, priority
}

// failurePreview preserves the first diagnostics and final status of long command output.
func failurePreview(text string, byteLimit, lineLimit int) string {
	text = strings.TrimRight(text, "\n")

	tail := tailPreview(text, byteLimit, lineLimit)
	if tail == text {
		return text
	}

	const marker = "\n[Middle of output omitted]\n"

	headBytes := (byteLimit - len(marker)) / 2
	headLines := lineLimit / 2

	head := text[:min(len(text), headBytes)]
	for len(head) > 0 && len(head) < len(text) && !utf8.RuneStart(text[len(head)]) {
		head = head[:len(head)-1]
	}

	lines := strings.SplitN(head, "\n", headLines+1)
	head = strings.Join(lines[:min(len(lines), headLines)], "\n")

	tail = tailPreview(text, byteLimit-len(marker)-headBytes, lineLimit-headLines-1)

	return head + marker + tail
}

// tailPreview bounds a preview by both bytes and lines without splitting a UTF-8 rune.
func tailPreview(text string, byteLimit, lineLimit int) string {
	trimmed := strings.TrimRight(text, "\n")

	start := max(0, len(trimmed)-byteLimit)
	for start < len(trimmed) && !utf8.RuneStart(trimmed[start]) {
		start++
	}

	for end, lines := len(trimmed), 0; end > start; lines++ {
		index := strings.LastIndexByte(trimmed[start:end], '\n')
		if index == -1 {
			break
		}

		if lines+1 == lineLimit {
			start += index + 1
			break
		}

		end = start + index
	}

	return trimmed[start:]
}
