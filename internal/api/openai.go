package api

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/fluctio-ai/fluctio/internal/agent"
	"github.com/fluctio-ai/fluctio/internal/auth"
	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/store"
)

// chatCompletionRequest mirrors the OpenAI chat completion request.
//
// The agent (and its configured LLM model) is pinned by the URL path
// (/{agentID}/v1/chat/completions), so Model is repurposed as the
// session selector: a vanilla OpenAI client's model string doubles as
// the conversation id. Unknown values are created on first use; ""
// maps to the "default" session. The value is echoed back in the
// response's model field.
type chatCompletionRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Stream   *bool         `json:"stream,omitempty"`
	// Params is a fluctio extension: a freeform structured-parameter
	// blob the calling app submits alongside the chat. Rendered into
	// a per-turn system message so the agent's LLM can honor it when
	// calling tools (e.g. a third-party app's "model selector" +
	// "settings" UI translate to {provider, aspect_ratio, n} here,
	// rather than the user typing those into the prompt). Scope is
	// per-request — params don't persist across turns. OpenAI clients
	// that don't know about this field are unaffected (omitempty).
	Params map[string]any `json:"params,omitempty"`
	// Images is a fluctio extension: image attachments for the
	// current turn. Each entry is one of:
	//   - HTTPS URL: "https://example.com/photo.jpg" (must be
	//     reachable from the LLM provider; not validated here)
	//   - Data URL:  "data:image/png;base64,iVBORw0KGgo..."
	//
	// Accepted MIME types depend on the LLM model. Anthropic / OpenAI
	// vision models all support png, jpeg, webp; gif is hit-or-miss.
	// Per-image and total-request size limits are also model-side
	// (Anthropic ~5MB/image, OpenAI ~20MB) — fluctio does not enforce
	// its own ceiling, the upstream provider returns the rejection.
	Images []string `json:"images,omitempty"`
	// ImageURLs is an accepted alias for Images. The web-facing chat
	// endpoint historically calls this field `imageUrls`; allowing it
	// here means a caller writing one client against both endpoints
	// doesn't get silently dropped attachments when they pick the
	// wrong name.
	ImageURLs []string `json:"imageUrls,omitempty"`
	// Attachments is the typed, general-purpose attachment field. Each
	// entry can carry an optional Name which is sanitized and used as
	// the on-disk filename so the LLM sees `report.pdf` instead of
	// `image_3jk7l_0.pdf`. Unlike Images / ImageURLs, entries here are
	// NOT inlined as vision content parts — they only land in
	// /workspace and reach the LLM via the `[Attached: /workspace/X]`
	// breadcrumb. Use Images / ImageURLs (not Attachments) when you
	// want the bytes shown directly to a vision model.
	Attachments []attachmentRequest `json:"attachments,omitempty"`
}

// attachmentRequest is the wire form of a single attachment.
type attachmentRequest struct {
	URL  string `json:"url"`
	Name string `json:"name,omitempty"`
}

// allAttachments flattens the three input shapes (Images, ImageURLs,
// Attachments) into one ordered slice for materialization into
// /workspace. Clients normally pick one; mixing is allowed.
func (r chatCompletionRequest) allAttachments() []agent.Attachment {
	n := len(r.Images) + len(r.ImageURLs) + len(r.Attachments)
	if n == 0 {
		return nil
	}
	out := make([]agent.Attachment, 0, n)
	for _, u := range r.Images {
		out = append(out, agent.Attachment{URL: u})
	}
	for _, u := range r.ImageURLs {
		out = append(out, agent.Attachment{URL: u})
	}
	for _, a := range r.Attachments {
		out = append(out, agent.Attachment{URL: a.URL, Name: a.Name})
	}
	return out
}

// inlineImageURLs returns just the URLs eligible for vision inline
// (PhotoURLs → image_url content blocks). Only Images and ImageURLs
// qualify — by contract they're caller-asserted images. The general
// Attachments field is excluded: feeding a PDF / zip URL through the
// vision channel returns HTTP 400 from upstream providers and sinks
// the whole turn. Attachments reach the LLM via the
// `[Attached: /workspace/<file>]` breadcrumb instead.
func (r chatCompletionRequest) inlineImageURLs() []string {
	if len(r.Images) == 0 && len(r.ImageURLs) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.Images)+len(r.ImageURLs))
	out = append(out, r.Images...)
	out = append(out, r.ImageURLs...)
	return out
}

