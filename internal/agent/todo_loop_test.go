package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

// scriptedProvider answers every call with the next scripted response and
// records the request messages each call saw. Once the script runs out it
// answers with a text reply (no tools), which ends the loop instead of
// hanging a test.
type scriptedProvider struct {
	mu       sync.Mutex
	script   []provider.Response
	requests [][]provider.Message
}

func (p *scriptedProvider) next(messages []provider.Message) provider.Response {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, messages)
	if len(p.script) == 0 {
		return provider.Response{Content: "[script exhausted]"}
	}
	resp := p.script[0]
	p.script = p.script[1:]
	return resp
}

func (p *scriptedProvider) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

func (p *scriptedProvider) request(i int) []provider.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests[i]
}

func (p *scriptedProvider) Chat(ctx context.Context, messages []provider.Message, tools []provider.Tool, model string, maxTokens int, temperature float64) (*provider.Response, error) {
	resp := p.next(messages)
	return &resp, nil
}

func (p *scriptedProvider) ChatStream(ctx context.Context, messages []provider.Message, tools []provider.Tool, model string, maxTokens int, temperature float64) (*provider.StreamReader, error) {
	resp := p.next(messages)
	raw, _ := json.Marshal(map[string]any{
		"role":       "assistant",
		"content":    resp.Content,
		"tool_calls": resp.ToolCalls,
	})
	ch := make(chan provider.StreamChunk, 1)
	ch <- provider.StreamChunk{Content: resp.Content, ToolCalls: resp.ToolCalls, Done: true, RawAssistant: raw}
	close(ch)
	return provider.NewStreamReader(ch), nil
}

// TestHandleMessageTodoGateEndToEnd drives the real ReAct loop through the
// shape the user reported: the model does the work, answers, and never
// ticks todo.md. The gate must send the turn back, run the tick, and
// archive the finished list — all inside the one turn.
func TestHandleMessageTodoGateEndToEnd(t *testing.T) {
	home := t.TempDir()
	ws := t.TempDir()
	prov := &scriptedProvider{script: []provider.Response{
		// Round 1: the "final" answer while the checklist still has an
		// open item.
		{Content: "Report is written."},
		// Round 2: the model ticks the item it actually finished.
		{ToolCalls: []provider.ToolCall{{
			ID:       "call_tick",
			Type:     "function",
			Function: provider.FunctionCall{Name: "edit_file", Arguments: `{"path":"todo.md","old_string":"- [ ] write the report","new_string":"- [x] write the report"}`},
		}}},
		// Round 3: the short confirmation the reminder asks for.
		{Content: "Ticked the checklist."},
	}}
	a := NewAgent(config.ResolvedAgent{
		ID: "todo-e2e", Home: home, Workspace: ws, Model: "test/model",
		MaxTokens: 1024, MaxToolIterations: 8,
	}, prov, nil, t.TempDir())
	a.authGate = nil // host-mode test: no write-approval prompts

	const chatID = "todo-e2e-chat"
	// bindSession scopes host-mode file tools to sessions/<key>/.
	scope := filepath.Join(ws, "sessions", chatID)
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatalf("mkdir scope: %v", err)
	}
	writeTodoFile(t, scope, "- [x] gather sources\n- [ ] write the report\n")

	reply := a.HandleMessage(context.Background(), bus.InboundMessage{Channel: "web", ChatID: chatID, Text: "write the report"})

	if n := prov.calls(); n != 3 {
		t.Fatalf("LLM calls = %d, want 3 (answer, reconciliation round, confirmation)", n)
	}

	// Request 2 rode on top of the delivered answer plus the reminder.
	req2 := prov.request(1)
	if len(req2) < 2 {
		t.Fatalf("request 2 has %d messages", len(req2))
	}
	reminder, answer := req2[len(req2)-1], req2[len(req2)-2]
	if reminder.Role != "system" || !strings.Contains(reminder.Content, "todo.md check") {
		t.Fatalf("request 2 must end with the todo reminder, got %s: %q", reminder.Role, firstLine(reminder.Content))
	}
	if !strings.Contains(reminder.Content, "- [ ] write the report") {
		t.Fatalf("reminder must list the open item:\n%s", reminder.Content)
	}
	if answer.Role != "assistant" || answer.Content != "Report is written." {
		t.Fatalf("the delivered answer must ride along before the reminder, got %+v", answer)
	}

	// Request 3 saw the tick round.
	var sawTick bool
	for _, m := range prov.request(2) {
		for _, tc := range m.ToolCalls {
			if tc.ID == "call_tick" {
				sawTick = true
			}
		}
		if m.Role == "tool" && m.ToolCallID == "call_tick" && !strings.Contains(m.Content, "Edited") {
			t.Fatalf("edit_file result = %q, want an applied edit", m.Content)
		}
	}
	if !sawTick {
		t.Fatal("request 3 does not carry the edit_file round")
	}

	// The now-terminal list was archived by the runtime and cleared.
	if got := readTodoFile(t, scope); got != "" {
		t.Fatalf("todo.md = %q, want it cleared after the turn", got)
	}
	snaps := archivedSnapshots(t, scope)
	if len(snaps) != 1 {
		t.Fatalf("snapshots = %v, want exactly one", snaps)
	}
	for name, content := range snaps {
		if !strings.HasSuffix(name, ".done.md") || !strings.Contains(content, "- [x] write the report") {
			t.Fatalf("snapshot %q = %q, want the ticked checklist", name, content)
		}
	}

	// Both text segments reached the caller (answer first).
	if !strings.HasPrefix(reply, "Report is written.") || !strings.Contains(reply, "Ticked the checklist.") {
		t.Fatalf("reply = %q, want the answer followed by the confirmation", reply)
	}
}

