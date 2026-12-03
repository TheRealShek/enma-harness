//go:build !linux

package tools

import "context"

// runSandbox refuses execution on platforms without the configured Linux backend.
func runSandbox(context.Context, string, string, string) commandResult {
	return commandResult{ExitCode: -1, Error: "run_command requires Linux and Bubblewrap"}
}
