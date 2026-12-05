package provider

import (
	"encoding/json"
	"testing"
)

// wireMessage is the decode target for asserting on toAPIMessages output.
type wireMessage struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls"`
	ToolCallID string     `json:"tool_call_id"`
}

func decodeWire(t *testing.T, raw []json.RawMessage) []wireMessage {
	t.Helper()
	out := make([]wireMessage, 0, len(raw))
	for i, r := range raw {
		var m wireMessage
		if err := json.Unmarshal(r, &m); err != nil {
			t.Fatalf("wire msg[%d] does not decode: %v (%s)", i, err, r)
		}
		out = append(out, m)
	}
	return out
}

// wireRoles renders the wire as "system|user|asst(A,B)|tool(A)".
func wireRoles(wire []wireMessage) string {
	out := ""
	for i, m := range wire {
		if i > 0 {
			out += "|"
		}
		switch {
		case m.Role == "assistant" && len(m.ToolCalls) > 0:
			out += "asst("
			for j, tc := range m.ToolCalls {
				if j > 0 {
					out += ","
				}
				out += tc.ID
			}
			out += ")"
		case m.Role == "tool":
			out += "tool(" + m.ToolCallID + ")"
		default:
			out += m.Role
		}
	}
	return out
}

// assertStrictToolPairing applies the validation a strict chat API applies
// before accepting a request: every tool message must directly answer a
// tool_call of the assistant message above it (nothing but other replies
// in between), and every declared tool_call must be answered right below.
func assertStrictToolPairing(t *testing.T, msgs []Message) []wireMessage {
	t.Helper()
	wire := decodeWire(t, toAPIMessages(msgs))
	for i, m := range wire {
		if m.Role != "tool" {
			continue
		}
		if m.ToolCallID == "" {
			t.Fatalf("wire msg[%d] is a tool message without tool_call_id: %+v", i, m)
		}
		j := i - 1
		for j >= 0 && wire[j].Role == "tool" {
			j--
		}
		if j < 0 || wire[j].Role != "assistant" || len(wire[j].ToolCalls) == 0 {
			t.Fatalf("wire msg[%d] (tool %q) dangles — no assistant tool_calls directly above it: %s",
				i, m.ToolCallID, wireRoles(wire))
		}
		declared := false
		for _, tc := range wire[j].ToolCalls {
			if tc.ID == m.ToolCallID {
				declared = true
			}
		}
		if !declared {
			t.Fatalf("wire msg[%d] (tool %q) answers none of wire msg[%d]'s tool_calls: %s",
				i, m.ToolCallID, j, wireRoles(wire))
		}
	}
	for i, m := range wire {
		if m.Role != "assistant" {
			continue
		}
		answered := map[string]bool{}
		for k := i + 1; k < len(wire) && wire[k].Role == "tool"; k++ {
			if answered[wire[k].ToolCallID] {
				t.Fatalf("wire msg[%d] answers %q twice: %s", k, wire[k].ToolCallID, wireRoles(wire))
			}
			answered[wire[k].ToolCallID] = true
		}
		for _, tc := range m.ToolCalls {
			if tc.ID == "" {
				t.Fatalf("wire msg[%d] declares an id-less tool_call: %s", i, wireRoles(wire))
			}
			if !answered[tc.ID] {
				t.Fatalf("wire msg[%d] declares tool_call %q that is never answered: %s", i, tc.ID, wireRoles(wire))
			}
		}
	}
	return wire
}

func call(id, name string) ToolCall {
	return ToolCall{ID: id, Type: "function", Function: FunctionCall{Name: name, Arguments: "{}"}}
}

// TestToAPIMessagesDropsDanglingToolResults covers the shape a session
// working set is left in when its assistant(tool_calls) message is lost
// while the tool result survives (the getByKey reload race): the result
// dangles, and every later turn 400s with "Messages with role 'tool' must
// be a response to a preceding message with 'tool_calls'".
func TestToAPIMessagesDropsDanglingToolResults(t *testing.T) {
	msgs := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "run it"},
		{Role: "assistant", Content: "let me check"},
		{Role: "tool", ToolCallID: "call_lost", Name: "exec", Content: "orphaned result"},
		{Role: "assistant", Content: "done"},
		{Role: "user", Content: "next"},
	}
	wire := assertStrictToolPairing(t, msgs)
	if got, want := wireRoles(wire), "system|user|assistant|assistant|user"; got != want {
		t.Fatalf("wire = %s, want %s", got, want)
	}
	if wire[2].Content != "let me check" || wire[3].Content != "done" {
		t.Fatalf("assistant text must survive the repair: %+v", wire)
	}
}