// TestHandleMessageTodoGateCleanTurnAddsNoRound: with nothing to reconcile
// the gate is invisible — one call, exactly as before.
func TestHandleMessageTodoGateCleanTurnAddsNoRound(t *testing.T) {
	home := t.TempDir()
	ws := t.TempDir()
	prov := &scriptedProvider{script: []provider.Response{{Content: "Hi!"}}}
	a := NewAgent(config.ResolvedAgent{
		ID: "todo-clean", Home: home, Workspace: ws, Model: "test/model",
		MaxTokens: 1024, MaxToolIterations: 8,
	}, prov, nil, t.TempDir())

	reply := a.HandleMessage(context.Background(), bus.InboundMessage{Channel: "web", ChatID: "todo-clean-chat", Text: "hello"})

	if n := prov.calls(); n != 1 {
		t.Fatalf("LLM calls = %d, want 1 for a turn without a checklist", n)
	}
	if reply != "Hi!" {
		t.Fatalf("reply = %q", reply)
	}
}

// TestHandleMessageTodoGateStopsAtBudget: a model that keeps answering
// without touching the checklist must not loop forever — the turn ends
// after the budget and the open list is left as the honest record.
func TestHandleMessageTodoGateStopsAtBudget(t *testing.T) {
	home := t.TempDir()
	ws := t.TempDir()
	prov := &scriptedProvider{script: []provider.Response{
		{Content: "Done (ignores the checklist)."},
		{Content: "Still done."},
		{Content: "Really done now."},
		{Content: "This call must not happen."},
	}}
	a := NewAgent(config.ResolvedAgent{
		ID: "todo-budget", Home: home, Workspace: ws, Model: "test/model",
		MaxTokens: 1024, MaxToolIterations: 8,
	}, prov, nil, t.TempDir())
	a.authGate = nil

	const chatID = "todo-budget-chat"
	scope := filepath.Join(ws, "sessions", chatID)
	if err := os.MkdirAll(scope, 0o755); err != nil {
		t.Fatalf("mkdir scope: %v", err)
	}
	writeTodoFile(t, scope, "- [ ] never ticked\n")

	a.HandleMessage(context.Background(), bus.InboundMessage{Channel: "web", ChatID: chatID, Text: "go"})

	if want := 1 + maxTodoReconcileRounds; prov.calls() != want {
		t.Fatalf("LLM calls = %d, want %d (answer + %d reconciliation rounds)", prov.calls(), want, maxTodoReconcileRounds)
	}
	if got := readTodoFile(t, scope); got != "- [ ] never ticked\n" {
		t.Fatalf("open list must be left in place, got %q", got)
	}
	if len(archivedSnapshots(t, scope)) != 0 {
		t.Fatal("an open list must not be archived")
	}
}
