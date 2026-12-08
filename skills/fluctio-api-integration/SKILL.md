# Fluctio API Integration

Use this skill when integrating an upstream application with Fluctio as an
agent runtime.

The canonical reference is `docs/upstream-api.md` in the Fluctio repository.
Follow that document over guesses from existing dashboard code.

## Integration Boundary

Use `/v1/*` for upstream applications:

- `POST /v1/{agentID}/chat/completions` for end-user chat.
- `GET /v1/{agentID}/models` to list an agent's sessions as OpenAI models.
- `GET /v1/agents` to list agent IDs accessible to the API key.
- `GET /v1/usage` for billing dashboards.
- `PUT /v1/quota`, `GET /v1/quota`, `DELETE /v1/quota` for paid-plan limits.

Use `/api/*` or the `fluctio` CLI only for operator/admin workflows such as
creating agents, configuring providers, installing skills, managing channels,
and runtime/project administration.

## Required Inputs

Before writing integration code, identify:

- Fluctio base URL.
- API key, stored server-side only.
- Agent ID (`agt_...` — from `GET /v1/agents` or the dashboard).
- Upstream stable conversation/session ID field.
- Whether usage/quota billing must be wired.
- Whether attachments/images must be supported.

Do not expose Fluctio API keys to browsers or mobile clients. Route calls
through the upstream backend.

## Chat Contract

Chat is per-agent: the agent is pinned by the URL path, and the OpenAI
`model` field doubles as the session selector. No custom headers.

Call:

```http
POST /v1/{agentID}/chat/completions
Authorization: Bearer <FLUCTIO_API_KEY>
Content-Type: application/json
```

Body:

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
  out-of-scope agents answer `404`; agents are created in the dashboard
  or via the CLI, not through this API.
- `model` routes the turn to a persistent server-side session: the same
  value = the same conversation. Unknown values are created on first
  use; `""` maps to `default`. Only `[A-Za-z0-9._-]` are accepted.
- `params` is per-turn structured context. It is shown to the agent but not
  persisted.
- Use `images` or `imageUrls` for image URLs/data URLs intended for vision
  models.
- Use `attachments` for general files, with optional `name`.

## Usage And Quota

Query usage:

```http
GET /v1/usage?user_id=u_...&days=30
Authorization: Bearer <FLUCTIO_API_KEY>
```

Set quota after subscription changes:

```http
PUT /v1/quota
Authorization: Bearer <FLUCTIO_API_KEY>
Content-Type: application/json

{
  "user_id": "u_...",
  "monthly_token_limit": 5000000,
  "monthly_request_limit": 10000,
  "reset_day": 1
}
```

## Implementation Checklist

1. Add server-side Fluctio client configuration:
   - base URL (including the agent: `http://host:18953/v1/{agentID}`; `http://host:18953/{agentID}/v1` is an equivalent alias for clients that auto-append `/v1`)
   - API key
2. Map upstream conversation IDs to deterministic `model` strings.
3. Implement streaming SSE parsing for `/v1/chat/completions`.
4. Add attachment support only if the product UI needs it.
5. Add `/v1/usage` and `/v1/quota` only if billing/paid limits are required.
6. Handle OpenAI-style error objects:
   - `400` invalid request
   - `401` auth failure
   - `404` inaccessible agent
   - `429` rate/quota limit
   - `503` subsystem disabled

## Do Not

- Do not call dashboard `/api/chat/stream` for upstream app chat unless you are
  embedding Fluctio's own dashboard semantics.
- Do not put Fluctio API keys in frontend code.
- Do not reuse one `model` (session) value across unrelated conversations.
- Do not configure agents/providers/skills through `/v1`; use dashboard,
  `/api/*`, or CLI for admin workflows.
