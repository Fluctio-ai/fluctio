package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/agent/tools"
	"github.com/fluctio-ai/fluctio/internal/provider"
	"github.com/fluctio-ai/fluctio/internal/session"
)

// loopRoles renders a message list as "user|asst(A,B)|tool(A)|system" so a
// test can pin structure and order without dumping content.
func loopRoles(msgs []provider.Message) string {
	var b strings.Builder
	for i, m := range msgs {
		if i > 0 {
			b.WriteByte('|')
		}
		switch {
		case m.Role == "assistant" && len(m.ToolCalls) > 0:
			b.WriteString("asst(")
			for j, tc := range m.ToolCalls {
				if j > 0 {
					b.WriteByte(',')
				}
				b.WriteString(tc.ID)
			}
			b.WriteByte(')')
		case m.Role == "tool":
			b.WriteString("tool(" + m.ToolCallID + ")")
		default:
			b.WriteString(m.Role)
		}
	}
	return b.String()
}

// assertToolGroupsIntact fails when a tool message is not the immediate
// answer to an assistant tool_calls message, or a declared call has no
// answer in the run right below it.
func assertToolGroupsIntact(t *testing.T, msgs []provider.Message) {
	t.Helper()
	for i, m := range msgs {
		if m.Role == "tool" {
			j := i - 1
			for j >= 0 && msgs[j].Role == "tool" {
				j--
			}
			if j < 0 || msgs[j].Role != "assistant" || len(msgs[j].ToolCalls) == 0 {
				t.Fatalf("msg[%d] tool(%q) dangles: %s", i, m.ToolCallID, loopRoles(msgs))
			}
		}
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		answered := map[string]bool{}
		for k := i + 1; k < len(msgs) && msgs[k].Role == "tool"; k++ {
			answered[msgs[k].ToolCallID] = true
		}
		for _, tc := range m.ToolCalls {
			if !answered[tc.ID] {
				t.Fatalf("msg[%d] declares %q with no reply: %s", i, tc.ID, loopRoles(msgs))
			}
		}
	}
}

func loopCalls(ids ...string) []provider.ToolCall {
	var calls []provider.ToolCall
	for _, id := range ids {
		calls = append(calls, provider.ToolCall{ID: id, Type: "function", Function: provider.FunctionCall{Name: "exec", Arguments: "{}"}})
	}
	return calls
}

// TestBreakOnLoopDetectionPadsBeforeWarning: a loop-detected round ends with
// the assistant's tool_calls, then one not-executed pad per call, and only
// then the warning. The warning used to land between the tool_calls and the
// pads, which strict chat APIs reject.
func TestBreakOnLoopDetectionPadsBeforeWarning(t *testing.T) {
	sess := session.NewManager(t.TempDir()).Get("web", "", "chat-loop-1", "")
	user := provider.Message{Role: "user", Content: "go"}
	asst := provider.Message{Role: "assistant", Content: "again", ToolCalls: loopCalls("A", "B")}
	sess.Append(user)
	sess.Append(asst)

	live := breakOnLoopDetection(sess, []provider.Message{user, asst}, asst.ToolCalls)

	want := "user|asst(A,B)|tool(A)|tool(B)|system"
	if got := loopRoles(live); got != want {
		t.Fatalf("live messages = %s, want %s", got, want)
	}
	stored := sess.GetMessages()
	if got := loopRoles(stored); got != want {
		t.Fatalf("session messages = %s, want %s", got, want)
	}
	assertToolGroupsIntact(t, stored)
	for _, m := range stored[2:4] {
		if !strings.Contains(m.Content, "not executed") {
			t.Fatalf("pad content = %q, want the not-executed note", m.Content)
		}
	}
	if stored[4].Role != "system" || !strings.Contains(stored[4].Content, "Loop detected") {
		t.Fatalf("warning must come last: %+v", stored[4])
	}
}

