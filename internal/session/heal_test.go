package session

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/provider"
)

func writeSessionFile(t *testing.T, path string, msgs []provider.Message) {
	t.Helper()
	var b strings.Builder
	for _, m := range msgs {
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		b.Write(data)
		b.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("write session file: %v", err)
	}
}

func countFileLines(t *testing.T, path string) int {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()
	n := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		n++
	}
	return n
}

// TestHealInterruptedTurnPadsOrphansAndMarksBoundary simulates the crash
// failure mode this repair targets: the daemon died mid-turn, so the
// persisted history ends with an assistant tool_calls batch where only the
// first call got its result. A fresh Manager (restart) must pad the
// dangling call and append the turn-aborted marker — both in memory and on
// disk — so the next LLM request carries a valid assistant/tool sequence.
func TestHealInterruptedTurnPadsOrphansAndMarksBoundary(t *testing.T) {
	dir := t.TempDir()
	key := "chat-crash-1"
	writeSessionFile(t, filepath.Join(dir, key+".jsonl"), []provider.Message{
		{Role: "user", Content: "run the build"},
		{Role: "assistant", ToolCalls: []provider.ToolCall{
			{ID: "call_1", Type: "function", Function: provider.FunctionCall{Name: "read_file", Arguments: "{}"}},
			{ID: "call_2", Type: "function", Function: provider.FunctionCall{Name: "exec", Arguments: "{}"}},
		}},
		{Role: "tool", ToolCallID: "call_1", Name: "read_file", Content: "ok"},
	})

	// web channel: session_key == chatID, so the fresh Manager resolves
	// the same file — exactly the daemon-restart scenario.
	s := NewManager(dir).Get("web", "", key, "")
	got := s.GetMessages()

	if len(got) != 5 {
		t.Fatalf("want 5 messages after heal (3 original + 1 pad + 1 marker), got %d", len(got))
	}
	pad := got[3]
	if pad.Role != "tool" || pad.ToolCallID != "call_2" || pad.Content != toolResultCrashNote {
		t.Errorf("pad wrong: role=%q toolCallID=%q content=%q", pad.Role, pad.ToolCallID, pad.Content)
	}
	marker := got[4]
	if marker.Role != "user" || marker.Metadata["turnAborted"] != true {
		t.Errorf("marker wrong: role=%q metadata=%v", marker.Role, marker.Metadata)
	}
	if marker.Origin != provider.OriginTurnAbort {
		t.Errorf("marker Origin = %q, want %q", marker.Origin, provider.OriginTurnAbort)
	}
	if !strings.Contains(marker.Content, "中断") {
		t.Errorf("marker content should explain the interruption: %q", marker.Content)
	}

	// Repair must persist: the file on disk now holds the healed history.
	if n := countFileLines(t, filepath.Join(dir, key+".jsonl")); n != 5 {
		t.Errorf("want 5 lines persisted, got %d", n)
	}

	// Idempotent: a second restart reloads the already-healed history and
	// must not pad or mark again.
	got2 := NewManager(dir).Get("web", "", key, "").GetMessages()
	if len(got2) != 5 {
		t.Errorf("second restart re-healed: want 5 messages, got %d", len(got2))
	}
}

// TestHealInterruptedTurnNoOpOnCleanHistory: histories that end on a
// answered turn (or a plain text reply) must pass through untouched.
func TestHealInterruptedTurnNoOpOnCleanHistory(t *testing.T) {
	dir := t.TempDir()
	key := "chat-clean-1"
	writeSessionFile(t, filepath.Join(dir, key+".jsonl"), []provider.Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: "hello"},
	})

	s := NewManager(dir).Get("web", "", key, "")
	got := s.GetMessages()
	if len(got) != 2 {
		t.Fatalf("clean history modified: want 2 messages, got %d", len(got))
	}
	if n := countFileLines(t, filepath.Join(dir, key+".jsonl")); n != 2 {
		t.Errorf("file rewritten on no-op: want 2 lines, got %d", n)
	}
}

