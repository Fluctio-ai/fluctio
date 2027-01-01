package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/fluctio-ai/fluctio/internal/store"
)

// MessageFetcher is the subset of *store.DBStore fetch_messages needs.
type MessageFetcher interface {
	// ListSessionMessagesBySeq returns messages whose seq falls in any of
	// the supplied [start,end] ranges for one (owner, agent, session),
	// ascending by seq. Fluctio is single-user: an agent's memory is
	// shared across its chatters, so chatter_user_id is not a filter here.
	// Empty slice when no rows match.
	ListSessionMessagesBySeq(ctx context.Context, agentID, sessionKey string, ranges [][2]int) ([]store.SessionMessage, error)
}

// fetchMessagesArgs is the JSON schema for fetch_messages.
type fetchMessagesArgs struct {
	SessionKey string `json:"session_key"`
	// Segments is a list of [seq_start, seq_end] pairs from a
	// memory_search result pointer. A topic in an interleaved
	// conversation often covers several disjoint ranges; pass them all
	// and fetch_messages returns the union, in seq order.
	Segments [][2]int `json:"segments"`
	// Legacy single-range fields — still accepted so older pointers
	// (and hand-written calls) work. Ignored when Segments is non-empty.
	SeqStart int `json:"seq_start"`
	SeqEnd   int `json:"seq_end"`
	// Expect carries the summary's keywords (copy them from the
	// memory_search result's Keywords line). When provided, fetch_messages
	// self-checks the pointer: zero keyword overlap with what came back
	// means the summary's real conclusion probably landed outside the
	// segments (03b 审计 #1, 全量路径 LLM 选段偏窄) — the fetch widens the
	// segments once and retries automatically. Optional; omit on a bare
	// pointer fetch.
	Expect string `json:"expect"`
}

// RegisterFetchMessages registers the fetch_messages tool. The LLM gets
// (session_key, segments) pointers from memory_search results and calls
// this tool to retrieve the verbatim original messages of a topic.
//
// The fetcher is wired via SetMessageFetcher on the Registry after Agent
// construction (same pattern as SetSummarySearcher).
func RegisterFetchMessages(r *Registry) {
	r.Register("fetch_messages",
		"Retrieve verbatim original messages of one topic from a past conversation session, "+
			"given a session_key and the segments pointer returned by memory_search. "+
			"Call this after memory_search to read the exact conversation a summary refers to. "+
			"Fetch proactively when a recalled summary is load-bearing for your answer — "+
			"you do NOT need to wait for the user to ask for 原话/verbatim wording. "+
			"Pass expect (copy the summary's Keywords) so the tool can detect a misaligned pointer and widen the segments automatically. "+
			memoryBudgetNote,
		map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"session_key": map[string]interface{}{
					"type":        "string",
					"description": "Session key from a memory_search result pointer",
				},
				"segments": map[string]interface{}{
					"type":        "array",
					"description": "List of [seq_start, seq_end] pairs from a memory_search result. Pass every pair the pointer shows — a topic often spans several disjoint ranges.",
					"items": map[string]interface{}{
						"type":     "array",
						"items":    map[string]interface{}{"type": "integer"},
						"minItems": 2,
						"maxItems": 2,
					},
				},
				"seq_start": map[string]interface{}{
					"type":        "integer",
					"description": "Legacy single-range pointer start. Ignored when segments is set.",
				},
				"seq_end": map[string]interface{}{
					"type":        "integer",
					"description": "Legacy single-range pointer end. Ignored when segments is set.",
				},
				"expect": map[string]interface{}{
					"type":        "string",
					"description": "Comma-separated keywords copied from the memory_search result's Keywords line. Optional but recommended: with it, a zero-overlap fetch widens the segments once and retries.",
				},
			},
			"required": []string{"session_key"},
		}, makeFetchMessages(r))
}

