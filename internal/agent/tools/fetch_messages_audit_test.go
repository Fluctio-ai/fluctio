package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/store"
)

// 03b 审计 #2 + #1 regression tests (2026-12-31).

func TestFormatFetchedMessagesFiltersToolNoiseAndShowsRealSeq(t *testing.T) {
	msgs := []store.SessionMessage{
		{Seq: 3, Role: "user", Content: "退款费率是多少"},
		{Seq: 4, Role: "assistant", Content: ""},
		{Seq: 5, Role: "assistant", Content: "让我查一下", ToolCallID: ""},
		{Seq: 6, Role: "tool", Content: "Found: huge exec noise\n" + strings.Repeat("x", 500)},
		{Seq: 7, Role: "assistant", Content: "退款费按 23 算"},
	}
	out := formatFetchedMessages(msgs, "s-1", [][2]int{{3, 7}})
	if strings.Contains(out, "huge exec noise") {
		t.Fatalf("tool results must be filtered from fetch output:\n%s", out)
	}
	if !strings.Contains(out, "[seq=3] [user] 退款费率是多少") {
		t.Fatalf("rows must carry the real archive seq, not an in-result counter:\n%s", out)
	}
	if !strings.Contains(out, "[seq=7] [assistant] 退款费按 23 算") {
		t.Fatalf("conversational rows must survive the filter:\n%s", out)
	}
	if strings.Contains(out, "[seq=4]") {
		t.Fatalf("empty assistant round-trips must be dropped:\n%s", out)
	}
}

func TestFormatFetchedMessagesRuneSafeTruncation(t *testing.T) {
	// CJK: 3 bytes per rune — the old byte-slice truncation split
	// characters in half. A single huge CJK message forces the cap.
	huge := strings.Repeat("退", 20000) // 60000 bytes, far over the 12KB cap
	msgs := []store.SessionMessage{
		{Seq: 1, Role: "user", Content: huge},
		{Seq: 2, Role: "assistant", Content: "回复"},
	}
	out := formatFetchedMessages(msgs, "s-2", [][2]int{{1, 2}})
	if len(out) > maxFetchMessageBytes+200 {
		t.Fatalf("output must respect the byte cap, got %d", len(out))
	}
	if !strings.Contains(out, "[truncated") {
		t.Fatalf("over-cap fetch must carry the truncation marker")
	}
	// The truncated prefix must be valid UTF-8 (no split rune).
	for i, r := range out {
		if r == 0xFFFD {
			t.Fatalf("replacement rune at %d — truncation split a character", i)
		}
	}
}

// TestFormatSummaryCompactCarriesPointer pins 03b 审计 #4: every compact
// index row carries a fetch_messages pointer, so a hit row is one hop from
// the verbatim archive (the second hop via memory_fetch never happened in
// the recorded usage).
func TestFormatSummaryCompactCarriesPointer(t *testing.T) {
	hits := []store.ConversationSummary{
		{ID: 1, Topic: "退款费率", Summary: "退款费按 23 算", SessionKey: "s-1",
			SeqStart: 3, SeqEnd: 9, Segments: [][2]int{{3, 5}, {8, 9}}},
	}
	out := formatSummaryCompact(hits, "退款", nil, summaryHistory{})
	if !strings.Contains(out, "[session_key=s-1 segments=3-5,8-9]") {
		t.Fatalf("compact row missing the fetch_messages pointer:\n%s", out)
	}
}

// 03b 审计 #1 read-side fallback tests (拍板 2026-12-31, 方案 c).

func TestProbeTokensAndOverlap(t *testing.T) {
	// CJK bigrams + latin words, same granularity class as the scorer.
	tk := probeTokens("退款费改成 23")
	if !tk["退款"] || !tk["23"] {
		t.Fatalf("tokens missing CJK bigram or latin word: %v", tk)
	}
	if !probeOverlap("退款 费率", "用户确认退款费按 17 算") {
		t.Fatalf("shared bigram must count as overlap")
	}
	if probeOverlap("退款费率", "完全无关的内容") {
		t.Fatalf("zero-overlap must be detected — that is the widen trigger")
	}
	// Unverifiable inputs count as overlap (fallback only fires on real
	// zero-signal matches, never on absent data).
	if !probeOverlap("好", "任何内容") {
		t.Fatalf("single-char CJK expect (no bigram) must not trigger widening")
	}
	if !probeOverlap("", "") {
		t.Fatalf("empty expect must be a no-verdict pass")
	}
}