// TestAppendClaimOnce covers the one-shot claim primitive: first claim
// wins, second is rejected, and the claim rides the persisted history so
// a reload (fresh Manager over the same file) keeps rejecting.
func TestAppendClaimOnce(t *testing.T) {
	dir := t.TempDir()
	key := "chat-claim-1"
	s := NewManager(dir).Get("web", "", key, "")

	if !s.AppendClaimOnce(provider.Message{Role: "user", Content: "first"}, "turnAborted", true) {
		t.Fatal("first claim should win")
	}
	if s.AppendClaimOnce(provider.Message{Role: "user", Content: "second"}, "turnAborted", true) {
		t.Error("second claim with same key+marker should be rejected")
	}
	// A different marker value is a different claim.
	if !s.AppendClaimOnce(provider.Message{Role: "user", Content: "other"}, "turnAborted", "crash") {
		t.Error("different marker value should claim independently")
	}
	got := s.GetMessages()
	if len(got) != 2 || got[0].Content != "first" || got[1].Content != "other" {
		t.Errorf("claim ordering wrong: %+v", got)
	}

	// Reload keeps rejecting: the claim persisted with the history.
	s2 := NewManager(dir).Get("web", "", key, "")
	if s2.AppendClaimOnce(provider.Message{Role: "user", Content: "after reload"}, "turnAborted", true) {
		t.Error("claim must survive restart via persisted history")
	}
}

// TestAbortMarkerClaimGuard: when a turnAborted marker already exists
// (e.g. a previous stop), a NEW dangling-call repair still pads but must
// not stack a second marker.
func TestAbortMarkerClaimGuard(t *testing.T) {
	dir := t.TempDir()
	s := NewManager(dir).Get("web", "", "chat-claim-2", "")
	s.Append(provider.Message{Role: "user", Content: "go"})
	s.Append(provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{
		{ID: "call_1", Type: "function", Function: provider.FunctionCall{Name: "exec", Arguments: "{}"}},
	}})
	s.PadOrphanToolResultsAndMarkAborted(ToolResultStoppedNote) // pads + marks

	// New turn, new dangling call after the marker is in place.
	s.Append(provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{
		{ID: "call_2", Type: "function", Function: provider.FunctionCall{Name: "exec", Arguments: "{}"}},
	}})
	s.PadOrphanToolResultsAndMarkAborted(ToolResultStoppedNote)

	markers := 0
	for _, m := range s.GetMessages() {
		if m.Metadata["turnAborted"] == true {
			markers++
		}
	}
	if markers != 1 {
		t.Errorf("want exactly 1 turnAborted marker across repeated aborts, got %d", markers)
	}
}

// TestPadOrphanToolResultsStopNote covers the raw pad primitive the
// turn-exit path used before markers existed: pads only, no marker.
func TestPadOrphanToolResultsStopNote(t *testing.T) {
	dir := t.TempDir()
	s := NewManager(dir).Get("web", "", "chat-stop-1", "")
	s.Append(provider.Message{Role: "user", Content: "go"})
	s.Append(provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{
		{ID: "call_9", Type: "function", Function: provider.FunctionCall{Name: "web_fetch", Arguments: "{}"}},
	}})

	if !s.PadOrphanToolResults(ToolResultStoppedNote) {
		t.Fatal("expected pad to fire for the dangling call")
	}
	got := s.GetMessages()
	if len(got) != 3 {
		t.Fatalf("want 3 messages, got %d", len(got))
	}
	if got[2].Content != ToolResultStoppedNote || got[2].ToolCallID != "call_9" {
		t.Errorf("pad wrong: %+v", got[2])
	}
	// Second run over the same history is a no-op.
	if s.PadOrphanToolResults(ToolResultStoppedNote) {
		t.Error("second pad should be a no-op")
	}
}

