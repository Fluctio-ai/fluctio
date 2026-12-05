package session

import (
	"encoding/json"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/provider"
)

func asst(ids ...string) provider.Message {
	m := provider.Message{Role: "assistant"}
	for _, id := range ids {
		m.ToolCalls = append(m.ToolCalls, provider.ToolCall{
			ID: id, Type: "function", Function: provider.FunctionCall{Name: "exec", Arguments: "{}"},
		})
	}
	return m
}

func tool(id, content string) provider.Message {
	return provider.Message{Role: "tool", ToolCallID: id, Name: "exec", Content: content}
}

// roles renders a message list as "user|asst(A,B)|tool(A)|system" so a
// table test can pin structure (and order) without dumping content. An
// assistant without tool calls renders as a bare "assistant".
func roles(msgs []provider.Message) string {
	out := make([]byte, 0, 64)
	for i, m := range msgs {
		if i > 0 {
			out = append(out, '|')
		}
		switch {
		case m.Role == "assistant" && len(m.ToolCalls) > 0:
			out = append(out, "asst("...)
			for j, tc := range m.ToolCalls {
				if j > 0 {
					out = append(out, ',')
				}
				out = append(out, tc.ID...)
			}
			out = append(out, ')')
		case m.Role == "tool":
			out = append(out, "tool("...)
			out = append(out, m.ToolCallID...)
			out = append(out, ')')
		case m.Role == "system":
			out = append(out, "system["...)
			out = append(out, m.Content...)
			out = append(out, ']')
		default:
			out = append(out, m.Role...)
		}
	}
	return string(out)
}

func TestRepairToolPairing(t *testing.T) {
	cases := []struct {
		name    string
		in      []provider.Message
		want    string
		changed bool
	}{
		{
			name:    "well-formed parallel group is untouched",
			in:      []provider.Message{{Role: "user"}, asst("A"), tool("A", "a"), asst("B", "C"), tool("B", "b"), tool("C", "c"), {Role: "assistant", Content: "done"}},
			want:    "user|asst(A)|tool(A)|asst(B,C)|tool(B)|tool(C)|assistant",
			changed: false,
		},
		{
			name:    "system note after the results stays put (no phantom rewrite)",
			in:      []provider.Message{asst("A"), tool("A", "a"), {Role: "system", Content: "note"}, {Role: "user"}},
			want:    "asst(A)|tool(A)|system[note]|user",
			changed: false,
		},
		{
			// The shape the getByKey lost-update race leaves behind: the
			// assistant(tool_calls) was erased, its result was not.
			name:    "tool result whose assistant was lost is dropped",
			in:      []provider.Message{{Role: "user"}, {Role: "assistant", Content: "working"}, tool("X", "orphan"), {Role: "assistant", Content: "done"}},
			want:    "user|assistant|assistant",
			changed: true,
		},
		{
			name:    "tool result after a user message is dropped",
			in:      []provider.Message{{Role: "user"}, tool("X", "orphan"), {Role: "user"}},
			want:    "user|user",
			changed: true,
		},
		{
			name:    "tool result answering an undeclared id is dropped",
			in:      []provider.Message{asst("A"), tool("A", "a"), tool("Z", "stray"), {Role: "user"}},
			want:    "asst(A)|tool(A)|user",
			changed: true,
		},
		{
			name:    "duplicate answer for one id is dropped",
			in:      []provider.Message{asst("A"), tool("A", "a"), tool("A", "a again"), {Role: "user"}},
			want:    "asst(A)|tool(A)|user",
			changed: true,
		},
		{
			name:    "result without a tool_call_id is dropped",
			in:      []provider.Message{asst("A"), tool("", "idless"), {Role: "user"}},
			want:    "asst(A)|tool(A)|user",
			changed: true,
		},
		{
			// The pre-fix loop-detector shape: the warn sat between the
			// assistant and the pad results.
			name:    "system note wedged into the group moves below the results",
			in:      []provider.Message{asst("A"), {Role: "system", Content: "loop"}, tool("A", "a"), {Role: "user"}},
			want:    "asst(A)|tool(A)|system[loop]|user",
			changed: true,
		},
		{
			name:    "unanswered call the conversation moved past gets a pad",
			in:      []provider.Message{asst("A", "B"), tool("A", "a"), {Role: "user"}},
			want:    "asst(A,B)|tool(A)|tool(B)|user",
			changed: true,
		},
		{
			name:    "group with no results at all before a user message is padded",
			in:      []provider.Message{{Role: "user"}, asst("A"), {Role: "user"}},
			want:    "user|asst(A)|tool(A)|user",
			changed: true,
		},
		{
			// Tail of an interrupted turn belongs to healInterruptedTurn,
			// which adds the boundary marker; the repair must not pre-empt it.
			name:    "unanswered trailing group is left to the crash heal",
			in:      []provider.Message{{Role: "user"}, asst("A", "B"), tool("A", "a")},
			want:    "user|asst(A,B)|tool(A)",
			changed: false,
		},
		{
			name:    "reorder still applies to a trailing group without padding it",
			in:      []provider.Message{{Role: "user"}, asst("A", "B"), {Role: "system", Content: "loop"}, tool("A", "a")},
			want:    "user|asst(A,B)|tool(A)|system[loop]",
			changed: true,
		},
		{
			// Older sessions only carried the calls inside RawAssistant.
			name: "tool_calls known only through RawAssistant still own their results",
			in: []provider.Message{
				{Role: "assistant", RawAssistant: json.RawMessage(`{"role":"assistant","content":"","tool_calls":[{"id":"A","type":"function","function":{"name":"exec","arguments":"{}"}}]}`)},
				tool("A", "a"),
				{Role: "user"},
			},
			want:    "assistant|tool(A)|user",
			changed: false,
		},
		{
			name: "id-less tool_call cannot be answered; its group is padded past",
			in: []provider.Message{
				{Role: "assistant", ToolCalls: []provider.ToolCall{
					{ID: "", Type: "function"},
					{ID: "B", Type: "function", Function: provider.FunctionCall{Name: "exec"}},
				}},
				tool("", "idless"),
				{Role: "user"},
			},
			want:    "asst(,B)|tool(B)|user",
			changed: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := roles(tc.in)
			got, changed := repairToolPairing(tc.in)
			if roles(tc.in) != before {
				t.Fatal("input slice was mutated")
			}
			if r := roles(got); r != tc.want {
				t.Fatalf("repaired = %q, want %q", r, tc.want)
			}
			if changed != tc.changed {
				t.Fatalf("changed = %v, want %v", changed, tc.changed)
			}
			if changed {
				assertToolPairing(t, got)
			}
		})
	}
}

