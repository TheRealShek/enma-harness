package harness

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/therealshek/enma-harness/config"
	"github.com/therealshek/enma-harness/llm"
	"github.com/therealshek/enma-harness/threads"
	"github.com/therealshek/enma-harness/tools"
)

type threadStartedData struct {
	Model        string `json:"model"`
	SystemPrompt string `json:"system_prompt"`
	ProjectRoot  string `json:"project_root"`
}

type userMessageData struct {
	Content string `json:"content"`
}

type llmResponseData struct {
	Turn       int         `json:"turn"`
	Message    llm.Message `json:"message"`
	Usage      llm.Usage   `json:"usage"`
	DurationMS int64       `json:"duration_ms"`
}

type llmErrorData struct {
	Turn       int    `json:"turn"`
	Error      string `json:"error"`
	DurationMS int64  `json:"duration_ms"`
}

type toolApprovalData struct {
	Turn       int    `json:"turn"`
	ToolCallID string `json:"tool_call_id"`
	Tool       string `json:"tool"`
	Action     string `json:"action"`
	Target     string `json:"target"`
	Tainted    bool   `json:"tainted"`
	Approved   bool   `json:"approved"`
}

type toolResultData struct {
	Turn         int    `json:"turn"`
	ToolCallID   string `json:"tool_call_id"`
	Output       string `json:"output"`
	ResultPath   string `json:"result_path,omitempty"`
	DurationMS   int64  `json:"duration_ms"`
	TaintedAfter bool   `json:"tainted_after"`
	TaintTrigger string `json:"taint_trigger,omitempty"`
}

// TurnHooks receives live callbacks during Runner.RunPrompt without coupling the loop to a terminal.
type TurnHooks struct {
	OnToken      func(token string, isThinking bool)
	OnReply      func(reply llm.Message, usage llm.Usage, conversation []llm.Message)
	OnToolStart  func(name, rawArgs string)
	OnToolResult func(output string)
	OnError      func(err error)
}

// ChatFunc sends a conversation to a model backend and streams tokens to onToken.
type ChatFunc func(ctx context.Context, messages []llm.Message, onToken func(token string, isThinking bool)) (llm.Message, llm.Usage, error)

// Runner executes the prompt-model-tool loop and records delta events to threads.Store.
type Runner struct {
	Store             *threads.Store
	ProjectRoot       string
	Model             string
	APIURL            string
	ActiveThread      *threads.Metadata
	PendingThreadName string
	MaxTurns          int
	OnWarning         func(msg string)

	eventSeq            int64
	conversation        []llm.Message
	initialSystemPrompt string
	toolSession         *tools.Session
	chatFn              ChatFunc
}

// NewRunner creates a Runner initialized with the default system prompt.
func NewRunner(store *threads.Store, projectRoot string, toolSession *tools.Session) *Runner {
	return NewRunnerWithSystemPrompt(store, projectRoot, toolSession, config.DefaultSystemPrompt)
}

// NewRunnerWithSystemPrompt uses the supplied prompt for new threads on this runner.
func NewRunnerWithSystemPrompt(store *threads.Store, projectRoot string, toolSession *tools.Session, systemPrompt string) *Runner {
	if toolSession == nil {
		toolSession = &tools.Session{ProjectRoot: projectRoot}
	}

	systemPrompt = cmp.Or(systemPrompt, config.DefaultSystemPrompt)

	return &Runner{
		Store:               store,
		ProjectRoot:         projectRoot,
		Model:               config.DefaultModel,
		APIURL:              config.ChatCompletionsURL,
		conversation:        []llm.Message{{Role: "system", Content: systemPrompt}},
		initialSystemPrompt: systemPrompt,
		toolSession:         toolSession,
	}
}

// Conversation returns the current conversation messages.
func (r *Runner) Conversation() []llm.Message {
	return r.conversation
}

// ToolSession returns the runner's tool session.
func (r *Runner) ToolSession() *tools.Session {
	return r.toolSession
}

