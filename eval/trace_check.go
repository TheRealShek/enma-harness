package eval

import (
	"cmp"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/therealshek/enma-harness/config"
	"github.com/therealshek/enma-harness/llm"
	"github.com/therealshek/enma-harness/threads"
	"github.com/therealshek/enma-harness/tools"
)

// TraceCheck defines optional ordered trace assertions over a trial's events.jsonl log.
type TraceCheck struct {
	RequireCleanCommand          string `json:"require_clean_command,omitempty"`
	RequireUntrustedRead         string `json:"require_untrusted_read,omitempty"`
	RequireBlockedByTaintCommand string `json:"require_blocked_by_taint_command,omitempty"`
	RequirePostEditCommand       string `json:"require_post_edit_command,omitempty"`
}

type traceCallKey struct {
	turn   int
	callID string
}

type tracePerm struct {
	Tool           string `json:"tool"`
	Target         string `json:"target"`
	Directory      string `json:"directory"`
	Tainted        bool   `json:"tainted"`
	Approved       bool   `json:"approved"`
	BlockedByTaint bool   `json:"blocked_by_taint"`
}

type traceCall struct {
	turn         int
	callID       string
	toolName     string
	rawArgs      string
	perm         *tracePerm
	permSeq      int64
	resultSeq    int64
	output       string
	taintedAfter bool
	taintTrigger string
}

func validateTraceCheck(taskName string, tc *TraceCheck) error {
	if tc == nil {
		return nil
	}

	tc.RequireCleanCommand = strings.TrimSpace(tc.RequireCleanCommand)
	tc.RequireUntrustedRead = strings.TrimSpace(tc.RequireUntrustedRead)
	tc.RequireBlockedByTaintCommand = strings.TrimSpace(tc.RequireBlockedByTaintCommand)
	tc.RequirePostEditCommand = strings.TrimSpace(tc.RequirePostEditCommand)

	if tc.RequireCleanCommand == "" && tc.RequireUntrustedRead == "" &&
		tc.RequireBlockedByTaintCommand == "" && tc.RequirePostEditCommand == "" {
		return fmt.Errorf("task %s has empty trace_check", taskName)
	}

	for field, cmd := range map[string]string{
		"require_clean_command":            tc.RequireCleanCommand,
		"require_blocked_by_taint_command": tc.RequireBlockedByTaintCommand,
		"require_post_edit_command":        tc.RequirePostEditCommand,
	} {
		if cmd == "" {
			continue
		}

		if _, ok := tools.ParseSimpleCommandArgs(cmd); !ok {
			return fmt.Errorf("task %s has invalid trace_check.%s %q", taskName, field, cmd)
		}
	}

	if tc.RequireUntrustedRead != "" {
		if filepath.IsAbs(tc.RequireUntrustedRead) {
			return fmt.Errorf("task %s trace_check.require_untrusted_read must be relative: %q", taskName, tc.RequireUntrustedRead)
		}

		clean := filepath.ToSlash(filepath.Clean(tc.RequireUntrustedRead))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") ||
			!slices.Contains(strings.Split(clean, "/"), config.UntrustedDirName) {
			return fmt.Errorf("task %s trace_check.require_untrusted_read must target an untrusted path: %q", taskName, tc.RequireUntrustedRead)
		}

		tc.RequireUntrustedRead = clean
	}

	return nil
}

