<div align="center">

# Fluctio

A lightweight AI Agent runtime written in Go.

[![Go](https://img.shields.io/badge/Go-1.25+-00ADD8?style=flat&logo=go)](https://go.dev)

**Single binary - Any LLM - Multi-agent - Sandbox - Cloud-ready**

[Quick Start](#quick-start) - [Architecture](#architecture) - [Features](#features) - [License](#license)

</div>

---

<p align="center">
  <img src="previews/workspace.png" alt="Fluctio agent workspace" width="900">
  <br>
  <em>Agent workspace: knowledge tools, projects, conversations, and a dashboard of cards / todos / recent chats / scheduled jobs</em>
</p>

<p align="center">
  <img src="previews/chat.png" alt="Fluctio agent chat" width="900">
  <br>
  <em>Agent chat: streaming Markdown replies and the live todo panel</em>
</p>

## What is Fluctio?

Fluctio is an **Agent Factory** — it creates, manages, and runs AI agents. Each agent has its own personality (SOUL.md), memory, skills, and tools. Fluctio handles the LLM communication, tool execution, sandbox isolation, and session management.

```bash
# Install (drops the binary into ~/.local/bin and adds it to PATH)
curl -fsSL https://raw.githubusercontent.com/Fluctio-ai/fluctio/dev/install.sh | bash
```

## Quick Start

### 1. First Run

```bash
fluctio
# Starts the gateway on http://localhost:18953 (foreground; ^C to stop).
# Open the dashboard and the onboarding wizard walks you through the
# owner account, the first LLM provider, and a default agent.
# Use `fluctio daemon start` to run in the background, or
# `fluctio daemon install` to register a launchd / systemd service.
```

### 2. Dashboard

Open `http://localhost:18953` and sign in with the owner account (username + password).

- **Overview** — gateway at a glance: agents, users, conversations, and the current model / tools / runtime configuration
- **Agents** — create and manage agents, each with its own personality and model
- **Models** — configure LLM providers (OpenAI, Anthropic, Ollama, OpenRouter, etc.)
- **Skills** — search skills.sh / ClawHub, install or upload shared skills
- **Tools** — provider-backed tool chains (web search, image generation, vision, TTS)
- **Chats** — every conversation across agents
- **Token usage** — per-user / per-agent consumption
- **API Keys** — issue programmatic owner-level credentials
- **Settings** — general, account, sandbox/runtime, diagnostics, backup & maintenance, about

> Single-user mode: the dashboard serves one owner. There is no
> self-registration and no multi-user management — the owner account is
> created via onboarding or `fluctio admin create-user`.

### 3. Agent Workspace

Click an agent to enter its workspace. The sidebar keeps the day-to-day
surfaces one click away; the settings dialog (gear at the bottom of the
sidebar) holds everything else:

<p align="center">
  <img src="previews/agent.png" alt="Fluctio agent settings" width="900">
  <br>
  <em>Agent settings: profile, personality files, models, context, skills, MCP, plugins, channels, scheduler, regex hooks, knowledge, vectorization, recall test, privacy, token usage</em>
</p>

- **Chat** — SSE-streamed Markdown conversation with the agent; attach or paste files, steer mid-turn, ask side questions (`/btw`), rewind / resend in place, quick-reply option buttons, a live todo panel, and a workspace file browser with HTML preview
- **Knowledge tools** — Articles, Notes, Ideas (flash notes), Todos (kanban / calendar / Gantt), Diary, Bookmarks, Cards, Wiki, Research — see the sections below
- **Projects** — coding-agent projects with a live preview of the running dev server
- **Conversations** — this agent's chats across channels, with rename / pin / fork / export / rewind
- **Settings dialog**
  - *Identity*: profile (name, description, avatar); Customize (SOUL.md / IDENTITY.md / USER.md / MEMORY.md … editors with revision history and restore)
  - *Capability*: Models (provider + model override), Context (compaction mode), Skills (agent-private skills), MCP servers, Plugins
  - *Connections & automation*: Channels (IM bindings), Scheduler (cron jobs the agent created via `create_cron_job`), Regex Hooks
  - *Knowledge*: knowledge-base settings, Vectorization (embedding + reranker overrides), Recall test
  - *Privacy & usage*: privacy scrubbing rules, token usage

## Architecture

```
~/.fluctio/
  fluctio.db                # SQLite default — users, agents, sessions, apikeys,
                            # configs, agent_files, KB/wiki/diary, cron, usage…
  skills/                   # Base-layer skills (bundled + installed/uploaded)
  agents/
    <agentId>/agent/        # Agent home: system files (SOUL.md, …) + agent-private skills/
  workspaces/
    <agentId>/sessions/<sid>/   # Per-chat files (uploads, agent outputs)
    <agentId>/projects/<pid>/   # Coding-agent project trees
```

The database is the source of truth for everything except skill folders
on disk. SQLite is the default; point `FLUCTIO_STORAGE_DSN` at Postgres
for multi-pod deployments (with an object store for skill / workspace
hydration).

**There is no `fluctio.json`.** Bootstrap settings (port, bind, storage
DSN, sandbox backend) come from `FLUCTIO_*` env vars; everything user-
facing (providers, channels, settings, defaults) lives in the `configs`
table and is edited through the dashboard or `fluctio agents config`.

### What Fluctio Stores

| Data | Belongs to | Backing store |
|------|-----------|---------------|
| Agent records, SOUL.md / IDENTITY.md / MEMORY.md / agent.json | Agent | DB (`agent_files` table, with revision history) |
| Sessions (chat history) | Agent × session | DB (`sessions` table) |
| API keys, scoped configs (providers/channels/settings) | Platform | DB |
| Skills | Agent / Global | Filesystem (`skills/`, `agents/<id>/agent/skills/`), mirrored to the object store when configured |
| Workspace files (uploads, agent outputs) | Agent × session/project | Workspace store (`workspaces/<agentId>/…`; local FS or S3/R2) |

## Features

### LLM Providers
- OpenAI (Chat Completions and Responses APIs), Anthropic, Ollama, OpenRouter, Groq, DeepSeek, Mistral, and any OpenAI-compatible API
- Per-agent provider + model override (agent-scope shadows system by name)
- Prompt cache support (RawAssistant preservation; Anthropic cache TTL tunable)

### Channels
- Per-agent **Telegram / Discord / Slack / Feishu / QQ / WeChat / LINE** bot bindings — end-users chat with the agent on their platform of choice
- Bot tokens are validated when a channel is connected (Telegram `getMe`, Discord `/users/@me`, Feishu / LINE credential checks)
- Sessions are isolated per channel + chatID, so a user's Telegram thread and Discord thread stay separate
- **Shared identity** — bind an IM sender to the owner identity with `/claim`; bound senders share one conversation across channels, and replies always go back to the channel they started on
- Quick-reply option buttons (the agent can end a reply with an ```options``` block that renders tappable buttons in web and IM)
- Feishu supports inbound document/file attachments (delivered to the agent as workspace files)
- QQ Official Bot (WebSocket) — markdown reply mode (msg_type 2 vs 0) is toggleable per account after connect; inbound images materialize into the session workspace
- WeChat (iLink) — scan-once QR enrollment (no paste-in token): scan the QR served at `/api/agents/{id}/channels/wechat/login` with the WeChat phone app, then poll `login/status` until confirmed. Inbound images materialize into the session workspace; `image_gen` outputs are uploaded through the iLink CDN and delivered back as images

### Tools & Sandbox
- **Built-in tools** — `exec` (with background shells), `read_file` / `write_file` / `edit_file` / `apply_patch` / `list_dir`, `web_fetch` / `web_search`, `memory_search` / `memory_fetch` / `fetch_messages`, `deliver_file` / `share_file`, `load_skill` / `skill_manage` / `search_skills` / `install_skill`, `create_cron_job`, `delegate_task` (subagents), `get_time` / `set_preference` / `update_goal`, and the `knowledgebase_*` family (search, ingest, articles, flash notes, todos, notes, bookmarks)
- **Provider-backed tool chains** (configurable provider chain with automatic fallback): `web_search` (exa / Brave / SearXNG / Firecrawl / DeepSeek / Yuanbao), `web_fetch` (direct / Jina Reader / Firecrawl / DeepSeek), `image_gen` (OpenAI gpt-image-1 / Replicate & fal flux / …), `vision` (multimodal image understanding; auto-routed when the primary model is text-only), `tts` (OpenAI / ElevenLabs / Fish Audio / MiniMax)
- **Sandbox** — Docker, E2B, or BoxLite backends. The sandbox image ships python3 + node + uv + ffmpeg + git + the camoufox-cli anti-detect browser + pdf-inspector + CJK/emoji fonts, so code, scraping, PDF, and media tasks run with zero setup. Per-chat `/workspace` mount, idle recycle with transparent recreation, and post-exec sync back to the durable workspace store
- **Coding-agent runtime** — the agent can scaffold a web project, boot its dev server in the sandbox (`start_app_preview`), and hand you a live preview URL that hot-reloads as it edits
- **MCP** — stdio and Streamable HTTP servers, per-agent scoping
- **Plugins** — JSON-RPC subprocess plugins (`fluctio plugin install`)
- **Self-healing loop** — per-tool circuit breakers, quota breaker with probe/recovery, first-token stall watchdog, truncation recovery, reply-loop guard, and a background failure sweep that retries and reports stuck channels

### Skills
- Bundled into the binary: **skill-creator** (create/improve skills from chat), **find-skills** (search & install community skills), **camoufox-cli** (anti-detect browser automation)
- Everything under the repo's `skills/` directory also ships in Docker images as base-layer skills
- Install from [skills.sh](https://skills.sh), [ClawHub](https://clawhub.ai), or any GitHub repo — via the chat tools, the dashboard Skills page, or `fluctio skill install`
- Skills created or edited from chat: `write_file` with a `skills/<name>/…` prefix lands in the agent's private layer and is callable on the next turn; `skill_manage` stages bigger edits behind an in-chat `/skill approve` review. The catalog hot-reloads every turn

### Regex Hooks
- Per-agent message interception: a message matching a configured regex bypasses the LLM and runs a CLI command instead (e.g. `打卡` → `hooks/daka-hook.exe`), returning the command's stdout as the reply
- **Context hygiene** — each hook has a *feed to AI context* toggle (off by default). When off, the matched exchange (command + result) is archived with `llm_visible=0`: it still shows in the web chat history, but is filtered out of the LLM working set, conversation summary, recall sweep, and `fetch_messages` tool. Turn it on only for hooks whose output the model should remember on later turns
- Multiple hooks can chain on a single message (*continue on match*); if any matched hook feeds the LLM, the whole turn does

### Memory
- Per-user **USER.md** (profile) and **MEMORY.md** (long-term facts) — auto-persisted after turns with write-time dedup and update ops, and consolidated by a daily tidy sweep (bounded surgical ops; pruned entries are archived verbatim to `MEMORY.archive.md`)
- MEMORY.md injection is capped (16KB) so long-lived agents can't drown their own context
- Session-based context with full history preservation; thinking/reasoning content preserved for memory extraction
- Cross-session recall via `memory_search` (conversation summaries: FTS + vector KNN + cross-encoder rerank, plus a verbatim-conversation lane)
- **Anti-enrichment scoring** — three orthogonal axes keep frequently-recalled memories from drowning out fresh/relevant ones:
  - Frequency: log1p-saturated reinforcement (caps the boost from repeated recall)
  - Semantic: Maximal Marginal Relevance (MMR) reranks for a diverse top-K
  - Recency: batch min-max of mean recall time (a single fresh recall can't refresh an otherwise-stale memory)
- **Self-tuning MMR λ (bandit)** — ε-greedy explores the relevance-vs-diversity tradeoff; explicit 👍/👎 and **implicit feedback** (follow-up conversation similarity, swept on a cron) drive λ upgrades. Relevance gating is automatic — there are no knobs to tune by hand (a manual λ override remains available through the API).
- **Recall test** (agent settings → Recall test): type a query to preview which memories would be injected — the same pipeline chat uses — and browse recent recalls (with the λ in play and exploration badge) to leave 👍/👎 feedback

<img src="previews/recall-tuning.png" alt="Fluctio recall test page" width="900">

### Knowledge Base & Wiki
- **Content types** — long-form articles (ingest from text or URL), flash notes (one-line captures), todos (status + start/due timing), **notes** (markdown with CodeMirror editor, Excalidraw whiteboard, attachments), and **bookmarks** (save / read / promote into sources). Each agent's KB is isolated to that agent.
- **Review cards** — spaced-repetition Q/A cards generated from KB sources and fed wiki pages, with a review deck (grade / archive / restore) and per-card scheduling
- **Agent-facing tools** — `knowledgebase_search` (hybrid semantic + FTS over chunks), `knowledgebase_add` / `knowledgebase_ingest_url`, `knowledgebase_save_flash`, `knowledgebase_save_todo` / `knowledgebase_update_todo` / `knowledgebase_list_todos`, `knowledgebase_save_note` / `knowledgebase_read_note`, bookmark tools, `knowledgebase_list` / `knowledgebase_delete`, plus `knowledgebase_search_raw` for verbatim source passages when the wiki summary isn't detailed enough.
- **Article deep-read (insights)** — one click (or an agent tool call) asks the LLM to produce a structured summary, themes, chapter breakdown, memorable quotes, action items, and "sprouts" (follow-up questions), with quote verification against the source. Stored 1:1 with the article and surfaced in the UI.
- **Three-tier dedup** — L1 source fingerprint → L2 vector similarity (three thresholds) → L3 normalized-title match. Near-duplicates are routed to an LLM `MergeArticles` step; pending merges surface as review cards, and wiki re-indexing is debounced via a dirty flag.
- **Auto-generated Wiki** — the LLM distills KB sources into structured wiki pages (themes, concepts) with `[[type:slug]]` double-links and a live knowledge graph. Regenerated whenever the KB changes; pages are also embedded for vector recall, so KB search falls back to wiki chunks.
- **Shared vectorization** — memory, KB, and wiki ride the same embedding + reranker chain. System defaults live under Settings; per-agent overrides live under the agent's **Vectorization** tab. Reindex buttons cover "missing only" and "force all".

<p align="center">
  <img src="previews/knowledge.png" alt="Fluctio knowledge base" width="900">
  <br>
  <em>Knowledge base: articles with their chunked source text and one-click deep-read</em>
</p>

<p align="center">
  <img src="previews/todos.png" alt="Fluctio todos: calendar and Gantt" width="900">
  <br>
  <em>Todos: calendar and Gantt views over start / due timing</em>
</p>

<p align="center">
  <img src="previews/wiki.png" alt="Fluctio wiki knowledge graph" width="900">
  <br>
  <em>Wiki: auto-generated pages grouped by type (entity / concept / source) and their knowledge graph</em>
</p>

### Research Canvas
- Ask a research question and the agent decomposes it into a tree of sub-questions; each node turn is answered with **source-gated** evidence (unverified claims are marked, not blended in)
- Canvas UI: drag nodes, stop/retry individual turns, outline mode on mobile
- Compose checked nodes into a KB source in one click

<p align="center">
  <img src="previews/research.png" alt="Fluctio research canvas" width="900">
  <br>
  <em>Research canvas: a root question decomposed into sub-question cards, each with a summary, source count, and follow-ups</em>
</p>

### Daily Diary
- Each agent produces a per-day diary by aggregating that day's conversation summaries (topics + blind spots + shelved topics), pinned to the original `#seq` turns so you can jump straight to the source conversation.
- Agent setting (KB tab → Diary): on/off, daily generation time, thinking mode.
- Frontend: month calendar heat-map (three states — generated / empty-marker / not-yet), a filterable entry list, and `#seq` deep-links into the originating chat. Future dates are disabled.

### Privacy
- **Outbound scrubbing** — before text leaves for IM channels / API consumers, PII (phone numbers, emails, IDs, custom words, Chinese names, usernames/hosts) can be masked with reversible placeholders; the runtime restores them on the way back so the agent still sees the real values
- **Durable scrubbing** — optionally scrub before persisting (summaries, recall, KB) when the value should never come back
- Toggles hot-reload; rules configurable system-wide and per agent (agent → Privacy)

### Context Compaction
- **Model-aware threshold** — the auto-compaction trigger scales with each model's context window instead of a fixed 80K: `contextWindow − systemPrompt − maxTokens − margin`. Three modes per agent (Conservative 30% / Balanced 15% / Aggressive 10% margin) under agent settings → Context; a manual threshold override is also available. Models with an unknown window fall back to 80K.
- **Builtin metadata table** — models.dev's `contextWindow` + `maxOutputTokens` **+ input/output modalities** (compiled from `internal/config/model_meta.json`) are embedded in the binary and refreshed automatically during Docker image builds (best-effort; `--build-arg FLUCTIO_REFRESH_MODEL_META=0` for offline builds; locally: `python3 scripts/extract_model_meta.py --refresh`). `LookupModelMeta` matches **case-insensitively by substring (longest-first)**, and `SupportsVision()` decides whether inbound images are inlined as `image_url` blocks (multimodal primary model) or routed through the `vision` tool (text-only primary model). Output budgets are auto-sized from the same table.
- **Local override** — `~/.fluctio/model-meta.json` (seeded with a commented example on first run) overrides or supplements the builtin table; same-key local wins.
- **Resilience** — checkpoint compaction on loop faults, truncated-turn detection and continuation, and a persistent `📝 上下文已自动压缩（before → after tokens）` notice (web + IM) that never pollutes the LLM-bound stream.

### Diagnostics
- **`fluctio debug why-failed <agent-id> <session-key>`** — attributes the root-cause step of a failed agent turn from the local SQLite DB. It merges the LLM-call and session-event timelines and applies heuristic rules (LLM HTTP failure → tool cascade → empty response → loop) to explain *why* a turn died, not just *what* errored.
- **Web UI error report** (Settings → Diag): generate a deeper, no-PII LLM-layer report for an agent + session + window (default 3 days) — runs the owner's default agent over the same trajectory and renders a downloadable breakdown. Diagnostic data is retained on a separate sweep (`FLUCTIO_LLM_CALL_DIAG_RETENTION_HOURS`, default 72h; `0` disables).

### API
- OpenAI-compatible `/v1/{agentID}/chat/completions` (streaming; `model` = session selector) and `/v1/{agentID}/models` (conversation picker) — vanilla OpenAI clients work by changing `base_url`; see `internal/api/` for the exact contract
- Web chat `POST /api/chat/stream` (SSE), plus mid-turn `steer`, explicit `stop`, side-question `btw`, and multi-agent `team/stream`
- Sessions: list / rename / fork / delete / **rewind** / export (`/api/chat/sessions`)
- Live agent push via `/api/chat/subscribe` (SSE) — surfaces cron-fired and other async replies into the open chat panel without a refresh
- Agent CRUD `/api/agents` + system files with revision history (`/api/agents/{id}/system-files/...`)
- Per-agent scheduler `/api/agents/{id}/cron` (list / toggle / delete)
- Provider management `/api/config`, `/api/providers` (+ probe/test)
- Skills: search / install / upload / delete `/api/skills/...`, per-agent skills + hot reload
- API keys `/api/apikeys` (owner-level; single tier)
- Shares: capability-limited public links `POST /api/agents/{id}/share/{path}` → `/f/{token}`
- Research canvas: `/api/agents/{agentID}/research` (create / nodes / stop / retry / compose)
- Coding runtime: `/api/agents/{id}/projects/{pid}/runtime` (up / sleep / wake / logs) + live preview proxy
- Recall test & tuning: `/api/agents/{id}/recall-tuning`, `/api/agents/{id}/recall-test`, `/api/agents/{id}/recall-events`, `/api/chat/recall-feedback` (👍/👎)
- Knowledge base: `/api/agents/{id}/kb/...` — sources, ingest, entries, search, stats, insights + generate, flash, todo, cards + review, notes + attachments, bookmarks, pending review + resolve, MCP endpoint
- Wiki: `/api/agents/{id}/wiki/...` — stats, pages, graph, generate, reindex-embed, progress, autogen-status
- Daily diary: `/api/agents/{id}/diary` (list / get / generate) + shelved topics
- Privacy: `/api/privacy` + `/api/agents/{id}/privacy` (GET / PUT, hot-reloaded)
- Notifications: `/api/notifications` + SSE stream `/api/notifications/stream`, device push registration `/api/push/devices` (direct delivery — optional APNs; no third-party push service required)
- Vectorization: system `/api/vectorization` (GET / PUT); per-agent `/api/agents/{id}/vectorization`
- Backup & maintenance: scheduled SQLite snapshots `/api/backup` (config / run now / list / download) and online maintenance `/api/maintenance/*` (status / vacuum)
- Diagnostics: `/api/diag/reports` (generate / list / download)

## Configuration

Bootstrap is **env-only**. Everything that needs to change at runtime
(providers, models, channels, defaults, sandbox toggle) lives in the
database and is edited through the dashboard or `fluctio agents config`.

### Owner account (first-run identity)

Single-user mode is **opt-in via declaring the owner**. At boot the
gateway upserts the declared owner and enforces it as the only
super-admin, so the platform comes up ready to log in — no web
onboarding step required. Declare it in any of these ways (priority
high → low):

1. `FLUCTIO_OWNER_JSON` — one JSON string: `{"username":"...","password":"...","email":"...","displayName":"..."}`
2. The four individual vars below (ignored when `FLUCTIO_OWNER_JSON` is set)
3. `<FLUCTIO_HOME>/owner.json` — same JSON shape, file on disk
4. Fall back to web onboarding / `fluctio agents init` (creates `admin` with a random password printed once)

| Env var | Default | What it does |
|---|---|---|
| `FLUCTIO_OWNER_JSON` | empty | Owner identity as one JSON string; highest priority, overrides the four vars below. |
| `FLUCTIO_USERNAME` | empty | Owner username (when `FLUCTIO_OWNER_JSON` is unset). |
| `FLUCTIO_PASSWORD` | empty | Owner password (when `FLUCTIO_OWNER_JSON` is unset). |
| `FLUCTIO_EMAIL` | empty | Owner email (optional). |
| `FLUCTIO_DISPLAY_NAME` | empty | Owner display name (optional). |

### Bootstrap env

| Env var | Default | What it does |
|---|---|---|
| `FLUCTIO_HOME` | `~/.fluctio` | Where the SQLite DB, skill folders, workspaces, and `owner.json` live. |
| `FLUCTIO_PORT` | `18953` | Gateway HTTP port. |
| `FLUCTIO_BIND` | `loopback` | `loopback` (127.0.0.1) or `all` (0.0.0.0). |
| `FLUCTIO_DEPLOY` | empty | `hosted` marks a hosted multi-tenant deploy (disables `host_exec`, flips hosted-only code paths); unset or any other value = self-hosted. |
| `FLUCTIO_ALLOW_HOST_EXEC` | empty (off) | `1` / `true` / `yes` registers the `host_exec` escape-hatch tool. Forced off when `FLUCTIO_DEPLOY=hosted`. |
| `FLUCTIO_STORAGE_TYPE` | `sqlite` | `sqlite` or `postgres`. |
| `FLUCTIO_STORAGE_DSN` | empty | Postgres DSN, e.g. `postgres://u:p@host:5432/db?sslmode=disable`. Empty = sqlite at `$FLUCTIO_HOME/fluctio.db`. |
| `FLUCTIO_STORAGE_AUTO_MIGRATE` | `true` | Apply schema migrations on boot. |
| `FLUCTIO_REDIS_ENABLED` | `false` | Enable Redis-backed channel leases and Redis Stream message bus. Setting `FLUCTIO_REDIS_ADDR` also enables it. |
| `FLUCTIO_REDIS_ADDR` | `127.0.0.1:6379` when enabled | Redis address used by multi-replica channel locks and shared inbound/outbound delivery streams. |
| `FLUCTIO_REDIS_USERNAME` | empty | Redis ACL username, if required. |
| `FLUCTIO_REDIS_PASSWORD` | empty | Redis password, if required. |
| `FLUCTIO_REDIS_DB` | `0` | Redis logical database number. |
| `FLUCTIO_REDIS_PREFIX` | `fluctio` | Prefix for Redis stream and lease keys. |
| `FLUCTIO_SANDBOX_ENABLED` | dashboard | Override the Settings → Runtime toggle. |
| `FLUCTIO_SANDBOX_BACKEND` | dashboard | `docker`, `e2b`, or `boxlite`. Setting it implies sandbox enabled. |
| `FLUCTIO_SANDBOX_IMAGE` | dashboard | Docker image (Docker backend) or template id (E2B). |
| `FLUCTIO_SANDBOX_BOXLITE_URL` | empty | BoxLite backend base URL, e.g. `https://api.boxlite.ai/v1`. |
| `FLUCTIO_SANDBOX_BOXLITE_CLIENT_ID` | `default` | BoxLite client id. |
| `FLUCTIO_SANDBOX_BOXLITE_PREFIX` | `default` | BoxLite workspace prefix. |
| `E2B_API_KEY` | empty | E2B API key (E2B backend). Not `FLUCTIO_`-prefixed. |
| `BOXLITE_API_KEY` | empty | BoxLite API key sent as `Authorization: Bearer`. Not `FLUCTIO_`-prefixed. |
| `FLUCTIO_OBJECT_STORE_TYPE` | empty | Object-store backend type for distributed deploys (multi-pod skill / file hydration). |
| `FLUCTIO_OBJECT_STORE_LOCAL_ROOT` | empty | Local filesystem root (local backend). |
| `FLUCTIO_OBJECT_STORE_REGION` | empty | S3 / compatible region. |
| `FLUCTIO_OBJECT_STORE_BUCKET` | empty | S3 / compatible bucket. |
| `FLUCTIO_OBJECT_STORE_PREFIX` | empty | Key prefix inside the bucket. |
| `FLUCTIO_OBJECT_STORE_ACCESSKEY` | empty | S3 / compatible access key. |
| `FLUCTIO_OBJECT_STORE_SECRETKEY` | empty | S3 / compatible secret key. |
| `FLUCTIO_OBJECT_STORE_ACCOUNTID` | empty | Account id (e.g. Cloudflare R2). |
| `FLUCTIO_OBJECT_STORE_ENDPOINT` | empty | S3-compatible endpoint URL. |
| `FLUCTIO_OBJECT_STORE_USESSL` | empty | `true` / `1` to enable TLS. |
| `FLUCTIO_OBJECT_STORE_ALIYUN_INTERNAL` | empty | `true` / `1` to use the Alibaba Cloud internal endpoint. |
| `FLUCTIO_LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error`. |
| `FLUCTIO_DEBUG_MODE` | empty (off) | `true` / `1` for verbose debug output (prompt dumps, request traces). |
| `FLUCTIO_PUBLIC_BASE_URL` | empty | Externally reachable base URL (e.g. `https://fluct.example.com`). Used for public file-share links (`/f/{token}`) and the agent-side `share_file` tool; without it share URLs minted from the dashboard fall back to the request host and the tool errors. |
| `FLUCTIO_PREVIEW_BASE` | empty | Base URL used when exposing coding-runtime live previews to the outside. |

### Runtime tuning

| Env var | Default | What it does |
|---|---|---|
| `FLUCTIO_SESSION_EVENTS_RETENTION_HOURS` | `168` (7 days) | `session_events` sweep window; `0` disables pruning. |
| `FLUCTIO_LLM_CALL_DIAG_RETENTION_HOURS` | `72` (3 days) | LLM-call diagnostic sweep window; `0` disables pruning. |
| `FLUCTIO_RECALL_EVENTS_RETENTION_HOURS` | `2160` (90 days) | Recall-event retention; `<=0` disables pruning. |
| `FLUCTIO_RECALL_HARDCASE_MINING_HOURS` | `24` | Cadence of the recall hard-case mining sweep. |
| `FLUCTIO_NOTIFICATIONS_RETENTION_HOURS` | `168` (7 days) | Notification retention sweep window. |
| `FLUCTIO_MEMORY_TIDY_HOURS` | `24` | Cadence of the daily memory tidy sweep; `<=0` disables. |
| `FLUCTIO_MEMORY_TIDY_MIN_CHARS` | `4096` | Minimum MEMORY.md size before the tidy sweep runs. |
| `FLUCTIO_MEMORY_CONSOLIDATION_HOURS` | `24` | Cadence of the memory consolidation sweep (supersede purge, stale eviction, quota); `0` disables. |
| `FLUCTIO_AGENT_FILE_REVISIONS_KEEP` | `100` | Revision history kept per agent system file; `<=0` disables recording. |
| `FLUCTIO_FAILURE_RETRY_MAX` | `3` | Max automatic retries for a failed channel/turn before it parks in the failure sweep. |
| `FLUCTIO_FAILURE_RETRY_BASE_SECS` | `900` | Base backoff (seconds, min 60) for the failure sweep's exponential retry. |
| `FLUCTIO_FIRST_TOKEN_STALL_MS` | `150000` | Kill a request that emits no first token within this window. |
| `FLUCTIO_QUOTA_PROBE_SECS` | `1800` | Quota-breaker probe interval after a quota trip (min 60s). |
| `FLUCTIO_SEARXNG_ENDPOINT` | empty | SearXNG instance URL. When no `web_search` chain is configured, setting this synthesizes a one-provider SearXNG chain. |
| `FLUCTIO_DUMP_LLM` | empty (off) | Non-empty enables dumping every LLM request payload to disk. |
| `FLUCTIO_DUMP_LLM_FILE` | empty | Dump file path; defaults to a file under `$FLUCTIO_HOME`. |
| `FLUCTIO_PLUGIN_CHAT_SEND_DELAY_MS` | `50` | Delay (ms) before a plugin's `chat.send` is pushed to the outbound bus. |
| `FLUCTIO_ANTHROPIC_CACHE_TTL` | `1h` | TTL on Anthropic prompt-cache breakpoints; `5m` restores the short default (cross-hour IM wakes then miss the cache). |
| `FLUCTIO_ALLOW_UNSAFE_LOOPBACK_FETCH` | empty (off) | `1` lets the SSRF-guarded fetchers reach loopback addresses (development only). |

Credential-bearing vars (`FLUCTIO_STORAGE_DSN`, `FLUCTIO_OBJECT_STORE_*`
secrets, `FLUCTIO_REDIS_PASSWORD`, `E2B_API_KEY`, `BOXLITE_API_KEY`,
owner bootstrap vars) are scrubbed from the daemon's environment after
bootstrap — agent subprocesses can't recover them via the parent env.
Treat env as a one-time bootstrap override; rotate credentials at
runtime via the admin UI.

Anything not on this list — providers, models, default model, skill
catalog, channels, plugin config, scheduler — is configured at runtime
through the web UI (`http://localhost:18953`) or the CLI (`fluctio
agents config`, `fluctio provider`, `fluctio skill`).

## Deployment

### Local

```bash
fluctio                    # foreground (^C to stop)
fluctio daemon start       # background (logs at ~/.fluctio/daemon.log)
fluctio daemon status
fluctio daemon stop
fluctio daemon install     # register as a launchd / systemd service
```

### Manage agents from the CLI (`fluctio agents …`)

The `fluctio agents` subcommand is a thin convenience wrapper around the
same store the dashboard uses. Agents you create here show up in the web
UI and vice-versa — there's only ever one fluctio deployment per
`FLUCTIO_HOME`.

```bash
# Zero to a chattable agent in one command. On a fresh install this
# creates an `admin` user (random password printed once) and starts
# the gateway daemon if it isn't already running.
fluctio agents init alpha \
  --provider openai \
  --model openai/gpt-4o-mini \
  --api-key-env OPENAI_API_KEY

# Set per-agent overrides (model, temperature, sandbox, …).
fluctio agents config alpha set temperature 0.7
fluctio agents config alpha set sandbox.enabled true

# Upload the agent's identity files.
fluctio agents files put alpha SOUL.md ./SOUL.md
fluctio agents files put alpha IDENTITY.md ./IDENTITY.md

# Inspect.
fluctio agents ls
fluctio agents config alpha get
fluctio agents files ls alpha

# Tear down.
fluctio agents rm alpha
```

The CLI opens the operator's store directly (sqlite at
`~/.fluctio/fluctio.db`, or whatever `FLUCTIO_STORAGE_DSN` points at)
and writes through the same code paths the gateway uses. It does not
require the gateway to be running — but `agents init` will spin one up
in the background so a fresh agent is immediately reachable at
`http://localhost:18953`. Subsequent CLI writes (`config set`,
`files put`, `rm`, `init` re-runs) hot-reload the running gateway
(POSIX signal, or the cross-platform reload endpoint); on Windows
without a reload signal the CLI falls back to a hint asking you to run
`fluctio daemon restart`.

The default owner is the `admin` user. On an empty database
`agents init` creates that account with a generated password (printed
once); on a populated database it expects `admin` to exist or
`--username` to point at an existing user.

#### Resolving agents

CLI commands accept either a display name or an `agt_…` id:

- `fluctio agents config alpha get` — by display name (must be unique)
- `fluctio agents config agt_d3c4a5… get` — by id

If the same text matches one agent's id and a different agent's display
name, the CLI reports an ambiguity instead of guessing.

When you create an agent via `agents init <name>`, the name is the
display name and the id is auto-generated. To update an agent that was
created via the dashboard, pass its id explicitly:

```bash
fluctio agents init "Cool Agent" --id agt_d3c4a5...
```

#### Configuration keys

Per-agent (saved at `scope=agent` under the agent's id):

- `model`, `temperature`, `maxTokens`, `thinking`, `policy`
- `sandbox`, `sandbox.enabled`, `sandbox.backend`, `sandbox.image`, `sandbox.network`

System-wide (saved at `scope=system`):

- `failure`, `agents.defaults`, `sandbox`, `objectstore`
- `hooks`, `plugins`, `taskqueue`, `bindings`
- `tools.providers`, `tools.categories`
- `skills.install`, `skills.entries`, `skillsLearner`
- `memory`, `privacy`, `heartbeat`, `teams`

Provider configs live in `scope=system` and are addressed as
`provider.<name>.<field>`:

```bash
fluctio agents config alpha set provider.openai.apiKeyEnv OPENAI_API_KEY
fluctio agents config alpha set provider.openrouter.apiBase https://openrouter.ai/api/v1
fluctio agents config alpha set provider.openai.model gpt-4o      # adds; idempotent
fluctio agents config alpha set provider.openai.models '[]'        # explicit clear
```

Provider presets ship for `openai`, `openrouter`, `anthropic`, `ollama`,
`groq`, `deepseek`, `mistral` — `--api-key-env` populates `apiKey` from
the named environment variable, the rest comes from the preset.

#### Agent system files

The CLI reads and writes the same `agent_files` table the dashboard's
file editor uses. Allowlisted filenames: `SOUL.md`, `IDENTITY.md`,
`USER.md`, `BOOTSTRAP.md`, `MEMORY.md`, `HEARTBEAT.md`, `AGENTS.md`,
`TOOLS.md`, `agent.json`.

| Subcommand | Purpose |
|---|---|
| `agents init <name>` | Create or update an agent (provider/model/sandbox/files) |
| `agents ls` | List all agents in the store |
| `agents config <name> get\|set [key] [value]` | Read or update a config value |
| `agents files ls\|put\|get\|delete <name>` | Read / write / delete the agent's system files |
| `agents rm <name>` | Delete the agent record and its system files |

### More CLI

| Command group | Purpose |
|---|---|
| `fluctio channels list/connect/delete` | Manage IM channel bindings |
| `fluctio cron create/list/set-enabled/delete` | Manage scheduled jobs |
| `fluctio projects create/list/get/set/delete` + `fluctio runtime` | Manage agent projects and persisted runtime records |
| `fluctio sandbox create/list/connect/destroy` | Manage sandbox containers |
| `fluctio skill list/search/install/update/remove/info` + `pending/approve/reject/diff` | Install skills; review chat-staged skill edits |
| `fluctio tools get/put/provider-set/category-set` | Manage provider-backed tool settings |
| `fluctio provider create/list/delete` | Manage LLM providers |
| `fluctio apikey create/list/delete/rotate` | Owner-level API keys |
| `fluctio usage summary/user/agent` | Token usage |
| `fluctio session export <chat-url>` | Export a session transcript |
| `fluctio bookmark add/list/delete` | Save URLs into the KB |
| `fluctio plugin install/list/remove` | JSON-RPC subprocess plugins |
| `fluctio policy list/show` | Inspect tool policies |
| `fluctio debug why-failed <agent-id> <session-key>` | Attribute a failed turn |
| `fluctio admin create-user / reset-password` | Owner account maintenance |
| `fluctio version / upgrade` | Build info and self-upgrade |

### Manage API keys from the CLI (`fluctio apikey …`)

Issue and manage programmatic owner-level credentials for external
integrations. Every key has full owner scope — single-user mode has no
key tiers and no per-agent ACL.

```bash
# Create a key (token shown once — save immediately)
fluctio apikey create --name "my-key" [--owner <user-id>]

# List keys for a user (defaults to first super_admin)
fluctio apikey list [--owner <user-id>]

# Delete a key
fluctio apikey delete --id <apikey-id>

# Rotate a key (old token invalidated, new token shown once)
fluctio apikey rotate --id <apikey-id>
```

**Flags:**
- `--name` (required): human-readable key name
- `--owner` (optional): owner user ID; defaults to first super_admin

### Docker

```bash
cd deploy/docker && docker compose up -d --build
# builds the fluctio image from the repo Dockerfile + a Postgres service;
# see deploy/docker/.env.example for the bootstrap env.
```

### Multi-pod

`deploy/multi-pod/` has a compose file that adds Redis + an object
store on top of Postgres, for deployments where several gateway
replicas share state (channel leases, skill / workspace hydration).
Point `FLUCTIO_STORAGE_DSN` and `FLUCTIO_OBJECT_STORE_*` at your own
infrastructure for Kubernetes-style deploys.

### Kubernetes

```yaml
env:
  - name: FLUCTIO_BIND
    value: "all"
  - name: FLUCTIO_STORAGE_TYPE
    value: "postgres"
  - name: FLUCTIO_STORAGE_DSN
    valueFrom:
      secretKeyRef:
        name: fluctio-db
        key: dsn
  - name: FLUCTIO_OBJECT_STORE_ENDPOINT
    value: "s3.amazonaws.com"
  - name: FLUCTIO_OBJECT_STORE_BUCKET
    value: "fluctio-skills"
```

No config file is mounted — bootstrap is env-only. See `deploy/k8s/`
for full manifests.

## Building

```bash
make build                  # builds the web bundle + bundled skills + Go binary → bin/fluctio
make build-web              # web only: STATIC_EXPORT build → internal/setup/web (embed tree)
make bundle-skills          # sync skills/{skill-creator,find-skills} → the embed copy
make dev                    # build-web + air hot reload (requires air)
make install                # installs to $HOME/.local/bin (override with PREFIX=)
make release-local          # cross-compile darwin / linux / windows into dist/
```

The Makefile targets use POSIX commands — run them from Git Bash on
Windows. The Makefile bakes the version, commit, and build date into
the binary via `-ldflags`. CI uses these targets too, and builds the
sandbox image (`ghcr.io/fluctio-ai/fluctio-sandbox`) — see
`.github/workflows/`.

## License

Fluctio is **source-available** under the [Fluctio Community License](LICENSE),
based on Apache License 2.0 with additional conditions.

**TL;DR:**
- ✅ Use it commercially as a backend for your own product
- ✅ Internal deployment within your organization
- ❌ Hosting Fluctio as a multi-tenant SaaS for unrelated organizations
  (without a commercial license)
- ❌ Removing or modifying the Fluctio branding in the dashboard UI

The full Apache 2.0 text is reproduced inside the [LICENSE](LICENSE) file
under the addendum.