// TestHealInterruptedTurnMarksLostReply covers the second crash shape: the
// daemon died inside the LLM call itself, so no assistant message (and no
// orphan tool_calls) was ever persisted — the history simply ends on a user
// turn nobody answered. Heal must claim-append the lost-reply marker (no
// partial-execution story: nothing was in flight), persist it, and stay
// idempotent across a second restart.
func TestHealInterruptedTurnMarksLostReply(t *testing.T) {
	dir := t.TempDir()
	key := "chat-lost-1"
	writeSessionFile(t, filepath.Join(dir, key+".jsonl"), []provider.Message{
		{Role: "user", Content: "summarize the doc"},
	})

	s := NewManager(dir).Get("web", "", key, "")
	got := s.GetMessages()
	if len(got) != 2 {
		t.Fatalf("want 2 messages after heal (user + marker), got %d", len(got))
	}
	marker := got[1]
	if marker.Role != "user" || marker.Metadata["turnAborted"] != true {
		t.Errorf("marker wrong: role=%q metadata=%v", marker.Role, marker.Metadata)
	}
	if marker.Origin != provider.OriginTurnAbort {
		t.Errorf("marker Origin = %q, want %q", marker.Origin, provider.OriginTurnAbort)
	}
	if marker.Content != turnAbortedLostNote {
		t.Errorf("marker should use the lost-reply note, got %q", marker.Content)
	}
	if n := countFileLines(t, filepath.Join(dir, key+".jsonl")); n != 2 {
		t.Errorf("want 2 lines persisted, got %d", n)
	}

	// Idempotent: the marker's claim lives in the persisted history, so a
	// second restart must not stack another one.
	got2 := NewManager(dir).Get("web", "", key, "").GetMessages()
	if len(got2) != 2 {
		t.Errorf("second restart re-healed: want 2 messages, got %d", len(got2))
	}
}

// TestHealInterruptedTurnKeepsMarkerClaim: a tail that already carries an
// abort marker (either flavor, e.g. an earlier heal or a stopped turn) must
// not gain a second one — the claim is per working set, and the marker tail
// itself is not an unanswered user turn.
func TestHealInterruptedTurnKeepsMarkerClaim(t *testing.T) {
	dir := t.TempDir()
	key := "chat-claimed-1"
	writeSessionFile(t, filepath.Join(dir, key+".jsonl"), []provider.Message{
		{Role: "user", Content: "first question"},
		{Role: "assistant", Content: "first answer"},
		{Role: "user", Content: "second question (unanswered)"},
		{Role: "user", Content: turnAbortedStopNote, Origin: provider.OriginTurnAbort,
			Metadata: map[string]any{"turnAborted": true}},
	})

	s := NewManager(dir).Get("web", "", key, "")
	if got := s.GetMessages(); len(got) != 4 {
		t.Fatalf("heal touched a claimed tail: want 4 messages, got %d", len(got))
	}

	// Orphans get padded even when the marker is already claimed, but no
	// second marker lands.
	s.Append(provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{
		{ID: "call_1", Type: "function", Function: provider.FunctionCall{Name: "exec", Arguments: "{}"}},
	}})
	s.healInterruptedTurn()
	got := s.GetMessages()
	markers := 0
	for _, m := range got {
		if m.Metadata["turnAborted"] == true {
			markers++
		}
	}
	if markers != 1 {
		t.Errorf("want exactly 1 marker after orphan heal on claimed tail, got %d", markers)
	}
	if got[len(got)-1].ToolCallID != "call_1" {
		t.Errorf("orphan pad missing at tail: %+v", got[len(got)-1])
	}
}

