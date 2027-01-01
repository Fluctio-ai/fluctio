package provider

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/fluctio-ai/fluctio/internal/httpclient"
)

// newLLMHTTPClient returns an *http.Client suitable for streaming LLM
// API calls.
//
// Why not the zero-value &http.Client{}: it has no client-level timeout
// (which we want — long SSE streams take minutes to drain) but also no
// ResponseHeaderTimeout, so if the upstream server stops writing AFTER
// completing the TCP/TLS handshake but BEFORE the headers come back,
// `client.Do` blocks forever. We hit this in production: a chat goes
// silent mid-conversation, the per-chat taskQueue serializes behind
// the wedged request, every subsequent user message queues too, only
// a pod restart recovers.
//
// DefaultTransport already provides sensible DialContext/Timeout
// (30s), TLSHandshakeTimeout (10s), and IdleConnTimeout (90s) — we
// only need to add ResponseHeaderTimeout. Clone() first because
// mutating DefaultTransport would affect every other consumer in the
// process (it's a documented global shared resource).
//
// 120s is generous for LLM APIs: response headers come back well under
// 1s on a healthy path, but the long tail (e.g. LongCat occasionally
// parking a request before the first byte) needs the headroom so a big
// conversation-summary extraction isn't cut off at 60s. Normal calls are
// unaffected — they return headers in well under a second.
func newLLMHTTPClient() *http.Client {
	// CloneDefault, not a raw DefaultTransport type-assertion — Install()
	// wraps DefaultTransport in a uaTransport and the assertion panics.
	tr := httpclient.CloneDefault()
	tr.ResponseHeaderTimeout = 120 * time.Second
	// Force HTTP/1.1 — LongCat's HTTP/2 path does not honor prompt
	// caching (returns cached_tokens=0 over H2; H1 hits). Verified
	// 2026-07-27: identical body, curl HTTP/1.1 → cached_tokens>0,
	// gateway HTTP/2 → cached_tokens=0.
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	}
	tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
	tr.ForceAttemptHTTP2 = false
	return &http.Client{Transport: httpclient.Wrap(tr)}
}

// Origin tags a Message that was produced by the runtime rather than a
// real user / model exchange. Empty means "this came from the user
// (or the model in response to the user)" — the common case. Hooks
// that filter user-visible history or skip FTS indexing for runtime
// inserts gate on this.
const (
	OriginUser        = "" // default — pre-existing producers stay correct without edits
	OriginGoalContext = "goal_context"
	OriginCron        = "cron"       // scheduled-task trigger — a cron-fired inbound, not a real user turn
	OriginTurnAbort   = "turn_abort" // turn-abort boundary marker (crash heal / stopped turn) — LLM-visible, rendered as a UI notice
	OriginTurnError   = "turn_error" // turn-failure notice (LLM call dead after retries) — LLM-visible boundary, rendered as a UI error notice, feeds the failure-retry sweep
	OriginProjectCard = "project_card" // first-turn PROJECT.md snapshot — injected orientation context, not a real user turn
	OriginInjected    = "injected"     // auto-query context block ([MEM]/[KB]) injected into the working set — not a real user turn
)

// IsTurnMarker reports whether origin tags a runtime-written turn boundary
// (abort marker / failure notice) rather than conversation content. These
// are the messages a resend rolls back and a crash heal must not stack a
// second copy of — call sites should ask this instead of enumerating the
// concrete origins, so a new marker type doesn't need a sweep of every
// rollback / heal / history-render / chain-analysis site.
func IsTurnMarker(origin string) bool {
	return origin == OriginTurnAbort || origin == OriginTurnError
}

// IsFailureNotice reports whether origin tags a persisted turn-FAILURE
// notice (as opposed to an abort boundary). Only failure notices carry the
// turnError/toolsExecuted metadata the failure-retry sweep keys on.
func IsFailureNotice(origin string) bool { return origin == OriginTurnError }

