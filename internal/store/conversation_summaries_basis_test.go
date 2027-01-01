package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Tests for the trust/authority + time-semantics decisions (06/07/08/09,
// 拍板 2026-12-31).

func TestNormalizeSummaryBasis(t *testing.T) {
	for in, want := range map[string]string{
		"user_stated":        "user_stated",
		"USER_STATED":        "user_stated",
		"approved_decision":  "approved_decision",
		"assistant_inferred": "assistant_inferred",
		"evidence":           "evidence",
		"":                   "",
		"nonsense":           "",
	} {
		if got := NormalizeSummaryBasis(in); got != want {
			t.Fatalf("NormalizeSummaryBasis(%q) = %q, want %q", in, got, want)
		}
	}
	// Legacy '' behaves as user_stated on the read side (拍板 07-3).
	var legacy ConversationSummary
	if got := EffectiveSummaryBasis(legacy); got != SummaryBasisUserStated {
		t.Fatalf("legacy basis = %q, want user_stated", got)
	}
}

func TestSummaryBasisAuthorityOrdering(t *testing.T) {
	// user tiers outrank evidence; evidence outranks assistant inference;
	// assistant_inferred may only replace its own kind (07-4).
	u := SummaryBasisAuthority(SummaryBasisUserStated)
	d := SummaryBasisAuthority(SummaryBasisApprovedDecision)
	e := SummaryBasisAuthority(SummaryBasisEvidence)
	i := SummaryBasisAuthority(SummaryBasisAssistantInferred)
	if !(u == d && d > e && e > i) {
		t.Fatalf("authority ordering wrong: user=%d decision=%d evidence=%d inferred=%d", u, d, e, i)
	}
	// user_stated is never overwritten by assistant_inferred.
	if i >= u {
		t.Fatalf("assistant_inferred must not be able to supersede user_stated")
	}
}

func TestInsertConversationSummaryBasisAndUpdatedAt(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	id, err := db.InsertConversationSummary(ctx, ConversationSummary{
		AgentID: "a1", SessionKey: "s1", Topic: "退款费率",
		Summary: "用户确认退款费按 23 算", Keywords: []string{"退款"},
		SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated",
	})
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	got, err := db.GetConversationSummariesByIDs(ctx, []int64{id})
	if err != nil || len(got) != 1 {
		t.Fatalf("load: %v (%d rows)", err, len(got))
	}
	if EffectiveSummaryBasis(got[0]) != SummaryBasisUserStated {
		t.Fatalf("basis round-trip = %q, want user_stated", got[0].Basis)
	}
	if got[0].UpdatedAt.IsZero() {
		t.Fatalf("insert must stamp updated_at (08)")
	}

	// Rewrite (upsert) refreshes updated_at and decays access_count (08).
	if err := db.IncrementConversationSummaryAccess(ctx, []int64{id}); err != nil {
		t.Fatalf("increment: %v", err)
	}
	if _, err := db.InsertConversationSummary(ctx, ConversationSummary{
		AgentID: "a1", SessionKey: "s1", Topic: "退款费率",
		Summary: "用户确认退款费按 23 算（改用 25）", Keywords: []string{"退款"},
		SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated",
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	got, err = db.GetConversationSummariesByIDs(ctx, []int64{id})
	if err != nil || len(got) != 1 {
		t.Fatalf("reload: %v", err)
	}
	if got[0].AccessCount != 0 { // 1 / 2 = 0 (integer decay)
		t.Fatalf("rewrite must decay access_count (08-2), got %d", got[0].AccessCount)
	}
	if !strings.Contains(got[0].Summary, "25") {
		t.Fatalf("rewrite must replace content, got %q", got[0].Summary)
	}
}

func TestApplyConflictDemotion(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	old := now.AddDate(0, -1, 0)

	// Case 1: same topic, user_stated newer beats assistant_inferred older.
	batch := []ConversationSummary{
		{ID: 1, Topic: "退款费率", Keywords: []string{"退款", "费率"}, Basis: "assistant_inferred",
			Kind: "durable", UpdatedAt: old},
		{ID: 2, Topic: "退款费率", Keywords: []string{"退款", "费率"}, Basis: "user_stated",
			Kind: "durable", UpdatedAt: now},
	}
	out := ApplyConflictDemotion(append([]ConversationSummary{}, batch...))
	var demoted *ConversationSummary
	for i := range out {
		if out[i].ID == 1 {
			if !out[i].ConflictDemoted {
				t.Fatalf("older assistant_inferred row must be demoted")
			}
			if !strings.Contains(out[i].ConflictNote, "可能为旧版本") {
				t.Fatalf("demotion note missing: %q", out[i].ConflictNote)
			}
			demoted = &out[i]
		}
		if out[i].ID == 2 && out[i].ConflictDemoted {
			t.Fatalf("newer user_stated row must not be demoted")
		}
	}
	if demoted == nil {
		t.Fatalf("row 1 missing from output — 读时不删条, only annotate")
	}

	// Case 2: both user_stated, same updated day → both kept with a
	// conflict note, neither demoted (拍板 09).
	batch2 := []ConversationSummary{
		{ID: 3, Topic: "发货时间", Keywords: []string{"发货"}, Basis: "user_stated", UpdatedAt: now},
		{ID: 4, Topic: "发货时间", Keywords: []string{"发货"}, Basis: "user_stated", UpdatedAt: now.Add(2 * time.Hour)},
	}
	out2 := ApplyConflictDemotion(batch2)
	for _, s := range out2 {
		if s.ConflictDemoted {
			t.Fatalf("same-day user_stated tie must not demote either side, id=%d", s.ID)
		}
		if !strings.Contains(s.ConflictNote, "冲突") {
			t.Fatalf("tie must carry a conflict note, id=%d: %q", s.ID, s.ConflictNote)
		}
	}

	// Unrelated entries stay untouched.
	out3 := ApplyConflictDemotion([]ConversationSummary{
		{ID: 5, Topic: "天气", Keywords: []string{"天气"}, Basis: "evidence"},
		{ID: 6, Topic: "午餐", Keywords: []string{"午饭"}, Basis: "evidence"},
	})
	for _, s := range out3 {
		if s.ConflictDemoted || s.ConflictNote != "" {
			t.Fatalf("unrelated entries must not be flagged, id=%d", s.ID)
		}
	}
}

func TestEpisodicAgeDecayInRerank(t *testing.T) {
	// 09: episodic rows decay with age; durable rows are NOT demoted by
	// age alone. Two otherwise-identical rows differing only in kind+age:
	// the old durable one must still outrank (or tie with) a fresh
	// episodic twin on pure base score.
	now := time.Now()
	oldDurable := ConversationSummary{
		ID: 1, Topic: "部署流程", Keywords: []string{"部署"}, Kind: "durable",
		Summary: "部署需要先跑测试", CreatedAt: now.AddDate(0, -3, 0), Importance: 5,
	}
	oldEpisodic := ConversationSummary{
		ID: 2, Topic: "部署演练", Keywords: []string{"部署"}, Kind: "episodic",
		Summary: "部署演练记录", CreatedAt: now.AddDate(0, -3, 0), Importance: 5,
	}
	freshEpisodic := ConversationSummary{
		ID: 3, Topic: "无关主题", Keywords: []string{"别的"}, Kind: "episodic",
		Summary: "另一个话题", CreatedAt: now, Importance: 5,
	}
	got := reRankSummaries([]ConversationSummary{oldDurable, oldEpisodic, freshEpisodic}, "部署", 10)
	ranks := map[int64]int{}
	for i, s := range got {
		ranks[s.ID] = i + 1
	}
	if ranks[1] > ranks[2] {
		t.Fatalf("3-month-old durable must not age-decay below its episodic twin (09)")
	}
	if ranks[2] < ranks[3] {
		t.Fatalf("3-month-old episodic must decay below a fresh one (ranks: %v)", ranks)
	}
}

// TestRecallDebugHitNoteRoundTrip pins the 09 verdict visibility: the
// conflict/demotion note written into RecallDebugHit must survive the
// recall_debug_events JSON round-trip, so "which entry was demoted and why"
// is answerable from stored events without a re-run.
func TestRecallDebugHitNoteRoundTrip(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	err := db.InsertRecallDebugEvent(ctx, RecallDebugEvent{
		AgentID: "a1", Lane: "memory_search", Trigger: "tool", Query: "退款费率",
		Hits: []RecallDebugHit{
			{ID: "7", HitType: "both", Note: "（可能为旧版本，更新于 2026-12-01）"},
			{ID: "8", HitType: "fts"},
		},
	})
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	events, err := db.ListRecallDebugEvents(ctx, "a1", "memory_search", 10, 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("list: %v (%d events)", err, len(events))
	}
	hits := events[0].Hits
	if len(hits) != 2 {
		t.Fatalf("hits = %d, want 2", len(hits))
	}
	if hits[0].Note != "（可能为旧版本，更新于 2026-12-01）" {
		t.Fatalf("note round-trip failed: %q", hits[0].Note)
	}
	if hits[1].Note != "" {
		t.Fatalf("clean hit must carry no note, got %q", hits[1].Note)
	}
}

// 05 读侧组装 tests (拍板 2026-12-31, 完整版).

func TestSupersedeEventChainAndDangling(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	// v1 → v2 → v3: two supersede flips ending at v3 (active).
	v1, _ := db.InsertConversationSummary(ctx, ConversationSummary{
		AgentID: "a1", SessionKey: "s1", Topic: "退款费率",
		Summary: "退款费按 17 算", Keywords: []string{"退款", "费率"},
		SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated",
	})
	v2, _ := db.InsertConversationSummary(ctx, ConversationSummary{
		AgentID: "a1", SessionKey: "s2", Topic: "退款费率",
		Summary: "退款费按 20 算", Keywords: []string{"退款", "费率"},
		SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated",
	})
	v3, _ := db.InsertConversationSummary(ctx, ConversationSummary{
		AgentID: "a1", SessionKey: "s3", Topic: "退款费率",
		Summary: "退款费按 23 算", Keywords: []string{"退款", "费率"},
		SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated",
	})
	f1, err := db.MarkSummarySupersededWithEvent(ctx, SupersedeEvent{
		AgentID: "a1", OldID: v1, NewID: v2, Reason: "费率 17→20",
	})
	if err != nil || !f1 {
		t.Fatalf("flip v1: %v flipped=%v", err, f1)
	}
	f2, err := db.MarkSummarySupersededWithEvent(ctx, SupersedeEvent{
		AgentID: "a1", OldID: v2, NewID: v3, Reason: "费率 20→23",
	})
	if err != nil || !f2 {
		t.Fatalf("flip v2: %v flipped=%v", err, f2)
	}
	// A second flip attempt on v1 must be refused (first-wins) and write
	// no duplicate event.
	f3, err := db.MarkSummarySupersededWithEvent(ctx, SupersedeEvent{
		AgentID: "a1", OldID: v1, NewID: v3, Reason: "double flip",
	})
	if err != nil || f3 {
		t.Fatalf("second flip must be refused, got flipped=%v err=%v", f3, err)
	}

	// Timeline for the active row: both events, oldest first.
	evs, err := db.ListSupersedeHistory(ctx, "a1", v3, 10)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(evs) != 2 {
		t.Fatalf("events = %d, want 2 (A→B, B→C)", len(evs))
	}
	if evs[0].Reason != "费率 17→20" || evs[1].Reason != "费率 20→23" {
		t.Fatalf("timeline order/content wrong: %q then %q", evs[0].Reason, evs[1].Reason)
	}
	if evs[0].OldSummary != "退款费按 17 算" {
		t.Fatalf("event must snapshot the old version's content: %q", evs[0].OldSummary)
	}

	// Dangling: prune physically deletes the superseded rows; the timeline
	// must survive intact off its own snapshots (05 悬空引用).
	if _, err := db.db.ExecContext(ctx,
		`DELETE FROM conversation_summaries WHERE id IN (?, ?)`, v1, v2); err != nil {
		t.Fatalf("prune old rows: %v", err)
	}
	evs2, err := db.ListSupersedeHistory(ctx, "a1", v3, 10)
	if err != nil || len(evs2) != 2 {
		t.Fatalf("dangling timeline: %v (%d events), want 2 events after physical prune", err, len(evs2))
	}
}

// 06A facts 小表 tests (拍板后重启 2026-12-31).

func TestUpsertFactMiscoverageRules(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	// Plain insert.
	id1, err := db.UpsertFact(ctx, Fact{AgentID: "a1", Key: "refund.fee", Value: "17", Basis: "user_stated", SummaryID: 1})
	if err != nil || id1 == 0 {
		t.Fatalf("insert: %v (%d)", err, id1)
	}
	// Same key+scope same value → refresh, no new row.
	id2, err := db.UpsertFact(ctx, Fact{AgentID: "a1", Key: "refund.fee", Value: "17", SummaryID: 2})
	if err != nil || id2 != id1 {
		t.Fatalf("same value must refresh the same row, got id %d vs %d (err %v)", id2, id1, err)
	}
	// New value → new row + old row superseded.
	id3, err := db.UpsertFact(ctx, Fact{AgentID: "a1", Key: "refund.fee", Value: "23", Basis: "user_stated", SummaryID: 3})
	if err != nil || id3 == id1 {
		t.Fatalf("new value must insert a new row, got %d (err %v)", id3, err)
	}
	act, _ := db.ListActiveFacts(ctx, "a1", 10)
	if len(act) != 1 || act[0].Value != "23" {
		t.Fatalf("active facts = %+v, want exactly the new value", act)
	}
	if act[0].SupersededByFactID != 0 || act[0].ID != id3 {
		t.Fatalf("active row wrong: %+v", act[0])
	}
	// Scope isolation: prod value must not touch the unscoped one.
	if _, err := db.UpsertFact(ctx, Fact{AgentID: "a1", Key: "refund.fee", Scope: "prod", Value: "17"}); err != nil {
		t.Fatalf("scoped insert: %v", err)
	}
	act, _ = db.ListActiveFacts(ctx, "a1", 10)
	if len(act) != 2 {
		t.Fatalf("scoped rows must coexist: %+v", act)
	}
	// Invalid keys are dropped silently (0, nil).
	if id, err := db.UpsertFact(ctx, Fact{AgentID: "a1", Key: "  ", Value: "x"}); err != nil || id != 0 {
		t.Fatalf("invalid key must be dropped, got %d %v", id, err)
	}
}

func TestListFactsForQueryMatches(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	// Parent summary carries the Chinese keywords the query will use.
	parent := ConversationSummary{
		AgentID: "a1", SessionKey: "s1", Topic: "退款费率",
		Summary: "退款费按 23 算", Keywords: []string{"退款", "费率"},
		SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated",
	}
	pid, _ := db.InsertConversationSummary(ctx, parent)
	if _, err := db.UpsertFact(ctx, Fact{AgentID: "a1", Key: "refund.fee", Value: "23", Basis: "user_stated", SummaryID: pid}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	// English query: key-segment match.
	got, err := db.ListFactsForQuery(ctx, "a1", "refund fee", 4)
	if err != nil || len(got) != 1 || got[0].Value != "23" {
		t.Fatalf("key-segment match: %v (%+v)", err, got)
	}
	// Chinese query: parent-summary keyword match.
	got, err = db.ListFactsForQuery(ctx, "a1", "退款费是多少", 4)
	if err != nil || len(got) != 1 || got[0].Key != "refund.fee" {
		t.Fatalf("parent-keyword match: %v (%+v)", err, got)
	}
	// Unrelated query → no facts.
	got, _ = db.ListFactsForQuery(ctx, "a1", "天气怎么样", 4)
	if len(got) != 0 {
		t.Fatalf("unrelated query must not match: %+v", got)
	}
}

// 05 head-lift: multi-hop chains resolve to the active head, old-wording
// queries reach current truth, old rows never surface as themselves.
func TestFTSHeadLiftMultiHop(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	old1, _ := db.InsertConversationSummary(ctx, ConversationSummary{
		AgentID: "a1", SessionKey: "s1", Topic: "退款费率",
		Summary: "用户确认退费按 17 算", Keywords: []string{"退费"}, SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated",
	})
	old2, _ := db.InsertConversationSummary(ctx, ConversationSummary{
		AgentID: "a1", SessionKey: "s2", Topic: "退款费率",
		Summary: "用户确认退费按 20 算", Keywords: []string{"退费"}, SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated",
	})
	head, _ := db.InsertConversationSummary(ctx, ConversationSummary{
		AgentID: "a1", SessionKey: "s3", Topic: "退款费率",
		Summary: "用户确认按 23 算", Keywords: []string{"费率"}, SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated",
	})
	db.MarkSummarySupersededWithEvent(ctx, SupersedeEvent{AgentID: "a1", OldID: old1, NewID: old2, Reason: "17→20"})
	db.MarkSummarySupersededWithEvent(ctx, SupersedeEvent{AgentID: "a1", OldID: old2, NewID: head, Reason: "20→23"})

	// Query uses ONLY the old wording 退费 — the head's own text/keywords
	// don't contain it; the head must still surface via the 2-hop lift.
	hits, err := db.SearchConversationSummariesFTS(ctx, "a1", "退费规则", 10)
	if err != nil {
		t.Fatalf("fts: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != head || !hits[0].MatchedViaSuperseded {
		t.Fatalf("2-hop old-wording query must lift to active head %d, got %v", head, firstHitIDOrNone(hits))
	}
}

// 06A fact authority gate: assistant_inferred must not overwrite a
// user_stated fact (07-4 applies to facts too).
func TestUpsertFactAuthorityGate(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	if _, err := db.UpsertFact(ctx, Fact{AgentID: "a1", Key: "refund.fee", Value: "23", Basis: "user_stated"}); err != nil {
		t.Fatalf("seed fact: %v", err)
	}
	_, err := db.UpsertFact(ctx, Fact{AgentID: "a1", Key: "refund.fee", Value: "99", Basis: "assistant_inferred"})
	if !errors.Is(err, ErrFactAuthorityDenied) {
		t.Fatalf("assistant_inferred must be refused over user_stated, got err=%v", err)
	}
	act, _ := db.ListActiveFacts(ctx, "a1", 10)
	if len(act) != 1 || act[0].Value != "23" {
		t.Fatalf("old value must survive the refused write: %+v", act)
	}
	// User-tier rewrite still allowed.
	if _, err := db.UpsertFact(ctx, Fact{AgentID: "a1", Key: "refund.fee", Value: "25", Basis: "user_stated"}); err != nil {
		t.Fatalf("same-tier rewrite must pass: %v", err)
	}
}

// 05 vector-lane head lift: mixed active+superseded ids resolve to heads.
func TestLiftSupersededIDs(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	oldID, _ := db.InsertConversationSummary(ctx, ConversationSummary{
		AgentID: "a1", SessionKey: "s1", Topic: "费率", Summary: "按 17 算", SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated",
	})
	headID, _ := db.InsertConversationSummary(ctx, ConversationSummary{
		AgentID: "a1", SessionKey: "s2", Topic: "费率", Summary: "按 23 算", SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated",
	})
	otherID, _ := db.InsertConversationSummary(ctx, ConversationSummary{
		AgentID: "a1", SessionKey: "s3", Topic: "其他", Summary: "无关", SeqStart: 1, SeqEnd: 2, Kind: "episodic",
	})
	db.MarkSummarySupersededWithEvent(ctx, SupersedeEvent{AgentID: "a1", OldID: oldID, NewID: headID})

	got, err := db.LiftSupersededIDs(ctx, "a1", []int64{oldID, otherID})
	if err != nil {
		t.Fatalf("lift: %v", err)
	}
	// Heads only: the active row (otherID) is the caller's job — memory_search
	// fetches active rows itself and merges via AppendLiftedHeads.
	if len(got) != 1 || got[0].ID != headID {
		t.Fatalf("lifted = %+v, want only the active head %d", got, headID)
	}
	// The shared merge: a head already among the candidates is not added
	// twice; a new one is appended once and flagged.
	active := []ConversationSummary{{ID: otherID}, {ID: headID}}
	merged := AppendLiftedHeads(active, append(append([]ConversationSummary{}, got...), got...))
	if len(merged) != 2 {
		t.Fatalf("heads already present or duplicated must not be appended: %+v", merged)
	}
	fresh := AppendLiftedHeads([]ConversationSummary{{ID: otherID}}, got)
	if len(fresh) != 2 || fresh[1].ID != headID || !fresh[1].MatchedViaSuperseded {
		t.Fatalf("missing head must be appended once and flagged: %+v", fresh)
	}
}

// The shared vector read path fetches each starting row once, returns active
// rows and lifted heads together, and batch-counts the same history chain.
func TestGetActiveSummariesWithHeadsAndCounts(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	v1, _ := db.InsertConversationSummary(ctx, ConversationSummary{AgentID: "a1", SessionKey: "s1", Summary: "v1", SeqStart: 1, SeqEnd: 1})
	v2, _ := db.InsertConversationSummary(ctx, ConversationSummary{AgentID: "a1", SessionKey: "s2", Summary: "v2", SeqStart: 1, SeqEnd: 1})
	head, _ := db.InsertConversationSummary(ctx, ConversationSummary{AgentID: "a1", SessionKey: "s3", Summary: "head", SeqStart: 1, SeqEnd: 1})
	other, _ := db.InsertConversationSummary(ctx, ConversationSummary{AgentID: "a1", SessionKey: "s4", Summary: "other", SeqStart: 1, SeqEnd: 1})
	db.MarkSummarySupersededWithEvent(ctx, SupersedeEvent{AgentID: "a1", OldID: v1, NewID: v2})
	db.MarkSummarySupersededWithEvent(ctx, SupersedeEvent{AgentID: "a1", OldID: v2, NewID: head})

	got, err := db.GetActiveSummariesWithHeads(ctx, "a1", []int64{v1, v2, head, other})
	if err != nil {
		t.Fatalf("active with heads: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("active+lifted rows = %+v, want head and independent active row", got)
	}
	seen := map[int64]bool{}
	for _, r := range got {
		seen[r.ID] = true
	}
	if !seen[head] || !seen[other] {
		t.Fatalf("missing active rows in %+v", got)
	}
	counts, err := db.CountSupersedeHistory(ctx, "a1", []int64{head, other}, 10)
	if err != nil {
		t.Fatalf("count history: %v", err)
	}
	if counts[head] != 2 || counts[other] != 0 {
		t.Fatalf("history counts = %v, want head=2 other=0", counts)
	}
}

// TestApplyConflictDemotionClearsStaleVerdicts pins the "Idempotent" claim
// in the doc comment: verdicts are recomputed from scratch per batch. A row
// demoted in one batch (the FTS top-K inside reRankSummaries) that reaches
// the next batch (memory_search's fused pool) WITHOUT its conflict partner
// must come back clean — a stale ConflictDemoted silently excluded it from
// reinforcement.
func TestApplyConflictDemotionClearsStaleVerdicts(t *testing.T) {
	old := ConversationSummary{ID: 1, Topic: "退款费率", Keywords: []string{"退款"},
		UpdatedAt: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}
	newer := ConversationSummary{ID: 2, Topic: "退款费率", Keywords: []string{"退款"},
		UpdatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}

	batch := ApplyConflictDemotion([]ConversationSummary{old, newer})
	if !batch[0].ConflictDemoted || batch[0].ConflictNote == "" {
		t.Fatalf("older same-topic row must be demoted: %+v", batch[0])
	}
	// Same batch again: stable.
	again := ApplyConflictDemotion(append([]ConversationSummary{}, batch...))
	if !again[0].ConflictDemoted || again[1].ConflictDemoted || again[1].ConflictNote != "" {
		t.Fatalf("verdicts must be stable across runs: %+v", again)
	}
	// Without the partner the stale verdict must not survive — neither in a
	// multi-row batch nor as a lone row.
	solo := ApplyConflictDemotion([]ConversationSummary{batch[0]})
	if solo[0].ConflictDemoted || solo[0].ConflictNote != "" {
		t.Fatalf("stale demotion survived into a batch without the conflict partner: %+v", solo[0])
	}
}
