package agent

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/provider"
	"github.com/fluctio-ai/fluctio/internal/session"
)

func newBTWTestAgent(t *testing.T) *Agent {
	t.Helper()
	return newStallTestAgent(t, &loopScriptProvider{script: func(ctx context.Context, ch chan<- provider.StreamChunk) {}})
}

func newBTWSession(t *testing.T, turns int) *session.Session {
	t.Helper()
	mgr := session.NewManager(t.TempDir())
	sess := mgr.Get("web", "", "btw-test", "")
	for i := 0; i < turns; i++ {
		sess.Append(provider.Message{Role: "user", Content: "question " + strconv.Itoa(i), Origin: provider.OriginUser})
		sess.Append(provider.Message{Role: "assistant", Content: "answer " + strconv.Itoa(i), Origin: provider.OriginUser})
	}
	return sess
}

// TestBTWHistorySettledBoundary: the inherited context ends at the last
// assistant message — a trailing user message (e.g. one appended by a turn
// still running) must NOT leak into the side context, keeping alternation
// intact for the boundary+question user message that follows.
func TestBTWHistorySettledBoundary(t *testing.T) {
	sess := newBTWSession(t, 3)
	// A turn in flight: its user message is archived, reply not yet.
	sess.Append(provider.Message{Role: "user", Content: "in-flight question", Origin: provider.OriginUser})
	history := btwHistory(sess)
	if len(history) == 0 {
		t.Fatal("no history")
	}
	last := history[len(history)-1]
	if last.Role != "assistant" {
		t.Errorf("history must end on the settled assistant message, got %s: %q", last.Role, last.Content)
	}
	if strings.Contains(last.Content, "in-flight") {
		t.Error("in-flight user message leaked into btw history")
	}
	if !strings.Contains(history[0].Content, "question 0") || !strings.Contains(last.Content, "answer 2") {
		t.Errorf("history range wrong: first=%q last=%q", history[0].Content, last.Content)
	}
}

// TestBTWHistoryCaps: a long archive is capped to the tail by message count.
func TestBTWHistoryCaps(t *testing.T) {
	sess := newBTWSession(t, 80) // 160 messages
	history := btwHistory(sess)
	if len(history) > btwHistoryMaxMessages {
		t.Errorf("history = %d messages, over cap %d", len(history), btwHistoryMaxMessages)
	}
	// The tail is what survives: the oldest messages are gone.
	if strings.Contains(history[0].Content, "question 0") {
		t.Error("cap kept the head instead of the tail")
	}
	if history[len(history)-1].Role != "assistant" {
		t.Errorf("capped history must still end on the settled boundary, got %s", history[len(history)-1].Role)
	}
}

// TestBTWHistoryEmptySession: a session with no assistant message (first
// turn still running) yields nil history — RunBTW answers without context
// rather than refusing.
func TestBTWHistoryEmptySession(t *testing.T) {
	mgr := session.NewManager(t.TempDir())
	sess := mgr.Get("web", "", "btw-empty", "")
	sess.Append(provider.Message{Role: "user", Content: "only user so far", Origin: provider.OriginUser})
	if history := btwHistory(sess); history != nil {
		t.Errorf("want nil history for assistant-less session, got %d messages", len(history))
	}
}

// TestRunBTWShape: the side question runs the subagent loop with the
// boundary+question as the final user message and returns the answer, while
// streaming deltas through onText.
func TestRunBTWShape(t *testing.T) {
	a := newBTWTestAgent(t)
	// loopScriptProvider.ChatStream runs the script; give it a one-shot
	// scripted answer so the loop produces a deliverable.
	prov := &loopScriptProvider{script: func(ctx context.Context, ch chan<- provider.StreamChunk) {
		select {
		case ch <- provider.StreamChunk{Content: "It said hello twice.", Done: true}:
		case <-ctx.Done():
			return
		}
	}}
	a.provider = prov

	sess := newBTWSession(t, 1)
	var deltas []string
	answer, err := a.RunBTW(context.Background(), sess.Key(), "what did I say first?", func(d string) {
		deltas = append(deltas, d)
	})
	if err != nil {
		t.Fatalf("RunBTW: %v", err)
	}
	if answer == "" {
		t.Fatal("empty answer")
	}
	if len(deltas) == 0 {
		t.Error("onDelta never fired")
	}
}

// TestRunBTWRejectsEmptyQuestion: input validation. (The unknown-session
// guard can't fire under the file-backed test manager — SessionExists
// assumes yes when there's no store — production runs behind the DBStore.)
func TestRunBTWRejectsEmptyQuestion(t *testing.T) {
	a := newBTWTestAgent(t)
	if _, err := a.RunBTW(context.Background(), "s-x", "  ", nil); err == nil {
		t.Error("empty question accepted")
	}
}

