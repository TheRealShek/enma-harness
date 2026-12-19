# Tool flows

Enma exposes six tools to the model. Each diagram follows a request from the model through permission checks and execution, then back to the model with a result.

## How to read the diagrams

The harness executes tool calls sequentially. Project tools run through `tools.ExecuteWithContext`. It records results and available permission events, persists session taint, and adds each result to the conversation. Saved threads write one file per result under `tool-results/`. The model sees the saved path and status, along with the full bounded page for file reads and directory listings when it fits the prompt. Compacted pages retain their header and saved path. Long command failures show the beginning and end of the captured output.

For file tools, relative paths resolve against the project root. Permission checks inspect the real target, including symlinks and the nearest existing parent of a new path. Secret access, sensitive writes, and access outside the project can require approval. Reads under the configured system and Go dependency allowlist are exempt from outside-project approval. All file writes require approval when the session is tainted.

When a request asks for approval, the CLI offers **Approve**, **Reject**, or **Reject with feedback**. It warns if the session has read untrusted data. Rejection prevents execution. Feedback travels back to the model in the rejected tool's result, and rejections without feedback still include the policy reason when available. File approvals cover only that request. Eligible command approvals can cover a command type for the session, and the CLI displays that scope. Headless requests requiring approval reject unless an appropriate approval callback is supplied.

Any argument, validation, or I/O failure returns an error through the same result path. The diagrams group these failures rather than drawing an arrow from every operation. Limits and policy lists come from `config/config.go`.

## `read_file`

**Purpose:** Read a slice of a UTF-8 file. **Inputs:** required `path`, optional `offset` (first line is 1) and `limit`.

```mermaid
flowchart TD
    M["Model requests read_file"] --> P["Resolve path, display label, and real target"]
    P --> G{"Permission required?"}
    G -->|No| V["Validate arguments and file; read UTF-8 content"]
    G -->|Yes| A{"User approves?"}
    A -->|Yes| V
    A -->|Reject or feedback| D["Return rejection, including any feedback"]
    V --> S["Validate offset; select lines within requested limit and output caps"]
    S --> T["Update taint; wrap untrusted-path text in untrusted_data tags"]
    T --> R["Return Read header, text, and any continuation notice"]
    D --> N["Harness records result; model chooses next action"]
    R --> N
    N -.->|Another read needed| M
```

The default offset is 1. A positive `limit` requests fewer lines; otherwise configured caps apply. Output begins with a `Read "<path>" (lines X-Y of Z)` header (using a normalized project-relative path when inside the project, or an absolute path outside) and returns `Read "<path>" (empty file)` for an empty file at offset 1. The output is capped at 500 lines and `ReadFileMaxBytes`, currently derived from the context budget. The implementation reads the whole file before selecting the output, so this is an output cap, not a file-read memory cap. A first line exceeding the byte cap returns a notice instead of partial text.

A successful read of a resolved project path named `untrusted` or beneath one taints the session and wraps returned text. An approved read outside the project and outside the read allowlist also taints the session, without the path-based wrapper. Missing files return an error naming the normalized path and pointing to `list_files` on the parent directory; directories, invalid UTF-8, and offsets beyond the file return errors.

## `list_files`

**Purpose:** List one directory, without recursion. **Inputs:** optional `path` (default `.`), `offset` (default 1), and `limit`.

```mermaid
flowchart TD
    M["Model requests list_files"] --> P["Resolve directory path, display label, and real target"]
    P --> G{"Permission required?"}
    G -->|No| V["Validate arguments and directory"]
    G -->|Yes| A{"User approves?"}
    A -->|Yes| V
    A -->|Reject or feedback| D["Return rejection, including any feedback"]
    V --> L["Read name-sorted entries; validate offset"]
    L --> S["Select requested page, capped at 100 entries or 8 KiB of names; suffix directories with / "]
    S --> T["Update taint for untrusted or non-allowlisted outside access"]
    T --> R["Return List header, names, and any continuation notice"]
    D --> N["Harness records result; model chooses next action"]
    R --> N
    N -.->|Another page needed| M
```

