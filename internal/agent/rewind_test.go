package agent

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/provider"
	"github.com/fluctio-ai/fluctio/internal/session"
	"github.com/fluctio-ai/fluctio/internal/store"
)

const rewindTestAgentID = "agt_rewind_agent_test"

// newRewindAgent wires a real sqlite store + session manager onto a bare
// Agent — the minimal surface RewindWebChatSession reaches for.
func newRewindAgent(t *testing.T) (*Agent, *store.DBStore, *session.Manager, string) {
	t.Helper()
	ctx := context.Background()
	db, err := store.NewDBStore("sqlite", filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	adapter := session.NewStoreAdapter(db, "")
	mgr := session.NewManagerWithStoreForUser(t.TempDir(), adapter, "", rewindTestAgentID)
	ag := &Agent{name: rewindTestAgentID, agentID: rewindTestAgentID, sessions: mgr, dataStore: db}

	sess := mgr.Get("web", "", "s-rewind-agent", "")
	for _, m := range []provider.Message{
		{Role: "user", Content: "q1"},
		{Role: "assistant", Content: "a1"},
		{Role: "user", Content: "q2"},
		{Role: "assistant", Content: "a2"},
	} {
		sess.Append(m)
	}
	return ag, db, mgr, sess.Key()
}

func archiveContents(t *testing.T, db *store.DBStore, key string) []string {
	t.Helper()
	rows, err := db.ListSessionMessages(context.Background(), rewindTestAgentID, key)
	if err != nil {
		t.Fatalf("ListSessionMessages: %v", err)
	}
	out := make([]string, len(rows))
	for i, m := range rows {
		out[i] = m.Content
	}
	return out
}

func TestRewindWebChatSession(t *testing.T) {
	ctx := context.Background()
	ag, db, mgr, key := newRewindAgent(t)
	if err := db.SetSessionLastSummarizedSeq(ctx, rewindTestAgentID, key, 3); err != nil {
		t.Fatalf("set watermark: %v", err)
	}

	resolved, removed, err := ag.RewindWebChatSession(key, 2)
	if err != nil {
		t.Fatalf("RewindWebChatSession: %v", err)
	}
	if resolved != key || removed != 2 {
		t.Errorf("resolved/removed = %q/%d, want %q/2", resolved, removed, key)
	}
	if got := archiveContents(t, db, key); len(got) != 2 || got[0] != "q1" || got[1] != "a1" {
		t.Errorf("archive = %v, want [q1 a1]", got)
	}
	rec, err := db.GetSession(ctx, rewindTestAgentID, key)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if len(rec.Messages) != 2 || rec.Messages[0].Content != "q1" || rec.Messages[1].Content != "a1" {
		t.Errorf("working set = %#v, want q1/a1", rec.Messages)
	}
	if rec.LastSummarizedSeq != 1 {
		t.Errorf("LastSummarizedSeq = %d, want 1 (lowered to beforeSeq-1)", rec.LastSummarizedSeq)
	}
	// The cached session carries the rebuilt working set too.
	if msgs := mgr.GetByKey(key).GetMessages(); len(msgs) != 2 {
		t.Errorf("cached working set = %d messages, want 2", len(msgs))
	}
}

func TestRewindWebChatSessionRejectsForkChildInRange(t *testing.T) {
	_, db, _, key := newRewindAgent(t)
	if err := db.SaveSession(context.Background(), rewindTestAgentID, "s-child", &store.SessionRecord{
		Channel:          "web",
		ParentSessionKey: key,
		ParentForkSeq:    3,
	}); err != nil {
		t.Fatalf("save fork child: %v", err)
	}
	ag := &Agent{name: rewindTestAgentID, agentID: rewindTestAgentID, sessions: mustSessions(t, db), dataStore: db}

	_, _, err := ag.RewindWebChatSession(key, 2)
	if !errors.Is(err, ErrRewindHasForkChildren) {
		t.Fatalf("err = %v, want ErrRewindHasForkChildren", err)
	}
	if got := archiveContents(t, db, key); len(got) != 4 {
		t.Errorf("archive changed on rejected rewind: %v", got)
	}
}

func TestRewindWebChatSessionAllowsForkChildOutsideRange(t *testing.T) {
	_, db, _, key := newRewindAgent(t)
	if err := db.SaveSession(context.Background(), rewindTestAgentID, "s-child", &store.SessionRecord{
		Channel:          "web",
		ParentSessionKey: key,
		ParentForkSeq:    1,
	}); err != nil {
		t.Fatalf("save fork child: %v", err)
	}
	ag := &Agent{name: rewindTestAgentID, agentID: rewindTestAgentID, sessions: mustSessions(t, db), dataStore: db}

	if _, _, err := ag.RewindWebChatSession(key, 2); err != nil {
		t.Fatalf("rewind with child prefix ending before the cut: %v", err)
	}
	if got := archiveContents(t, db, key); len(got) != 2 {
		t.Errorf("archive = %v, want 2 live rows", got)
	}
}

func TestRewindWebChatSessionErrors(t *testing.T) {
	ag, _, mgr, key := newRewindAgent(t)

	if _, _, err := ag.RewindWebChatSession("s-missing", 0); !errors.Is(err, ErrRewindNotFound) {
		t.Errorf("missing session err = %v, want ErrRewindNotFound", err)
	}
	if _, _, err := ag.RewindWebChatSession(key, -1); !errors.Is(err, ErrRewindInvalidSeq) {
		t.Errorf("negative seq err = %v, want ErrRewindInvalidSeq", err)
	}

	sess := mgr.GetByKey(key)
	sess.BeginTurn()
	_, _, err := ag.RewindWebChatSession(key, 0)
	sess.EndTurn()
	if !errors.Is(err, ErrRewindTurnInFlight) {
		t.Errorf("in-flight err = %v, want ErrRewindTurnInFlight", err)
	}
}

// mustSessions builds a fresh manager over the same DB (the first test's
// manager is intentionally not shared across rewind scenarios).
func mustSessions(t *testing.T, db *store.DBStore) *session.Manager {
	t.Helper()
	return session.NewManagerWithStoreForUser(t.TempDir(), session.NewStoreAdapter(db, ""), "", rewindTestAgentID)
}
