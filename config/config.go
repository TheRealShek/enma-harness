package config

// Model and API defaults.
const (
	ChatCompletionsURL  = "http://localhost:11434/v1/chat/completions"
	DefaultModel        = "qwen35-4b-32k"
	DefaultSystemPrompt = "Answer directly. Avoid meta commentary, self-evaluation, and unnecessary explanations. Keep internal reasoning concise and minimal. Explain only when asked or when needed for clarity. Keep responses concise but complete."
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
	DefaultEvalTasksDir   = "../enma-evals/v1/tasks"
	DefaultEvalResultsDir = "../enma-evals/v1/results"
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