Output begins with a `List "<path>" (complete, N entries)` or `List "<path>" (entries X-Y of Z)` header, or `List "<path>" (empty)` for an empty directory. Returned entries are prefixed with the directory path (except `.`) so they can be passed directly to other tools, and paginated results include the next `offset`. A positive `limit` can request a smaller page. The tool reads the full directory entry list before pagination. Missing directories (including a hint when prefixed with `workspace/`), file paths, and invalid offsets return errors. If `./...` is missing, the error suggests passing one existing directory such as `.` for the root. Listing an untrusted directory taints the session, but does not add the text wrapper used by `read_file`.

## `edit_file`

**Purpose:** Replace one occurrence of text in an existing file. **Inputs:** `path`, `target`, and `replacement` are required strings. The optional boolean `match_indent` defaults to `false`. Unknown fields and `null` values are rejected. An explicit empty replacement deletes the matched text.

```mermaid
flowchart TD
    M["Model requests edit_file"] --> P["Resolve path and check sensitive, outside-project and taint rules"]
    P --> G{"Permission required?"}
    G -->|No| V["Validate arguments; read existing regular UTF-8 file"]
    G -->|Yes| A{"User approves?"}
    A -->|Yes| V
    A -->|Reject or feedback| D["Return rejection, including any feedback"]
    V --> E{"File empty?"}
    E -->|Yes| B["Require empty target; use replacement as new content"]
    E -->|No| C["Match exactly, or restore a unique missing indent on explicit retry"]
    B --> W["Write temp file, sync, preserve permissions, rename into place"]
    C --> W
    W --> R["Return edit confirmation and bounded context for trusted paths"]
    D --> N["Harness records result; model chooses next action"]
    R --> N
    N -.->|Another edit needed| M
```

Copy a short, unique block of current file text verbatim into `target`. Successful edits report the project-relative path and a short excerpt for trusted project files. The error can show the exact source when one block matches except for whitespace, or suggest a starting line when unchanged lines identify one likely location. Line labels sit outside the source. Ambiguous and missing targets leave the file untouched. For duplicate matches, add adjacent unchanged text to identify the intended occurrence.

If the editor suggests `match_indent: true`, retry with the same target and replacement. Exact matches take precedence. An indentation retry requires one whole-line block in the current file with the same extra leading spaces or tabs on every nonblank line. Text inside each line and requested line endings must match. A replacement at the target's base indentation gets the same missing prefix. A replacement already at the file's base indentation is used as supplied. Use exact edits for indentation-sensitive text such as multiline literals.

## `write_file`

**Purpose:** Create a UTF-8 file, optionally replacing an existing file. **Inputs:** required `path` and `content`, optional `overwrite` (default `false`).

```mermaid
flowchart TD
    M["Model requests write_file"] --> P["Resolve path and check sensitive, outside-project and taint rules"]
    P --> G{"Permission required?"}
    G -->|No| V["Validate arguments and UTF-8 content"]
    G -->|Yes| A{"User approves?"}
    A -->|Yes| V
    A -->|Reject or feedback| D["Return rejection, including any feedback"]
    V --> E{"Target exists?"}
    E -->|No| B["Use default file permissions"]
    E -->|Yes| C["Require a regular file and overwrite=true"]
    C --> H{"Non-empty?"}
    H -->|Yes| J["Require fresh human approval"]
    J -->|Reject| D
    J -->|Approve| F
    H -->|No| F
    B --> F["Create missing parent directories"]
    F --> W["Sync temp file and publish it atomically"]
    W --> R["Return write confirmation and byte count"]
    D --> N["Harness records result; model chooses next action"]
    R --> N
    N -.->|Another write needed| M
```

Use `edit_file` to modify an existing file. A whole-file replacement requires `overwrite: true`. Replacing a non-empty file also requires a fresh human approval, so headless evals deny it. Replacements preserve file permissions. New files are published without clobbering a path that appeared during the write. New files receive mode `0644`, and missing parent directories request `0755` subject to the umask. The result reports the project-relative path and bytes written.

## `run_command`

**Purpose:** Execute a Bash command inside the mandatory Linux sandbox. **Inputs:** required `command`, optional `cwd` (default project root).

