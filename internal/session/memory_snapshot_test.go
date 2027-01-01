package session

import "testing"

// TestSessionMemorySnapshotTakenOnce pins the C3 snapshot contract: the
// loader runs once per (session, chatter) and the returned map is stable
// for the life of the in-process session — AutoPersist rewrites after the
// snapshot never re-snapshot (the system prompt must stay byte-stable).
func TestSessionMemorySnapshotTakenOnce(t *testing.T) {
	s := NewManager(t.TempDir()).Get("web", "", "chat-memsnap", "")

	calls := 0
	load := func() map[string]string {
		calls++
		return map[string]string{"MEMORY.md": "v1", "USER.md": "u1"}
	}

	snap := s.MemorySnapshot("u1", load)
	if snap["MEMORY.md"] != "v1" {
		t.Fatalf("first snapshot = %v, want v1", snap)
	}
	// Simulate a mid-session rewrite happening between turns: the caller
	// would load fresh content, but the session must keep the first.
	stale := func() map[string]string {
		calls++
		return map[string]string{"MEMORY.md": "v2", "USER.md": "u1"}
	}
	if again := s.MemorySnapshot("u1", stale); again["MEMORY.md"] != "v1" {
		t.Fatalf("snapshot must not refresh mid-session, got %v", again)
	}
	if calls != 1 {
		t.Fatalf("loader calls = %d, want 1 for one chatter", calls)
	}

	// A different chatter on a shared session gets their own snapshot.
	if other := s.MemorySnapshot("u2", stale); other["MEMORY.md"] != "v2" {
		t.Fatalf("per-chatter snapshot must be independent, got %v", other)
	}
	if calls != 2 {
		t.Fatalf("loader calls = %d, want 2 after the second chatter", calls)
	}
}