func TestExpandRanges(t *testing.T) {
	got := expandRanges([][2]int{{0, 9}}, 6)
	if got[0][0] != 0 || got[0][1] != 15 {
		t.Fatalf("lower bound must clamp at 0: %v", got)
	}
	got = expandRanges([][2]int{{30, 47}}, 6)
	if got[0][0] != 24 || got[0][1] != 53 {
		t.Fatalf("expand = %v, want [{24 53}]", got)
	}
}

// stubFetcher is a MessageFetcher over a fixed seq→message table.
type stubFetcher struct {
	rows map[int]store.SessionMessage
	// calls records the ranges each query asked for.
	calls [][][2]int
}

func (f *stubFetcher) ListSessionMessagesBySeq(_ context.Context, _, _ string, ranges [][2]int) ([]store.SessionMessage, error) {
	f.calls = append(f.calls, ranges)
	seen := map[int]bool{}
	var out []store.SessionMessage
	for _, rg := range ranges {
		for seq := rg[0]; seq <= rg[1]; seq++ {
			if m, ok := f.rows[seq]; ok && !seen[seq] {
				seen[seq] = true
				out = append(out, m)
			}
		}
	}
	return out, nil
}

// TestFetchMessagesWidensOnZeroOverlap drives the full tool: the pointer
// covers seq 30-47 (noise), the conclusion lives at 50-52, expect carries
// the summary's keywords → the first fetch shows zero overlap, the tool
// widens once, and the reply contains the verbatim conclusion.
func TestFetchMessagesWidensOnZeroOverlap(t *testing.T) {
	f := &stubFetcher{rows: map[int]store.SessionMessage{
		30: {Seq: 30, Role: "user", Content: "完全无关的闲聊内容"},
		31: {Seq: 31, Role: "assistant", Content: "好的"},
		50: {Seq: 50, Role: "user", Content: "退款费改成 23"},
		51: {Seq: 51, Role: "assistant", Content: "已确认，退款费按 23 算"},
	}}
	r := &Registry{agentID: "a", userID: "u", msgFetcher: f}
	args, _ := json.Marshal(fetchMessagesArgs{
		SessionKey: "s-1",
		Segments:   [][2]int{{30, 47}},
		Expect:     "退款,费率",
	})
	out, err := makeFetchMessages(r)(context.Background(), args)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !strings.Contains(out, "退款费按 23 算") {
		t.Fatalf("widened fetch must surface the conclusion:\n%s", out)
	}
	if len(f.calls) != 2 {
		t.Fatalf("exactly one widening retry expected, got %d fetches", len(f.calls))
	}
	// The widened query must be the padded original, merged.
	widened := f.calls[1]
	if widened[0][0] != 24 || widened[0][1] != 53 {
		t.Fatalf("widened ranges = %v, want [{24 53}]", widened)
	}
}

// TestFetchMessagesNoWidenWithoutExpect: the fallback is opt-in via expect —
// a bare pointer fetch never triggers it (backward compatible).
func TestFetchMessagesNoWidenWithoutExpect(t *testing.T) {
	f := &stubFetcher{rows: map[int]store.SessionMessage{
		30: {Seq: 30, Role: "user", Content: "完全无关的闲聊内容"},
	}}
	r := &Registry{agentID: "a", userID: "u", msgFetcher: f}
	args, _ := json.Marshal(fetchMessagesArgs{SessionKey: "s-1", Segments: [][2]int{{30, 47}}})
	if _, err := makeFetchMessages(r)(context.Background(), args); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(f.calls) != 1 {
		t.Fatalf("bare fetch must not widen, got %d fetches", len(f.calls))
	}
}