// TestPersistPTLCompactionKeepsToolGroupsIntact: the retained-tail anchor
// is a longest-common-suffix walk that stops at the first content mismatch
// — typically a tool result compaction truncated. In a parallel group that
// is the FIRST result, so the naive anchor starts the tail at the second
// result, whose assistant(tool_calls) just got summarized away. Every later
// request would be rejected for that dangling reply.
func TestPersistPTLCompactionKeepsToolGroupsIntact(t *testing.T) {
	big := strings.Repeat("x", maxRetainedToolResultBytes+500)
	sess := session.NewManager(t.TempDir()).Get("web", "", "chat-ptl-1", "")
	original := []provider.Message{
		{Role: "user", Content: "u0"},
		{Role: "assistant", Content: "earlier reply"},
		{Role: "user", Content: "u1"},
		{Role: "assistant", ToolCalls: loopCalls("A", "B")},
		{Role: "tool", ToolCallID: "A", Content: big},
		{Role: "tool", ToolCallID: "B", Content: "b"},
		{Role: "assistant", Content: "done"},
	}
	for _, m := range original {
		sess.Append(m)
	}

	// What callLLMWithPTLRecovery hands back: summary in place of the
	// first turn + the same tail with the oversized first result truncated.
	compacted := []provider.Message{
		{Role: "user", Content: "[Conversation Summary]\n..."},
		original[2],
		{Role: "assistant", ToolCalls: loopCalls("A", "B")},
		{Role: "tool", ToolCallID: "A", Content: big[:maxRetainedToolResultBytes] + "\n[... result truncated ...]"},
		original[5],
		original[6],
	}
	persistPTLCompaction(sess, compacted)

	got := sess.GetMessages()
	assertToolGroupsIntact(t, got)
	if len(got) == 0 || !strings.HasPrefix(got[0].Content, "[Conversation Summary]") {
		t.Fatalf("summary must head the persisted history: %s", loopRoles(got))
	}
	if want := "user|asst(A,B)|tool(A)|tool(B)|assistant"; loopRoles(got) != want {
		t.Fatalf("persisted = %s, want %s", loopRoles(got), want)
	}
}

// TestPersistPTLCompactionNoOpOnUntouchedTail: when the compacted tail is
// identical to the session's, there is nothing to gain and the session must
// not be rewritten.
func TestPersistPTLCompactionNoOpOnUntouchedTail(t *testing.T) {
	sess := session.NewManager(t.TempDir()).Get("web", "", "chat-ptl-2", "")
	original := []provider.Message{
		{Role: "user", Content: "u1"},
		{Role: "assistant", ToolCalls: loopCalls("A")},
		{Role: "tool", ToolCallID: "A", Content: "a"},
	}
	for _, m := range original {
		sess.Append(m)
	}
	// Summary + the entire session as the "tail": merged would be longer.
	persistPTLCompaction(sess, append([]provider.Message{{Role: "user", Content: "[Conversation Summary]"}}, original...))
	if got := loopRoles(sess.GetMessages()); got != loopRoles(original) {
		t.Fatalf("session was rewritten for a no-gain compaction: %s", got)
	}
}

// TestExecuteToolsConcurrentlyKeepsResultsAlignedWithCalls: results are
// positional (result[i] answers toolCalls[i]). With a call refused by the
// mode allowlist in front of allowed ones, the runnable subset's positions
// no longer match, and the old loop wrote allowed results into the refusal
// slot and left the tail empty.
func TestExecuteToolsConcurrentlyKeepsResultsAlignedWithCalls(t *testing.T) {
	reg := tools.NewRegistry(t.TempDir(), t.TempDir())
	reg.Register("allowed_tool", "desc", map[string]any{"type": "object"}, func(ctx context.Context, args json.RawMessage) (string, error) {
		return "ran " + string(args), nil
	})
	reg.Register("denied_tool", "desc", map[string]any{"type": "object"}, func(ctx context.Context, args json.RawMessage) (string, error) {
		return "SHOULD NOT RUN", nil
	})
	mk := func(id, name, args string) provider.ToolCall {
		return provider.ToolCall{ID: id, Type: "function", Function: provider.FunctionCall{Name: name, Arguments: args}}
	}
	calls := []provider.ToolCall{
		mk("c0", "denied_tool", `{}`),
		mk("c1", "allowed_tool", `{"n":1}`),
		mk("c2", "denied_tool", `{}`),
		mk("c3", "allowed_tool", `{"n":3}`),
	}

	got := newSDKEngine("s-test").executeToolsConcurrently(context.Background(), reg, calls, t.TempDir(), []string{"allowed_tool"})

	if len(got) != len(calls) {
		t.Fatalf("got %d results for %d calls", len(got), len(calls))
	}
	for i, r := range got {
		if r.toolCallID != calls[i].ID || r.toolName != calls[i].Function.Name {
			t.Fatalf("results[%d] = {%s %s}, want it to answer %s (%s)", i, r.toolCallID, r.toolName, calls[i].ID, calls[i].Function.Name)
		}
	}
	if got[0].err == nil || got[2].err == nil {
		t.Fatalf("refused calls must carry the refusal: %+v", got)
	}
	if got[1].err != nil || got[1].result != `ran {"n":1}` {
		t.Fatalf("results[1] = %+v, want allowed_tool's output", got[1])
	}
	if got[3].err != nil || got[3].result != `ran {"n":3}` {
		t.Fatalf("results[3] = %+v, want allowed_tool's output", got[3])
	}
}
