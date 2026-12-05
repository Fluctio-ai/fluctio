package session

import (
	"context"
	"errors"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/provider"
)

// rewindStore is a minimal SessionStore for RewindTo: a fixed archive
// prefix plus a set of live rows by seq.
type rewindStore struct {
	noopSessionStore
	liveUser  map[int]bool
	prefix    []provider.Message
	rewoundTo int
	removed   int64
	saved     []provider.Message
	saves     int
}

func (r *rewindStore) SessionMessageIsLiveUser(_ context.Context, _, _ string, seq int) (bool, error) {
	return r.liveUser[seq], nil
}

func (r *rewindStore) ListLLMVisibleMessagesBefore(_ context.Context, _, _ string, beforeSeq int) ([]provider.Message, error) {
	r.rewoundTo = beforeSeq
	return append([]provider.Message(nil), r.prefix...), nil
}

func (r *rewindStore) SaveSession(_ context.Context, _, _ string, _, _, _, _ string, msgs []provider.Message) error {
	r.saves++
	r.saved = append([]provider.Message(nil), msgs...)
	return nil
}

func (r *rewindStore) RewindMessages(_ context.Context, _, _ string, beforeSeq int) (int64, error) {
	r.rewoundTo = beforeSeq
	return r.removed, nil
}

func newRewindSession(st *rewindStore) *Session {
	return &Session{
		store:      st,
		agentID:    "agt_rewind",
		sessionKey: "s-rewind",
		Messages: []provider.Message{
			{Role: "user", Content: "[Conversation Summary]\nold facts"},
			{Role: "user", Content: "second question"},
			{Role: "assistant", Content: "second answer"},
			{Role: "user", Content: "third question"},
		},
		LastConsolidated: 3,
	}
}

// The rebuilt working set must equal the archive prefix — the compressed
// summary disappears, the uncompressed turns it covered come back, and
// LastConsolidated resets so the next turn may re-compress them.
func TestRewindToRebuildsWorkingSet(t *testing.T) {
	st := &rewindStore{
		liveUser: map[int]bool{2: true},
		prefix: []provider.Message{
			{Role: "user", Content: "first question", Seq: 0},
			{Role: "assistant", Content: "first answer", Seq: 1},
		},
		removed: 2,
	}
	s := newRewindSession(st)

	removed, err := s.RewindTo(2)
	if err != nil {
		t.Fatalf("RewindTo: %v", err)
	}
	if removed != 2 {
		t.Errorf("removed = %d, want 2", removed)
	}
	if st.rewoundTo != 2 {
		t.Errorf("archive cut at %d, want 2", st.rewoundTo)
	}
	if st.saves != 1 {
		t.Fatalf("SaveSession calls = %d, want 1", st.saves)
	}
	if len(st.saved) != 2 || st.saved[0].Content != "first question" || st.saved[1].Content != "first answer" {
		t.Errorf("saved working set = %#v, want archive prefix", st.saved)
	}
	if len(s.Messages) != 2 {
		t.Fatalf("in-memory messages = %d, want 2", len(s.Messages))
	}
	if s.LastConsolidated != 0 {
		t.Errorf("LastConsolidated = %d, want 0", s.LastConsolidated)
	}
}

// A non-live target (wrong role, already rewound, negative fork seq)
// is rejected before anything is persisted.
func TestRewindToRejectsNonLiveUserTarget(t *testing.T) {
	st := &rewindStore{liveUser: map[int]bool{}, removed: 5}
	s := newRewindSession(st)

	_, err := s.RewindTo(3)
	if !errors.Is(err, ErrRewindNotLiveUser) {
		t.Fatalf("err = %v, want ErrRewindNotLiveUser", err)
	}
	if st.saves != 0 {
		t.Errorf("SaveSession calls = %d, want 0", st.saves)
	}
	if len(s.Messages) != 4 {
		t.Errorf("working set changed on rejected rewind")
	}
}

// An in-flight turn blocks the rewind before anything is persisted.
func TestRewindToRejectsTurnInFlight(t *testing.T) {
	st := &rewindStore{liveUser: map[int]bool{1: true}}
	s := newRewindSession(st)
	s.BeginTurn()
	defer s.EndTurn()

	_, err := s.RewindTo(1)
	if !errors.Is(err, ErrRewindTurnInFlight) {
		t.Fatalf("err = %v, want ErrRewindTurnInFlight", err)
	}
	if st.saves != 0 {
		t.Errorf("SaveSession calls = %d, want 0", st.saves)
	}
}

// File-backed dev mode has no archive to rewind.
func TestRewindToUnsupportedWithoutStore(t *testing.T) {
	s := &Session{sessionKey: "s-file", Messages: []provider.Message{{Role: "user", Content: "hi"}}}
	_, err := s.RewindTo(0)
	if !errors.Is(err, ErrRewindUnsupported) {
		t.Fatalf("err = %v, want ErrRewindUnsupported", err)
	}
}

// prefixStore serves a fixed parent archive (as ListMessages would after
// a rewind left a seq hole).
type prefixStore struct {
	noopSessionStore
	msgs []provider.Message
}

func (p prefixStore) ListMessages(context.Context, string, string) ([]provider.Message, error) {
	return p.msgs, nil
}

// The fork prefix is selected by seq: a rewound parent's archive has
// holes (0..4, 10, 11), so slicing by position would hand a fork at 10
// the message at 11 as well.
func TestParentPrefixMessagesUsesSeq(t *testing.T) {
	archive := []provider.Message{
		{Role: "user", Content: "q1", Seq: 0},
		{Role: "assistant", Content: "a1", Seq: 1},
		{Role: "user", Content: "q2", Seq: 10},
		{Role: "assistant", Content: "a2", Seq: 11},
	}
	s := &Session{
		store:            prefixStore{msgs: archive},
		agentID:          "agt_rewind",
		sessionKey:       "s-child",
		parentSessionKey: "s-parent",
		parentForkSeq:    10,
	}
	prefix := s.ParentPrefixMessages()
	if len(prefix) != 3 || prefix[len(prefix)-1].Seq != 10 {
		t.Fatalf("prefix = %#v, want seqs [0 1 10]", prefix)
	}
}
