package session

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/fluctio-ai/fluctio/internal/provider"
)

// gatedStore is a SessionStore whose GetSession models the real DBStore's
// read: it snapshots the row, then spends time scanning + JSON-decoding the
// blob BEFORE returning it. readLatency stretches that decode window; the
// gateOnRead-th read instead blocks on readGate after taking its snapshot,
// which makes the lost-update interleaving deterministic instead of
// timing-based (it signals readDone first so the test knows the snapshot
// is in hand).
type gatedStore struct {
	noopSessionStore
	key string

	mu    sync.Mutex
	saved []provider.Message
	reads int
	saves int

	readLatency time.Duration
	gateOnRead  int
	readGate    chan struct{}
	readDone    chan struct{}
}

func (g *gatedStore) ResolveActiveSessionKey(context.Context, string, string, string, string) (string, error) {
	return g.key, nil
}

func (g *gatedStore) SaveSession(_ context.Context, _, _ string, _, _, _, _ string, msgs []provider.Message) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.saves++
	g.saved = append([]provider.Message(nil), msgs...)
	return nil
}

func (g *gatedStore) GetSession(context.Context, string, string) ([]provider.Message, error) {
	g.mu.Lock()
	snapshot := append([]provider.Message(nil), g.saved...)
	g.reads++
	gated := g.reads == g.gateOnRead
	g.mu.Unlock()
	if !gated {
		return snapshot, nil
	}
	if g.readDone != nil {
		g.readDone <- struct{}{}
	}
	if g.readGate != nil {
		<-g.readGate
	}
	if g.readLatency > 0 {
		time.Sleep(g.readLatency)
	}
	return snapshot, nil
}

func (g *gatedStore) stored() []provider.Message {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]provider.Message(nil), g.saved...)
}

func (g *gatedStore) saveCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.saves
}

func callPair(id string) []provider.Message {
	return []provider.Message{
		{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: id, Type: "function", Function: provider.FunctionCall{Name: "exec"}}}},
		{Role: "tool", ToolCallID: id, Name: "exec", Content: "ok " + id},
	}
}

// assertToolPairing fails the test when a tool message is not the immediate
// answer to an assistant tool_calls message — the shape OpenAI-compatible
// APIs reject with "Messages with role 'tool' must be a response to a
// preceding message with 'tool_calls'".
func assertToolPairing(t *testing.T, msgs []provider.Message) {
	t.Helper()
	for i, m := range msgs {
		if m.Role != "tool" {
			continue
		}
		j := i - 1
		for j >= 0 && msgs[j].Role == "tool" {
			j--
		}
		if j < 0 || msgs[j].Role != "assistant" {
			t.Fatalf("msg[%d] is a dangling tool result (id=%q): no assistant tool_calls precede it", i, m.ToolCallID)
		}
		matched := false
		for _, tc := range msgs[j].ToolCalls {
			if tc.ID != "" && tc.ID == m.ToolCallID {
				matched = true
			}
		}
		if !matched {
			t.Fatalf("msg[%d] tool result id=%q answers none of assistant msg[%d]'s tool_calls", i, m.ToolCallID, j)
		}
	}
}

// TestManagerGetDuringTurnDoesNotLoseAppend pins the lost-update race in
// getByKey's store reload: a Get() that lands mid-turn reads the row, then
// decodes it, then writes the decoded copy back over s.Messages. An Append
// that lands inside that read→write window is on the store's copy of the
// row already — but the decoded snapshot predates it, so the write-back
// erases it from memory and the NEXT SaveSession persists the hole. When
// the erased message is the assistant(tool_calls) the turn goes on to save
// the tool result for, the working set is left with a dangling tool message
// and every later turn 400s.
func TestManagerGetDuringTurnDoesNotLoseAppend(t *testing.T) {
	st := &gatedStore{key: "chat-race-1", gateOnRead: 2, readGate: make(chan struct{}), readDone: make(chan struct{}, 1)}
	mgr := NewManagerWithStoreForUser(t.TempDir(), st, "user-1", "agent-1")
	s := mgr.Get("web", "", "chat-race-1", "")
	s.Append(provider.Message{Role: "user", Content: "run it"})

	s.BeginTurn()
	defer s.EndTurn()

	// A second request (history fetch, steer, …) resolves the same session
	// while the turn is in flight. Its store read (#2) snapshots the row
	// first…
	reloadDone := make(chan struct{})
	go func() {
		defer close(reloadDone)
		mgr.Get("web", "", "chat-race-1", "")
	}()
	<-st.readDone

	// …then the turn appends a tool-call round inside the decode window.
	s.Append(callPair("call_a")[0])
	s.Append(callPair("call_a")[1])
	s.Append(callPair("call_b")[0])
	s.Append(callPair("call_b")[1])

	// The read completes and writes its (now stale) snapshot back.
	close(st.readGate)
	<-reloadDone

	got := s.GetMessages()
	// One more append after the reload: this is the SaveSession that would
	// persist the hole.
	s.Append(provider.Message{Role: "assistant", Content: "done"})
	got = s.GetMessages()

	if want := 6; len(got) != want {
		t.Fatalf("working set lost messages across the mid-turn reload: got %d, want %d", len(got), want)
	}
	assertToolPairing(t, got)
	assertToolPairing(t, st.stored())
}