// Request ceiling for /v1/chat/completions: the JSON body carries the
// full conversation plus inline base64 images, so this is generous, but
// an unbounded read would let a bad client balloon gateway memory.
const maxChatCompletionsBody = 64 << 20 // 64 MiB

// Per-request attachment cap — each attachment is fetched and
// materialized into the workspace before the turn runs.
const maxChatCompletionsAttachments = 32

// defaultSessionKey is the session used when the OpenAI model field is
// empty. It is also always the first entry of the /models list so
// picker-only clients can always start a conversation.
const defaultSessionKey = "default"

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// chatCompletionChunk is a single SSE chunk in streaming mode.
type chatCompletionChunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []chunkChoice `json:"choices"`
}

type chunkChoice struct {
	Index        int        `json:"index"`
	Delta        chunkDelta `json:"delta"`
	FinishReason *string    `json:"finish_reason"`
}

type chunkDelta struct {
	Role    string `json:"role,omitempty"`
	Content string `json:"content,omitempty"`
}

// chatCompletionResponse is the non-streaming response.
type chatCompletionResponse struct {
	ID      string             `json:"id"`
	Object  string             `json:"object"`
	Created int64              `json:"created"`
	Model   string             `json:"model"`
	Choices []completionChoice `json:"choices"`
	Usage   completionUsage    `json:"usage"`
}

type completionChoice struct {
	Index        int         `json:"index"`
	Message      chatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

type completionUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// safeSessionKey validates the client-supplied session key (the OpenAI
// model field) before it is used as a filesystem path segment (attachments
// land under sessions/<key>/ in the agent workspace). Only
// [A-Za-z0-9._-] are allowed, and "", ".." and keys longer than 128
// bytes are rejected, so a crafted value cannot traverse out of the
// workspace root. Local mirror of internal/agent's safeIDPart to avoid
// cross-package coupling.
func safeSessionKey(s string) (string, error) {
	const maxLen = 128
	if s == "" {
		return "", fmt.Errorf("empty session key")
	}
	if len(s) > maxLen {
		return "", fmt.Errorf("session key too long: %d bytes", len(s))
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
		default:
			return "", fmt.Errorf("invalid character %q", r)
		}
	}
	if strings.Contains(s, "..") {
		return "", fmt.Errorf(`".." is not allowed`)
	}
	return s, nil
}

// resolveAgentFromPath resolves the caller's user space (set by
// authMiddleware) plus the agent pinned by the URL path — no fallback
// to a default agent. Shared by the per-agent routes: a missing agent
// and an agent outside the apikey's ACL answer the same 404 so the
// response cannot leak the existence of out-of-scope agents (mirrors
// /v1/agents filtering). It writes the error response itself and
// returns nil when that happened.
func (s *Server) resolveAgentFromPath(w http.ResponseWriter, r *http.Request) *agent.Agent {
	space, err := s.userSpaceFor(r)
	if err != nil {
		writeUnauth(w, err.Error())
		return nil
	}
	ag := space.Agents.AgentByID(r.PathValue("agentID"))
	ident, hasIdent := auth.FromContext(r.Context())
	if ag == nil || (hasIdent && !ident.CanAccessAgent(ag.ID())) {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error": map[string]string{"message": "agent not found", "type": "not_found_error"},
		})
		return nil
	}
	return ag
}