```mermaid
flowchart TD
    M["Model requests run_command"] --> V["Validate arguments and size; resolve cwd inside project"]
    V --> S["Parse Bash AST; inspect commands, flags, targets and nested syntax"]
    S --> P{"Policy decision?"}
    P -->|Deny| D["Return policy denial; do not execute"]
    P -->|Allow| B["Prepare fixed Bubblewrap sandbox"]
    P -->|Ask| G{"Matching eligible session grant?"}
    G -->|Yes| B
    G -->|No| A{"User choice?"}
    A -->|Approve| K["Remember scope if eligible; otherwise approve only this request"]
    K --> B
    A -->|Reject| R["Return rejection"]
    A -->|Reject with feedback| F["Return rejection and correction to model"]
    B --> H{"Sandbox ready?"}
    H -->|No| E["Return failure; no unrestricted fallback"]
    H -->|Yes| X["Run Bash with timeout, cancellation and bounded combined output"]
    X --> O["Collect exit status and output; clean up children"]
    O --> J["Return JSON result"]
    D --> N["Harness records result; model chooses next action"]
    R --> N
    F --> N
    E --> N
    J --> N
    N -.->|Retry or corrected command| M
```

The AST provides structure; policy determines permission. Recognized literal inspection commands and command-specific flags (including `ls -R`/`--recursive` and `rg -g`/`--glob` with literal non-dash-leading globs) can allow automatically. Invalid syntax and known forbidden operations deny. Assignments, expansions, redirects, compound syntax, destructive commands, and tainted sessions require fresh approval unless a mandatory denial applies first. For example, `rm file.txt` asks, while `rm -rf .` denies. Because `cwd` defaults to the project root and stdout/stderr are already combined, the tool description steers models away from `cd`, chaining, pipes, and `2>&1`, and toward file tools for reading and editing. The parser cannot determine every action performed by scripts, interpreters, or build hooks.

Eligible Go and Git command types can receive session grants with the same flags and working directory while package or path targets vary. Every new request is analyzed before a grant is considered. Grants expire on exit, `/new`, or `/resume`; they are not restored from logs. A rejected request never executes, and a corrected request passes through the whole flow again.

Shell negation (`!`) requires fresh approval in interactive sessions and is rejected in headless evals. Eval command denials identify unsupported shell syntax and show preapproved commands when available.

The sandbox mounts the writable project at `/workspace` and configured runtime paths read-only. It uses private home and temporary directories, a clean environment, and no network. Existing secret paths and project paths named `untrusted` are masked. Existing sensitive metadata is read-only. A working directory within a masked untrusted path is rejected. Use `read_file` or `list_files` to inspect marked paths. Defaults are a 30-second execution timeout, a 16 KiB command limit, and the last 32 KiB of retained combined stdout/stderr. Results include `output`, `exit_code`, and optional `truncated`, `error`, and `sandbox_notice` fields. The notice tells the model when untrusted project paths were masked. Early validation and permission failures return error text. A failed literal Go build, test, or vet command can return one `diagnostic_hint` with `read_file` arguments for a trusted workspace file.

This initial profile has no rollback or CPU, memory, disk, or process-count quotas. Opaque approved programs can still modify the writable project and create new sensitive paths. See `docs/architecture.md` for the sandbox's remaining limits.

## `read_tool_result`

Read a page of captured output from the active thread. Pass the exact thread-relative `path` shown in the tool response, such as `tool-results/000057.log`. The optional `offset` is a zero-based UTF-8 byte position. The optional `limit` defaults to 4 KiB and cannot exceed it. Use the returned `next_offset` to continue. For commands, these offsets refer to the captured command text. The tool also reports exit status and whether capture dropped earlier text.

Pass `query` in place of `offset` and `limit` to search the captured text for a literal, case-sensitive phrase. Enma returns up to six matching lines with zero-based byte offsets. Pass a returned offset in a paging call to see more context. Enma streams the authorized result to `rg` via stdin, uses `grep` if `rg` is missing, and scans in Go if both are missing.

The runner accepts only result paths already recorded in the active thread. It verifies the file against the recorded result before returning output. Retrieval preserves untrusted-data labels, does not rerun the original tool, and works after resuming the thread.
