# Enma Harness architecture

Enma Harness is a small Go CLI agent. You type a prompt, it streams a response from an OpenAI-compatible model server, runs local file tools when the model asks for them, and saves the conversation to disk.

If you are new to this repo, start with the turn loop below, then follow each layer from `config` up to `main`.

```mermaid
flowchart TD
    U["You: prompt"] --> S{"Starts with /?"}
    S -->|"/threads, /resume, /rename, /new"| C["cliSession.handleCommand (10 per page)"]
    C --> U
    S -->|"Normal prompt"| L["Runner.RunPrompt -> thread.started + user.message"]
    L --> M["chat(conversation, renderer.onToken)"]
    M -->|error| ERR["llm.error + renderer.stopSpinner"]
    ERR --> U
    M -->|ok| A["llm.response + renderer.finish"]
    A --> T{"reply.ToolCalls?"}
    T -->|No| U
    T -->|Yes| E["tools.ExecuteWithSession (symlink + taint + approval gates)"]
    E --> P["tool.approval + tool.result + persistTaintState"]
    P --> M
```

## 1. Central configuration (`config/config.go`)

Every package reads its URLs, prompts, and limits from `config`. Changing the model, `ChatCompletionsURL`, `MaxContextTokens`, `ReadFileMaxLines`, `ThreadsPerPage`, `ShowThinkingTraces`, or `InMemoryOnly` happens in one file.

The path lists for security checks live here too: `AlwaysSensitive` (`.git`, `.vscode`, `.zed`, `.mcp.json`), `SecretPaths` (`.env`, `.env.*`, `.enma`), and `TaintedSensitive` (`AGENTS.md`).

## 2. Local tools and security gates (`tools/`)

The model can't touch your disk on its own. It asks the harness to run a tool registered in `tools.All`:

- `read_file` reads UTF-8 line slices capped by `ReadFileMaxLines` and `ReadFileMaxBytes` (8% of `MaxContextTokens * 4`, using roughly four bytes per token).
- `list_files` paginates directory entries capped by `ListFilesMaxEntries`, marking folders with `/`.
- `edit_file` replaces one exact substring via the atomic write helper. An explicit retry can restore a uniform missing indent in one unique whole-line block. It can return bounded excerpts for trusted project paths.
- `write_file` creates new UTF-8 files and missing parent folders. Existing files require `overwrite: true`. Non-empty files also require fresh human approval.
- `run_command` analyzes Bash syntax, evaluates permissions, and executes inside a fixed Linux sandbox. Failed Go commands can suggest a file slice for one verified compiler location.
- `read_tool_result` pages or searches verified saved output from the active thread.

Why doesn't the CLI call `Run` directly? Because a model can ask to edit `.git/hooks` or follow hidden instructions inside an untrusted file. Every tool call goes through `ExecuteWithSession` instead.

Before a tool runs, `resolveRealPath` walks up to the nearest existing parent folder and runs `filepath.EvalSymlinks`. That stops a symlink inside the repo from hiding a real target outside it. Then `requiredApproval` enforces these rules in Go code:

1. Writes to `~/.enma` or `AlwaysSensitive` repo paths always ask. Reads, lists, and writes on `SecretPaths` always ask. The CLI offers approval, rejection, or rejection with feedback; file approvals are never remembered.
2. Outside-project reads and writes ask, except reads and listings inside `/usr`, `GOROOT`, or `GOMODCACHE`. The allowlist checks resolved paths with `filepath.Rel`. Approved reads outside the allowlist taint the session.
3. Reading or listing a resolved project path named `untrusted` or beneath one taints the session. Writing there does not taint the session. Edit confirmations omit source excerpts for these paths. `read_file` wraps each returned slice in `<untrusted_data>` tags. All writes in a tainted session require approval.

The read allowlist trusts system files and cached Go dependencies. Those dependencies can contain third-party text, so being allowlisted does not establish that their contents are trustworthy.

### Command execution

`tools.ExecuteWithContext` passes cancellation from `Runner` into `run_command`. Its arguments are `command` and optional `cwd`, confined to the resolved project root. `command_policy.go` parses Bash with `mvdan.cc/sh/v3/syntax` and applies Allow/Ask/Deny before considering a session grant. The parser exposes syntax; policy interprets executable names, options, and targets. It cannot establish the behavior of scripts, interpreters, build hooks, or dynamically expanded commands.

Literal inspection commands with recognized flags allow automatically. Eligible `go test/vet/build` and `git status/diff/log` requests ask once per session for a command type with identical flags and working directory; package or path targets may vary. Other commands, assignments, redirects, expansions, compound syntax, destructive commands, and tainted sessions require fresh approval. Known root-deletion and host administration requests deny without prompting. These rules and limits live in `config/config.go`.

The CLI has exactly three choices: Approve, Reject, and Reject with feedback. When a grant is available it displays the scope and remembers approval in memory. Otherwise it states that approval only covers the current request. Rejection with feedback returns the correction in the tool result without executing. Every replacement request is evaluated again. Grants clear on `/new` and `/resume` and are never reconstructed from event history. Headless Ask requests deny unless the caller supplies the structured approval callback; legacy file-tool eval approvals cannot authorize commands.

