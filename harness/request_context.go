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
	priority = 1

	switch {
	case strings.HasPrefix(first, "error:"):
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

	preview = note
	if fn.Name == "read_tool_result" && !strings.HasPrefix(first, "error:") {
		preview += "\n" + body
	} else if body != "" && body != header && !strings.HasPrefix(first, "error:") {
		tail := tailPreview(body, config.ToolResultPreviewBytes, config.ToolResultPreviewLines)
		if tail != body {
			preview += "\nShowing the end of the saved output."
		}

		preview += "\n" + tail
	}

	if failed && body != "" {
		note += "\n" + tailPreview(body, config.ToolResultDiagnosticBytes, config.ToolResultDiagnosticLines)
		priority = 2
	}

	if untrusted != "" {
		note = untrusted + "\n" + note + "\n</untrusted_data>"
		preview = untrusted + "\n" + preview + "\n</untrusted_data>"
	}

	return note, preview, priority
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