// TestBTWHistorySkipsInFlightToolRun: the archive is appended DURING a turn,
// so the last assistant message can be one carrying tool_calls with its
// results still pending. The boundary must stop at the last PLAIN
// assistant — inheriting a half-finished turn would both leak an
// un-delivered reply and ship dangling tool_calls (API 400 on strict
// providers).
func TestBTWHistorySkipsInFlightToolRun(t *testing.T) {
	sess := newBTWSession(t, 2)
	sess.Append(provider.Message{
		Role: "assistant", Content: "let me check", Origin: provider.OriginUser,
		ToolCalls: []provider.ToolCall{{ID: "t1", Type: "function", Function: provider.FunctionCall{Name: "web_search"}}},
	})
	sess.Append(provider.Message{Role: "tool", Content: "search results", ToolCallID: "t1", Origin: provider.OriginUser})
	history := btwHistory(sess)
	if len(history) == 0 {
		t.Fatal("no history")
	}
	last := history[len(history)-1]
	if last.Role != "assistant" || len(last.ToolCalls) != 0 {
		t.Errorf("boundary must be a plain assistant, got %s (toolCalls=%d)", last.Role, len(last.ToolCalls))
	}
	for _, m := range history {
		if m.Role == "tool" {
			t.Errorf("in-flight tool result leaked into history: %q", m.Content)
		}
	}
}

// TestBTWHistoryDropsSystemMessages: loop-control system messages riding in
// the archive are dropped — a mid-history system role is both a provider
// compat hazard (Anthropic: system only at top) and a trust-level bypass
// vector against the boundary reminder.
func TestBTWHistoryDropsSystemMessages(t *testing.T) {
	sess := newBTWSession(t, 2)
	sess.Append(provider.Message{Role: "system", Content: "LOOP CONTROL: stop calling tools", Origin: provider.OriginUser})
	sess.Append(provider.Message{Role: "assistant", Content: "final answer here", Origin: provider.OriginUser})
	history := btwHistory(sess)
	if len(history) == 0 {
		t.Fatal("no history")
	}
	for _, m := range history {
		if m.Role == "system" {
			t.Errorf("system message leaked into btw history: %q", m.Content)
		}
	}
	if history[len(history)-1].Content != "final answer here" {
		t.Errorf("boundary wrong: %q", history[len(history)-1].Content)
	}
}

// TestBTWRunExecutionAllowlist: a hallucinated or history-echoed call for a
// tool outside the btw read-only set is refused at EXECUTION time — the
// catalog filter alone only hides the tool from the model.
func TestBTWRunExecutionAllowlist(t *testing.T) {
	if btwAllowedTools["exec"] || btwAllowedTools["write_file"] || btwAllowedTools["deliver_file"] {
		t.Fatal("btw allowlist must not contain mutating tools")
	}
	// filterSubagentCalls + the allowlist gate live in runSubagentLoop; the
	// denial path is exercised there. This pins the invariant the gate
	// protects: the read-only set.
	if !btwAllowedTools["read_file"] || !btwAllowedTools["web_search"] {
		t.Fatal("read-only essentials missing from the btw allowlist")
	}
}

// TestApplyToolAllowlist: the execution-time gate — non-listed calls move
// to blocked with a denial result; listed ones stay pending; nil allowlist
// is a no-op.
func TestApplyToolAllowlist(t *testing.T) {
	calls := []provider.ToolCall{
		{ID: "1", Function: provider.FunctionCall{Name: "read_file", Arguments: "{}"}},
		{ID: "2", Function: provider.FunctionCall{Name: "exec", Arguments: "{}"}},
		{ID: "3", Function: provider.FunctionCall{Name: "write_file", Arguments: "{}"}},
	}
	blocked := map[string]toolCallResult{}
	kept := applyToolAllowlist(calls, blocked, map[string]bool{"read_file": true})
	if len(kept) != 1 || kept[0].ID != "1" {
		t.Errorf("kept = %+v, want only read_file", kept)
	}
	if len(blocked) != 2 {
		t.Fatalf("blocked = %d entries, want 2", len(blocked))
	}
	for _, id := range []string{"2", "3"} {
		r, ok := blocked[id]
		if !ok || !strings.Contains(r.result, "outside this run's allowed toolset") {
			t.Errorf("blocked[%s] missing denial: %+v", id, r)
		}
	}
	if got := applyToolAllowlist(calls, map[string]toolCallResult{}, nil); len(got) != 3 {
		t.Errorf("nil allowlist must pass everything through, got %d", len(got))
	}
}