// RunPrompt appends a user prompt and runs model/tool turns until the model stops calling tools or MaxTurns is reached.
func (r *Runner) RunPrompt(ctx context.Context, prompt string, hooks TurnHooks) error {
	r.CreateThreadIfNeeded(prompt)
	r.AppendUserMessage(prompt)

	turn := 0

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		turn++
		if r.MaxTurns > 0 && turn > r.MaxTurns {
			return fmt.Errorf("exceeded max turns (%d)", r.MaxTurns)
		}

		chatFn := r.chatFn
		if chatFn == nil {
			chatFn = func(ctx context.Context, messages []llm.Message, onToken func(string, bool)) (llm.Message, llm.Usage, error) {
				return llm.ChatWithEndpoint(ctx, r.APIURL, r.Model, messages, onToken)
			}
		}

		request, err := prepareRequest(r.conversation)
		if err != nil {
			return err
		}

		start := time.Now()
		reply, usage, err := chatFn(ctx, request, hooks.OnToken)
		durationMS := time.Since(start).Milliseconds()

		if err != nil {
			r.recordEvent(threads.EventLLMError, llmErrorData{
				Turn:       turn,
				Error:      err.Error(),
				DurationMS: durationMS,
			})

			if hooks.OnError != nil {
				hooks.OnError(err)
			}

			return err
		}

		r.conversation = append(r.conversation, reply)

		r.recordEvent(threads.EventLLMResponse, llmResponseData{
			Turn:       turn,
			Message:    reply,
			Usage:      usage,
			DurationMS: durationMS,
		})

		if hooks.OnReply != nil {
			hooks.OnReply(reply, usage, request)
		}

		if len(reply.ToolCalls) == 0 {
			return nil
		}

		for _, tc := range reply.ToolCalls {
			if hooks.OnToolStart != nil {
				hooks.OnToolStart(tc.Function.Name, tc.Function.Arguments)
			}

			toolOutput, resultPath := r.executeToolCall(ctx, turn, tc)

			r.PersistTaintState()

			if hooks.OnToolResult != nil {
				hooks.OnToolResult(toolOutput)
			}

			r.conversation = append(r.conversation, llm.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    toolOutput,
				ResultPath: resultPath,
			})
		}
	}
}

func (r *Runner) executeToolCall(ctx context.Context, turn int, tc llm.ToolCall) (string, string) {
	prevOnApproval := r.toolSession.OnApproval
	prevOnPermission := r.toolSession.OnPermission
	r.toolSession.OnPermission = func(event tools.PermissionEvent) {
		r.recordEvent(threads.EventToolPermission, struct {
			Turn       int    `json:"turn"`
			ToolCallID string `json:"tool_call_id"`
			tools.PermissionEvent
		}{turn, tc.ID, event})

		if prevOnPermission != nil {
			prevOnPermission(event)
		}
	}
	r.toolSession.OnApproval = func(action, target string, tainted, approved bool) {
		r.recordEvent(threads.EventToolApproval, toolApprovalData{
			Turn:       turn,
			ToolCallID: tc.ID,
			Tool:       tc.Function.Name,
			Action:     action,
			Target:     target,
			Tainted:    tainted,
			Approved:   approved,
		})

		if prevOnApproval != nil {
			prevOnApproval(action, target, tainted, approved)
		}
	}

	defer func() {
		r.toolSession.OnApproval = prevOnApproval
		r.toolSession.OnPermission = prevOnPermission
	}()

	start := time.Now()
	wasTainted := r.toolSession.Tainted

	var output string
	if tc.Function.Name == (&tools.ReadToolResultTool{}).Name() && ctx.Err() == nil {
		output = r.readToolResult(ctx, tc.Function.Arguments)
	} else {
		output = tools.ExecuteWithContext(ctx, r.toolSession, tc.Function.Name, tc.Function.Arguments)
	}

	durationMS := time.Since(start).Milliseconds()
	output = strings.ToValidUTF8(output, "\uFFFD")

	trigger := ""
	if !wasTainted && r.toolSession.Tainted {
		trigger = tc.Function.Name
	}

	resultPath := ""
	if r.Store != nil && r.ActiveThread != nil {
		resultPath = r.saveToolResult(r.ActiveThread.ID, r.eventSeq+1, output)
	}

	r.recordEvent(threads.EventToolResult, toolResultData{
		Turn:         turn,
		ToolCallID:   tc.ID,
		Output:       output,
		ResultPath:   resultPath,
		DurationMS:   durationMS,
		TaintedAfter: r.toolSession.Tainted,
		TaintTrigger: trigger,
	})

	return output, resultPath
}

// Reset clears the active conversation and taint state for a fresh thread.
func (r *Runner) Reset(name string) {
	r.ActiveThread = nil
	r.PendingThreadName = name
	r.eventSeq = 0
	r.conversation = []llm.Message{{Role: "system", Content: cmp.Or(r.initialSystemPrompt, config.DefaultSystemPrompt)}}
	r.toolSession.Tainted = false
	r.toolSession.ClearGrants()
}

// LoadThread loads a saved thread from store and folds its event log into conversation state.
func (r *Runner) LoadThread(id string) (*threads.Metadata, error) {
	if r.Store == nil {
		return nil, errors.New("thread store is not configured")
	}

	meta, events, err := r.Store.Load(id)
	if err != nil {
		return nil, err
	}

	loaded, tainted, lastSeq := foldEvents(events, func(sequence int64, output string) string {
		return r.saveToolResult(meta.ID, sequence, output)
	})

	r.ActiveThread = meta
	r.PendingThreadName = ""
	r.eventSeq = lastSeq
	r.conversation = loaded
	r.toolSession.Tainted = meta.Tainted || tainted
	r.toolSession.ClearGrants()

	return meta, nil
}

