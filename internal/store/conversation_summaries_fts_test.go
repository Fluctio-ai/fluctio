package store

import (
	"context"
	"testing"
)

// TestSearchConversationSummariesFTSScanShape guards the column-list/Scan
// alignment of the FTS search: every SELECT must list exactly what
// scanConversationSummaries reads (17 columns). A doubled append or a
// missed column list fails here with "expected N destination arguments"
// instead of silently returning zero hits in production (2026-08-18: a
// double `, kind, superseded_by` append made every memory recall return
// empty while all other tests stayed green).
func TestSearchConversationSummariesFTSScanShape(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	seed := []ConversationSummary{
		{AgentID: "a1", SessionKey: "s1", Topic: "SQLite WAL 模式原理",
			Summary: "SQLite WAL 模式的原理是修改写入独立 WAL 文件", Keywords: []string{"sqlite", "wal"},
			SeqStart: 1, SeqEnd: 5, Kind: "durable"},
		{AgentID: "a1", SessionKey: "s2", Topic: "无关主题",
			Summary: "完全无关的内容 rust async", Keywords: []string{"rust"},
			SeqStart: 1, SeqEnd: 2, Kind: "episodic"},
	}
	ids := make([]int64, 0, len(seed))
	for _, s := range seed {
		id, err := db.InsertConversationSummary(ctx, s)
		if err != nil {
			t.Fatalf("insert %s: %v", s.Topic, err)
		}
		ids = append(ids, id)
	}

	// Lexical match must surface the SQLite row (and not the unrelated one).
	hits, err := db.SearchConversationSummariesFTS(ctx, "a1", "SQLite WAL", 10)
	if err != nil {
		t.Fatalf("fts: %v", err)
	}
	if len(hits) != 1 || hits[0].Topic != "SQLite WAL 模式原理" {
		t.Fatalf("hits = %d (first topic %q), want 1 hit SQLite WAL 模式原理", len(hits), firstTopicOr(hits))
	}

	// 05 head-lift (拍板 2026-12-31 完整版): a query matching ONLY the
	// superseded old row resolves to its ACTIVE head — the old row itself
	// never surfaces, the head does (marked MatchedViaSuperseded). This is
	// what makes old-wording queries ("退费") reach the current truth.
	flipped, err := db.MarkSummarySupersededWithEvent(ctx, SupersedeEvent{AgentID: "a1", OldID: ids[0], NewID: ids[1]})
	if err != nil || !flipped {
		t.Fatalf("supersede: flipped=%v err=%v", flipped, err)
	}
	hits, err = db.SearchConversationSummariesFTS(ctx, "a1", "SQLite WAL", 10)
	if err != nil {
		t.Fatalf("fts after supersede: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != ids[1] || !hits[0].MatchedViaSuperseded {
		t.Fatalf("old-wording query must lift to the active head %d (marked), got %d hits: %+v",
			ids[1], len(hits), firstHitIDOrNone(hits))
	}
	for _, h := range hits {
		if h.ID == ids[0] {
			t.Fatalf("superseded row surfaced as itself")
		}
	}
}

func firstHitIDOrNone(hits []ConversationSummary) []int64 {
	out := make([]int64, len(hits))
	for i, h := range hits {
		out[i] = h.ID
	}
	return out
}

func firstTopicOr(hits []ConversationSummary) string {
	if len(hits) == 0 {
		return ""
	}
	return hits[0].Topic
}

// TestListConversationSummariesNeedingVectorScanShape guards the sqlite
// JOIN branch of the vector-backfill picker the same way the FTS test
// above guards the search: its s.-prefixed column list must carry
// kind + superseded_by too. The 2026-08 migration added those columns to
// every other SELECT but this one, so every sqlite backfill pass died on
// Scan with 15 columns vs 17 destinations instead of picking up rows.
func TestListConversationSummariesNeedingVectorScanShape(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	id, err := db.InsertConversationSummary(ctx, ConversationSummary{
		AgentID: "a1", SessionKey: "s1", Topic: "回填目标",
		Summary: "无向量的摘要应被向量回填选中", Keywords: []string{"vec"},
		SeqStart: 1, SeqEnd: 2, Kind: "durable",
	})
	if err != nil {
		t.Fatalf("insert: %v", err)
	}

	pending, err := db.ListConversationSummariesNeedingVector(ctx, "", 10)
	if err != nil {
		t.Fatalf("needing vector: %v", err)
	}
	found := false
	for _, p := range pending {
		if p.ID == id {
			found = true
			if p.Kind != "durable" || p.Topic != "回填目标" {
				t.Fatalf("misaligned scan: kind=%q topic=%q", p.Kind, p.Topic)
			}
		}
	}
	if !found {
		t.Fatalf("inserted summary not returned by the backfill picker")
	}
}

// Chinese queries carry no spaces: the old strings.Fields pre-filter
// turned a whole sentence into one unmatchable term, so the recall lane
// returned nothing and injected no memory for CJK users. The pre-filter
// now reuses the scorer's CJK bigram tokenizer.
func TestSearchConversationSummariesFTSCJKBigramQuery(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	seed := []ConversationSummary{
		{AgentID: "a1", SessionKey: "s1", Topic: "周报需单独一行标注出报日期",
			Summary: "用户要求销售周报在正文开始前单独写一行出报日期", Keywords: []string{"周报", "日期"},
			SeqStart: 1, SeqEnd: 5, Kind: "durable"},
		{AgentID: "a1", SessionKey: "s2", Topic: "无关主题",
			Summary: "完全无关的内容", Keywords: []string{},
			SeqStart: 1, SeqEnd: 2, Kind: "episodic"},
	}
	for _, s := range seed {
		if _, err := db.InsertConversationSummary(ctx, s); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	// No spaces anywhere in the query.
	hits, err := db.SearchConversationSummariesFTS(ctx, "a1",
		"这是本周的客服数据，给我整理一份客服周报，存到 report.md", 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits) == 0 || hits[0].Topic != "周报需单独一行标注出报日期" {
		t.Fatalf("hits=%d first=%q, want the 周报 summary recalled first",
			len(hits), firstTopicOr(hits))
	}
	for _, h := range hits {
		if h.Topic == "无关主题" {
			t.Fatalf("unrelated summary passed the pre-filter")
		}
	}
}