// TestRepairToolPairingPadCarriesCallIdentity: the pad must answer under the
// declared id and name the declared tool, or the wire pairing it exists to
// restore is wrong again.
func TestRepairToolPairingPadCarriesCallIdentity(t *testing.T) {
	in := []provider.Message{
		{Role: "assistant", Timestamp: 42, ToolCalls: []provider.ToolCall{
			{ID: "A", Type: "function", Function: provider.FunctionCall{Name: "read_file"}},
			{ID: "B", Type: "function", Function: provider.FunctionCall{Name: "web_search"}},
		}},
		tool("A", "a"),
		{Role: "user"},
	}
	got, _ := repairToolPairing(in)
	pad := got[2]
	if pad.Role != "tool" || pad.ToolCallID != "B" || pad.Name != "web_search" || pad.Content != toolResultLostNote {
		t.Fatalf("pad = %+v, want tool result for B by web_search", pad)
	}
	if pad.Timestamp != 42 {
		t.Fatalf("pad timestamp = %d, want the assistant's (42)", pad.Timestamp)
	}
}

// TestRepairToolPairingIsIdempotent: a second pass over repaired output must
// be a no-op, or every reload would log a warning and re-save the session.
func TestRepairToolPairingIsIdempotent(t *testing.T) {
	in := []provider.Message{
		{Role: "user"}, tool("X", "orphan"), asst("A", "B"), {Role: "system", Content: "loop"}, tool("A", "a"), {Role: "user"},
	}
	once, _ := repairToolPairing(in)
	twice, changed := repairToolPairing(once)
	if changed || roles(twice) != roles(once) {
		t.Fatalf("repair is not idempotent: %q -> %q (changed=%v)", roles(once), roles(twice), changed)
	}
}

// TestWellFormedLoadIsNotResaved: the load-time repair must not touch the
// store for a clean working set — a rewrite on every Get would be pure
// write amplification.
func TestWellFormedLoadIsNotResaved(t *testing.T) {
	st := &gatedStore{key: "chat-clean-1"}
	clean := []provider.Message{{Role: "user"}, asst("A"), tool("A", "a"), {Role: "assistant", Content: "done"}}
	st.mu.Lock()
	st.saved = append([]provider.Message(nil), clean...)
	st.mu.Unlock()

	mgr := NewManagerWithStoreForUser(t.TempDir(), st, "user-1", "agent-1")
	s := mgr.Get("web", "", "chat-clean-1", "")
	mgr.Get("web", "", "chat-clean-1", "")
	if got := roles(s.GetMessages()); got != roles(clean) {
		t.Fatalf("clean history changed on load: %q", got)
	}
	if n := st.saveCount(); n != 0 {
		t.Fatalf("clean history triggered %d working-set save(s) on load, want 0", n)
	}
}
