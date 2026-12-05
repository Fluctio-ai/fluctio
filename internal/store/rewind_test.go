package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

const (
	rewindAgent   = "agt_rewind_test"
	rewindSession = "s-rewind-test"
)

func openRewindDB(t *testing.T) *DBStore {
	t.Helper()
	db, err := NewDBStore("sqlite", filepath.Join(t.TempDir(), "rewind.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := db.db.ExecContext(context.Background(),
		`INSERT INTO agents (id, name, config) VALUES (?, 'rewind', '{}')`, rewindAgent); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	return db
}

func appendRewindMsg(t *testing.T, db *DBStore, role, content string, llmVisible bool) {
	t.Helper()
	if err := db.AppendSessionMessage(context.Background(), rewindAgent, rewindSession, SessionMessage{
		Role:       role,
		Content:    content,
		LLMVisible: llmVisible,
		// Local time mirrors sessionMessageFromProvider (the production
		// writer); the sqlite driver serializes with an offset, so mixing
		// zones here would break the text comparison.
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("append %s: %v", role, err)
	}
}

func seqs(msgs []SessionMessage) []int {
	out := make([]int, len(msgs))
	for i, m := range msgs {
		out[i] = m.Seq
	}
	return out
}

func equalSeqs(got, want []int) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// Rewind tombstones rows instead of deleting them: list readers must not
// see them, the seq counter must not reuse their numbers, and
// DeleteLastUserMessages must skip them when finding the live tail.
func TestRewindSessionMessages(t *testing.T) {
	db := openRewindDB(t)
	ctx := context.Background()

	appendRewindMsg(t, db, "user", "q1", true)
	appendRewindMsg(t, db, "assistant", "a1", true)
	appendRewindMsg(t, db, "user", "q2", true)
	appendRewindMsg(t, db, "assistant", "a2", true)
	appendRewindMsg(t, db, "user", "hidden", false)
	appendRewindMsg(t, db, "user", "q3", true)

	// Target validation.
	if ok, err := db.SessionMessageIsLiveUser(ctx, rewindAgent, rewindSession, 2); err != nil || !ok {
		t.Fatalf("seq 2 live user = %v, %v; want true", ok, err)
	}
	if ok, _ := db.SessionMessageIsLiveUser(ctx, rewindAgent, rewindSession, 1); ok {
		t.Errorf("seq 1 is an assistant row; must not validate as a rewind target")
	}

	removed, err := db.RewindSessionMessages(ctx, rewindAgent, rewindSession, 2)
	if err != nil {
		t.Fatalf("RewindSessionMessages: %v", err)
	}
	if removed != 4 {
		t.Errorf("removed = %d, want 4", removed)
	}
	// Idempotent replay.
	if again, _ := db.RewindSessionMessages(ctx, rewindAgent, rewindSession, 2); again != 0 {
		t.Errorf("second rewind removed = %d, want 0", again)
	}
	if ok, _ := db.SessionMessageIsLiveUser(ctx, rewindAgent, rewindSession, 2); ok {
		t.Errorf("rewound row still validates as live")
	}

	all, err := db.ListSessionMessages(ctx, rewindAgent, rewindSession)
	if err != nil {
		t.Fatalf("ListSessionMessages: %v", err)
	}
	if !equalSeqs(seqs(all), []int{0, 1}) {
		t.Errorf("live archive seqs = %v, want [0 1]", seqs(all))
	}

	turns, err := db.FirstUserTurns(ctx, rewindAgent, rewindSession, 5)
	if err != nil {
		t.Fatalf("FirstUserTurns: %v", err)
	}
	if !equalSeqs(seqs(turns), []int{0}) {
		t.Errorf("first user turns = %v, want [0]", seqs(turns))
	}

	byRange, err := db.ListSessionMessagesBySeq(ctx, rewindAgent, rewindSession, [][2]int{{0, 5}})
	if err != nil {
		t.Fatalf("ListSessionMessagesBySeq: %v", err)
	}
	if !equalSeqs(seqs(byRange), []int{0, 1}) {
		t.Errorf("bySeq = %v, want [0 1] (rewound + hidden filtered)", seqs(byRange))
	}

	now := time.Now()
	timeline, err := db.ListSessionMessagesByAgentAndTimeRange(ctx, rewindAgent, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("ListSessionMessagesByAgentAndTimeRange: %v", err)
	}
	if !equalSeqs(seqs(timeline), []int{0, 1}) {
		t.Errorf("time-range = %v, want [0 1]", seqs(timeline))
	}

	after, err := db.ListSessionMessagesAfterTime(ctx, rewindAgent, rewindSession, now.Add(-time.Hour), 100)
	if err != nil {
		t.Fatalf("ListSessionMessagesAfterTime: %v", err)
	}
	if !equalSeqs(seqs(after), []int{0, 1}) {
		t.Errorf("afterTime = %v, want [0 1]", seqs(after))
	}

	// seq numbers are never reused: the next append lands at 6, not 2.
	appendRewindMsg(t, db, "user", "q4", true)
	all, _ = db.ListSessionMessages(ctx, rewindAgent, rewindSession)
	if want := []int{0, 1, 6}; !equalSeqs(seqs(all), want) {
		t.Fatalf("after append seqs = %v, want %v", seqs(all), want)
	}

	// DeleteLastUserMessages acts on the live tail only.
	n, err := db.DeleteLastUserMessages(ctx, rewindAgent, rewindSession, 1)
	if err != nil || n != 1 {
		t.Fatalf("DeleteLastUserMessages = %d, %v; want 1", n, err)
	}
	var rewoundRows int
	if err := db.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM session_messages WHERE agent_id = ? AND session_key = ? AND rewound = TRUE`,
		rewindAgent, rewindSession).Scan(&rewoundRows); err != nil {
		t.Fatalf("count rewound: %v", err)
	}
	if rewoundRows != 4 {
		t.Errorf("rewound rows = %d, want 4 (soft-deleted rows must survive)", rewoundRows)
	}

	// Hidden rows stay out of the LLM prefix even when live. (The next
	// append reuses 6 because DeleteLastUserMessages physically deleted
	// the highest row — pre-existing behavior of the failed-turn path.)
	appendRewindMsg(t, db, "user", "hidden2", false)
	appendRewindMsg(t, db, "user", "q5", true)
	prefix, err := db.ListSessionMessagesForLLMBefore(ctx, rewindAgent, rewindSession, 100)
	if err != nil {
		t.Fatalf("ListSessionMessagesForLLMBefore: %v", err)
	}
	if want := []int{0, 1, 7}; !equalSeqs(seqs(prefix), want) {
		t.Errorf("LLM prefix = %v, want %v", seqs(prefix), want)
	}
	if ok, _ := db.SessionMessageIsLiveUser(ctx, rewindAgent, rewindSession, 6); !ok {
		t.Errorf("hidden live user row should still validate as a rewind target")
	}
}

func TestForkChildAtOrAfter(t *testing.T) {
	db := openRewindDB(t)
	ctx := context.Background()

	if err := db.SaveSession(ctx, rewindAgent, "s-child", &SessionRecord{
		Channel:          "web",
		ParentSessionKey: rewindSession,
		ParentForkSeq:    5,
	}); err != nil {
		t.Fatalf("SaveSession child: %v", err)
	}

	cases := []struct {
		forkSeq int
		want    bool
	}{
		{5, true},  // boundary is inclusive
		{4, true},  // child prefix reaches into the cut range
		{6, false}, // prefix stops before the cut
	}
	for _, c := range cases {
		got, err := db.ForkChildAtOrAfter(ctx, rewindAgent, rewindSession, c.forkSeq)
		if err != nil {
			t.Fatalf("ForkChildAtOrAfter(%d): %v", c.forkSeq, err)
		}
		if got != c.want {
			t.Errorf("ForkChildAtOrAfter(%d) = %v, want %v", c.forkSeq, got, c.want)
		}
	}
}
