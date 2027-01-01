package agent

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/store"
)

// Integration tests for the 06 选项 B supersedes candidates + 07-4
// server-side authority gate (拍板 2026-12-31), driven through the real
// persistConversationSummary pipeline with a scripted extractor.
//
// Fixture: the outdated rule lives in another session, backdated past the
// 15 most recent rows — so the candidate pool only reaches it through the
// FTS-similarity expansion (the transcript mentions 退款费, the old row's
// keywords match, the 15 fillers don't).

func setupSupersedeFixture(t *testing.T) (*store.DBStore, int64) {
	t.Helper()
	ctx := context.Background()
	db, err := store.NewDBStore("sqlite", filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	oldID, err := db.InsertConversationSummary(ctx, store.ConversationSummary{
		AgentID: "agt", SessionKey: "s-old", Topic: "退款费率",
		Summary: "用户确认退款费按 17 算", Keywords: []string{"退款", "费率"},
		SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated",
	})
	if err != nil {
		t.Fatalf("seed old summary: %v", err)
	}
	// Backdate past the fillers so the recent-15 window can't include it:
	// reaching the candidate pool must go through the 06B similar-expansion.
	if _, err := db.DB().ExecContext(ctx,
		`UPDATE conversation_summaries SET created_at = '2026-01-01 00:00:00', updated_at = '2026-01-01 00:00:00' WHERE id = ?`,
		oldID); err != nil {
		t.Fatalf("backdate: %v", err)
	}
	// 15 unrelated fresh rows fill the recent window entirely.
	for i := 0; i < 15; i++ {
		if _, err := db.InsertConversationSummary(ctx, store.ConversationSummary{
			AgentID: "agt", SessionKey: fmt.Sprintf("s-filler-%d", i),
			Topic: fmt.Sprintf("无关主题%d", i), Summary: "内容完全无关 天气 rust 出行",
			Keywords: []string{"无关"}, SeqStart: 1, SeqEnd: 2, Kind: "episodic",
		}); err != nil {
			t.Fatalf("seed filler %d: %v", i, err)
		}
	}
	// The session being summarized: an explicit rule change turn.
	for _, m := range []store.SessionMessage{
		{Seq: 0, Role: "user", Content: "退款费改成 23，以后都按 23", LLMVisible: true},
		{Seq: 0, Role: "assistant", Content: "好的，退款费已更新为 23", LLMVisible: true},
	} {
		if err := db.AppendSessionMessage(ctx, "agt", "s-new", m); err != nil {
			t.Fatalf("seed message: %v", err)
		}
	}
	return db, oldID
}

func supersedeFixtureTopicsJSON(oldID int64, basis string) string {
	// AppendSessionMessage assigns seq from 0, so the seeded two-message
	// window is [0..1] and the LLM's segments must stay inside it
	// (validateTopics drops out-of-window segments).
	return `{"topics":[{"topic":"退款费率","summary":"用户现在确认退款费按 23 算","keywords":["退款","费率"],` +
		`"importance":5,"kind":"durable","basis":"` + basis + `",` +
		`"supersedes":[{"old_id":` + strconv.FormatInt(oldID, 10) + `,"reason":"费率从 17 变更为 23"}],` +
		`"segments":[{"s":0,"e":1}]}]}`
}

// TestTranscriptTailIsBounded pins the embedding input of the 06B
// candidate-similarity probe. It used to hand the WHOLE window transcript
// to the embedding API; embedders reject input past their token limit and
// that rejection was swallowed, so a long window silently lost the vector
// lane of the supersede candidate pool.
func TestTranscriptTailIsBounded(t *testing.T) {
	var msgs []store.SessionMessage
	for i := 0; i < 200; i++ {
		msgs = append(msgs, store.SessionMessage{
			Seq: i + 1, Role: "user", LLMVisible: true,
			Content: fmt.Sprintf("第%d条 ", i+1) + strings.Repeat("长", 160),
		})
	}
	got := transcriptTail(msgs, candidateProbeBudgetBytes)
	if len(got) > candidateProbeBudgetBytes {
		t.Fatalf("embedding input = %d bytes, want ≤ %d", len(got), candidateProbeBudgetBytes)
	}
	// The newest messages win: they carry the window's current state, which
	// is what a supersede candidate has to match.
	if !strings.Contains(got, "第200条") || strings.Contains(got, "第1条 ") {
		t.Fatalf("probe must keep the most recent messages, got head %q", got[:40])
	}
	// A window within budget rides through byte-identical to the transcript.
	if short := transcriptTail(msgs[:3], candidateProbeBudgetBytes); short != renderTranscript(msgs[:3]) {
		t.Fatalf("a window within budget must not be clipped:\n%s", short)
	}
}

// float32LEBlob encodes a vector the way the store's sqlite vec0 table
// stores embeddings (little-endian float32s), for direct fixture inserts.
func float32LEBlob(vec []float32) []byte {
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}

// fixedEmbedder returns one fixed vector for every input — enough to drive
// the extraction pipeline's vector probe.
type fixedEmbedder struct{ vec []float32 }

func (e *fixedEmbedder) Embed(context.Context, []string) ([][]float32, error) {
	return [][]float32{e.vec}, nil
}
func (e *fixedEmbedder) Model() string   { return "fixed-embedder" }
func (e *fixedEmbedder) Dim() int        { return len(e.vec) }
func (e *fixedEmbedder) Available() bool { return true }

// TestPersistSupersedeVectorLift pins 05 head-lift on the extraction
// candidate pool's VECTOR probe (the FTS probe lifts inside
// SearchConversationSummariesFTS): a superseded row that is a vector
// neighbor of the window must contribute its ACTIVE head to the pool, so
// the LLM can supersede the current version. Neither the old row nor the
// head shares a token with the transcript — only the vector lane reaches
// them — and both are backdated out of the recent-15 window.
func TestPersistSupersedeVectorLift(t *testing.T) {
	ctx := context.Background()
	db, err := store.NewDBStore("sqlite", filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	seed := func(sessionKey, topic, summary string) int64 {
		id, err := db.InsertConversationSummary(ctx, store.ConversationSummary{
			AgentID: "agt", SessionKey: sessionKey, Topic: topic,
			Summary: summary, Keywords: []string{"口径"},
			SeqStart: 1, SeqEnd: 2, Kind: "durable", Basis: "user_stated",
		})
		if err != nil {
			t.Fatalf("seed %s: %v", topic, err)
		}
		if _, err := db.DB().ExecContext(ctx,
			`UPDATE conversation_summaries SET created_at = '2026-01-01 00:00:00', updated_at = '2026-01-01 00:00:00' WHERE id = ?`,
			id); err != nil {
			t.Fatalf("backdate: %v", err)
		}
		return id
	}
	oldID := seed("s-old", "旧口径", "先前口径")
	headID := seed("s-head", "当前口径", "以最新口径为准")
	if _, err := db.MarkSummarySupersededWithEvent(ctx, store.SupersedeEvent{AgentID: "agt", OldID: oldID, NewID: headID}); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	for i := 0; i < 15; i++ {
		if _, err := db.InsertConversationSummary(ctx, store.ConversationSummary{
			AgentID: "agt", SessionKey: fmt.Sprintf("s-filler-%d", i),
			Topic: fmt.Sprintf("无关主题%d", i), Summary: "内容完全无关 天气 rust 出行",
			Keywords: []string{"无关"}, SeqStart: 1, SeqEnd: 2, Kind: "episodic",
		}); err != nil {
			t.Fatalf("seed filler: %v", err)
		}
	}
	// Only the superseded OLD row carries the window's vector, so the KNN
	// returns exactly that row — the head is reachable only via the lift.
	vec := make([]float32, 1024)
	vec[0] = 1
	if _, err := db.DB().ExecContext(ctx,
		`INSERT INTO conversation_summaries_vec(summary_id, embedding) VALUES (?, ?)`,
		oldID, float32LEBlob(vec)); err != nil {
		t.Fatalf("seed vector: %v", err)
	}
	for _, m := range []store.SessionMessage{
		{Seq: 0, Role: "user", Content: "退款费改成 23，以后都按 23", LLMVisible: true},
		{Seq: 0, Role: "assistant", Content: "好的，退款费已更新为 23", LLMVisible: true},
	} {
		if err := db.AppendSessionMessage(ctx, "agt", "s-new", m); err != nil {
			t.Fatalf("seed message: %v", err)
		}
	}

	f := &fakeSummarizer{responses: []string{supersedeFixtureTopicsJSON(headID, "user_stated")}}
	persistConversationSummary(ctx, db, f, "m", &fixedEmbedder{vec: vec}, "", "agt", "s-new")

	got, err := db.GetConversationSummariesByIDs(ctx, []int64{headID})
	if err != nil || len(got) != 1 {
		t.Fatalf("load head: %v", err)
	}
	if got[0].SupersededBy == 0 {
		t.Fatalf("vector-lifted head never reached the candidate pool — supersedes of it were rejected (05 head-lift must apply to the extraction probe too)")
	}
}

func TestPersistSupersedeAuthorityGate(t *testing.T) {
	ctx := context.Background()

	t.Run("assistant_inferred must not supersede user_stated", func(t *testing.T) {
		db, oldID := setupSupersedeFixture(t)
		f := &fakeSummarizer{responses: []string{supersedeFixtureTopicsJSON(oldID, "assistant_inferred")}}
		persistConversationSummary(ctx, db, f, "m", nil, "", "agt", "s-new")

		got, err := db.GetConversationSummariesByIDs(ctx, []int64{oldID})
		if err != nil || len(got) != 1 {
			t.Fatalf("load old: %v", err)
		}
		if got[0].SupersededBy != 0 {
			t.Fatalf("authority gate failed: assistant_inferred superseded user_stated (superseded_by=%d)", got[0].SupersededBy)
		}
	})

	t.Run("user_stated supersedes user_stated", func(t *testing.T) {
		db, oldID := setupSupersedeFixture(t)
		f := &fakeSummarizer{responses: []string{supersedeFixtureTopicsJSON(oldID, "user_stated")}}
		persistConversationSummary(ctx, db, f, "m", nil, "", "agt", "s-new")
		newRows, err := db.ListConversationSummariesBySession(ctx, "agt", "s-new")
		if err != nil || len(newRows) != 1 {
			t.Fatalf("list new: %v (%d rows)", err, len(newRows))
		}
		got, err := db.GetConversationSummariesByIDs(ctx, []int64{oldID})
		if err != nil || len(got) != 1 {
			t.Fatalf("load old: %v", err)
		}
		if got[0].SupersededBy == 0 {
			t.Fatalf("equal authority supersede was refused — the 06B candidate expansion or gate is broken")
		}
		if store.EffectiveSummaryBasis(newRows[0]) != store.SummaryBasisUserStated {
			t.Fatalf("new basis = %q, want user_stated", newRows[0].Basis)
		}
		if newRows[0].UpdatedAt.IsZero() {
			t.Fatalf("new row must carry updated_at (08)")
		}
	})
}