func makeFetchMessages(r *Registry) ToolFunc {
	return func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
		var args fetchMessagesArgs
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", fmt.Errorf("parse args: %w", err)
		}

		if args.SessionKey == "" {
			return "", fmt.Errorf("session_key is required")
		}

		ranges := normalizeSegments(args.Segments, args.SeqStart, args.SeqEnd)
		if len(ranges) == 0 {
			return "", fmt.Errorf("segments (or seq_start/seq_end) are required")
		}

		// Scope by owner (user_id = agent owner) + agent + session.
		// Fluctio is single-user: an agent's memory is shared across all
		// its chatters, so fetch_messages and memory_search both scope by
		// agent only — a summary surfaced for one chatter must be fetchable
		// regardless of which chatter originally produced it.
		ownerID := r.userID
		agentID := r.agentID
		if ownerID == "" || agentID == "" {
			return "", fmt.Errorf("fetch_messages requires a chat context")
		}

		if r.msgFetcher == nil {
			return "", fmt.Errorf("fetch_messages not available: store not wired")
		}

		msgs, err := r.msgFetcher.ListSessionMessagesBySeq(ctx, agentID, args.SessionKey, ranges)
		if err != nil {
			return "", fmt.Errorf("fetch messages: %w", err)
		}
		if len(msgs) == 0 {
			return fmt.Sprintf("No messages found for session %q across %d segment range(s). "+
				"The session may have been archived or the segments pointer may be wrong.",
				args.SessionKey, len(ranges)), nil
		}

		// recall.consumed: the LLM followed a memory_search pointer —
		// that recall was adopted, not just surfaced. Best-effort.
		flushRecallConsumed(ctx, r)

		// 03b 审计 #1 read-side fallback (拍板 2026-12-31, 方案 c): with
		// expect provided, a fetch whose content shares no token with the
		// summary's keywords means the summary's real conclusion probably
		// landed OUTSIDE the pointer's segments (the full-extraction path
		// lets the LLM pick segments, and it can pick too narrow). Widen
		// the segments once and retry — the widened window supersedes the
		// original fetch. Missing/zero result on the widened window keeps
		// the original with a hint.
		rows := conversationalRows(msgs)
		beforeRows := len(rows)
		if args.Expect != "" {
			if !probeRowsOverlap(args.Expect, rows) {
				widened := normalizeSegments(expandRanges(ranges, fetchWidenPad), -1, -1)
				wmsgs, werr := r.msgFetcher.ListSessionMessagesBySeq(ctx, agentID, args.SessionKey, widened)
				if werr == nil && len(wmsgs) > len(msgs) {
					msgs = wmsgs
					rows = conversationalRows(wmsgs)
					ranges = widened
					slog.Info("fetch_messages pointer misaligned, widened once",
						"session", args.SessionKey, "expect", args.Expect,
						"from_msgs", beforeRows, "to_msgs", len(wmsgs))
				}
			}
		}

		return formatFetchedRows(rows, len(msgs), args.SessionKey, ranges), nil
	}
}

// fetchWidenPad is the per-end seq padding of the 03b 审计 #1 widening
// retry: one widening step ≈ half a typical exchange, enough to reach a
// conclusion that landed just outside a too-narrow pointer.
const fetchWidenPad = 6

// conversationalRows drops tool results and empty round-trips — the rows
// the pointer is about. Shared by the expect-overlap probe and the
// formatter so "visible" cannot drift between them.
func conversationalRows(msgs []store.SessionMessage) []store.SessionMessage {
	out := make([]store.SessionMessage, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == "tool" || strings.TrimSpace(m.Content) == "" {
			continue
		}
		out = append(out, m)
	}
	return out
}

// probeRowsOverlap checks one row at a time so the expect probe never builds
// a second full transcript (and reuses the small expected-token set).
func probeRowsOverlap(expect string, rows []store.SessionMessage) bool {
	expected := probeTokens(expect)
	if len(expected) == 0 {
		return true
	}
	for _, m := range rows {
		if tokenSetsOverlap(expected, probeTokens(m.Content)) {
			return true
		}
	}
	return false
}

// probeTokens extracts the overlap tokens of a keyword string: latin/number
// words (lowercased) plus CJK bigrams — same granularity class as the
// recall scorer's tokenizer. A single CJK char yields no bigram, so an
// all-single-char expect produces an empty set (the caller treats that as
// "no verdict").
func probeTokens(s string) map[string]bool {
	toks := make(map[string]bool)
	var word, han []rune
	flush := func() {
		if len(word) > 0 {
			toks[string(word)] = true
			word = word[:0]
		}
	}
	for _, r := range []rune(strings.ToLower(s)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			// A contiguous letter/digit run is ONE token — do not flush
			// between its characters (23 is a value, not "2" and "3").
			word = append(word, r)
		case unicode.Is(unicode.Han, r):
			flush()
			han = append(han, r)
		default:
			flush()
		}
	}
	flush()
	for i := 0; i+1 < len(han); i++ {
		toks[string(han[i:i+2])] = true
	}
	return toks
}

