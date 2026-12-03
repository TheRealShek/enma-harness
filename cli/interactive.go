package cli

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/therealshek/enma-harness/config"
	"github.com/therealshek/enma-harness/harness"
	"github.com/therealshek/enma-harness/llm"
	"github.com/therealshek/enma-harness/threads"
	"github.com/therealshek/enma-harness/tools"
)

// RunInteractive wires the store, runner, and terminal loop for interactive CLI sessions.
func RunInteractive(ctx context.Context) error {
	scanner := bufio.NewScanner(os.Stdin)

	wd, _ := os.Getwd()

	var store *threads.Store

	if !config.InMemoryOnly {
		var err error

		store, err = threads.DefaultStore()
		if err != nil {
			fmt.Println(styleError("Warning: thread persistence disabled:"), err)
		}
	}

	runner := harness.NewRunner(store, wd, newToolSession(wd, scanner))
	runner.OnWarning = func(msg string) {
		fmt.Println(styleError(msg))
	}

	cli := &cliSession{
		runner:  runner,
		scanner: scanner,
	}

	// Read user prompts and handle slash commands before running a turn.
	for {
		fmt.Print(styleUser("You:") + " ")

		if !scanner.Scan() {
			break
		}

		input := scanner.Text()
		if strings.TrimSpace(input) == "" {
			continue
		}

		if cli.handleCommand(input) {
			continue
		}

		fmt.Println()

		// Stream the model response and tool executions through the runner.
		renderer := newStreamRenderer()

		_ = runner.RunPrompt(ctx, input, harness.TurnHooks{
			OnToken: renderer.onToken,
			OnReply: func(reply llm.Message, usage llm.Usage, conversation []llm.Message) {
				renderer.finish(reply, usage, conversation)
			},
			OnToolStart:  printToolArgs,
			OnToolResult: printToolOutput,
			OnError: func(err error) {
				renderer.stopSpinner()
				fmt.Println(styleError("Error:"), err)
			},
		})
	}

	return scanner.Err()
}

// newToolSession creates a tool session with approval, rejection and correction on stdin.
func newToolSession(wd string, scanner *bufio.Scanner) *tools.Session {
	return &tools.Session{
		ProjectRoot: wd,
		Prompt: func(req tools.PermissionRequest) tools.ApprovalResponse {
			return promptPermission(scanner, req)
		},
	}
}

// promptPermission keeps the rejected command blocked while collecting feedback for the model.
func promptPermission(scanner *bufio.Scanner, req tools.PermissionRequest) tools.ApprovalResponse {
	if req.Tainted {
		fmt.Println(styleError("Warning: session has read untrusted data. Review the request before approving."))
	}

	fmt.Printf("%s %s\n", styleTool("Approval required:"), sanitizeDisplay(req.Action))
	fmt.Println("  " + sanitizeDisplay(req.Target))

	if req.Directory != "" {
		fmt.Println("Directory:", sanitizeDisplay(req.Directory))
	}

	fmt.Println("Reason:", sanitizeDisplay(req.Reason))

	if req.Scope != "" && !req.Tainted && req.Tool == "run_command" {
		fmt.Println("Session scope:", sanitizeDisplay(req.Scope))
		fmt.Println("[a] Approve this command type for this session")
	} else if req.Tool == "run_command" {
		fmt.Println("[a] Approve this command (fresh approval required next time)")
	} else {
		fmt.Println("[a] Approve this action (fresh approval required next time)")
	}

	fmt.Print("[r] Reject  [f] Reject with feedback\nChoice [r]: ")

	if !scanner.Scan() {
		return tools.ApprovalResponse{}
	}

	switch strings.ToLower(strings.TrimSpace(scanner.Text())) {
	case "a":
		return tools.ApprovalResponse{Approved: true}
	case "f":
		fmt.Print("Feedback for the model: ")

		if scanner.Scan() {
			return tools.ApprovalResponse{Feedback: scanner.Text()}
		}
	}

	return tools.ApprovalResponse{}
}
