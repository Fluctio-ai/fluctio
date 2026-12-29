package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
)

// ChatEvent represents a real-time event emitted during the agent ReAct loop.
type ChatEvent struct {
	Type string         `json:"type"` // "content", "content_delta", "tool_call", "tool_result", "steer", "error", "done", "turn_pending", "subagent_progress", "skill_pending", "reconnecting"
	Data map[string]any `json:"data,omitempty"`
}

type chatEventsKey struct{}

type segmentEmitterKey struct{}

// ContextWithSegmentEmitter attaches a callback that delivers completed
// non-final assistant text segments (e.g. the line before a tool call)
// immediately. Gateway IM turns install one so each completed paragraph
// reaches the channel while the turn is still running; without it the
// loop accumulates every segment and the caller only receives the
// joined reply at turn end.
func ContextWithSegmentEmitter(ctx context.Context, fn func(string)) context.Context {
	return context.WithValue(ctx, segmentEmitterKey{}, fn)
}

func segmentEmitterFromContext(ctx context.Context) func(string) {
	fn, _ := ctx.Value(segmentEmitterKey{}).(func(string))
	return fn
}

// emitCompletedSegment pushes a completed intermediate segment through
// the context emitter if one is installed. It returns true when an
// emitter handled the segment (even if it was blank) so the caller
// skips replyParts accumulation and the final outbound doesn't repeat
// text that already shipped early.
func emitCompletedSegment(ctx context.Context, text string) bool {
	fn := segmentEmitterFromContext(ctx)
	if fn == nil {
		return false
	}
	if strings.TrimSpace(text) != "" {
		fn(text)
	}
	return true
}

//
// Deprecated: prefer ContextWithStream which carries the persistence
// sink + hub alongside the legacy channel. Kept for callers that only
// need the channel (tests, simple non-persistent flows).
func ChatEventsFromContext(ctx context.Context) chan<- ChatEvent {
	ch, _ := ctx.Value(chatEventsKey{}).(chan<- ChatEvent)
	return ch
}

// ContextWithChatEvents returns a new context with the events channel attached.
//
// Deprecated: prefer ContextWithStream so events also persist + publish
// to the hub for resume-on-reconnect.
func ContextWithChatEvents(ctx context.Context, ch chan<- ChatEvent) context.Context {
	return context.WithValue(ctx, chatEventsKey{}, ch)
}

// emitEvent fans one event out to every consumer registered on ctx:
//   - the persistent sink (session_events table) — assigns a seq used by
//     reconnecting clients to dedup replayed events
//   - the in-process hub (live subscribers across tabs / handlers)
//   - the legacy channel (the synchronous SSE handler that's still
//     holding the request open)
//
// Persistence is best-effort and logged on failure — a DB hiccup
// shouldn't kill the turn. Hub publishes never block (full-buffer
// subscribers are skipped). The legacy channel send respects
// ctx.Done() so the agent goroutine doesn't leak when the channel
// consumer is gone but the agent ctx is cancelled.
func emitEvent(ctx context.Context, evt ChatEvent) {
	stream := streamFromContext(ctx)

	// Skip persistence for high-volume live-only events. content_delta
	// streams ~one chunk per generated token (100+ rows per turn for a
	// modest answer), which would dwarf the rest of session_events for
	// no replay value: the trailing `content` event carries the full
	// final text, so a refresh in the middle of a turn just rejoins
	// the live hub and gets the final on completion.
	// reconnecting is transient connection status: replaying a past
	// outage's "reconnecting" on a mid-turn refresh would flash a stale
	// indicator for no replay value.
	persist := evt.Type != "content_delta" && evt.Type != "reconnecting"

	// Hold the stream's publish lock from seq allocation through hub
	// publish: the sink assigns seqs at append time while Publish fans
	// out in caller-goroutine order, so without this a smaller-seq event
	// from a slower goroutine could arrive AFTER a bigger one — and the
	// subscriber's `Seq <= sinceSeq` dedup would silently drop it for
	// the rest of the connection. Live-only events (no seq) bypass the
	// lock so a stalled content_delta subscriber can't head-of-line
	// block persisted events.
	if persist && stream != nil {
		stream.publishMu.Lock()
		defer stream.publishMu.Unlock()
	}

	var seq int64 = -1
	if persist && stream != nil && stream.sink != nil && stream.userID != "" && stream.sessionKey != "" {
		blob, _ := json.Marshal(evt.Data)
		s, err := stream.sink.AppendSessionEvent(ctx, stream.agentID, stream.sessionKey, evt.Type, blob)
		if err != nil {
			slog.Warn("persist chat event failed",
				"agent", stream.agentID, "session", stream.sessionKey,
				"type", evt.Type, "error", err)
		} else {
			seq = s
		}
	}

	if stream != nil && stream.hub != nil && stream.userID != "" && stream.sessionKey != "" {
		stream.hub.Publish(ctx, stream.userID, stream.agentID, stream.sessionKey, EventEnvelope{Seq: seq, Event: evt})
	}

	// Legacy channel path: prefer the channel held on streamCtx (set by
	// the new SSE handler); fall back to the deprecated chatEventsKey
	// channel for callers that haven't migrated.
	var ch chan<- ChatEvent
	if stream != nil {
		ch = stream.channel
	}
	if ch == nil {
		ch = ChatEventsFromContext(ctx)
	}
	if ch == nil {
		return
	}
	select {
	case ch <- evt:
	case <-ctx.Done():
	}
}
