# Enma Harness

Enma Harness is a Go CLI agent with local file tools, sandboxed Bash commands, and resumable conversations. Use file tools to inspect project paths named `untrusted`, which are masked inside the command sandbox.

## Getting started

Install Go and start an OpenAI-compatible chat completions server. The default backend is local Ollama with `qwen35-4b-32k`. Set the endpoint and model in [config/config.go](config/config.go).

```bash
go run .
```

Enter a request at the `You:` prompt. Threads and captured tool output are saved under `~/.enma/threads/`. Enma shows complete file and directory pages when they fit, then shortens older results as the context fills. It can page or search saved output on demand. Whole-file replacement of a non-empty file requires your approval. `edit_file` can recover a uniform indentation mismatch on an explicit retry.

- `/threads [page]` lists saved threads for the current directory.
- `/resume [name-or-id]` resumes a thread or opens the thread picker.
- `/rename <name>` renames the current thread.
- `/new [name]` starts a fresh thread.

## Testing and docs

Run `go test -race ./...`. Shell execution and its integration tests require Linux, Bash, Bubblewrap (`bwrap`), and unprivileged user namespaces.

- [Tools](docs/tools.md) covers tool flows and approvals.
- [Architecture](docs/architecture.md) explains the harness and sandbox limits.
- [Evals](docs/evals.md) explains how to run benchmarks and configure preapproved commands for headless trials.