// Message represents a chat message.
// When storing in session, keep ALL fields exactly as returned by the LLM
// to ensure prompt cache hits on subsequent turns.
type Message struct {
	Role         string        `json:"role"`
	Content      string        `json:"content,omitempty"`
	ContentParts []ContentPart `json:"content_parts,omitempty"` // multimodal input (user messages)
	ToolCalls    []ToolCall    `json:"tool_calls,omitempty"`
	ToolCallID   string        `json:"tool_call_id,omitempty"`
	Name         string        `json:"name,omitempty"`
	Thinking     string        `json:"thinking,omitempty"`  // model's reasoning (for memory extraction)
	Timestamp    int64         `json:"timestamp,omitempty"` // unix ms, for memory timeline

	// Metadata is UI-only state attached to a tool-role message (e.g.
	// { "sandbox": true } so the chat UI can badge it). Not sent to the
	// LLM — provider.toLLMMessages / anthropic / openai serializers
	// ignore it.
	Metadata map[string]any `json:"metadata,omitempty"`

	// RawAssistant preserves the exact assistant message JSON as returned by the API.
	// When sending history back to the LLM, use this instead of re-serializing from
	// parsed fields — guarantees prompt cache hits by maintaining byte-identical prefix.
	// Only set on role="assistant" messages.
	RawAssistant json.RawMessage `json:"_raw,omitempty"`

	// Origin distinguishes runtime-injected messages from real user /
	// assistant exchanges. Empty (OriginUser) is the default. Set today
	// by the /goal continuation path (OriginGoalContext), cron-fired
	// inbounds (OriginCron), the turn-abort boundary markers written
	// by Session.healInterruptedTurn / PadOrphanToolResultsAndMarkAborted
	// (OriginTurnAbort), the first-turn PROJECT.md snapshot
	// (OriginProjectCard), and the auto-query context blocks the KB and
	// memory lanes inject before the model call (OriginInjected).
	// User-visible history (WebChatHistory) and the FTS index filter
	// on this so synthetic prompts don't pollute either view. Rides
	// as part of the JSONB sessions.messages working set and as a
	// column on the structured session_messages archive.
	Origin string `json:"origin,omitempty"`

	// Provider and Model record which LLM produced this message.
	// Only set on role="assistant" messages by the agent loop.
	// Not sent to the LLM — used for session_messages archive
	// and billing audit trails.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`

	// Seq is the message's position in session_messages (0-based,
	// COALESCE(MAX(seq),-1)+1). Populated by providerMessageFromStored
	// when a session is restored from DB; zero on live in-flight messages
	// not yet archived. json:"-" so it never reaches the LLM (keeps the
	// prompt prefix byte-identical for cache hits) nor the sessions.messages
	// JSON blob (re-derived from the DB row on load). Surfaced only by
	// WebChatHistory so the daily-diary #seq-N deep links can scroll to a
	// message via a DOM id.
	Seq int `json:"-"`
}

// TextContent returns the message's user-visible text. Falls back to
// joining the `text` parts of ContentParts when Content is empty —
// which is the shape we store for user messages that arrive with
// attachments (Content="" + ContentParts=[text, image_url, ...]).
// Without this fallback, history/preview/title code that gates on
// `Content != ""` silently drops every multimodal turn.
//
// Also strips the legacy "[Attached: <filename>]\n" breadcrumb that
// older client versions prepended to outgoing chat text. New sends no
// longer add it, but historical sessions still carry it baked into
// stored content; without stripping here the prefix shows up in chat
// bubbles, page titles, and sidebar entries.
func (m Message) TextContent() string {
	if m.Content != "" {
		return StripAttachedPrefix(m.Content)
	}
	var parts []string
	for _, p := range m.ContentParts {
		if p.Type == "text" && p.Text != "" {
			parts = append(parts, p.Text)
		}
	}
	return StripAttachedPrefix(strings.Join(parts, "\n"))
}

// StripAttachedPrefix removes one or more leading "[Attached: …]" tags
// (followed by optional whitespace / newline) from a string. Exposed
// so non-Message callers (e.g. raw store rows in session adapters)
// can apply the same cleanup.
func StripAttachedPrefix(s string) string {
	for {
		if !strings.HasPrefix(s, "[Attached:") {
			break
		}
		end := strings.IndexByte(s, ']')
		if end < 0 {
			break
		}
		s = strings.TrimLeft(s[end+1:], " \t\r\n")
	}
	return s
}

// ContentPart represents a part of multimodal content.
type ContentPart struct {
	Type     string    `json:"type"` // "text" or "image_url"
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

// ImageURL represents an image URL for vision messages.
type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"` // "auto", "low", "high"
}

