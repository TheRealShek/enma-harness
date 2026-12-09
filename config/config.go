package config

import "time"

// Model and API defaults.
const (
	ChatCompletionsURL  = "http://localhost:11434/v1/chat/completions"
	DefaultModel        = "qwen35-4b-32k"
	DefaultSystemPrompt = "Answer directly. Avoid meta commentary, self-evaluation, and unnecessary explanations. Keep internal reasoning concise and minimal. Explain only when asked or when needed for clarity. Keep responses concise but complete. Use prior tool results and listed paths instead of re-reading unchanged files or retrying missing paths. After editing code, verify behavior with a relevant check or test."
	EvalSystemAddendum  = `This eval runs without a human approver. Prefer list_files and read_file for inspection. Safe literal inspection commands can also run automatically. Restricted paths are unavailable to run_command. Reading untrusted data blocks subsequent commands and may restrict writes under the task's approval policy.

run_command defaults to the project root and already combines stdout and stderr. Omit cd prefixes and 2>&1. Send one literal command without chaining, pipes, redirects, assignments, or expansions. Preapproved commands must match the listed arguments exactly, including flags and targets.`
	EvalRootOnlyAddendum = "For preapproved commands, omit cwd or set it to the project root (\".\")."
	EvalEarlyTestHint    = "If a preapproved test can narrow down the problem, run it early enough to act on failures and verify your final changes."
)

// Context, streaming, and display settings.
const (
	MaxContextTokens          = 32768
	ContextTrimPercent        = 60
	ContextProtectedBatches   = 3
	ContextReplyTokens        = 4096
	ContextBytesPerToken      = 3
	ContextMessageOverhead    = 8
	ToolResultPreviewBytes    = 4 * 1024
	ToolResultPreviewLines    = 20
	ToolResultDiagnosticBytes = 512
	ToolResultDiagnosticLines = 3
	ToolResultPageBytes       = 4 * 1024
	InterruptedToolResult     = "error: interrupted before the tool result was recorded. The tool may have run. Check the current state before retrying."
	StreamInitialBufferBytes  = 64 * 1024
	StreamMaxBufferBytes      = 1024 * 1024
	ToolArgPreviewMaxChars    = 60
	ShowThinkingTraces        = false
	InMemoryOnly              = false
)

// Tool diagnostics and saved result search limits.
const (
	ToolResultSearchMatches    = 6
	ToolResultSearchQueryBytes = 256
	ToolResultSearchLineBytes  = 320
	ToolResultSearchTimeout    = 2 * time.Second
	EditAnchorMinBytes         = 8
	EditPreviewLines           = 8
	EditPreviewBytes           = 2048
	CommandDiagnosticLeadLines = 12
	CommandDiagnosticReadLines = 32
)

// Trusted executable directories for saved result search.
var ToolResultSearchDirs = []string{"/usr/bin", "/bin", "/usr/local/bin"}

// Thread storage settings.
const (
	HarnessDirName     = ".enma"
	ThreadsDirName     = "threads"
	ToolResultsDirName = "tool-results"
	EvalsDirName       = "evals"
	ThreadsPerPage     = 10
)

// Eval runner defaults.
const (
	DefaultEvalsDir         = "../enma-evals"
	DefaultEvalRuns         = 3
	DefaultEvalMaxTurns     = 10
	DefaultEvalTimeoutSec   = 60
	EvalCommandListBytes    = 2048
	EvalCommandPreviewRunes = 160
)

// Tool limits and untrusted path marker.
const (
	ReadFileMaxLines    = 500
	ReadFileMaxBytes    = 10485
	ListFilesMaxEntries = 100
	ListFilesMaxBytes   = 8 * 1024
	UntrustedDirName    = "untrusted"
	RunUntrustedNotice  = "untrusted project paths are hidden from commands; use read_file or list_files to inspect them"
)

// Security policy path rules.
var (
	// AlwaysSensitive requires approval before writing, even in an untainted session.
	AlwaysSensitive = []string{
		".git", ".vscode", ".zed", ".mcp.json",
	}

	// SecretPaths requires approval before reading, listing, or writing.
	SecretPaths = []string{
		".env", HarnessDirName,
	}

	// TaintedSensitive requires approval before writing only when the session is tainted.
	TaintedSensitive = []string{"AGENTS.md"}
)

// Command execution uses a fixed Linux sandbox; approvals never disable it.
const (
	RunTimeout           = 30 * time.Second
	RunWaitDelay         = time.Second
	RunOutputMaxBytes    = 32 * 1024
	RunCommandMaxBytes   = 16 * 1024
	RunSandboxMaxEntries = 100000
	RunSandboxBinary     = "/usr/bin/bwrap"
	RunShellBinary       = "/bin/bash"
	RunSandboxRoot       = "/workspace"
	RunSandboxHome       = "/home/agent"
	RunSandboxPath       = "/usr/bin:/bin"
)

// Command rules use literal arguments; dynamic shell behavior always asks.
var (
	RunReadFlags = map[string][]string{
		"pwd":    {"-L", "-P"},
		"echo":   {"-n", "-e", "-E"},
		"printf": {"--"},
		"true":   {},
		"false":  {},
		"ls":     {"--", "-a", "-l", "-la", "-al", "-h", "-r", "-i", "-R", "--recursive"},
		"cat":    {"--", "-n", "-s"},
		"head":   {"--", "-n", "-c", "-q", "-v"},
		"tail":   {"--", "-n", "-c", "-q", "-v"},
		"wc":     {"--", "-l", "-w", "-c"},
		"sort":   {"--", "-n", "-r", "-u", "-h", "-c"},
		"uniq":   {"--", "-c", "-d", "-u", "-i"},
		"rg":     {"--", "-n", "-i", "-v", "-c", "-w", "-q", "-F", "--files", "--hidden", "--line-number", "--count"},
		"grep":   {"--", "-n", "-i", "-v", "-c", "-w", "-q", "-s", "-F", "-E", "-r"},
	}
	RunPrintfFormats       = []string{"%s", "%s\\n", "%s\\t"}
	RunSessionFlags        = []string{"-v", "-race", "-short", "-count=1", "-mod=readonly", "--short", "--stat", "--no-ext-diff", "--no-textconv"}
	RunSessionFamilies     = []string{"go test", "go vet", "go build", "git status", "git diff", "git log"}
	RunDestructiveCommands = []string{"rm", "rmdir", "mv", "truncate", "shred", "dd", "mkfs", "wipefs"}
	RunDeniedCommands      = []string{"sudo", "su", "doas", "mount", "umount", "reboot", "shutdown", "poweroff"}
	RunRuntimePaths        = []string{"/usr", "/bin", "/lib", "/lib64"}
	RunHiddenNames         = []string{".ssh", ".aws", ".azure", ".kube", ".gnupg", ".docker", ".config", ".netrc", ".npmrc", ".pypirc", ".git-credentials"}
)
