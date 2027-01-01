package tools

import (
	"strings"
	"testing"
	"time"

	"github.com/fluctio-ai/fluctio/internal/memtrust"
	"github.com/fluctio-ai/fluctio/internal/store"
)

func mkSum(id int64) store.ConversationSummary { return store.ConversationSummary{ID: id} }

// TestFuseSummariesRRFDualLaneHitRanksFirst: a summary found by both the
// FTS and the vector lane must outrank summaries found by only one lane,
// regardless of its rank inside either lane.
func TestFuseSummariesRRFDualLaneHitRanksFirst(t *testing.T) {
	fts := []store.ConversationSummary{mkSum(1), mkSum(2), mkSum(3), mkSum(4)}
	vec := []store.ConversationSummary{mkSum(5), mkSum(6), mkSum(2), mkSum(7)}

	out := FuseSummariesRRF(fts, vec, 0)
	if len(out) == 0 || out[0].ID != 2 {
		t.Fatalf("first = %v, want id=2 (present in both lanes)", firstID(out))
	}
}

// TestFuseSummariesRRFKeepsFtsOrderWithinLane: single-lane input must
// degrade to that lane's own order (rank fusion of one list = its order).
func TestFuseSummariesRRFKeepsFtsOrderWithinLane(t *testing.T) {
	fts := []store.ConversationSummary{mkSum(10), mkSum(20), mkSum(30)}
	out := FuseSummariesRRF(fts, nil, 0)
	if len(out) != 3 || out[0].ID != 10 || out[2].ID != 30 {
		t.Fatalf("order = %v, want [10 20 30]", idList(out))
	}
}

// TestFuseSummariesRRFLimitCapsAndTieBreaksById: the cap applies after
// fusion, and equal scores (same ranks in disjoint lanes) tie-break by ID
// deterministically.
func TestFuseSummariesRRFLimitCapsAndTieBreaksById(t *testing.T) {
	fts := []store.ConversationSummary{mkSum(9), mkSum(1)}
	vec := []store.ConversationSummary{mkSum(3), mkSum(7)}
	out := FuseSummariesRRF(fts, vec, 3)
	if len(out) != 3 {
		t.Fatalf("len = %d, want cap 3", len(out))
	}
	// rank-1 items from both lanes (ids 9 and 3) tie; the smaller ID wins.
	if out[0].ID != 3 {
		t.Fatalf("tie-break first = %d, want 3", out[0].ID)
	}
}

// TestApplyRelativeFloorDropsTail: with a strong best hit, hits below
// alpha×best must drop; the best hit always survives.
func TestApplyRelativeFloorDropsTail(t *testing.T) {
	hits := []store.ConversationSummary{mkSum(1), mkSum(2), mkSum(3), mkSum(4)}
	scores := map[int64]float64{1: 0.90, 2: 0.61, 3: 0.30, 4: 0.68}
	// floor = 0.75 × 0.90 = 0.675 → keeps 1 (0.90) and 4 (0.68); drops 2, 3.
	out := applyRelativeFloor(hits, scores, 0.75)
	if len(out) != 2 || out[0].ID != 1 || out[1].ID != 4 {
		t.Fatalf("kept = %v, want [1 4]", idList(out))
	}
}

// TestApplyRelativeFloorKeepsUnscoredAndDegenerate: hits without a score
// stay (no evidence to drop), and a single hit / empty scores pass through.
func TestApplyRelativeFloorKeepsUnscoredAndDegenerate(t *testing.T) {
	hits := []store.ConversationSummary{mkSum(1), mkSum(2), mkSum(3)}
	scores := map[int64]float64{1: 0.9}
	out := applyRelativeFloor(hits, scores, 0.75)
	if len(out) != 3 {
		t.Fatalf("unscored hits dropped: kept = %v, want all 3", idList(out))
	}
	single := applyRelativeFloor(hits[:1], nil, 0.75)
	if len(single) != 1 {
		t.Fatalf("single hit = %d, want passthrough 1", len(single))
	}
}

func firstID(list []store.ConversationSummary) int64 {
	if len(list) == 0 {
		return -1
	}
	return list[0].ID
}

func idList(list []store.ConversationSummary) []int64 {
	out := make([]int64, 0, len(list))
	for _, s := range list {
		out = append(out, s.ID)
	}
	return out
}