func TestToAPIMessagesDropsInvalidReplies(t *testing.T) {
	cases := []struct {
		name string
		in   []Message
		want string
	}{
		{
			name: "reply after a user message",
			in: []Message{
				{Role: "user", Content: "a"},
				{Role: "tool", ToolCallID: "X", Content: "stray"},
				{Role: "user", Content: "b"},
			},
			want: "user|user",
		},
		{
			name: "reply answering an undeclared id",
			in: []Message{
				{Role: "user", Content: "a"},
				{Role: "assistant", ToolCalls: []ToolCall{call("A", "exec")}},
				{Role: "tool", ToolCallID: "A", Content: "a"},
				{Role: "tool", ToolCallID: "Z", Content: "stray"},
				{Role: "user", Content: "b"},
			},
			want: "user|asst(A)|tool(A)|user",
		},
		{
			name: "duplicate reply for one id",
			in: []Message{
				{Role: "user", Content: "a"},
				{Role: "assistant", ToolCalls: []ToolCall{call("A", "exec")}},
				{Role: "tool", ToolCallID: "A", Content: "a"},
				{Role: "tool", ToolCallID: "A", Content: "a again"},
				{Role: "user", Content: "b"},
			},
			want: "user|asst(A)|tool(A)|user",
		},
		{
			name: "reply without a tool_call_id",
			in: []Message{
				{Role: "user", Content: "a"},
				{Role: "assistant", ToolCalls: []ToolCall{call("A", "exec")}},
				{Role: "tool", ToolCallID: "", Content: "idless"},
				{Role: "tool", ToolCallID: "A", Content: "a"},
				{Role: "user", Content: "b"},
			},
			want: "user|asst(A)|tool(A)|user",
		},
		{
			// Pre-fix loop-detector shape: the warn sat between the
			// assistant and the pad results.
			name: "system message wedged between tool_calls and their replies",
			in: []Message{
				{Role: "user", Content: "a"},
				{Role: "assistant", Content: "trying", ToolCalls: []ToolCall{call("A", "exec")}},
				{Role: "system", Content: "Loop detected"},
				{Role: "tool", ToolCallID: "A", Content: "not executed"},
				{Role: "user", Content: "b"},
			},
			want: "user|assistant|system|user",
		},
		{
			name: "partially answered group is stripped as a whole",
			in: []Message{
				{Role: "user", Content: "a"},
				{Role: "assistant", Content: "trying", ToolCalls: []ToolCall{call("A", "exec"), call("B", "exec")}},
				{Role: "tool", ToolCallID: "A", Content: "a"},
				{Role: "user", Content: "b"},
			},
			want: "user|assistant|user",
		},
		{
			name: "id-less tool_call and its reply are dropped, real call kept",
			in: []Message{
				{Role: "user", Content: "a"},
				{Role: "assistant", ToolCalls: []ToolCall{call("", "exec"), call("A", "exec")}},
				{Role: "tool", ToolCallID: "", Content: "idless"},
				{Role: "tool", ToolCallID: "A", Content: "a"},
				{Role: "user", Content: "b"},
			},
			want: "user|asst(A)|tool(A)|user",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire := assertStrictToolPairing(t, tc.in)
			if got := wireRoles(wire); got != tc.want {
				t.Fatalf("wire = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestToAPIMessagesWellFormedHistoryUntouched: the scanner must leave a
// clean history byte-for-byte alone — in particular the cached assistant
// message is still replayed verbatim (prompt-cache prefix).
func TestToAPIMessagesWellFormedHistoryUntouched(t *testing.T) {
	raw := json.RawMessage(`{"role":"assistant","content":"","reasoning_content":"thinking","tool_calls":[{"id":"A","type":"function","function":{"name":"exec","arguments":"{}"}},{"id":"B","type":"function","function":{"name":"exec","arguments":"{}"}}]}`)
	msgs := []Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "run"},
		{Role: "assistant", ToolCalls: []ToolCall{call("A", "exec"), call("B", "exec")}, RawAssistant: raw},
		{Role: "tool", ToolCallID: "B", Content: "b"},
		{Role: "tool", ToolCallID: "A", Content: "a"},
		{Role: "assistant", Content: "done"},
	}
	// Replies in the model's own order, not the declaration order: valid.
	oa, ot := findOrphanToolCalls(msgs)
	if len(oa) != 0 || len(ot) != 0 {
		t.Fatalf("clean history flagged: assistant=%v tool=%v", oa, ot)
	}
	wire := decodeWire(t, toAPIMessages(msgs))
	if string(toAPIMessages(msgs)[2]) != string(raw) {
		t.Fatalf("cached assistant not replayed verbatim")
	}
	if got, want := wireRoles(wire), "system|user|asst(A,B)|tool(B)|tool(A)|assistant"; got != want {
		t.Fatalf("wire = %s, want %s", got, want)
	}
}

// TestToAPIMessagesRebuildsWhenCacheDisagrees: a cached RawAssistant whose
// tool_calls no longer match the parsed calls must not be replayed — the
// replies below answer the parsed ids.
func TestToAPIMessagesRebuildsWhenCacheDisagrees(t *testing.T) {
	stale := json.RawMessage(`{"role":"assistant","content":"","tool_calls":[{"id":"A","type":"function","function":{"name":"exec","arguments":"{}"}}]}`)
	msgs := []Message{
		{Role: "user", Content: "run"},
		{Role: "assistant", ToolCalls: []ToolCall{call("A", "exec"), call("B", "exec")}, RawAssistant: stale},
		{Role: "tool", ToolCallID: "A", Content: "a"},
		{Role: "tool", ToolCallID: "B", Content: "b"},
		{Role: "user", Content: "next"},
	}
	out := toAPIMessages(msgs)
	if string(out[1]) == string(stale) {
		t.Fatal("stale cache was replayed verbatim; tool B would have no declared call")
	}
	wire := assertStrictToolPairing(t, msgs)
	if got, want := wireRoles(wire), "user|asst(A,B)|tool(A)|tool(B)|user"; got != want {
		t.Fatalf("wire = %s, want %s", got, want)
	}
}

// TestToAPIMessagesCacheOnlyToolCalls: older sessions stored the calls only
// inside RawAssistant; a complete one still replays verbatim, an incomplete
// one is rebuilt as text-only.
func TestToAPIMessagesCacheOnlyToolCalls(t *testing.T) {
	raw := func(ids string) json.RawMessage {
		return json.RawMessage(`{"role":"assistant","content":"hi","tool_calls":[` + ids + `]}`)
	}
	complete := []Message{
		{Role: "user", Content: "run"},
		{Role: "assistant", Content: "hi", RawAssistant: raw(`{"id":"A","type":"function","function":{"name":"exec","arguments":"{}"}}`)},
		{Role: "tool", ToolCallID: "A", Content: "a"},
	}
	out := toAPIMessages(complete)
	if string(out[1]) != string(complete[1].RawAssistant) {
		t.Fatal("complete cache-only group was not replayed verbatim")
	}
	incomplete := []Message{
		{Role: "user", Content: "run"},
		{Role: "assistant", Content: "hi", RawAssistant: raw(`{"id":"A","type":"function","function":{"name":"exec","arguments":"{}"}}`)},
		{Role: "user", Content: "next"},
	}
	wire := assertStrictToolPairing(t, incomplete)
	if got, want := wireRoles(wire), "user|assistant|user"; got != want {
		t.Fatalf("wire = %s, want %s", got, want)
	}
}

// TestFindOrphanToolCalls pins the scanner's two result maps directly.
func TestFindOrphanToolCalls(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: "0"},                                                  // 0
		{Role: "assistant", ToolCalls: []ToolCall{call("A", "exec")}},                 // 1 complete
		{Role: "tool", ToolCallID: "A", Content: "a"},                                 // 2
		{Role: "assistant", ToolCalls: []ToolCall{call("B", "exec"), call("C", "x")}}, // 3 C never answered
		{Role: "tool", ToolCallID: "B", Content: "b"},                                 // 4
		{Role: "user", Content: "5"},                                                  // 5
		{Role: "tool", ToolCallID: "D", Content: "dangles after user"},                // 6
		{Role: "assistant", ToolCalls: []ToolCall{call("E", "exec")}},                 // 7 complete
		{Role: "tool", ToolCallID: "E", Content: "e"},                                 // 8
		{Role: "tool", ToolCallID: "E", Content: "duplicate"},                         // 9
	}
	oa, ot := findOrphanToolCalls(msgs)
	if !oa[3] || len(oa) != 1 {
		t.Fatalf("orphanAssistant = %v, want exactly {3}", oa)
	}
	for i, want := range map[int]bool{2: false, 4: true, 6: true, 8: false, 9: true} {
		if ot[i] != want {
			t.Fatalf("orphanTool[%d] = %v, want %v (full: %v)", i, ot[i], want, ot)
		}
	}
}

// TestResponseInputDropsDanglingOutput: the Responses wire shares the
// scanner — a function_call_output with no function_call above it is
// rejected the same way.
func TestResponseInputDropsDanglingOutput(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: "run"},
		{Role: "assistant", Content: "text only"},
		{Role: "tool", ToolCallID: "call_lost", Content: "orphaned"},
		{Role: "assistant", Content: "done"},
	}
	var outputs int
	for _, item := range toResponseInput(msgs) {
		var probe struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(item, &probe); err != nil {
			t.Fatalf("item does not decode: %v (%s)", err, item)
		}
		if probe.Type == "function_call_output" {
			outputs++
		}
	}
	if outputs != 0 {
		t.Fatalf("dangling function_call_output survived the Responses wire build (%d)", outputs)
	}
}

// TestToAnthropicMessagesDropsDanglingToolResult: Anthropic rejects a
// tool_result block with no tool_use ahead of it just like OpenAI does.
func TestToAnthropicMessagesDropsDanglingToolResult(t *testing.T) {
	_, out := toAnthropicMessages([]Message{
		{Role: "user", Content: "run"},
		{Role: "assistant", Content: "text only"},
		{Role: "tool", ToolCallID: "call_lost", Content: "orphaned"},
		{Role: "assistant", Content: "done"},
	})
	for i, am := range out {
		var blocks []map[string]any
		if err := json.Unmarshal(am.Content, &blocks); err != nil {
			continue
		}
		for _, b := range blocks {
			if bt, _ := b["type"].(string); bt == "tool_result" {
				t.Fatalf("dangling tool_result survived Anthropic wire build at msg %d", i)
			}
		}
	}
}