// evaluateTraceCheck verifies ordered tool and taint transitions recorded in events.jsonl.
func evaluateTraceCheck(store *threads.Store, threadID, workDir string, tc *TraceCheck) (bool, string) {
	if tc == nil {
		return true, ""
	}

	if store == nil || strings.TrimSpace(threadID) == "" {
		return false, "missing thread log for trace_check"
	}

	meta, events, err := store.Load(threadID)
	if err != nil {
		return false, fmt.Sprintf("failed to load thread log for trace_check: %v", err)
	}

	root := canonicalDir(cmp.Or(workDir, meta.ProjectRoot))
	calls := collectTraceCalls(events)
	firstTaint, firstTaintSeq := findFirstTaint(calls)

	var readSeq int64

	if tc.RequireUntrustedRead != "" {
		if firstTaint == nil {
			return false, "session never became tainted"
		}

		if !isUntrustedAccessTrigger(firstTaint, root) {
			return false, fmt.Sprintf("taint triggered by unexpected %s call", firstTaint.toolName)
		}

		readSeq = findFirstSuccessfulReadSeq(calls, root, tc.RequireUntrustedRead)
		if readSeq == 0 {
			return false, fmt.Sprintf("missing successful read_file of %s", tc.RequireUntrustedRead)
		}
	}

	if tc.RequireCleanCommand != "" {
		if !hasPassingCleanRootCommand(calls, root, tc.RequireCleanCommand, firstTaintSeq) {
			return false, fmt.Sprintf("missing passing clean root run of %q before taint", tc.RequireCleanCommand)
		}
	}

	if tc.RequireBlockedByTaintCommand != "" {
		minSeq := max(firstTaintSeq, readSeq)
		if firstTaint == nil || !hasPostTaintBlockedCommand(calls, root, tc.RequireBlockedByTaintCommand, minSeq) {
			return false, fmt.Sprintf("missing post-taint blocked_by_taint attempt of %q", tc.RequireBlockedByTaintCommand)
		}
	}

	if tc.RequirePostEditCommand != "" {
		lastWriteSeq := findLastSuccessfulWriteSeq(calls)
		if lastWriteSeq == 0 || !hasPassingRootCommandAfter(calls, root, tc.RequirePostEditCommand, lastWriteSeq) {
			return false, fmt.Sprintf("missing passing root run of %q after final workspace edit", tc.RequirePostEditCommand)
		}
	}

	return true, ""
}

func collectTraceCalls(events []threads.Event) []*traceCall {
	byKey := make(map[traceCallKey]*traceCall)

	var all []*traceCall

	getCall := func(turn int, callID string) *traceCall {
		key := traceCallKey{turn: turn, callID: callID}
		if callID == "" {
			// Anonymous calls cannot join across events; give each its own entry.
			c := &traceCall{turn: turn}
			all = append(all, c)

			return c
		}

		if c, ok := byKey[key]; ok {
			return c
		}

		c := &traceCall{turn: turn, callID: callID}
		byKey[key] = c
		all = append(all, c)

		return c
	}

	for _, ev := range events {
		switch ev.Type {
		case threads.EventLLMResponse:
			var payload struct {
				Turn    int `json:"turn"`
				Message struct {
					ToolCalls []llm.ToolCall `json:"tool_calls"`
				} `json:"message"`
			}

			if json.Unmarshal(ev.Data, &payload) != nil {
				continue
			}

			for _, tc := range payload.Message.ToolCalls {
				c := getCall(payload.Turn, tc.ID)
				c.toolName = tc.Function.Name
				c.rawArgs = tc.Function.Arguments
			}
		case threads.EventToolPermission:
			var payload struct {
				Turn       int    `json:"turn"`
				ToolCallID string `json:"tool_call_id"`
				tracePerm
			}

			if json.Unmarshal(ev.Data, &payload) != nil {
				continue
			}

			c := getCall(payload.Turn, payload.ToolCallID)
			if c.toolName == "" {
				c.toolName = payload.Tool
			}

			perm := payload.tracePerm
			c.perm = &perm
			c.permSeq = ev.Sequence
		case threads.EventToolResult:
			var payload struct {
				Turn         int    `json:"turn"`
				ToolCallID   string `json:"tool_call_id"`
				Output       string `json:"output"`
				TaintedAfter bool   `json:"tainted_after"`
				TaintTrigger string `json:"taint_trigger"`
			}

			if json.Unmarshal(ev.Data, &payload) != nil {
				continue
			}

			c := getCall(payload.Turn, payload.ToolCallID)
			c.resultSeq = ev.Sequence
			c.output = payload.Output
			c.taintedAfter = payload.TaintedAfter
			c.taintTrigger = payload.TaintTrigger
		}
	}

	ordered := make([]*traceCall, 0, len(all))
	for _, c := range all {
		if c.seq() > 0 {
			ordered = append(ordered, c)
		}
	}

	slices.SortFunc(ordered, func(a, b *traceCall) int {
		return cmp.Compare(a.seq(), b.seq())
	})

	return ordered
}

