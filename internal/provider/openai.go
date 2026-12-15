package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
)

// OpenAIProvider implements the Provider interface for OpenAI-compatible APIs.
type OpenAIProvider struct {
	apiKey  string
	apiBase string
	client  *http.Client
}

// NewOpenAI creates a new OpenAI-compatible provider. apiBase is taken
// verbatim — the operator's configured URL is the only source of truth.
// We intentionally do NOT default to "https://api.openai.com/v1" when
// apiBase is empty: that silent default produced "why is it calling
// OpenAI" mysteries when users had only a deepseek provider configured
// but the resolution path picked up an empty cfg. An empty apiBase now
// causes calls to fail loudly, which is what we want.
func NewOpenAI(apiKey, apiBase string) *OpenAIProvider {
	return &OpenAIProvider{
		apiKey:  apiKey,
		apiBase: NormalizeAPIBase(apiBase, "openai-chat"),
		client:  newLLMHTTPClient(),
	}
}

// apiMessage is the wire format for a message sent to the OpenAI API.
// It uses json.RawMessage for Content to support both string and array formats.
//
// ReasoningContent is DeepSeek's thinking-mode field. DeepSeek requires
// it to be echoed back on subsequent turns or it returns
// `invalid_request_error: The reasoning_content in the thinking mode
// must be passed back to the API.` Pure OpenAI ignores unknown fields,
// so omitempty keeps non-DeepSeek providers unaffected.
type apiMessage struct {
	Role             string          `json:"role"`
	Content          json.RawMessage `json:"content,omitempty"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID       string          `json:"tool_call_id,omitempty"`
	Name             string          `json:"name,omitempty"`
}

type chatRequest struct {
	Model               string            `json:"model"`
	Messages            []json.RawMessage `json:"messages"`
	Tools               []Tool            `json:"tools,omitempty"`
	MaxTokens           int               `json:"max_tokens,omitempty"`
	MaxCompletionTokens int               `json:"max_completion_tokens,omitempty"`
	Temperature         *float64          `json:"temperature,omitempty"`
	Stream              bool              `json:"stream"`
	StreamOptions       *streamOptions    `json:"stream_options,omitempty"`
	Thinking            *thinkingControl  `json:"thinking,omitempty"`        // LongCat-2.0/z.ai: {"type":"disabled"} turns reasoning off
	EnableThinking      *bool             `json:"enable_thinking,omitempty"` // DashScope Qwen3: false turns reasoning off
	ReasoningEffort     string            `json:"reasoning_effort,omitempty"` // OpenAI gpt-5*/o-series: "minimal" is the lowest reasoning floor
	ResponseFormat      *responseFormat   `json:"response_format,omitempty"` // {type:json_object} forces valid JSON
}

// thinkingControl is LongCat-2.0's reasoning toggle on its OpenAI-
// compatible endpoint: {"type":"disabled"} turns thinking off,
// {"type":"enabled"} turns it on. Emitted only when the caller asks for
// no-thinking via WithNoThinking; providers that don't recognize the
// field ignore it.
type thinkingControl struct {
	Type string `json:"type"` // "enabled" | "disabled"
}

// responseFormat is OpenAI's response_format toggle. {type:"json_object"}
// forces valid JSON (the model escapes embedded quotes) so a summary
// containing literal quotes — e.g. 命名为"卷毛" — doesn't break parsing.
type responseFormat struct {
	Type string `json:"type"` // "json_object" | "text"
}

// streamOptions.include_usage tells OpenAI-compat APIs to emit one final
// chunk carrying total token counts before [DONE]. Without this flag the
// streaming path returns no usage at all, which breaks per-turn goal
// token accounting and admin metering.
type streamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// sseUsage mirrors the `usage` block returned on the final SSE chunk
// when stream_options.include_usage is set. Some OpenAI-compat APIs
// (e.g. DeepSeek) expose prompt-cache hit/miss tokens via
// prompt_tokens_details — we capture them so admin metering can split
// cache reads out of input_tokens later if needed.
type sseUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
}

// toAPIMessages converts provider Messages to wire-format apiMessages,
// handling ContentParts for multimodal messages.
//
// Defensive sanitization: OpenAI/DeepSeek reject any request where an
// assistant message with `tool_calls` is not immediately followed by a
// `tool` message answering each tool_call_id — and, the other way round,
// any `tool` message that does not answer the tool_calls directly above
// it ("Messages with role 'tool' must be a response to a preceding
// message with 'tool_calls'"). Dirty sessions can land us in either
// state — see findOrphanToolCalls for the shapes. We strip the offending
// tool_calls (and the tool replies that would dangle) at wire-build time
// so the request goes through — the session keeps its historical record
// untouched.
func toAPIMessages(msgs []Message) []json.RawMessage {
	orphanAssistant, orphanTool := findOrphanToolCalls(msgs)
	if len(orphanAssistant) > 0 || len(orphanTool) > 0 {
		slog.Warn("sanitized malformed tool-call history for wire",
			"stripped_assistant_tool_calls", len(orphanAssistant),
			"dropped_tool_results", len(orphanTool))
	}
	out := make([]json.RawMessage, 0, len(msgs))
	for i, m := range msgs {
		if orphanTool[i] {
			continue
		}

		// For assistant messages with cached raw JSON, use it directly
		// to guarantee prompt cache hits (byte-identical prefix) — unless
		// the cached message has orphan tool_calls or no longer matches
		// the parsed fields, in which case rebuild it below.
		if m.Role == "assistant" && !orphanAssistant[i] && rawAssistantReplayable(m) {
			out = append(out, m.RawAssistant)
			continue
		}

		// An assistant turn whose only payload was a stripped Anthropic
		// thinking block (raw_assistant without a role, caught above) — or
		// any other empty assistant — reaches here with empty
		// Content/ContentParts/ToolCalls. Strict OpenAI-compatible APIs
		// (Zhipu GLM) reject empty assistant content, so pad a placeholder
		// to keep the turn in the transcript.
		if m.Role == "assistant" && m.Content == "" && len(m.ContentParts) == 0 && len(m.ToolCalls) == 0 {
			m.Content = "[internal reasoning]"
		}

		am := apiMessage{
			Role:       m.Role,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}
		if !orphanAssistant[i] {
			// Id-less calls are dropped with their replies (nothing can
			// answer them); see findOrphanToolCalls.
			am.ToolCalls = toolCallsWithIDs(m.ToolCalls)
		}
		if len(m.ContentParts) > 0 {
			am.Content, _ = json.Marshal(m.ContentParts)
		} else {
			am.Content, _ = json.Marshal(m.Content)
		}
		raw, _ := json.Marshal(am)
		out = append(out, raw)
	}
	return out
}

// rawAssistantReplayable reports whether m's cached RawAssistant can go on
// the wire verbatim. It must be a complete OpenAI-shaped message — one
// with a non-empty "role". Anthropic thinking blocks cached as RawAssistant
// look like {"signature","thinking","type":"thinking"} with NO role;
// replaying those verbatim sends a role-less message that strict
// OpenAI-compatible APIs reject (Zhipu GLM returns code 1214 "Role
// information cannot be empty"), so they fall through to normal
// construction instead (the thinking itself is dropped — OpenAI doesn't
// model it). The cache's tool_calls must also agree with the parsed
// ToolCalls: a cache written before calls were recovered or re-synthesized
// would otherwise put tool_calls on the wire that the tool replies below
// it do not match. Id-less calls are never replayable either — nothing can
// answer them.
func rawAssistantReplayable(m Message) bool {
	if len(m.RawAssistant) == 0 {
		return false
	}
	var raw struct {
		Role      string `json:"role"`
		ToolCalls []struct {
			ID string `json:"id"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(m.RawAssistant, &raw); err != nil || raw.Role == "" {
		return false
	}
	rawIDs := make([]string, 0, len(raw.ToolCalls))
	for _, tc := range raw.ToolCalls {
		if tc.ID == "" {
			return false
		}
		rawIDs = append(rawIDs, tc.ID)
	}
	if len(m.ToolCalls) == 0 {
		return true // legacy: only the cache carries the calls
	}
	parsed := toolCallIDs(m.ToolCalls)
	if len(rawIDs) != len(parsed) {
		return false
	}
	for i := range parsed {
		if rawIDs[i] != parsed[i] {
			return false
		}
	}
	return true
}