// 05 读侧组装 formatter tests (拍板 2026-12-31, 完整版).
func TestFormatSummaryResultsSupersedeHistory(t *testing.T) {
	hits := []store.ConversationSummary{
		{ID: 7, AgentID: "a", SessionKey: "s-new", Topic: "退款费率",
			Summary: "退款费按 23 算", Keywords: []string{"退款", "费率"},
			SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated"},
	}
	counts := map[int64]int{7: 1}
	events := map[int64][]store.SupersedeEvent{7: {{
		ID: 1, AgentID: "a", OldID: 3, NewID: 7,
		Reason: "费率 17→23", OldTopic: "退款费率",
		OldSummary: "退款费按 17 算", OldBasis: "user_stated", OldKind: "durable",
		OldCreatedAt: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
		CreatedAt:    time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
	}}}

	// Default (active-only): the hint line, no timeline.
	out := formatSummaryResults(hits, "退款", nil, summaryHistory{counts: counts})
	if !strings.Contains(out, "1 superseded history version") {
		t.Fatalf("hint line missing on a hit with history:\n%s", out)
	}
	if strings.Contains(out, "[旧版本]") {
		t.Fatalf("timeline must not render without include_history:\n%s", out)
	}

	// include_history=true: the full 变化过程 timeline.
	out = formatSummaryResults(hits, "退款", nil, summaryHistory{events: events})
	if !strings.Contains(out, "[旧版本] 退款费率 — 退款费按 17 算") {
		t.Fatalf("timeline must render the old snapshot:\n%s", out)
	}
	if !strings.Contains(out, "费率 17→23") {
		t.Fatalf("timeline must carry the recorded reason:\n%s", out)
	}
	if !strings.Contains(out, "durable｜用户确认｜更新于 2026-08-01") {
		t.Fatalf("timeline must carry the old version's trust+as-of label:\n%s", out)
	}

	// No history → no hint noise.
	out = formatSummaryResults(hits, "退款", nil, summaryHistory{})
	if strings.Contains(out, "superseded history") {
		t.Fatalf("clean hit must not carry a history hint:\n%s", out)
	}
}

// 05 best-effect additions: timeline carries the old session's fetch
// pointer; include_history works on the compact (>5 hits) path too.
func TestHistoryTimelineCarriesPointerAndCompact(t *testing.T) {
	ev := store.SupersedeEvent{
		ID: 1, OldID: 3, NewID: 7, Reason: "费率 17→23", OldTopic: "退款费率",
		OldSummary: "退款费按 17 算", OldSessionKey: "s-old", OldSeqStart: 5, OldSeqEnd: 9,
		OldCreatedAt: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
		CreatedAt:    time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
	}
	hits := []store.ConversationSummary{{ID: 7, SessionKey: "s-new", Topic: "退款费率", Summary: "退款费按 23 算", Basis: "user_stated"}}
	events := map[int64][]store.SupersedeEvent{7: {ev}}

	out := formatSummaryResults(hits, "退款", nil, summaryHistory{events: events})
	if !strings.Contains(out, "[session_key=s-old segments=5-9]") {
		t.Fatalf("timeline must render the old version's fetch pointer:\n%s", out)
	}

	// Compact path: hint + timeline render when include_history supplied.
	compactHits := make([]store.ConversationSummary, 6)
	for i := range compactHits {
		compactHits[i] = store.ConversationSummary{ID: int64(i + 1), SessionKey: "s", Topic: "t", Summary: "s"}
	}
	compactHits[0] = hits[0]
	compact := formatSummaryCompact(compactHits, "退款", nil, summaryHistory{events: events})
	if !strings.Contains(compact, "1 history version(s)") {
		t.Fatalf("compact row must carry the history hint:\n%s", compact)
	}
	if !strings.Contains(compact, "[旧版本] 退款费率 — 退款费按 17 算") {
		t.Fatalf("compact include_history must render the timeline:\n%s", compact)
	}
	if !strings.Contains(compact, "[session_key=s-old segments=5-9]") {
		t.Fatalf("compact timeline must carry the old pointer:\n%s", compact)
	}
}

// 06A formatter regression: the FULL-results formatter must render the
// [FACT] lines (this was silently missing once — the simplify pass caught
// it; the compact path had its own copy).
func TestFormatSummaryResultsFacts(t *testing.T) {
	hits := []store.ConversationSummary{{ID: 7, SessionKey: "s", Topic: "退款费率", Summary: "按 23 算", Basis: "user_stated"}}
	facts := []store.Fact{{
		Key: "refund.fee", Value: "23", Basis: "user_stated", Scope: "prod",
		UpdatedAt: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
	}}
	out := formatSummaryResults(hits, "退款", facts, summaryHistory{})
	if !strings.Contains(out, "[FACT] refund.fee = 23 (用户确认 scope=prod, 更新于 2026-12-31)") {
		t.Fatalf("full formatter must render [FACT] lines with trust/scope/date:\n%s", out)
	}
	if strings.Index(out, "[FACT]") > strings.Index(out, "--- Summary 1") {
		t.Fatalf("facts must render BEFORE the summary bodies:\n%s", out)
	}
	compact := formatSummaryCompact(append(hits, store.ConversationSummary{ID: 8, SessionKey: "s", Topic: "t", Summary: "s"}),
		"退款", facts, summaryHistory{})
	if !strings.Contains(compact, "[FACT] refund.fee = 23") {
		t.Fatalf("compact formatter must render [FACT] lines:\n%s", compact)
	}
}

// TestFormatSummaryCompactTrustRules pins 07-2 on the compact (>5 hits)
// path, which used to diverge from the full formatter: assistant_inferred
// entries rank after confirmed ones and carry their trust label, and the
// shared unconfirmed-memory directive heads the result.
func TestFormatSummaryCompactTrustRules(t *testing.T) {
	hits := make([]store.ConversationSummary, 6)
	for i := range hits {
		hits[i] = store.ConversationSummary{
			ID: int64(i + 1), SessionKey: "s", Topic: "推测条目", Summary: "内容",
			Kind: "durable", Basis: "assistant_inferred",
			UpdatedAt: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
		}
	}
	hits[0].Topic, hits[0].Basis = "用户确认的规则", "user_stated"

	out := formatSummaryCompact(hits, "规则", nil, summaryHistory{})
	if !strings.Contains(out, memtrust.UnconfirmedMemoryDirective) {
		t.Fatalf("compact result must carry the shared trust directive:\n%s", out)
	}
	if !strings.Contains(out, "助手推断（未确认）") || !strings.Contains(out, "用户确认") {
		t.Fatalf("compact rows must carry their trust label:\n%s", out)
	}
	if strings.Index(out, "用户确认的规则") > strings.Index(out, "推测条目") {
		t.Fatalf("confirmed entries must rank before assistant_inferred ones:\n%s", out)
	}
}