// ToolCall represents a function call requested by the model.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall contains the function name and arguments.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Tool describes a tool available to the model.
type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolFunction describes a function tool.
type ToolFunction struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Parameters  interface{} `json:"parameters"`
}

// Usage reports token counts returned by the provider. Zero values are
// fine — admin metering and goal budget treat absent fields as "not
// reported"; downstream consumers that strictly need counts (goal
// budget enforcement) check for the zero-value Usage and fall back to
// unbounded behaviour.
type Usage struct {
	InputTokens         int
	OutputTokens        int
	CacheReadTokens     int // Anthropic prompt-cache hit tokens (read)
	CacheCreationTokens int // Anthropic prompt-cache write tokens
}

// ContextUsed is the real context footprint of the request that produced
// this usage (C4 双轨, 拍板 2026-12-31): input + cache reads + cache
// writes. Zero when the provider reported no usage — callers must fall
// back to EstimateTokens in that case.
func (u Usage) ContextUsed() int {
	return u.InputTokens + u.CacheReadTokens + u.CacheCreationTokens
}

// CacheHitRatio is the share of ContextUsed served from the provider's
// prompt cache (cache reads) — the C6 observability metric. 0 when the
// provider reported no usage.
func (u Usage) CacheHitRatio() float64 {
	if used := u.ContextUsed(); used > 0 {
		return float64(u.CacheReadTokens) / float64(used)
	}
	return 0
}

// Response is the result of a Chat call.
type Response struct {
	Content      string
	ToolCalls    []ToolCall
	Thinking     string          // model's reasoning/thinking content (extracted for memory)
	Usage        Usage           // token counts for metering (zero when provider didn't report)
	RawAssistant json.RawMessage // exact API response message JSON (for cache-safe replay)
	FinishReason string          // provider stop reason (e.g. "stop", "length", "end_turn", "max_tokens")
}

// HasToolCalls returns true if the response contains tool calls.
func (r *Response) HasToolCalls() bool {
	return len(r.ToolCalls) > 0
}

// StreamChunk represents a single chunk from a streaming response.
type StreamChunk struct {
	Content   string
	ToolCalls []ToolCall
	Done      bool
	// Thinking is emitted once at message_stop (if the model produced any)
	// so callers can persist it alongside the final assistant message —
	// required so the next turn can echo content[].thinking back to
	// extended-thinking providers (Anthropic + DeepSeek /anthropic compat).
	Thinking          string
	ThinkingSignature string
	// Usage is reported on the final (Done) chunk if the provider
	// emitted token counts (Anthropic message_delta.usage, OpenAI
	// usage block). Zero on intermediate chunks.
	Usage Usage
	// RawAssistant is the fully-serialized assistant message in the
	// provider's wire format, emitted on the final (Done) chunk. When
	// set, callers should persist it verbatim onto Message.RawAssistant
	// instead of reconstructing — required so DeepSeek (OpenAI-compat
	// thinking mode) sees the correct top-level `reasoning_content` on
	// replay, which it does not auto-generate.
	RawAssistant json.RawMessage
	// FinishReason is the provider stop reason, set on the final (Done)
	// chunk (e.g. "stop", "length", "end_turn", "max_tokens").
	FinishReason string
}

// StreamReader reads streaming chunks from an LLM response.
type StreamReader struct {
	ch  chan StreamChunk
	err error

	// lastEvent is when the provider last received a generation event
	// that yields no chunk (Unix ns; 0 = none yet). Thinking and
	// tool-call argument deltas are accumulated until Done, so a model
	// can stream for minutes without one chunk moving — chunk silence
	// alone cannot tell it from a dead stream, and the agent's
	// first-token watchdog reads this instead. Written by the producer
	// goroutine only. Keep-alive frames do NOT count: only evidence
	// that generation has started does.
	lastEvent atomic.Int64

	// inner is the source stream when this reader republishes another
	// reader's chunks (privacy restore wrappers). Activity is read
	// through to it — the wrapper's own lastEvent only moves when a
	// chunk passes, which is exactly what is missing while thinking.
	inner *StreamReader
}

// NewStreamReader creates a new StreamReader with the given channel.
func NewStreamReader(ch chan StreamChunk) *StreamReader {
	return &StreamReader{ch: ch}
}