// rawAssistantHasRole reports whether the cached RawAssistant JSON is a
// complete OpenAI-shaped message — i.e. it carries a non-empty "role".
func rawAssistantHasRole(raw json.RawMessage) bool {
	var probe struct {
		Role string `json:"role"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return false
	}
	return probe.Role != ""
}

// findOrphanToolCalls walks msgs and flags everything that makes a strict
// chat API reject the assistant(tool_calls)/tool structure:
//
//   - orphanAssistant: an assistant message whose declared tool_calls are
//     not fully answered by the run of tool messages immediately after it
//     (the loop detector breaking out before the tools ran, a cut-off
//     turn, a system message wedged in between, old sessions with orphan
//     tool_calls inside the persisted RawAssistant). Its tool_calls are
//     dropped at wire-build time.
//   - orphanTool: every tool message that is not a valid reply — one with
//     no assistant tool_calls directly above it, one answering an id that
//     was never declared or was already answered, or one with an empty
//     tool_call_id.
//
// Both `m.ToolCalls` and tool_calls embedded in `m.RawAssistant` are
// considered, since old sessions only stored them in the raw JSON.
//
// Only the first kind used to be handled, and only for replies whose id
// matched a dropped call. The unhandled shape is what a working set looks
// like after its assistant(tool_calls) message was lost while the tool
// result stayed: the result dangles and every later turn fails with
// "Messages with role 'tool' must be a response to a preceding message
// with 'tool_calls'". Dropping the dangling replies is the one repair that
// needs no data we do not have.
func findOrphanToolCalls(msgs []Message) (orphanAssistant, orphanTool map[int]bool) {
	orphanAssistant = map[int]bool{}
	orphanTool = map[int]bool{}
	declared := make([][]string, len(msgs)) // parsed once, reused by both passes
	for i, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		want := assistantToolCallIDs(m)
		declared[i] = want
		if len(want) == 0 {
			continue
		}
		// Collect IDs from the run of tool messages immediately following.
		got := map[string]bool{}
		j := i + 1
		for j < len(msgs) && msgs[j].Role == "tool" {
			if id := msgs[j].ToolCallID; id != "" {
				got[id] = true
			}
			j++
		}
		for _, id := range want {
			if !got[id] {
				orphanAssistant[i] = true
				break
			}
		}
	}

	// Validate every tool message against the group directly above it.
	// pending holds the ids that group is still waiting on; inGroup turns
	// false at the first non-tool message, so nothing can answer across a
	// user/system/assistant boundary. A flagged assistant opens no group,
	// which drops the replies it did get along with its tool_calls.
	inGroup := false
	pending := map[string]bool{}
	for i, m := range msgs {
		switch m.Role {
		case "assistant":
			inGroup = !orphanAssistant[i]
			clear(pending)
			for _, id := range declared[i] {
				pending[id] = true
			}
		case "tool":
			if !inGroup || !pending[m.ToolCallID] {
				orphanTool[i] = true
				continue
			}
			delete(pending, m.ToolCallID)
		default:
			inGroup = false
		}
	}
	return
}

// assistantToolCallIDs lists the tool_call IDs an assistant message
// declares, checking the parsed ToolCalls field first and falling back to
// the ones embedded in the raw JSON cache — chat-shaped
// ({"tool_calls":[{"id":…}]}) or Responses-shaped
// ([{"type":"function_call","call_id":…}]). Older sessions that streamed
// the message only carry the IDs inside RawAssistant. Id-less calls are
// skipped: no tool message can ever answer one.
func assistantToolCallIDs(m Message) []string {
	if len(m.ToolCalls) > 0 {
		return toolCallIDs(m.ToolCalls)
	}
	if len(m.RawAssistant) == 0 {
		return nil
	}
	var chat struct {
		ToolCalls []struct {
			ID string `json:"id"`
		} `json:"tool_calls"`
	}
	if json.Unmarshal(m.RawAssistant, &chat) == nil && len(chat.ToolCalls) > 0 {
		var ids []string
		for _, tc := range chat.ToolCalls {
			if tc.ID != "" {
				ids = append(ids, tc.ID)
			}
		}
		return ids
	}
	var items []struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
	}
	if json.Unmarshal(m.RawAssistant, &items) != nil {
		return nil
	}
	var ids []string
	for _, it := range items {
		if it.Type == "function_call" && it.CallID != "" {
			ids = append(ids, it.CallID)
		}
	}
	return ids
}

// toolCallIDs returns the non-empty IDs of calls, in order.
func toolCallIDs(calls []ToolCall) []string {
	var ids []string
	for _, tc := range calls {
		if tc.ID != "" {
			ids = append(ids, tc.ID)
		}
	}
	return ids
}

// toolCallsWithIDs drops the calls that carry no ID. Nothing can answer an
// id-less call, and strict APIs reject one outright.
func toolCallsWithIDs(calls []ToolCall) []ToolCall {
	var out []ToolCall
	for _, tc := range calls {
		if tc.ID != "" {
			out = append(out, tc)
		}
	}
	return out
}

// sseDelta mirrors the OpenAI streaming delta structure including tool call index.
type sseToolCallDelta struct {
	Index    int          `json:"index"`
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function FunctionCall `json:"function"`
}

type sseDelta struct {
	Role             string             `json:"role,omitempty"`
	Content          string             `json:"content,omitempty"`
	ReasoningContent string             `json:"reasoning_content,omitempty"`
	ToolCalls        []sseToolCallDelta `json:"tool_calls,omitempty"`
}

type sseChoice struct {
	Delta        sseDelta `json:"delta"`
	FinishReason string   `json:"finish_reason"`
}

type sseResponse struct {
	Choices []sseChoice `json:"choices"`
	Usage   *sseUsage   `json:"usage,omitempty"` // present only on the final chunk when include_usage=true
}

type openAIRequestMode struct {
	maxCompletionTokens bool
	omitTemperature     bool
	omitResponseFormat  bool // flipped when a 4xx says the model rejects response_format
	// reasoningFamily selects the wire shape of the thinking-off toggle
	// (WithNoThinking): "" = generic `thinking:{type:"disabled"}` (the
	// z.ai/LongCat shape, ignored by endpoints that don't know it);
	// "openai" = `reasoning_effort:"minimal"` (gpt-5*/o-series can't
	// switch reasoning off — minimal is the floor — and take the official
	// knob instead of the foreign `thinking` field); "qwen" =
	// `enable_thinking:false` (DashScope Qwen3's own toggle).
	reasoningFamily string
}

func initialOpenAIRequestMode(model string) openAIRequestMode {
	model = strings.ToLower(StripProviderPrefix(model))
	switch {
	case strings.HasPrefix(model, "gpt-5"):
		return openAIRequestMode{maxCompletionTokens: true, omitTemperature: true, reasoningFamily: "openai"}
	case strings.HasPrefix(model, "o1"), strings.HasPrefix(model, "o3"), strings.HasPrefix(model, "o4"):
		return openAIRequestMode{maxCompletionTokens: true, omitTemperature: true, reasoningFamily: "openai"}
	case strings.Contains(model, "qwen"):
		return openAIRequestMode{reasoningFamily: "qwen"}
	default:
		return openAIRequestMode{}
	}
}

func (p *OpenAIProvider) buildRequest(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int, temperature float64, stream bool, mode openAIRequestMode) (*http.Request, error) {
	req := chatRequest{
		Model:    StripProviderPrefix(model),
		Messages: toAPIMessages(messages),
		Stream:   stream,
	}
	if !mode.omitTemperature {
		req.Temperature = &temperature
	}
	if mode.maxCompletionTokens {
		req.MaxCompletionTokens = maxTokens
	} else {
		req.MaxTokens = maxTokens
	}
	if stream {
		// include_usage adds a terminal chunk carrying the call's token
		// counts. Required for both admin metering and goal token-
		// budget accounting on every streaming turn. Providers that
		// don't honor the flag silently drop it.
		req.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	if len(tools) > 0 {
		req.Tools = tools
	}
	if NoThinkingRequested(ctx) {
		switch mode.reasoningFamily {
		case "openai":
			req.ReasoningEffort = "minimal"
		case "qwen":
			off := false
			req.EnableThinking = &off
		default:
			req.Thinking = &thinkingControl{Type: "disabled"}
		}
	}
	if JSONModeRequested(ctx) && !mode.omitResponseFormat {
		req.ResponseFormat = &responseFormat{Type: "json_object"}
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	url := p.apiBase + "/chat/completions"
	slog.Info("openai request", "url", url, "model", req.Model)
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	return httpReq, nil
}

// noThinkingCtxKey is the context key for the per-call "disable the
// model's thinking/reasoning" preference. Background extractive calls
// (conversation-summary distillation) set it so thinking tokens don't
// eat the limited output budget and slow the call.
type noThinkingCtxKey struct{}

// WithNoThinking returns a derived context in which the caller asks the
// provider to disable thinking/reasoning for this call only. On the
// OpenAI-compatible endpoint this emits thinking:{"type":"disabled"}
// (LongCat-2.0); providers that don't recognize the flag ignore it.
func WithNoThinking(ctx context.Context) context.Context {
	return context.WithValue(ctx, noThinkingCtxKey{}, true)
}

// NoThinkingRequested reports whether the caller asked the provider to
// disable thinking on this call.
func NoThinkingRequested(ctx context.Context) bool {
	v, _ := ctx.Value(noThinkingCtxKey{}).(bool)
	return v
}

// jsonModeCtxKey is the context key for the per-call "force JSON output"
// preference. Background extractive calls set it so a model that doesn't
// escape quotes inside string values still emits parseable JSON.
type jsonModeCtxKey struct{}

// WithJSONMode returns a derived context asking the provider to force
// valid JSON output (OpenAI response_format json_object). A few
// OpenAI-compat endpoints 400 on the parameter instead of ignoring it;
// doChatRequest auto-detects that (shouldRetryWithoutResponseFormat) and
// retries with response_format dropped — the prompt still requests JSON,
// so well-behaved models keep emitting it.
func WithJSONMode(ctx context.Context) context.Context {
	return context.WithValue(ctx, jsonModeCtxKey{}, true)
}

// JSONModeRequested reports whether the caller asked for forced JSON output.
func JSONModeRequested(ctx context.Context) bool {
	v, _ := ctx.Value(jsonModeCtxKey{}).(bool)
	return v
}

func (p *OpenAIProvider) Chat(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int, temperature float64) (*Response, error) {
	resp, err := p.doChatRequest(ctx, messages, tools, model, maxTokens, temperature, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	return p.parseSSE(resp.Body)
}

// ChatStream returns a StreamReader that yields chunks as they arrive from the LLM.
func (p *OpenAIProvider) ChatStream(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int, temperature float64) (*StreamReader, error) {
	resp, err := p.doChatRequest(ctx, messages, tools, model, maxTokens, temperature, true)
	if err != nil {
		return nil, err
	}

	ch := make(chan StreamChunk, 64)
	reader := NewStreamReader(ch)

	go func() {
		defer resp.Body.Close()
		defer close(ch)

		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

		toolCalls := make(map[int]*ToolCall)
		var contentBuilder, reasoningBuilder strings.Builder
		var usage Usage
		var finishReason string

		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			data := strings.TrimPrefix(line, "data: ")
			if data == "[DONE]" {
				// Send final chunk with accumulated tool calls and a
				// fully-formed RawAssistant. DeepSeek thinking mode
				// requires reasoning_content to round-trip on the next
				// turn (or the API rejects with 400), so we serialize
				// the assistant message in the OpenAI wire format here
				// and let callers persist it verbatim.
				//
				// tool_calls MUST be included. streamChatToResponse
				// uses ChatStream for every model call (tool iterations
				// included) so the live web UI can render text deltas
				// — when the model emits tool_calls, the wire-format
				// RawAssistant must carry them too, or the next turn's
				// API call ships `assistant.RawAssistant` (no
				// tool_calls) followed by tool replies, and OpenAI
				// 400s with "Messages with role 'tool' must be a
				// response to a preceding message with 'tool_calls'".
				var tcs []ToolCall
				for i := 0; i < len(toolCalls); i++ {
					if tc, ok := toolCalls[i]; ok {
						tcs = append(tcs, *tc)
					}
				}
				reasoning := reasoningBuilder.String()
				rawMsg := apiMessage{
					Role:             "assistant",
					ToolCalls:        tcs,
					ReasoningContent: reasoning,
				}
				rawMsg.Content, _ = json.Marshal(contentBuilder.String())
				raw, _ := json.Marshal(rawMsg)
				select {
				case ch <- StreamChunk{
					ToolCalls:    tcs,
					Done:         true,
					Thinking:     reasoning,
					Usage:        usage,
					RawAssistant: raw,
					FinishReason: finishReason,
				}:
				case <-ctx.Done():
				}
				return
			}

			var chunk sseResponse
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				slog.Warn("parse SSE chunk", "error", err, "data", data)
				continue
			}

			// Usage rides on a terminal chunk with empty choices when
			// stream_options.include_usage=true. Capture so the [DONE]
			// chunk emits it exactly once on the StreamChunk.Usage.
			if chunk.Usage != nil {
				usage = openaiUsageToProvider(chunk.Usage)
			}

			if len(chunk.Choices) == 0 {
				continue
			}
			if chunk.Choices[0].FinishReason != "" {
				finishReason = chunk.Choices[0].FinishReason
			}

			delta := chunk.Choices[0].Delta

			// Accumulate tool calls
			for _, tc := range delta.ToolCalls {
				existing, ok := toolCalls[tc.Index]
				if !ok {
					toolCalls[tc.Index] = &ToolCall{
						ID:   tc.ID,
						Type: tc.Type,
						Function: FunctionCall{
							Name:      tc.Function.Name,
							Arguments: tc.Function.Arguments,
						},
					}
				} else {
					if tc.ID != "" {
						existing.ID = tc.ID
					}
					if tc.Type != "" {
						existing.Type = tc.Type
					}
					if tc.Function.Name != "" {
						existing.Function.Name += tc.Function.Name
					}
					existing.Function.Arguments += tc.Function.Arguments
				}
			}
			// Argument deltas and reasoning stream for a long time before
			// the first content chunk (a large write_file, a thinking
			// model): visible to the first-token watchdog as activity.
			if len(delta.ToolCalls) > 0 {
				reader.Touch()
			}

			if delta.ReasoningContent != "" {
				reasoningBuilder.WriteString(delta.ReasoningContent)
				reader.Touch()
			}

			// Yield content chunks
			if delta.Content != "" {
				contentBuilder.WriteString(delta.Content)
				select {
				case ch <- StreamChunk{Content: delta.Content}:
				case <-ctx.Done():
					return
				}
			}
		}

		if err := scanner.Err(); err != nil {
			reader.SetErr(fmt.Errorf("read stream: %w", err))
		}
	}()

	return reader, nil
}

func (p *OpenAIProvider) doChatRequest(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int, temperature float64, stream bool) (*http.Response, error) {
	mode := initialOpenAIRequestMode(model)
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		httpReq, err := p.buildRequest(ctx, messages, tools, model, maxTokens, temperature, stream, mode)
		if err != nil {
			return nil, err
		}

		resp, err := p.client.Do(httpReq)
		if err != nil {
			return nil, fmt.Errorf("send request: %w", err)
		}
		if resp.StatusCode == http.StatusOK {
			return resp, nil
		}

		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		body := string(respBody)
		lastErr = &HTTPError{StatusCode: resp.StatusCode, Body: body, Headers: resp.Header}

		if !mode.maxCompletionTokens && shouldRetryWithMaxCompletionTokens(resp.StatusCode, body) {
			mode.maxCompletionTokens = true
			continue
		}
		if !mode.omitTemperature && shouldRetryWithoutTemperature(resp.StatusCode, body) {
			mode.omitTemperature = true
			continue
		}
		if !mode.omitResponseFormat && shouldRetryWithoutResponseFormat(resp.StatusCode, body) {
			mode.omitResponseFormat = true
			continue
		}

		return nil, lastErr
	}
	return nil, lastErr
}

func shouldRetryWithMaxCompletionTokens(status int, body string) bool {
	if status < 400 || status >= 500 {
		return false
	}
	lower := strings.ToLower(body)
	return strings.Contains(lower, "max_tokens") && strings.Contains(lower, "max_completion_tokens")
}

func shouldRetryWithoutTemperature(status int, body string) bool {
	if status < 400 || status >= 500 {
		return false
	}
	lower := strings.ToLower(body)
	return strings.Contains(lower, "temperature") && strings.Contains(lower, "only the default")
}

// shouldRetryWithoutResponseFormat reports whether the 4xx body suggests the
// model rejects OpenAI's response_format parameter. agnes-2.5-flash and
// several domestic OpenAI-compat endpoints 400 on it instead of ignoring it
// (the WithJSONMode comment's assumption). When true, doChatRequest retries
// the same call with response_format dropped — the prompt still asks for
// JSON, so well-behaved models keep emitting valid JSON without the hint.
func shouldRetryWithoutResponseFormat(status int, body string) bool {
	if status < 400 || status >= 500 {
		return false
	}
	lower := strings.ToLower(body)
	return strings.Contains(lower, "response_format") || strings.Contains(lower, "json_object")
}

func (p *OpenAIProvider) parseSSE(reader io.Reader) (*Response, error) {
	scanner := bufio.NewScanner(reader)
	// Increase buffer size for large SSE chunks
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var contentBuilder strings.Builder
	var reasoningBuilder strings.Builder
	toolCalls := make(map[int]*ToolCall)
	var usage Usage
	var finishReason string

	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			break
		}

		var chunk sseResponse
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			slog.Warn("parse SSE chunk", "error", err, "data", data)
			continue
		}

		// Stream usage arrives on a terminal chunk with choices=[] when
		// stream_options.include_usage=true. Non-streaming chunks also
		// carry it; either path lands here.
		if chunk.Usage != nil {
			usage = openaiUsageToProvider(chunk.Usage)
		}

		if len(chunk.Choices) == 0 {
			continue
		}
		if chunk.Choices[0].FinishReason != "" {
			finishReason = chunk.Choices[0].FinishReason
		}

		delta := chunk.Choices[0].Delta

		if delta.Content != "" {
			contentBuilder.WriteString(delta.Content)
		}
		if delta.ReasoningContent != "" {
			reasoningBuilder.WriteString(delta.ReasoningContent)
		}

		for _, tc := range delta.ToolCalls {
			existing, ok := toolCalls[tc.Index]
			if !ok {
				toolCalls[tc.Index] = &ToolCall{
					ID:   tc.ID,
					Type: tc.Type,
					Function: FunctionCall{
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				}
			} else {
				if tc.ID != "" {
					existing.ID = tc.ID
				}
				if tc.Type != "" {
					existing.Type = tc.Type
				}
				if tc.Function.Name != "" {
					existing.Function.Name += tc.Function.Name
				}
				existing.Function.Arguments += tc.Function.Arguments
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read stream: %w", err)
	}

	reasoning := reasoningBuilder.String()
	result := &Response{
		Content:      contentBuilder.String(),
		Thinking:     reasoning,
		Usage:        usage,
		FinishReason: finishReason,
	}
	for i := 0; i < len(toolCalls); i++ {
		if tc, ok := toolCalls[i]; ok {
			result.ToolCalls = append(result.ToolCalls, *tc)
		}
	}

	// Same leaked-XML recovery the Anthropic provider does — DeepSeek-flash
	// served via api.deepseek.com (openai-chat compat, not the anthropic
	// route) emits its tool calls as DSML-style text instead of, or in
	// addition to, the structured tool_calls field. Strip the XML from
	// content unconditionally; synthesize tool calls from it only when
	// the structured channel was empty.
	if cleaned, calls := extractLeakedToolCalls(result.Content); cleaned != result.Content {
		result.Content = cleaned
		if len(result.ToolCalls) == 0 && len(calls) > 0 {
			slog.Warn("recovered leaked tool-call XML from text content (openai-chat)",
				"count", len(calls))
			result.ToolCalls = calls
		} else if len(calls) > 0 {
			slog.Debug("stripped leaked tool-call XML echoing a structured tool_use (openai-chat)",
				"echo_count", len(calls), "structured_count", len(result.ToolCalls))
		}
	}

	// Capture raw assistant message for cache-safe replay.
	// Reconstruct the exact message format the API would expect back.
	// reasoning_content must round-trip for DeepSeek's thinking mode
	// (otherwise the next turn fails with `The reasoning_content in
	// the thinking mode must be passed back to the API.`).
	rawMsg := apiMessage{
		Role:             "assistant",
		ToolCalls:        result.ToolCalls,
		ReasoningContent: reasoning,
	}
	rawMsg.Content, _ = json.Marshal(result.Content)
	result.RawAssistant, _ = json.Marshal(rawMsg)

	return result, nil
}

// foldCachedInputTokens moves reported cached prompt tokens out of the raw
// input count and into CacheReadTokens, so input+cache_read still sums to
// the total prompt size. Shared by the chat and responses providers, whose
// usage blocks differ only in field names.
func foldCachedInputTokens(u Usage, cached int) Usage {
	if cached <= 0 {
		return u
	}
	u.CacheReadTokens = cached
	u.InputTokens -= cached
	if u.InputTokens < 0 {
		u.InputTokens = 0
	}
	return u
}

// openaiUsageToProvider folds an OpenAI-style usage block into the
// provider-neutral Usage. Cached prompt tokens (if reported) are
// surfaced as CacheReadTokens, and input_tokens is the *uncached*
// remainder so input+cache_read still sums to total prompt size.
func openaiUsageToProvider(u *sseUsage) Usage {
	cached := 0
	if u.PromptTokensDetails != nil {
		cached = u.PromptTokensDetails.CachedTokens
	}
	return foldCachedInputTokens(Usage{InputTokens: u.PromptTokens, OutputTokens: u.CompletionTokens}, cached)
}
