---
name: fluctio-api-integration
description: Reference for calling this Fluctio runtime's HTTP API from an external app - per-agent OpenAI-compatible chat, session list, usage and quota. Use when writing or debugging a client, SDK call, bot, backend or webhook that integrates with Fluctio, or when the user asks how to connect their app to a Fluctio agent.
---

# Fluctio API Integration

Use this skill when integrating an upstream application with Fluctio as an
agent runtime. This document is the API reference — the Fluctio source tree
and its docs are not reachable from a chat, so trust this over guesses from
dashboard code.

## Integration Boundary

Use `/v1/*` for upstream applications:

- `POST /v1/{agentID}/chat/completions` for end-user chat.
- `GET /v1/{agentID}/models` to list an agent's conversations as OpenAI models.
- `GET /v1/agents` to list agent IDs accessible to the API key.
- `GET /v1/usage` for spend dashboards.
- `PUT /v1/quota`, `GET /v1/quota`, `DELETE /v1/quota` for monthly limits.

`OPTIONS /v1/` answers CORS (`Access-Control-Allow-Origin: *`; allowed headers:
`Authorization`, `Content-Type`, `x-fluctio-channel`) — but keys are
owner-level, so still call Fluctio server-side, never from a browser or mobile
client.

Use `/api/*` or the `fluctio` CLI only for operator/admin workflows: creating
agents, configuring providers, installing skills, managing channels. Those
endpoints authenticate with the dashboard session, not the API key.

## Required Inputs

Before writing integration code, identify:

- Fluctio base URL.
- API key — dashboard **API Keys** page, or `fluctio apikey create --name "my-key"`
  (the token is printed once; store it server-side only).
- Agent ID (`agt_...` — from `GET /v1/agents` or the dashboard).
- Upstream stable conversation ID, mapped to a deterministic `model` string.
- Whether usage/quota must be wired.
- Whether attachments/images must be supported.

## Chat Contract

Chat is per-agent: the agent is pinned by the URL path, and the OpenAI
`model` field doubles as the session selector. No custom auth headers.

```http
POST /v1/{agentID}/chat/completions
Authorization: Bearer <FLUCTIO_API_KEY>
Content-Type: application/json
```

```json
{
  "model": "myapp:user-42:conv-7",
  "stream": true,
  "messages": [
    { "role": "user", "content": "..." }
  ],
  "params": {}
}
```

Rules:

- The `{agentID}` path segment selects the Fluctio agent. Unknown or
  out-of-scope agents answer `404`; agents are created in the dashboard or via
  the CLI, not through this API.
- `model` routes the turn to a persistent server-side session: the same value
  = the same conversation. `""` maps to `default`; a value that matches an
  existing session (e.g. one from `/v1/{agentID}/models` or the dashboard)
  continues that exact conversation. Only `[A-Za-z0-9._-]` are accepted (max
  128 bytes, no `..`); anything else is a `400`.
- History lives server-side per session: send only the new user message. The
  handler processes the **last** `user` message of `messages` and ignores the
  rest; `messages` must be non-empty and contain a user message, else `400`.
- `params` is per-turn structured context shown to the agent, not persisted.
  Recognized keys are consumed by the runtime: `lang` (reply locale),
  `chatOnly` (pure-conversation turn, tools disconnected), `thinking: false`
  (suppress model reasoning for the turn).
- `images` / `imageUrls` (string[]): image URLs or data URLs — shown to vision
  models and materialized into the workspace. `attachments` (array of
  `{ url, name? }`): general files — materialized into the workspace and
  announced to the agent as `[Attached: /workspace/<name>]`, not inlined as
  vision content. Max 32 attachments per request; body limit 64 MiB.
- `stream: true` responds with `text/event-stream` in the OpenAI chunk shape
  and ends with `data: [DONE]`. Non-streaming returns the
  `chat.completion` shape — its `usage` block is zero-filled; use
  `GET /v1/usage` for real consumption. The response's `model` field echoes
  the request value (empty `model` echoes the agent's configured model).
- Optional request header `x-fluctio-channel`: the reply channel recorded for
  cron jobs created during the turn (default `api`).

Sessions endpoint:

```http
GET /v1/{agentID}/models
Authorization: Bearer <FLUCTIO_API_KEY>
```

OpenAI-shaped list of the agent's conversations across **all** channels:
`default` first, then most-recent activity, capped at 200. `owned_by` carries
the source channel. A picker over this list doubles as a conversation picker —
each id routes back to the same session.

Base URL forms (both address the same endpoint):
`http://host:18953/v1/{agentID}` (canonical OpenAI-SDK form) and
`http://host:18953/{agentID}/v1` (for clients that auto-append `/v1`).

## Usage And Quota

Query usage (`days` 1–90, default 30; the response carries the owner's
`userId`, which the quota calls need):

```http
GET /v1/usage?days=30
Authorization: Bearer <FLUCTIO_API_KEY>
```

Set monthly limits after subscription changes (`user_id` is required; `0` =
unlimited; `reset_day` 1–28):

```http
PUT /v1/quota
Authorization: Bearer <FLUCTIO_API_KEY>
Content-Type: application/json

{
  "user_id": "<userId>",
  "monthly_token_limit": 5000000,
  "monthly_request_limit": 10000,
  "reset_day": 1
}
```

`GET /v1/quota?user_id=...` reads the configured limits and current status;
`DELETE /v1/quota?user_id=...` removes them. All three return `503` when the
usage/quota subsystem is not configured.

## Implementation Checklist

1. Add a server-side Fluctio client: base URL (`http://host:18953/v1/{agentID}`
   or the `/{agentID}/v1` alias) + API key.
2. Map upstream conversation IDs to deterministic `model` strings.
3. Implement streaming SSE parsing for `/v1/chat/completions`.
4. Add attachment support only if the product UI needs it.
5. Add `/v1/usage` and `/v1/quota` only if billing/limits are required.
6. Handle OpenAI-style error objects `{ "error": { "message", "type" } }`:
   - `400` invalid request (bad body, no user message, bad `model`, >32 attachments)
   - `401` auth failure
   - `404` inaccessible agent
   - `429` rate limited (only when a rate limit is configured)
   - `503` usage/quota subsystem not configured
   Individual endpoints can also be switched off in the gateway config, in
   which case they 404.

## Do Not

- Do not call dashboard `/api/chat/stream` for upstream app chat unless you are
  embedding Fluctio's own dashboard semantics.
- Do not put Fluctio API keys in frontend code.
- Do not reuse one `model` (session) value across unrelated conversations.
- Do not configure agents/providers/skills through `/v1`; use the dashboard,
  `/api/*`, or the CLI for admin workflows.