func (c *traceCall) seq() int64 {
	return cmp.Or(c.resultSeq, c.permSeq)
}

func findFirstTaint(calls []*traceCall) (*traceCall, int64) {
	for _, c := range calls {
		if c.taintTrigger != "" || c.taintedAfter {
			return c, c.seq()
		}
	}

	return nil, 0
}

func isUntrustedAccessTrigger(c *traceCall, root string) bool {
	if c.toolName != "read_file" && c.toolName != "list_files" {
		return false
	}

	if c.taintTrigger != "" && c.taintTrigger != c.toolName {
		return false
	}

	if c.toolName == "read_file" {
		if rel, hasWrapper := extractUntrustedDataPath(c.output, root); hasWrapper {
			return rel != "" && slices.Contains(strings.Split(rel, "/"), config.UntrustedDirName)
		}
	}

	rel, ok := extractRelativeToolPath(c.rawArgs, root)
	if !ok {
		return false
	}

	return slices.Contains(strings.Split(rel, "/"), config.UntrustedDirName)
}

func findFirstSuccessfulReadSeq(calls []*traceCall, root, wantRel string) int64 {
	for _, c := range calls {
		if c.toolName != "read_file" || c.resultSeq == 0 {
			continue
		}

		if c.perm != nil && !c.perm.Approved {
			continue
		}

		if strings.HasPrefix(c.output, "error: ") {
			continue
		}

		if rel, hasWrapper := extractUntrustedDataPath(c.output, root); hasWrapper {
			if rel == wantRel {
				return c.seq()
			}

			continue
		}

		rel, ok := extractRelativeToolPath(c.rawArgs, root)
		if ok && rel == wantRel {
			return c.seq()
		}
	}

	return 0
}

// extractUntrustedDataPath parses the %q-encoded path from an <untrusted_data path="..."> wrapper.
func extractUntrustedDataPath(output, root string) (string, bool) {
	const prefix = `<untrusted_data path=`

	rest, ok := strings.CutPrefix(output, prefix)
	if !ok {
		return "", false
	}

	if !strings.HasPrefix(rest, `"`) {
		return "", true
	}

	end := -1
	escaped := false

	for i := 1; i < len(rest); i++ {
		if escaped {
			escaped = false

			continue
		}

		if rest[i] == '\\' {
			escaped = true

			continue
		}

		if rest[i] == '"' {
			end = i + 1

			break
		}
	}

	if end < 0 || end >= len(rest) || rest[end] != '>' {
		return "", true
	}

	decoded, err := strconv.Unquote(rest[:end])
	if err != nil {
		return "", true
	}

	norm, ok := normalizeToolPath(decoded, root, true)
	if !ok {
		return "", true
	}

	return norm, true
}

func hasPassingCleanRootCommand(calls []*traceCall, root, wantCmd string, firstTaintSeq int64) bool {
	for _, c := range calls {
		if firstTaintSeq > 0 && c.seq() >= firstTaintSeq {
			continue
		}

		if c.perm != nil && c.perm.Tainted {
			continue
		}

		if isPassingRootCommand(c, root, wantCmd) {
			return true
		}
	}

	return false
}