// HandleChatCompletions handles POST /v1/{agentID}/chat/completions.
func (s *Server) HandleChatCompletions(w http.ResponseWriter, r *http.Request) {
	// Bound the request body: a caller (or compromised api_key) could
	// otherwise stream an unbounded payload into memory.
	r.Body = http.MaxBytesReader(w, r.Body, maxChatCompletionsBody)
	var req chatCompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]string{"message": "invalid request body", "type": "invalid_request_error"},
		})
		return
	}

	if len(req.Messages) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]string{"message": "messages is required", "type": "invalid_request_error"},
		})
		return
	}

	// Attachment count cap: each one is fetched + materialized into the
	// workspace, so an unbounded array multiplies into slow provider
	// calls and workspace churn.
	if n := len(req.Images) + len(req.ImageURLs) + len(req.Attachments); n > maxChatCompletionsAttachments {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]string{
				"message": fmt.Sprintf("too many attachments (%d; max %d)", n, maxChatCompletionsAttachments),
				"type":    "invalid_request_error",
			},
		})
		return
	}

	ag := s.resolveAgentFromPath(w, r)
	if ag == nil {
		return
	}

	// Model doubles as the session selector (see chatCompletionRequest).
	// The session key becomes a filesystem path segment when attachments
	// materialize (sessions/<key>/ under the agent workspace), so a
	// crafted model string like "../.." must never reach the write path
	// — reject the request instead.
	sessionKey := req.Model
	if sessionKey == "" {
		sessionKey = defaultSessionKey
	}
	if _, err := safeSessionKey(sessionKey); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]string{"message": fmt.Sprintf("invalid model (session key): %v", err), "type": "invalid_request_error"},
		})
		return
	}
	// An existing session key (e.g. one copied out of the dashboard)
	// pins the turn to that exact session so it continues instead of
	// forking; anything else is a caller-chosen conversation name
	// routed through the (api, "", chatID) triple, minting on first use.
	sessionPin := ""
	if ag.Sessions().SessionExists(sessionKey) {
		sessionPin = sessionKey
	}

	// Extract the last user message
	var userText string
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			userText = req.Messages[i].Content
			break
		}
	}
	if userText == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]string{"message": "no user message found", "type": "invalid_request_error"},
		})
		return
	}

	// Materialize attached images into the agent's session workspace and
	// prepend the same `[Attached: /workspace/<file>]` breadcrumb the web
	// UI uses (web/src/app/agents/[id]/chat/page.tsx:639-645) so the wire
	// shape is identical across web and API entry points. Verbose "do not
	// probe" notes here actively backfire — models reflexively run
	// which/ls/file to "verify" the path when the prompt foregrounds it.
	// PhotoURLs is preserved so vision LLMs still see the image inline.
	// API clients can't address a project today — chat completions only
	// know session_key — so attachments always land in the loose-chat
	// scope. When/if we expose project addressing here, look up the
	// session row and pass its project_id instead of "".
	atts := req.allAttachments()
	attachmentPaths := ag.WriteSessionAttachments(r.Context(), sessionKey, "", atts)
	if len(attachmentPaths) > 0 {
		var b strings.Builder
		for _, p := range attachmentPaths {
			b.WriteString("[Attached: /workspace/")
			b.WriteString(p)
			b.WriteString("]\n")
		}
		b.WriteString(userText)
		userText = b.String()
	}

	// Build inbound message.
	// X-Fluctio-Channel lets callers override the reply channel so
	// cron jobs created during this turn route through the right
	// adapter (e.g. "pinclaw" → plugin channel.send → Cloud API).
	channel := r.Header.Get("x-fluctio-channel")
	if channel == "" {
		channel = "api"
	}
	msg := bus.InboundMessage{
		Channel:    channel,
		ChatID:     sessionKey,
		UserID:     "api-user",
		Text:       userText,
		PeerKind:   "dm",
		Params:     req.Params,
		PhotoURLs:  req.inlineImageURLs(),
		SessionKey: sessionPin,
	}

	slog.Info("chat completion request",
		"agent", ag.Name(),
		"session", sessionKey,
		"stream", req.Stream != nil && *req.Stream,
	)

	// Echo the caller's model string; when it was empty (session fell
	// back to "default") report the agent's configured model so the
	// response still names a real model.
	model := req.Model
	if model == "" {
		model = ag.Model()
	}
	chatID := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	now := time.Now().Unix()

	isStream := req.Stream != nil && *req.Stream
	if isStream {
		s.streamResponseFromAgent(w, r, ag, msg, chatID, model, now)
	} else {
		// Get reply from agent
		reply := ag.HandleMessage(r.Context(), msg)
		s.fullResponse(w, reply, chatID, model, now)
	}
}