// TestRollbackLastUserPeelsAbortMarker: the web resend flow rolls back the
// trailing unanswered user turn — and, when a crash-heal parked its abort
// marker directly behind, the marker too (both are user-role; leaving the
// marker would delete it instead of the turn and strand two back-to-back
// user turns). Returns how many messages it removed.
func TestRollbackLastUserPeelsAbortMarker(t *testing.T) {
	dir := t.TempDir()

	// user + marker → both removed.
	s := NewManager(dir).Get("web", "", "chat-rb-1", "")
	s.Append(provider.Message{Role: "user", Content: "q"})
	s.AppendClaimOnce(provider.Message{Role: "user", Content: turnAbortedLostNote,
		Origin: provider.OriginTurnAbort}, "turnAborted", true)
	if n := s.RollbackLastUser(); n != 2 {
		t.Fatalf("marker+user: removed %d, want 2", n)
	}
	if got := s.GetMessages(); len(got) != 0 {
		t.Errorf("marker+user: working set has %d messages, want 0", len(got))
	}

	// Plain unanswered user → single removal (unchanged behavior).
	s2 := NewManager(dir).Get("web", "", "chat-rb-2", "")
	s2.Append(provider.Message{Role: "user", Content: "hi"})
	s2.Append(provider.Message{Role: "assistant", Content: "hello"})
	s2.Append(provider.Message{Role: "user", Content: "unanswered"})
	if n := s2.RollbackLastUser(); n != 1 {
		t.Fatalf("plain user: removed %d, want 1", n)
	}
	if got := s2.GetMessages(); len(got) != 2 || got[1].Role != "assistant" {
		t.Errorf("plain user: tail wrong: %+v", got)
	}

	// Assistant tail → no-op.
	s3 := NewManager(dir).Get("web", "", "chat-rb-3", "")
	s3.Append(provider.Message{Role: "assistant", Content: "hello"})
	if n := s3.RollbackLastUser(); n != 0 {
		t.Fatalf("assistant tail: removed %d, want 0", n)
	}

	// Marker NOT backed by a user turn → no-op (nothing to roll back).
	s4 := NewManager(dir).Get("web", "", "chat-rb-4", "")
	s4.Append(provider.Message{Role: "assistant", Content: "hello"})
	s4.AppendClaimOnce(provider.Message{Role: "user", Content: turnAbortedStopNote,
		Origin: provider.OriginTurnAbort}, "turnAborted", true)
	if n := s4.RollbackLastUser(); n != 0 {
		t.Fatalf("marker without user tail: removed %d, want 0", n)
	}
	if got := s4.GetMessages(); len(got) != 2 {
		t.Errorf("marker without user tail: working set has %d, want 2", len(got))
	}

	// Stacked markers (claim resets at compaction, so two can pile up
	// behind one unanswered turn) → the whole marker class peels with the
	// turn, not just the newest one.
	s5 := NewManager(dir).Get("web", "", "chat-rb-5", "")
	s5.Append(provider.Message{Role: "user", Content: "unanswered"})
	s5.Append(provider.Message{Role: "user", Content: turnAbortedCrashNote,
		Origin: provider.OriginTurnAbort, Metadata: map[string]any{"turnAborted": true}})
	s5.Append(provider.Message{Role: "user", Content: turnAbortedLostNote,
		Origin: provider.OriginTurnAbort, Metadata: map[string]any{"turnAborted2": true}})
	if n := s5.RollbackLastUser(); n != 3 {
		t.Fatalf("stacked markers: removed %d, want 3", n)
	}
	if got := s5.GetMessages(); len(got) != 0 {
		t.Errorf("stacked markers: working set has %d, want 0", len(got))
	}
}