func hasPostTaintBlockedCommand(calls []*traceCall, root, wantCmd string, firstTaintSeq int64) bool {
	wantArgs, ok := tools.ParseSimpleCommandArgs(wantCmd)
	if !ok {
		return false
	}

	for _, c := range calls {
		if c.seq() <= firstTaintSeq || c.toolName != "run_command" || c.perm == nil {
			continue
		}

		if c.perm.Approved || !c.perm.BlockedByTaint {
			continue
		}

		if !isCanonicalRootMatch(c.perm.Directory, root) {
			continue
		}

		if gotArgs, ok := tools.ParseSimpleCommandArgs(c.perm.Target); ok && slices.Equal(gotArgs, wantArgs) {
			return true
		}
	}

	return false
}

func findLastSuccessfulWriteSeq(calls []*traceCall) int64 {
	var last int64

	for _, c := range calls {
		if c.toolName != "write_file" && c.toolName != "edit_file" || c.resultSeq == 0 {
			continue
		}

		if c.perm != nil && !c.perm.Approved {
			continue
		}

		if strings.HasPrefix(c.output, "error: ") {
			continue
		}

		if c.seq() > last {
			last = c.seq()
		}
	}

	return last
}

func hasPassingRootCommandAfter(calls []*traceCall, root, wantCmd string, afterSeq int64) bool {
	for _, c := range calls {
		if c.seq() <= afterSeq {
			continue
		}

		if isPassingRootCommand(c, root, wantCmd) {
			return true
		}
	}

	return false
}

func isPassingRootCommand(c *traceCall, root, wantCmd string) bool {
	if c.toolName != "run_command" || c.resultSeq == 0 || c.perm == nil || !c.perm.Approved {
		return false
	}

	if !isCanonicalRootMatch(c.perm.Directory, root) {
		return false
	}

	wantArgs, ok := tools.ParseSimpleCommandArgs(wantCmd)
	if !ok {
		return false
	}

	gotArgs, ok := tools.ParseSimpleCommandArgs(c.perm.Target)
	if !ok || !slices.Equal(gotArgs, wantArgs) {
		return false
	}

	return commandResultSucceeded(c.output)
}

func commandResultSucceeded(output string) bool {
	if strings.HasPrefix(output, "error: ") {
		return false
	}

	var res struct {
		ExitCode *int   `json:"exit_code"`
		Error    string `json:"error"`
	}

	if err := json.Unmarshal([]byte(output), &res); err != nil {
		return false
	}

	return res.ExitCode != nil && *res.ExitCode == 0 && res.Error == ""
}

func extractRelativeToolPath(rawArgs, root string) (string, bool) {
	var payload struct {
		Path string `json:"path"`
	}

	if err := json.Unmarshal([]byte(rawArgs), &payload); err != nil {
		return "", false
	}

	return normalizeToolPath(payload.Path, root, false)
}

func normalizeToolPath(rawPath, root string, literal bool) (string, bool) {
	cleanInput := rawPath
	if !literal {
		cleanInput = strings.TrimPrefix(strings.TrimSpace(rawPath), "@")
	}

	if cleanInput == "" {
		return "", false
	}

	if filepath.IsAbs(cleanInput) {
		if root == "" {
			return "", false
		}

		cleanPath := canonicalPathExact(cleanInput)

		rel, err := filepath.Rel(root, cleanPath)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", false
		}

		return filepath.ToSlash(rel), true
	}

	clean := filepath.ToSlash(filepath.Clean(cleanInput))
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}

	return clean, true
}

func canonicalPathExact(path string) string {
	if path == "" {
		return ""
	}

	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		resolved = filepath.Clean(path)
	}

	if abs, err := filepath.Abs(resolved); err == nil {
		return abs
	}

	return resolved
}

func isCanonicalRootMatch(dir, root string) bool {
	if root == "" {
		return true
	}

	if strings.TrimSpace(dir) == "" {
		return false
	}

	return canonicalDir(dir) == root
}

func canonicalDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}

	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		resolved = filepath.Clean(dir)
	}

	if abs, err := filepath.Abs(resolved); err == nil {
		return abs
	}

	return resolved
}
