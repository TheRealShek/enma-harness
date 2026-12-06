package config

import "time"

// Model and API defaults.
const (
	ChatCompletionsURL  = "http://localhost:11434/v1/chat/completions"
	DefaultModel        = "qwen35-4b-32k"
	DefaultSystemPrompt = "Answer directly. Avoid meta commentary, self-evaluation, and unnecessary explanations. Keep internal reasoning concise and minimal. Explain only when asked or when needed for clarity. Keep responses concise but complete. Use prior tool results and listed paths instead of re-reading unchanged files or retrying missing paths. After editing code, verify behavior with a targeted check or test."
)

// Context, streaming, and display settings.
const (
	MaxContextTokens         = 32768
	StreamInitialBufferBytes = 64 * 1024
	StreamMaxBufferBytes     = 1024 * 1024
	ToolArgPreviewMaxChars   = 60
	ShowThinkingTraces       = false
	InMemoryOnly             = false
)

// Thread storage settings.
const (
	HarnessDirName = ".enma"
	ThreadsDirName = "threads"
	EvalsDirName   = "evals"
	ThreadsPerPage = 10
)

// Eval runner defaults.
const (
	DefaultEvalsDir       = "../enma-evals"
	DefaultEvalRuns       = 3
	DefaultEvalMaxTurns   = 10
	DefaultEvalTimeoutSec = 60
)

// Tool limits and untrusted path marker.
const (
	ReadFileMaxLines    = 500
	ReadFileMaxBytes    = MaxContextTokens * 4 * 8 / 100 // 8% of MaxContextTokens (~4 bytes/token)
	ListFilesMaxEntries = 100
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

// OpenCode baseline runtime and artifact limits.
const (
	OpenCodeBinary              = "opencode"
	OpenCodeVersion             = "opencode v2.4.5"
	OpenCodeChatPath            = "/v1/chat/completions"
	OpenCodeRelayAddress        = "127.0.0.1:11434"
	OpenCodeStartupTimeout      = 10 * time.Second
	OpenCodeTraceBytes          = 16 * 1024 * 1024
	OpenCodeOutputTokens        = 4096
	OpenCodeShellDisabledNotice = "Shell policy: shell commands are disabled for this task. Use read, glob, and grep to inspect files."
	OpenCodeShellPolicyFormat   = "Shell policy: only these exact commands are permitted from %s (no extra flags, pipes, redirects, or cd): %s. Use workdir %q if needed, and use read, glob, and grep to inspect files."
)
