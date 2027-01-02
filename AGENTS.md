# Attaché Repository Guide

Attaché (`github.com/bowmanjd/attache`) is a standalone Go gateway, HTTP API with Server-Sent Events, and server-rendered web chat application that manages `pi --mode rpc` child processes on demand.

Before editing any HTML template, CSS, or browser JavaScript under `internal/web/`, read `internal/web/AGENTS.md` and `internal/web/static/css/variables.css`.

Read @AGENTS.local.md before starting work. The file is personal, untracked, and may not exist; skip it silently when absent.

## Repository Layout

- `cmd/attache/`: single binary entrypoint (`serve`, `jail-shell`, `check-path`, `notify-user`, `history`, `research`, `token`, `show`, `ask`, `conversations`, `status`, `model`).
- `internal/config/`: JSON configuration parsing, validation, `{member}` path template expansion, and `--dev-member` loopback guard.
- `internal/prompts/`: every prompt sent to a model, as Markdown in `defaults/`, with overrides from `prompts_dir`. Put new prompt text here, not in Go strings.
- `internal/skills/`: the skills that come with Attaché, in `defaults/`. A skill explains a command to the agent. Prefer a command with a skill over a new extension tool, so that the agent can also use it in scripts.
- `internal/localsocket/`: HTTP on Unix sockets, for commands that run on the same machine.
- `internal/store/`: `modernc.org/sqlite` WAL persistence, schema migrations for all gateway tables, external-content FTS5 search, cursor pagination, and attachments.
- `internal/agent/`: the SOLE package in this repository that knows `pi --mode rpc` wire framing and v3 JSONL session files. Exposes Attaché-named events and methods only.
- `internal/events/`: typed Attaché event bus, SSE hub, boot-prefixed monotonic ring buffer, `Last-Event-ID` replay, and `resync`.
- `internal/chat/`: Conversation orchestration, message persistence, slash-command routing, streaming coordination, and turn lifecycle.
- `internal/research/`: long work the agent starts with `attache research start`. Each task is an ordinary web Conversation, plus notification, cancelling, and resuming after a restart.
- `internal/worker/`: isolated agents for tasks that read untrusted content, such as `attache browse`. Each profile has its own commands and sandbox policy.
- `internal/notify/`: messages from scripts to people, each person's choice of channels, and the handler that `attache notify-user` calls.
- `internal/history/`: reads past Conversations with their steps, for `attache show` and for the `attache history` commands.
- `internal/httpapi/`: standard-library `net/http` JSON REST API, `/api/v1/events` SSE stream, and dev-mode proxy-header guard.
- `internal/web/`: Go `html/template`, `embed.FS`, `goldmark` + `chroma` Markdown rendering (raw HTML escaped by default), ~10 Hz trailing-block `<hx-partial>` streaming, and vendored htmx 4 (`hx-sse`).

## Architectural Rules

1. External Go dependencies are restricted strictly to five capability groups outside the standard library:
   - `modernc.org/sqlite`
   - `github.com/yuin/goldmark`, `github.com/yuin/goldmark-highlighting/v2`, `github.com/alecthomas/chroma/v2`
   - `github.com/coder/websocket`
   - `github.com/coreos/go-oidc/v3`, `golang.org/x/oauth2`
   - `github.com/SherClockHolmes/webpush-go`
2. Never leak `pi` RPC wire names, JSONL entry structures, or `pi` terminology outside `internal/agent/`.
3. Keep this public repository free of private hostnames, personal family names, private mount paths, or secrets.
4. Tests verify external observable behavior (HTTP status/JSON/SSE/HTML, SQLite state, deterministic fake-`pi` subprocess seam) without live network calls.

## Verification Gates

Run all four checks before committing:

```sh
gofmt -l .
go vet ./...
go test -race ./...
nix build
```

Some tests check what a real `pi` sends to the model server and which tools and files a worker's `pi` loads. They are skipped unless `ATTACHE_TEST_PI` holds the path of a `pi` binary. Set it when you change `extensions/attache-models.ts`, model configuration, or how agent processes start.
