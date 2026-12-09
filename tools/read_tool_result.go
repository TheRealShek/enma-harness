package tools

import (
	"errors"
	"fmt"

	"github.com/therealshek/enma-harness/config"
)

// ReadToolResultTool exposes paging over a result from the active thread.
type ReadToolResultTool struct{}

func (*ReadToolResultTool) Name() string { return "read_tool_result" }

func (*ReadToolResultTool) Description() string {
	return fmt.Sprintf("Read saved tool output from the current thread. Use the exact tool-results/… path shown in a previous result. Offset is a zero-based byte position, default 0. Limit defaults to %d bytes and cannot exceed it. Continue at the returned next_offset. Use query to search literally without paging.", config.ToolResultPageBytes)
}

func (*ReadToolResultTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query":  map[string]any{"type": "string", "minLength": 1, "description": "Case-sensitive literal search of the saved output. Omit offset and limit when searching."},
			"path":   map[string]any{"type": "string", "description": "Thread-relative saved result path"},
			"offset": map[string]any{"type": "integer", "minimum": 0},
			"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": config.ToolResultPageBytes},
		},
		"required": []string{"path"},
	}
}

func (*ReadToolResultTool) Run(string) (string, error) {
	return "", errors.New("saved results can only be read from an active harness thread")
}