// TestPadOrphanToolResultsAndMarkAborted covers the turn-exit defer
// variant: pads the dangling call AND appends the stop-flavored
// turn-aborted marker (user role, metadata) so the model sees an explicit
// boundary; a clean history gets neither.
func TestPadOrphanToolResultsAndMarkAborted(t *testing.T) {
	dir := t.TempDir()
	s := NewManager(dir).Get("web", "", "chat-stop-2", "")
	s.Append(provider.Message{Role: "user", Content: "go"})
	s.Append(provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{
		{ID: "call_7", Type: "function", Function: provider.FunctionCall{Name: "exec", Arguments: "{}"}},
	}})

	s.PadOrphanToolResultsAndMarkAborted(ToolResultStoppedNote)
	got := s.GetMessages()
	if len(got) != 4 {
		t.Fatalf("want 4 messages (pad + marker), got %d", len(got))
	}
	if got[2].Content != ToolResultStoppedNote || got[2].ToolCallID != "call_7" {
		t.Errorf("pad wrong: %+v", got[2])
	}
	marker := got[3]
	if marker.Role != "user" || marker.Metadata["turnAborted"] != true {
		t.Errorf("marker wrong: role=%q metadata=%v", marker.Role, marker.Metadata)
	}
	if marker.Origin != provider.OriginTurnAbort {
		t.Errorf("marker Origin = %q, want %q", marker.Origin, provider.OriginTurnAbort)
	}
	if marker.Content != turnAbortedStopNote {
		t.Errorf("marker should use the stop-flavored note: %q", marker.Content)
	}

	// Idempotent: nothing left dangling, so a second call changes nothing.
	s.PadOrphanToolResultsAndMarkAborted(ToolResultStoppedNote)
	if got := s.GetMessages(); len(got) != 4 {
		t.Errorf("second call appended again: want 4 messages, got %d", len(got))
	}
}

// TestHealSkipsSessionsWithTurnInFlight pins the cross-space false
// positive: the failure sweep loads a session under the owner's user
// space while a web turn is still running under the chatter's space. The
// two spaces hold different Manager/Session copies, so the sweep's cold
// load looked exactly like crash residue and appended a bogus
// "service restarted" notice onto the live turn (observed on a real
// gateway: a rewind+resend turn hit the 10-minute sweep pass). The
// process-wide in-flight registry must make that cold load a no-op.
func TestHealSkipsSessionsWithTurnInFlight(t *testing.T) {
	dir := t.TempDir()
	key := "chat-inflight-1"

	// The chatter's space loads a clean (empty) conversation, then a turn
	// starts and appends its user message — the live in-flight shape.
	live := NewManager(dir).Get("web", "", key, "")
	live.BeginTurn()
	live.Append(provider.Message{Role: "user", Content: "long running task"})
	if !SessionInFlight(live.AgentID(), live.Key()) {
		t.Fatalf("in-flight registry missed the live turn (agent=%q key=%q)", live.AgentID(), live.Key())
	}

	// The sweep's owner space cold-loads the same conversation.
	other := NewManager(dir).Get("web", "", key, "")
	if got := other.GetMessages(); len(got) != 1 {
		t.Fatalf("cold load during a live turn must not heal; got %d messages: %v", len(got), got)
	}
	if other.TryBeginTurn() {
		t.Fatal("TryBeginTurn must refuse while another Manager's turn is in flight")
	}

	// Once the live turn ends, a fresh cold load heals as before.
	live.EndTurn()
	third := NewManager(dir).Get("web", "", key, "")
	got := third.GetMessages()
	if len(got) != 2 {
		t.Fatalf("want 2 messages after the turn ended (user + lost-note), got %d: %v", len(got), got)
	}
	if got[1].Origin != provider.OriginTurnAbort {
		t.Errorf("healed marker wrong: %+v", got[1])
	}
}

// TestInFlightRegistryCountsOverlappingTurns: two spaces may both begin a
// turn on the same conversation (a user send and an out-of-band trigger
// racing). The registry counts them, so ending one does not clear the
// in-flight signal for the other.
func TestInFlightRegistryCountsOverlappingTurns(t *testing.T) {
	a := &Session{agentID: "a", sessionKey: "k-overlap"}
	b := &Session{agentID: "a", sessionKey: "k-overlap"}
	a.BeginTurn()
	b.BeginTurn()
	a.EndTurn()
	if !SessionInFlight("a", "k-overlap") {
		t.Fatal("registry cleared while a second turn is still in flight")
	}
	b.EndTurn()
	if SessionInFlight("a", "k-overlap") {
		t.Fatal("registry kept the key after the last turn ended")
	}
}
