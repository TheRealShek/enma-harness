# Enma Harness evals

The `eval` subcommand measures how harness changes (prompts, tool limits, error feedback, compaction, and security gates) affect a fixed model across repeated trials.

`run_command` uses the same AST policy and mandatory Linux sandbox in evals. Literal inspection commands can run automatically, while commands requiring Ask are rejected headlessly with the specific eval policy reason (including the task's preapproved commands for untainted misses) unless their exact parsed argument list matches an entry in the task's `allowed_commands` list (evaluated per invocation on clean, untainted, single-statement commands without session grant caching). Tasks that set `root_only_commands: true` require preapproved commands to run from the workspace root. Existing `allow_project` file approvals do not grant shell permissions. Network access is disabled, so tasks cannot download dependencies. Permission decisions appear as `tool.permission` events alongside approval and result events. In new eval logs, `blocked_by_taint` identifies a request that the clean eval policy would have allowed. The first tool result to set taint records `taint_trigger` and the call ID. Commands can run while clean in workspaces containing `untrusted/` because those paths are masked. The taint gauntlet regression test verifies that a clean test command and write can run before an explicit read sets taint.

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

## OpenCode baseline

Install the standalone OpenCode v2.4.5 binary on PATH and run Ollama locally with the same model and settings as Enma. Select the coding tasks individually because the v2 incident-label task requires Enma's taint trace.

~~~bash
go run . eval -suite v2 -harness opencode -filter 01- -runs 3
go run . eval -suite v2 -harness opencode -filter 02- -runs 3
~~~

OpenCode uses the task prompt (with a short shell-policy note listing `allowed_commands` so generic shell denials do not leave the agent guessing), fresh workspace, wall-clock timeout, and final check. Its own tool interface and step-limit behavior apply. The generated config allows the task's listed shell commands and uses only the local model. OpenCode and the final check run in separate Bubblewrap sandboxes. Only the agent sandbox can reach the configured loopback Chat Completions endpoint, through a relay restricted to the selected model.

Use fixtures prepared for benchmarking. OpenCode can read the full fixture, including paths Enma would mask.

Each run saves its version and model in `run.json`. Each trial directory holds the generated config and raw `opencode.jsonl`. `check_passed` shows the patch grade and `trace_passed` shows whether OpenCode ran the required root test successfully after its last edit. Cross-harness `-diff` shows patch grades for shared tasks, including completed grades from trials that hit a runner limit. Runs with Enma-specific taint assertions are rejected before starting trials.