`sandbox_linux.go` uses Bubblewrap mount, PID, and network namespaces, drops capabilities, disables nested user namespaces, and starts Bash without startup files. Only configured runtime paths and the project are mounted. The project appears writable at `/workspace`; home and `/tmp` are private. Existing secret and credential paths are masked, existing sensitive metadata is read-only, and hard links, special files, and protected symlinks block startup. The sandbox masks existing project paths named `untrusted`. Commands can run without taint when such paths are present. Use the file tools to read them. The command receives no host environment, agent sockets, or open application descriptors. Network is disabled; model HTTP traffic remains in the parent harness.

The supervisor enforces a timeout, bounded combined output, cancellation, and child cleanup. Output is returned with exit status, truncation, and execution errors. Sandbox setup failures block execution with no fallback. Programs, libraries, and dependencies outside the mounted runtime/project are unavailable; network downloads and nested sandbox execution are unsupported.

This is an initial profile, not complete credential or hostile-workload isolation. It protects paths present at startup; opaque approved programs may create new sensitive paths or execute destructive code inside the writable project. Concurrent host changes can race mount preparation. Arbitrarily named secrets inside readable project files remain readable. There are no CPU, memory, disk, or process-count quotas and no rollback. Further sandbox hardening and optional network/credential grants are separate work.

## 3. Thread storage (`threads/`)

When `InMemoryOnly` is false, `threads.Store` saves each conversation under `~/.enma/threads/<YYYYMMDD-HHMMSS-hex>/`:

- `meta.json` holds `id`, `name`, `project_root`, `model`, `tainted`, and timestamps, written atomically.
- `events.jsonl` appends one JSON `Event` per line (`thread.started`, `user.message`, `llm.response`, `llm.error`, `tool.approval`, `tool.permission`, `tool.result`) with zero duplicate message snapshots. Each `tool.result` also records the relative path to its private copy under `tool-results/`. The inline event output remains available to resume and evals. `tool.permission` records policy decisions, grant reuse, and feedback. On the first tool result that taints a thread, `taint_trigger` identifies the tool, and the call ID links it to the input. On load, a truncated trailing line from a crash is ignored instead of breaking the whole thread, and `foldEvents` reconstructs `[]Message` and `Tainted` for `/resume`. If a tool call has no recorded result, replay tells the model the call was interrupted and may have run. Resume never reruns it.

Keeping `meta.json` separate from `events.jsonl` lets `/rename` and taint updates happen without rewriting event history. Resuming a thread restores both `conversation` and `Session.Tainted`.

## 4. Streaming, display, and context (`llm/`, `harness/`, `cli/`)

`llm/chat.go` posts `[]llm.Message` and `tools.Specs()` to `ChatCompletionsURL` with `stream: true`. It routes `delta.reasoning`, `delta.reasoning_content`, and `<think>...</think>` blocks into `onToken(token, isThinking)`, assembles chunked `tool_calls` by index, and falls back to byte-based token estimates when the server omits `usage`.

`cli/display.go` renders streamed tokens with `cli/colors.go`. It shows control characters, invalid UTF-8, and misleading Unicode characters as visible escapes in displayed model text, tool arguments and output, approval prompts, and thread names. Raw tool data stays unchanged. When `ShowThinkingTraces` is false, it runs a rhombus spinner (`◇ ◈ ◆ ◈`) on TTY stdout and clears the line when the answer starts or errors. The harness still captures `reply.Reasoning` and saves it to `events.jsonl`.

Before each request, the runner estimates the size of the messages and tool schemas, including call arguments and reasoning. It keeps full bounded file and directory pages until context pressure requires compaction. At 60% of the context window it shortens older results until the estimate is within that threshold or only the last three tool batches have previews. It can shorten recent results too if the request would exceed the input budget with 4,096 tokens reserved for the reply. Saved output remains available by path. The runner reports an error if the remaining messages do not fit.

The context badge uses the messages sent in the request and prefers provider usage when available.

## 5. Runner and CLI loop (`harness/runner.go`, `cli/`, `main.go`)

`harness/runner.go` decouples the prompt-model-tool loop (`Runner.RunPrompt`) from terminal I/O so it can run both interactively and headless. `cli/interactive.go` and `cli/commands.go` wire `threads.Store`, `tools.Session`, and `Runner` for the `You:` loop, while `cli/eval_cmd.go` drives `eval/`. `main.go` dispatches `eval` vs. interactive mode. No thread folder is created on disk until you send a real prompt, so slash-only sessions (`/threads`, `/resume`, `/rename`, `/new`) leave nothing behind.

The eval CLI creates each runner with a task-specific system prompt built from the shared default and the eval policy. The runner sends it on the first request and records it in `thread.started` for replay. Interactive runners start with the shared default.
