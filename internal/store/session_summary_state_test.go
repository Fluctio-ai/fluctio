package store

import (
	"context"
	"testing"
	"time"
)

// TestSessionSummaryState guards the lazy-refresh probe (拍板 10): it must
// return exactly the two scalars the per-turn check reads — how far the
// summary progressed and when the session was last touched — and zero
// values (no error) when the row is missing.
func TestSessionSummaryState(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	// No row: a session that was never persisted must read as "nothing to
	// refresh", not as an error.
	seq, updatedAt, err := db.SessionSummaryState(ctx, "a1", "nope")
	if err != nil || seq != 0 || !updatedAt.IsZero() {
		t.Fatalf("missing row = (%d, %v, %v), want (0, zero, nil)", seq, updatedAt, err)
	}

	before := time.Now().Add(-time.Second)
	if err := db.SaveSession(ctx, "a1", "sess-sum-1", &SessionRecord{}); err != nil {
		t.Fatalf("save session: %v", err)
	}
	if err := db.SetSessionLastSummarizedSeq(ctx, "a1", "sess-sum-1", 7); err != nil {
		t.Fatalf("set last summarized seq: %v", err)
	}

	seq, updatedAt, err = db.SessionSummaryState(ctx, "a1", "sess-sum-1")
	if err != nil || seq != 7 {
		t.Fatalf("SessionSummaryState = (%d, %v, %v), want seq 7", seq, updatedAt, err)
	}
	// updated_at is the save stamp — the idle computation's input.
	if updatedAt.Before(before) || updatedAt.After(time.Now().Add(time.Minute)) {
		t.Fatalf("updated_at = %v, want the save time", updatedAt)
	}
}
