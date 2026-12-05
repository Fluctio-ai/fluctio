package session

import (
	"encoding/json"

	"github.com/fluctio-ai/fluctio/internal/provider"
)

// toolResultLostNote pads an assistant tool_call whose result is gone from
// the working set while the conversation moved on past it. Distinct from
// ToolResultStoppedNote (the turn was stopped before the tool returned) and
// toolResultCrashNote (the daemon died): here the reply may well have been
// produced — it just never made it into the saved history.
const toolResultLostNote = "(no result recorded — the tool reply was lost before it could be saved)"

// repairToolPairing rewrites a working set whose assistant(tool_calls)/tool
// structure is broken into one every chat API accepts, and reports whether
// anything changed. Each assistant tool_calls group must be followed
// immediately by one tool result per call id; OpenAI-compatible APIs reject
// anything else with "Messages with role 'tool' must be a response to a
// preceding message with 'tool_calls'", and once that shape is persisted
// every later turn fails the same way.
//
// What it fixes:
//   - a tool result with no assistant tool_calls directly ahead of it (the
//     assistant was lost, or the result landed after a user/system message)
//     is dropped;
//   - a result answering an id the assistant never declared, or answering
//     one twice, is dropped;
//   - a system message wedged between the assistant and its results moves
//     below the group;
//   - calls left unanswered while the conversation moved on get a pad.
//
// An unanswered group at the very END of the working set is left alone: that
// is a turn that was cut off, and healInterruptedTurn /
// PadOrphanToolResultsAndMarkAborted own it (they add the boundary marker
// the model needs, which this repair must not pre-empt).
//
// Pure function; the input slice is never mutated.
func repairToolPairing(msgs []provider.Message) ([]provider.Message, bool) {
	out := make([]provider.Message, 0, len(msgs))
	changed := false
	for i := 0; i < len(msgs); {
		m := msgs[i]
		calls := declaredToolCalls(m)
		if m.Role != "assistant" || len(calls) == 0 {
			if m.Role == "tool" {
				// Reached outside any group: nothing directly ahead
				// declares this call, so no API will accept it.
				changed = true
			} else {
				out = append(out, m)
			}
			i++
			continue
		}

		out = append(out, m)
		answered := make(map[string]bool, len(calls))
		var deferred []provider.Message // system notes wedged into the group
		movedOn := false                // a user/assistant message ended the group
		reordered := false              // a result had to climb over a note
		j := i + 1
	scan:
		for ; j < len(msgs); j++ {
			switch msgs[j].Role {
			case "system":
				deferred = append(deferred, msgs[j])
			case "tool":
				id := msgs[j].ToolCallID
				if id == "" || !containsID(calls, id) || answered[id] {
					changed = true
					continue scan
				}
				answered[id] = true
				if len(deferred) > 0 {
					reordered = true
				}
				out = append(out, msgs[j])
			default:
				movedOn = true
				break scan
			}
		}
		if movedOn {
			// Only a group the conversation moved PAST gets pads — a
			// trailing one belongs to the interrupted-turn heal path.
			for _, tc := range calls {
				if answered[tc.ID] {
					continue
				}
				out = append(out, provider.Message{
					Role:       "tool",
					ToolCallID: tc.ID,
					Name:       tc.Function.Name,
					Content:    toolResultLostNote,
					Timestamp:  m.Timestamp,
				})
				changed = true
			}
		}
		if reordered {
			changed = true
		}
		out = append(out, deferred...)
		i = j
	}
	return out, changed
}

// declaredToolCalls lists the tool calls an assistant message declares,
// skipping id-less entries (nothing can ever answer those). Parsed
// ToolCalls win; older sessions only stored the calls inside RawAssistant.
func declaredToolCalls(m provider.Message) []provider.ToolCall {
	calls := m.ToolCalls
	if len(calls) == 0 && len(m.RawAssistant) > 0 {
		var raw struct {
			ToolCalls []provider.ToolCall `json:"tool_calls"`
		}
		if json.Unmarshal(m.RawAssistant, &raw) == nil {
			calls = raw.ToolCalls
		}
	}
	out := calls[:0:0]
	for _, tc := range calls {
		if tc.ID != "" {
			out = append(out, tc)
		}
	}
	return out
}

func containsID(calls []provider.ToolCall, id string) bool {
	for _, tc := range calls {
		if tc.ID == id {
			return true
		}
	}
	return false
}