func (s *Server) streamResponseFromAgent(w http.ResponseWriter, r *http.Request, ag *agent.Agent, msg bus.InboundMessage, chatID, model string, created int64) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)

	flusher, ok := w.(http.Flusher)

	sr := ag.HandleMessageStream(r.Context(), msg)

	// Send role chunk
	s.writeSSEChunk(w, chatID, model, created, "assistant", "", nil)
	if ok {
		flusher.Flush()
	}

	// Forward chunks from StreamReader
	for {
		chunk, more := sr.Next()
		if chunk.Content != "" {
			s.writeSSEChunk(w, chatID, model, created, "", chunk.Content, nil)
			if ok {
				flusher.Flush()
			}
		}
		if chunk.Done || !more {
			break
		}
	}

	// Send finish chunk
	done := "stop"
	s.writeSSEChunk(w, chatID, model, created, "", "", &done)
	fmt.Fprint(w, "data: [DONE]\n\n")
	if ok {
		flusher.Flush()
	}
}

func (s *Server) writeSSEChunk(w http.ResponseWriter, id, model string, created int64, role, content string, finishReason *string) {
	chunk := chatCompletionChunk{
		ID:      id,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   model,
		Choices: []chunkChoice{
			{
				Index: 0,
				Delta: chunkDelta{
					Role:    role,
					Content: content,
				},
				FinishReason: finishReason,
			},
		},
	}
	data, _ := json.Marshal(chunk)
	fmt.Fprintf(w, "data: %s\n\n", data)
}

func (s *Server) fullResponse(w http.ResponseWriter, reply, chatID, model string, created int64) {
	resp := chatCompletionResponse{
		ID:      chatID,
		Object:  "chat.completion",
		Created: created,
		Model:   model,
		Choices: []completionChoice{
			{
				Index:        0,
				Message:      chatMessage{Role: "assistant", Content: reply},
				FinishReason: "stop",
			},
		},
		Usage: completionUsage{
			PromptTokens:     0,
			CompletionTokens: 0,
			TotalTokens:      0,
		},
	}
	writeJSON(w, http.StatusOK, resp)
}

// buildModelsList maps session metadata to OpenAI model rows. "default"
// is always first so picker-only clients can always start a
// conversation; everything else follows the lister's order (most
// recent first). Capped at modelsListCap rows.
//
// Channel-agnostic: every session of the agent is listed. The projected
// id is whatever handle routes back to that exact session — api rows
// surface their caller-chosen chat_id, every other row its session_key
// (which the chat handler pins directly via InboundMessage.SessionKey,
// so web/IM conversations are continuable from this API, not just
// visible). owned_by carries the source channel for context, and
// created mirrors the session's last activity.
func buildModelsList(metas []store.SessionMeta) []modelEntry {
	list := make([]modelEntry, 0, len(metas)+1)
	list = append(list, modelEntry{ID: defaultSessionKey, Object: "model", OwnedBy: "fluctio"})
	seen := map[string]bool{defaultSessionKey: true}
	for _, m := range metas {
		id := m.Key
		if m.Channel == "api" && m.ChatID != "" {
			id = m.ChatID
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		list = append(list, modelEntry{ID: id, Object: "model", Created: m.UpdatedAt.Unix(), OwnedBy: m.Channel})
		if len(list) >= modelsListCap {
			break
		}
	}
	return list
}

// modelEntry is one row of the OpenAI model list.
type modelEntry struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// modelsListCap bounds the /models payload — sessions accumulate from
// every channel (web, IM, cron), and a picker does not need history.
const modelsListCap = 200

// HandleListModels handles GET /v1/{agentID}/models. The "models" are
// the agent's conversations (api-channel chat IDs, most recent first):
// a vanilla OpenAI client's model picker doubles as the conversation
// picker, and chat requests route req.Model back to the same session.
// Unknown model values create the session on first chat, so the list
// never blocks a new conversation — "default" is always present.
func (s *Server) HandleListModels(w http.ResponseWriter, r *http.Request) {
	ag := s.resolveAgentFromPath(w, r)
	if ag == nil {
		return
	}
	agentID := ag.ID()

	var metas []store.SessionMeta
	if s.sessionLister != nil {
		var err error
		if metas, err = s.sessionLister(r.Context(), agentID, modelsListCap); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": map[string]string{"message": "list sessions: " + err.Error(), "type": "server_error"},
			})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": buildModelsList(metas)})
}