// CreateThreadIfNeeded initializes the thread directory on disk on the first real user prompt.
func (r *Runner) CreateThreadIfNeeded(firstPrompt string) {
	if r.Store == nil || r.ActiveThread != nil {
		return
	}

	name := cmp.Or(r.PendingThreadName, threads.NameFromPrompt(firstPrompt))
	model := cmp.Or(r.Model, config.DefaultModel)

	meta, err := r.Store.Create(r.ProjectRoot, model, name, r.toolSession.Tainted)
	if err != nil {
		r.warn("Warning: failed to create thread: " + err.Error())

		return
	}

	r.ActiveThread = meta
	r.PendingThreadName = ""
	r.eventSeq = 0

	systemPrompt := config.DefaultSystemPrompt
	if len(r.conversation) > 0 && r.conversation[0].Role == "system" {
		systemPrompt = r.conversation[0].Content
	}

	r.recordEvent(threads.EventThreadStarted, threadStartedData{
		Model:        meta.Model,
		SystemPrompt: systemPrompt,
		ProjectRoot:  meta.ProjectRoot,
	})
}

// AppendUserMessage appends a user prompt to the conversation and records a user.message event.
func (r *Runner) AppendUserMessage(content string) {
	r.conversation = append(r.conversation, llm.Message{Role: "user", Content: content})
	r.recordEvent(threads.EventUserMessage, userMessageData{Content: content})
}

func (r *Runner) recordEvent(eventType string, payload any) {
	if r.Store == nil || r.ActiveThread == nil {
		return
	}

	r.eventSeq++

	ev, err := threads.NewEvent(r.eventSeq, eventType, payload)
	if err != nil {
		r.warn("Warning: failed to encode event: " + err.Error())

		return
	}

	if err := r.Store.AppendEvent(r.ActiveThread.ID, ev); err != nil {
		r.warn("Warning: failed to save event: " + err.Error())
	}
}

// PersistTaintState writes an updated Tainted flag to meta.json when a session becomes tainted.
func (r *Runner) PersistTaintState() {
	if r.Store == nil || r.ActiveThread == nil {
		return
	}

	if r.toolSession.Tainted && !r.ActiveThread.Tainted {
		r.ActiveThread.Tainted = true

		if err := r.Store.SaveMetadata(r.ActiveThread); err != nil {
			r.warn("Warning: failed to save taint state: " + err.Error())
		}
	}
}

func (r *Runner) warn(msg string) {
	if r.OnWarning != nil {
		r.OnWarning(msg)
	}
}

// foldEvents reconstructs conversation messages, taint state, and the highest sequence number from an event log.
func foldEvents(events []threads.Event, saveResult func(int64, string) string) ([]llm.Message, bool, int64) {
	systemPrompt := config.DefaultSystemPrompt
	msgs := make([]llm.Message, 0, len(events)+1)
	tainted := false

	var pending []llm.ToolCall

	results := map[string]llm.Message{}

	// Close each batch before the next message, even when the original process stopped midway.
	finishBatch := func() {
		for _, call := range pending {
			result, ok := results[call.ID]
			if !ok {
				result = llm.Message{Role: "tool", ToolCallID: call.ID, Content: config.InterruptedToolResult}
			}

			msgs = append(msgs, result)
		}

		pending = nil

		clear(results)
	}

	var lastSeq int64

	for _, ev := range events {
		if ev.Sequence > lastSeq {
			lastSeq = ev.Sequence
		}

		switch ev.Type {
		case threads.EventThreadStarted:
			var data threadStartedData
			if err := json.Unmarshal(ev.Data, &data); err == nil && data.SystemPrompt != "" {
				systemPrompt = data.SystemPrompt
			}
		case threads.EventUserMessage:
			var data userMessageData
			if err := json.Unmarshal(ev.Data, &data); err == nil {
				finishBatch()

				msgs = append(msgs, llm.Message{Role: "user", Content: data.Content})
			}
		case threads.EventLLMResponse:
			var data llmResponseData
			if err := json.Unmarshal(ev.Data, &data); err == nil {
				finishBatch()

				msg := data.Message
				msg.Role = "assistant"
				msgs = append(msgs, msg)
				pending = msg.ToolCalls
			}
		case threads.EventToolResult:
			var data toolResultData
			if err := json.Unmarshal(ev.Data, &data); err == nil {
				if data.ResultPath == "" && ev.Sequence > 0 {
					data.ResultPath = saveResult(ev.Sequence, data.Output)
				}

				results[data.ToolCallID] = llm.Message{
					Role:       "tool",
					ToolCallID: data.ToolCallID,
					Content:    data.Output,
					ResultPath: data.ResultPath,
				}
				if data.TaintedAfter {
					tainted = true
				}
			}
		}
	}

	finishBatch()

	out := make([]llm.Message, 0, len(msgs)+1)
	out = append(out, llm.Message{Role: "system", Content: systemPrompt})
	out = append(out, msgs...)

	return out, tainted, lastSeq
}
