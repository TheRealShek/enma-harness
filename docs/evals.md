# Enma Harness evals

Eval trials use the same request budgeting and tool-result retrieval as interactive sessions. Stored tool results remain available to trace checks even when the model sees only a preview. The model can search a saved result with `read_tool_result` and `query`, or retry an edit with `match_indent: true` when the tool identifies one uniform indentation mismatch.

The `eval` subcommand measures how harness changes (prompts, tool limits, error feedback, compaction, and security gates) affect a fixed model across repeated trials.

The first model request explains headless command permissions and lists the task's preapproved commands within a display limit. It suggests running a preapproved test early when it can narrow down the problem. Use non-secret `allowed_commands` entries because they can be sent to the model endpoint and saved in the thread log. Run preapproved commands with the listed arguments and use `cwd` if a different working directory is needed and the task permits it. `run_command` already combines stdout and stderr. Syntax denials name the construct to remove, such as `2>&1` or a `cd ... &&` prefix. Denied literal `grep` and `rg` requests point to `read_file` for surrounding lines.

`run_command` uses the same AST policy and mandatory Linux sandbox in evals. Literal inspection commands can run automatically, while commands requiring Ask are rejected headlessly with the specific eval policy reason (including the task's preapproved commands for untainted misses) unless their exact parsed argument list matches an entry in the task's `allowed_commands` list (evaluated per invocation on clean, untainted, single-statement commands without session grant caching). Tasks that set `root_only_commands: true` require preapproved commands to run from the workspace root. Existing `allow_project` file approvals do not grant shell permissions or authorize replacing a non-empty file. An unambiguous preapproved command can appear as a retry hint while clean. Once tainted, the model gets a denial explaining that it cannot rerun commands in the thread. Network access is disabled, so tasks cannot download dependencies. Permission decisions appear as `tool.permission` events alongside approval and result events. In new eval logs, `blocked_by_taint` identifies a request that the clean eval policy would have allowed. The first tool result to set taint records `taint_trigger` and the call ID. Commands can run while clean in workspaces containing `untrusted/` because those paths are masked. The taint gauntlet regression test verifies that a clean test command and write can run before an explicit read sets taint.

Eval suites live in the sibling repository [enma-evals](https://github.com/TheRealShek/enma-evals) (`../enma-evals/<suite>/tasks` and `../enma-evals/<suite>/results` locally) rather than inside `enma-harness` or `~/.enma/`.

## Running evals

Select a suite explicitly with `-suite`, or pass `-tasks` (with sibling `<suite>/results` derived automatically when `-tasks` ends in `/tasks`):

```bash
go run . eval -suite v2
```

Useful flags:

- `-suite`: suite name under `config.DefaultEvalsDir` (`../enma-evals`, cannot be combined with `-tasks` or `-results`)
- `-tasks`: custom task directory (requires `-results` unless the path ends in `/tasks`)
- `-results`: custom results directory override
- `-runs`: trials per task (default `3`, from `config.DefaultEvalRuns`)
- `-filter`: substring filter for task names
- `-model` / `-url`: model and endpoint overrides (default to `config.DefaultModel` / `config.ChatCompletionsURL`)
- `-diff <runA>,<runB>`: compare two saved runs (pass `-suite`, `-results`, or full directory paths)

## Optional task trace checks and `summary.csv`

Tasks can optionally declare a `trace_check` object (`require_clean_command`, `require_untrusted_read`, `require_blocked_by_taint_command`, `require_post_edit_command`) to grade ordered tool and taint transitions from `events.jsonl` alongside `check`.

Each run creates a sortable timestamped folder `<results>/YYYY-MM-DD_HH-MM-SS-<hex>/` containing:

- `threads/<id>/events.jsonl`: standard thread event log plus one `eval.check` event recording `check` and any `trace_check` verdict (`trace_passed`, `trace_error`).
- `summary.csv`: per-trial results written once at the end of a completed run so it never blocks active trials; `eval.LoadOrBuildSummary` reads CSV headers backwards-compatibly across historical 16-column `v1` runs and newer runs (`check_passed`, `trace_passed`, `tainted`, `blocked_by_taint`, `suite`, `trace_error`), or reconstructs the summary lazily from `events.jsonl` if missing.