// Touch records that the provider sent a generation event (reasoning or
// tool-call argument delta). Producer goroutine only.
func (r *StreamReader) Touch() { r.lastEvent.Store(time.Now().UnixNano()) }

// LastEvent reports when the provider last sent a generation event that
// yielded no chunk; zero time if none has arrived.
func (r *StreamReader) LastEvent() time.Time {
	if r.inner != nil {
		return r.inner.LastEvent()
	}
	if ns := r.lastEvent.Load(); ns != 0 {
		return time.Unix(0, ns)
	}
	return time.Time{}
}

// ForwardActivityFrom makes LastEvent read through to src. For readers
// that wrap another reader (privacy restore wrappers); call before the
// first consumer read.
func (r *StreamReader) ForwardActivityFrom(src *StreamReader) {
	if src != nil && src != r {
		r.inner = src
	}
}

// Next returns the next chunk and whether more chunks are available.
func (r *StreamReader) Next() (StreamChunk, bool) {
	chunk, ok := <-r.ch
	return chunk, ok
}

// Err returns any error that occurred during streaming.
func (r *StreamReader) Err() error {
	return r.err
}

// SetErr sets the error on the stream reader.
func (r *StreamReader) SetErr(err error) {
	r.err = err
}

// Provider is the LLM provider interface.
type Provider interface {
	Chat(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int, temperature float64) (*Response, error)
	ChatStream(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int, temperature float64) (*StreamReader, error)
}

// StripProviderPrefix removes the "provider/" prefix from a model string.
// e.g. "minimax-coding-plan/MiniMax-M2.7" -> "MiniMax-M2.7"
func StripProviderPrefix(model string) string {
	if idx := strings.Index(model, "/"); idx >= 0 {
		return model[idx+1:]
	}
	return model
}

// SplitProviderModel splits "<providerKey>/<modelId>" into its two parts.
// When there's no slash (model uses the shared provider with no per-agent
// override), the first return is "" and the model name comes back
// unchanged. Inverse of "prov + / + model".
func SplitProviderModel(s string) (provider, model string) {
	if idx := strings.Index(s, "/"); idx >= 0 {
		return s[:idx], s[idx+1:]
	}
	return "", s
}

// NewProvider creates a Provider based on apiType.
// "anthropic-messages" creates an Anthropic provider, "openai-responses"
// creates an OpenAI Responses API provider, anything else creates
// OpenAI Chat Completions.
func NewProvider(apiKey, apiBase, apiType string) Provider {
	if apiType == "anthropic-messages" {
		return NewAnthropic(apiKey, apiBase)
	}
	if apiType == "openai-responses" {
		return NewOpenAIResponses(apiKey, apiBase)
	}
	return NewOpenAI(apiKey, apiBase)
}

// HTTPError wraps a non-2xx HTTP response from an LLM provider so callers
// (e.g. the agent loop's LLM-call diagnostics) can read the status code
// without parsing the error string. Network-layer errors (send/read
// failures, context cancellation) are NOT wrapped — they surface as-is so
// existing errors.Is(err, context.Canceled) checks keep working. Error()
// matches the legacy "API error <code>: <body>" string so nothing that
// depended on the message format breaks.
type HTTPError struct {
	StatusCode int
	Body       string
	// Headers carries the response headers on non-2xx replies so callers
	// can honor server pacing directives — today just Retry-After on 429/
	// 5xx (llmRetry switches to server-paced backoff when present). Nil
	// for HTTPErrors built outside a real HTTP response.
	Headers http.Header
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("API error %d: %s", e.StatusCode, e.Body)
}

// RetryAfterSeconds returns the Retry-After pacing directive when the
// provider sent one in seconds form, clamped to [0, 60]. The HTTP-date
// form (rare on LLM APIs) and malformed values report ok=false so the
// caller falls back to its normal backoff.
func (e *HTTPError) RetryAfterSeconds() (int, bool) {
	if e.Headers == nil {
		return 0, false
	}
	raw := strings.TrimSpace(e.Headers.Get("Retry-After"))
	if raw == "" {
		return 0, false
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs < 0 {
		return 0, false
	}
	if secs > 60 {
		secs = 60
	}
	return secs, true
}