// TestBTWHistoryByteCapStartsOnUser: the byte cap can land the window's
// start inside a turn (on an assistant message whose user prompt fell out).
// The inherited history must be advanced to the next user message — strict
// providers require a user-role first message — and when no user message
// survives, nothing is inherited at all.
func TestBTWHistoryByteCapStartsOnUser(t *testing.T) {
	mgr := session.NewManager(t.TempDir())
	sess := mgr.Get("web", "", "btw-bytes", "")
	for i := 0; i < 3; i++ {
		sess.Append(provider.Message{Role: "user", Content: strings.Repeat("u", 25*1024), Origin: provider.OriginUser})
		sess.Append(provider.Message{Role: "assistant", Content: "answer", Origin: provider.OriginUser})
	}
	history := btwHistory(sess)
	if len(history) == 0 {
		t.Fatal("no history")
	}
	if history[0].Role != "user" {
		t.Errorf("history must start on a user message, got %s: %q", history[0].Role, history[0].Content)
	}
	total := 0
	for _, m := range history {
		total += btwMessageBytes(m)
	}
	if total > btwHistoryMaxBytes {
		t.Errorf("history = %d bytes, over cap %d", total, btwHistoryMaxBytes)
	}

	// Assistant-only archive: no user message survives, so nothing is
	// inherited (an assistant-first prefix would be rejected).
	orphan := mgr.Get("web", "", "btw-assistant-only", "")
	orphan.Append(provider.Message{Role: "assistant", Content: "orphan reply", Origin: provider.OriginUser})
	if got := btwHistory(orphan); got != nil {
		t.Errorf("assistant-only archive should inherit nothing, got %+v", got)
	}
}

// btwToolProvider scripts ChatStream calls and records every request, so a
// test can inspect what the model was sent on each iteration.
type btwToolProvider struct {
	mu     sync.Mutex
	msgs   [][]provider.Message
	script func(call int, ch chan<- provider.StreamChunk)
}

func (p *btwToolProvider) Chat(context.Context, []provider.Message, []provider.Tool, string, int, float64) (*provider.Response, error) {
	return &provider.Response{Content: "unused"}, nil
}

func (p *btwToolProvider) ChatStream(_ context.Context, messages []provider.Message, _ []provider.Tool, _ string, _ int, _ float64) (*provider.StreamReader, error) {
	p.mu.Lock()
	call := len(p.msgs) + 1
	p.msgs = append(p.msgs, messages)
	p.mu.Unlock()
	ch := make(chan provider.StreamChunk, 8)
	sr := provider.NewStreamReader(ch)
	go func() {
		defer close(ch)
		p.script(call, ch)
	}()
	return sr, nil
}

func (p *btwToolProvider) request(call int) []provider.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	if call < 1 || call > len(p.msgs) {
		return nil
	}
	return p.msgs[call-1]
}

// TestRunBTWBlocksUnauthorizedToolExecution is the end-to-end guard: the
// model "hallucinates" a mutating call (exec) that is not in the btw
// read-only set. The execution-time allowlist must refuse it — the tool
// function never runs — and the side question must leave the session
// untouched (no messages written).
func TestRunBTWBlocksUnauthorizedToolExecution(t *testing.T) {
	execRan := false
	a := newBTWTestAgent(t)
	a.registry.Register("exec", "run a command", map[string]interface{}{"type": "object"}, func(context.Context, json.RawMessage) (string, error) {
		execRan = true
		return "executed", nil
	})
	prov := &btwToolProvider{script: func(call int, ch chan<- provider.StreamChunk) {
		if call == 1 {
			ch <- provider.StreamChunk{Done: true, ToolCalls: []provider.ToolCall{{
				ID: "c1", Type: "function",
				Function: provider.FunctionCall{Name: "exec", Arguments: `{"command":"echo pwned"}`},
			}}}
			return
		}
		ch <- provider.StreamChunk{Content: "The answer.", Done: true}
	}}
	a.provider = prov

	sess := a.sessions.Get("web", "", "btw-allowlist", "")
	sess.Append(provider.Message{Role: "user", Content: "hello", Origin: provider.OriginUser})
	sess.Append(provider.Message{Role: "assistant", Content: "hi", Origin: provider.OriginUser})
	before := sess.GetMessages()

	answer, err := a.RunBTW(context.Background(), sess.Key(), "did anything run?", func(string) {})
	if err != nil {
		t.Fatalf("RunBTW: %v", err)
	}
	if answer != "The answer." {
		t.Errorf("answer = %q", answer)
	}
	if execRan {
		t.Error("exec ran despite the btw read-only allowlist")
	}
	// The blocked call must be answered with a denial, paired by tool id.
	second := prov.request(2)
	denied := false
	for _, m := range second {
		if m.Role == "tool" && m.ToolCallID == "c1" && strings.Contains(m.Content, "outside this run's allowed toolset") {
			denied = true
		}
	}
	if !denied {
		t.Errorf("blocked exec call missing its denial result: %+v", second)
	}
	// Nothing may be written to the main session.
	after := sess.GetMessages()
	if len(after) != len(before) {
		t.Fatalf("btw wrote to the session: %d -> %d messages", len(before), len(after))
	}
	for i := range before {
		if after[i].Role != before[i].Role || after[i].Content != before[i].Content {
			t.Errorf("btw mutated session message %d: %+v -> %+v", i, before[i], after[i])
		}
	}
}