// probeOverlap reports whether the expect keywords and the fetched text
// share at least one token. Unverifiable inputs (empty expect tokens, empty
// text) count as overlap — the fallback only fires on a real zero-signal
// match, never on absent data.
func probeOverlap(expect, text string) bool {
	expected := probeTokens(expect)
	if len(expected) == 0 {
		return true
	}
	return tokenSetsOverlap(expected, probeTokens(text))
}

func tokenSetsOverlap(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

// expandRanges pads every range by `pad` on both ends (clamped at 0).
func expandRanges(ranges [][2]int, pad int) [][2]int {
	out := make([][2]int, 0, len(ranges))
	for _, r := range ranges {
		s := r[0] - pad
		if s < 0 {
			s = 0
		}
		out = append(out, [2]int{s, r[1] + pad})
	}
	return out
}

// normalizeSegments merges the new `segments` field with the legacy
// `seq_start/seq_end` pair, fixes s>e order, drops invalid (negative)
// entries, de-overlaps, and sorts ascending. Returns the effective
// ranges to query. Empty when neither source supplied anything usable.
func normalizeSegments(segs [][2]int, legacyStart, legacyEnd int) [][2]int {
	var out [][2]int
	for _, seg := range segs {
		if seg[0] > seg[1] {
			seg[0], seg[1] = seg[1], seg[0]
		}
		if seg[0] < 0 {
			continue
		}
		out = append(out, seg)
	}
	if len(out) == 0 && legacyStart >= 0 && legacyEnd >= 0 {
		s, e := legacyStart, legacyEnd
		if s > e {
			s, e = e, s
		}
		out = append(out, [2]int{s, e})
	}
	if len(out) <= 1 {
		return out
	}
	// Sort + merge overlapping so the SQL stays tight.
	return store.MergeSeqRanges(out)
}

// maxFetchMessageBytes caps a single tool response. Past this, the tail
// is truncated with a marker — protects the context window when a
// segment catches a large web_fetch result or similar.
const maxFetchMessageBytes = 12000

// formatFetchedMessages renders the fetched rows for the LLM (03b 审计 #2,
// 2026-12-31 修订):
//   - tool results and empty assistant round-trips are dropped — the
//     pointer is about what was SAID, and tool blobs were the noise that
//     made the KET pointer fetch useless;
//   - each line carries the row's real seq (not an in-result counter) so
//     the model can re-point at the verbatim conversation consistently
//     with the memory_search pointer's numbering;
//   - the byte cap truncates on a rune boundary (CJK content previously
//     split mid-character) and never mid-message when avoidable.
func formatFetchedMessages(msgs []store.SessionMessage, sessionKey string, ranges [][2]int) string {
	return formatFetchedRows(conversationalRows(msgs), len(msgs), sessionKey, ranges)
}

func formatFetchedRows(visible []store.SessionMessage, total int, sessionKey string, ranges [][2]int) string {
	if len(visible) == 0 {
		return fmt.Sprintf("Session %q: the %d fetched rows are all tool results or empty round-trips — "+
			"no conversational content in the requested segments. The pointer may be stale.",
			sessionKey, total)
	}

	var sb strings.Builder
	segParts := make([]string, len(ranges))
	for i, rg := range ranges {
		segParts[i] = strconv.Itoa(rg[0]) + "-" + strconv.Itoa(rg[1])
	}
	fmt.Fprintf(&sb, "Session %q, segments %s (%d of %d fetched messages shown; seq numbers are the original archive seq):\n\n",
		sessionKey, strings.Join(segParts, ", "), len(visible), total)

	for i, m := range visible {
		line := fmt.Sprintf("[seq=%d] [%s] %s\n", m.Seq, m.Role, m.Content)
		// Truncate if the running total would blow the cap — cut on a
		// rune boundary, never mid-character.
		if sb.Len()+len(line) > maxFetchMessageBytes {
			remaining := maxFetchMessageBytes - sb.Len()
			if remaining > 0 {
				sb.WriteString(softClipRunes(line, remaining))
			}
			fmt.Fprintf(&sb, "\n…[truncated — %d more messages omitted to fit the context window]", len(visible)-i)
			break
		}
		sb.WriteString(line)
	}
	return sb.String()
}

// softClipRunes clips s to at most limit bytes without splitting a rune.
func softClipRunes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
