# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What This Is

Fluctio is an "Agent Factory" — a single-binary AI Agent runtime written in Go (1.25, CGO-free, modernc SQLite) that creates, manages, and runs AI agents. The web console is a Next.js 16 static export embedded into the Go binary. Single-user (owner) mode by default; Postgres + Redis + object store for multi-pod deploys.

## Commands

```bash
make build            # full build: web bundle + bundled skills + Go binary → bin/fluctio
make build-web        # pnpm build in web/, copy web/out → internal/setup/web (embed tree)
make bundle-skills    # sync skills/ → internal/agent/bundled_skills/ (embed copy)
make test             # go test ./...
make dev              # build-web + air (Go hot reload; requires air)
make release-local    # cross-compile all platforms → dist/
scripts/dev-build.sh  # full build to tmp/fluctio with release-style version stamping
```

Single Go test / package:

```bash
go test ./internal/agent
```

Web (run inside `web/`, uses pnpm): `pnpm dev`, `pnpm build`, `pnpm lint` (eslint). No frontend test suite.

Run locally: `go run ./cmd/fluctio` (bare command = gateway on :18953), or the built `bin/fluctio`. Dashboard at `http://localhost:18953`.

Note: the Makefile targets use POSIX commands (cp, tar, install) — run from Git Bash on Windows.

## Critical Build Coupling

- **Web UI is embedded, not served live.** `web/` builds to a static export (`output: 'export'`), copied to `internal/setup/web` and embedded via `go:embed` (internal/setup/embed.go). Go-only changes don't need `make build-web`; frontend changes are invisible in the binary until `build-web` reruns.
- **Skills are embedded from a synced copy.** Source of truth is `skills/<name>/`; `internal/agent/bundled_skills/` is overwritten by `make bundle-skills`. Never edit the embed copy — edit `skills/`.

## Architecture

Composition root: `cmd/fluctio/main.go` (cobra CLI). It wires `gateway.New(env)` → `setup.NewServer` (dashboard HTTP + embedded UI) + `api.NewServer` (OpenAI-compatible API), adapting between them via `apiResolver` (main.go) — that adapter is where cache invalidation / hot-reload hooks (`InvalidateAgent`, `ReloadAgents`, `ReloadSandbox`, `RegisterChannelFromConfig`) are connected. Type-assertion failures there fail silently, so read the comments before changing the wiring.

Key packages (`internal/`):

- **gateway** — central orchestrator. Owns store, agent manager, channel registration, and background sweeps (`gateway_*.go`: retention, memory consolidation, recall sweep, wiki/diary autogen).
- **agent** — the agent loop and prompt pipeline: SOUL.md / IDENTITY.md / MEMORY.md system files (DB `agent_files`, not disk), context compaction, memory + cross-session recall, heartbeat, regex hooks, slash commands, subagents, skills. Built on `github.com/codeany-ai/open-agent-sdk-go`.
- **setup** — dashboard web server: every `/api/*` handler (`handlers_*.go`) plus the embedded UI.
- **api** — OpenAI-compatible per-agent chat `/v1/{agentID}/chat/completions` (streaming; `model` field = session selector) + `/v1/{agentID}/models` + websocket.
- **store** — dual SQLite/Postgres backend; DB is the source of truth for everything except skill folders. Schema auto-migrates on boot.
- Supporting: `channels` (Telegram/Discord/Slack/Feishu/QQ/WeChat/LINE bots), `sandbox` (docker/e2b/boxlite backends), `runtime` (coding-agent project dev-server + live preview, see docs/coding-agent-runtime.md), `mcp`, `plugin` (JSON-RPC subprocess), `bus` + `rediscoord` (multi-replica), `kb`/`wiki`/`diary`/`memoryindex`/`embedding` (shared vectorization chain), `cron`, `taskqueue`, `provider`, `policy`, `config` (env bootstrap).

Web console (`web/src/`): Next.js App Router, React 19, Tailwind 4, Base UI + shadcn components. All API calls are same-origin relative paths (`/api/...`, see `web/src/lib/api.ts`). i18n is zh-CN-first: strings live in `web/src/lib/locales/{zh-CN,en}.ts` — update both. Agent management is the tab-per-route tree under `app/agents/[id]/` (chat, customize, knowledge, wiki, models, channels, scheduler, …).

### Configuration model (read this before touching config)

There is **no config file**. Bootstrap (port, bind, storage DSN, sandbox backend) is env-only (`FLUCTIO_*` — full table in README.md). Everything user-facing (providers, channels, settings, defaults) lives in the DB `configs` table with `scope=system` or `scope=agent`; agent-scope entries shadow system ones by name. Credential-bearing env vars are scrubbed from the process environment after bootstrap.

## Docs Worth Reading First

- `README.md` — features, full env-var reference, CLI usage, deployment.
- `DESIGN.md` + `PRODUCT.md` — the design system. For UI work these are binding: single surge-cyan accent, neutral Geist grays, no gradients/glassmorphism/purple AI aesthetic, density over whitespace, CJK typography rules (no negative tracking, no uppercase on Chinese).
- `docs/adr/` — architecture decisions; `docs/upstream-api.md` — HTTP API reference; `docs/models.json` — model metadata table (compiled into the binary via scripts/extract_model_meta.py).

## Conventions

- Go tests are colocated with sources (`*_test.go`); many cover agent-loop edge cases — run the affected package before claiming a change works.
- Agent system filenames are allowlisted (`SOUL.md`, `IDENTITY.md`, `MEMORY.md`, etc.); CLI and dashboard read/write the same `agent_files` table.
- Windows lacks SIGHUP: CLI writes that should hot-reload the gateway fall back to a "run `fluctio daemon restart`" hint.