// TestManagerGetDuringTurnIsolatedPerManager: the same interleaving against
// a fresh manager proves the persisted working set is what a restart (or
// the next turn on another replica) would load.
func TestManagerGetReloadKeepsCrossProcessWrites(t *testing.T) {
	// No local write lands during the read: a write made by another process
	// (here: straight into the store) must still be picked up.
	st := &gatedStore{key: "chat-race-2"}
	mgr := NewManagerWithStoreForUser(t.TempDir(), st, "user-1", "agent-1")
	s := mgr.Get("web", "", "chat-race-2", "")
	s.Append(provider.Message{Role: "user", Content: "hello"})

	other := []provider.Message{
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "hi from pod B"},
	}
	st.mu.Lock()
	st.saved = other
	st.mu.Unlock()

	mgr.Get("web", "", "chat-race-2", "")
	if got := s.GetMessages(); len(got) != 2 || got[1].Content != "hi from pod B" {
		t.Fatalf("reload did not adopt a write made by another process: %+v", got)
	}
}

// TestManagerGetReloadHammer is the probabilistic twin of the gated test:
// a turn appends continuously while other requests reload the session with
// a realistic decode latency. It must never lose or mispair a message.
func TestManagerGetReloadHammer(t *testing.T) {
	st := &gatedStore{key: "chat-race-3", readLatency: 200 * time.Microsecond}
	mgr := NewManagerWithStoreForUser(t.TempDir(), st, "user-1", "agent-1")
	s := mgr.Get("web", "", "chat-race-3", "")
	s.Append(provider.Message{Role: "user", Content: "run it"})

	const rounds = 200
	s.BeginTurn()
	defer s.EndTurn()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					mgr.Get("web", "", "chat-race-3", "")
				}
			}
		}()
	}
	for i := 0; i < rounds; i++ {
		id := "call_" + strconv.Itoa(i)
		s.Append(callPair(id)[0])
		s.Append(callPair(id)[1])
	}
	close(stop)
	wg.Wait()

	got := s.GetMessages()
	if want := 1 + rounds*2; len(got) != want {
		t.Fatalf("working set lost messages: got %d, want %d", len(got), want)
	}
	assertToolPairing(t, got)
	assertToolPairing(t, st.stored())
}

// TestFreshLoadRepairsDanglingToolResult: a working set that was already
// poisoned (the hole got persisted before this fix) must heal on load —
// in memory and in the store — instead of 400ing every later turn.
func TestFreshLoadRepairsDanglingToolResult(t *testing.T) {
	st := &gatedStore{key: "chat-race-4"}
	poisoned := []provider.Message{
		{Role: "user", Content: "run it"},
		{Role: "tool", ToolCallID: "call_lost", Name: "exec", Content: "orphaned result"},
		{Role: "assistant", Content: "done"},
	}
	st.mu.Lock()
	st.saved = append([]provider.Message(nil), poisoned...)
	st.mu.Unlock()

	s := NewManagerWithStoreForUser(t.TempDir(), st, "user-1", "agent-1").Get("web", "", "chat-race-4", "")

	got := s.GetMessages()
	if len(got) != 2 || got[0].Content != "run it" || got[1].Content != "done" {
		t.Fatalf("dangling tool result was not dropped on load: %+v", got)
	}
	assertToolPairing(t, got)
	if stored := st.stored(); len(stored) != 2 {
		t.Fatalf("repair was not persisted to the working set: %+v", stored)
	}
}
