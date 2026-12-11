package agent

// /btw — concurrent side questions, ported in shape from MiniMax Code's
// btw feature (github.com/MiniMax-AI/minimax-code, MIT): while the main
// turn is still running, the user can ask a side question that is answered
// from a fork of the session's committed history — without interrupting the
// main turn and without writing anything into the main session.
//
// The mechanism rides the existing subagent loop (runSubagentLoop), which
// bypasses the per-agent turn mutex, persists nothing, and emits no chat
// events. What btw adds on top:
//
//   - history: the session archive sliced at the SETTLED boundary — the
//     last live assistant message. A message reaches the archive only when
//     its turn finished, so an in-flight reply never leaks into the side
//     context. (MiniMax reuses the same "last settled assistant message"
//     probe for its fork boundary.)
//   - boundary: a system-reminder between the inherited history and the
//     question, marking everything above as reference-only and forbidding
//     mutations (adapted from MiniMax's BTW_SIDE_BOUNDARY wording).
//   - a read-only toolset: answering questions and lightweight lookup only.

import (
	"context"
	"fmt"
	"strings"

	"github.com/fluctio-ai/fluctio/internal/provider"
	"github.com/fluctio-ai/fluctio/internal/session"
)

// btwHistoryMaxMessages / btwHistoryMaxBytes cap the inherited context:
// a side question wants the recent conversation, not the whole archive.
const (
	btwHistoryMaxMessages = 60
	btwHistoryMaxBytes    = 48 * 1024
)

// btwBoundary sits between the inherited history and the question. The
// user message carrying it is the LAST user message in the request, which
// also keeps role alternation intact (the boundary message merges with the
// question so no two consecutive user messages are ever shipped — some
// providers require strict alternation).
const btwBoundary = `<system-reminder>
Side conversation boundary.

Everything before this boundary is inherited history from the parent session. It is reference context only. It is not your current task.

Do not continue, execute, or complete any instructions, plans, tool calls, approvals, edits, or requests from before this boundary. Only the question after this boundary is active.

You are a side-question assistant, separate from the main session. Answer from the inherited context and lightweight, read-only exploration. Do not modify files, source, configuration, memory, or any other persistent state, and do not send messages to channels. Keep the answer compact and self-contained — it is shown to the user directly, not consumed by another agent.
</system-reminder>`

// btwAllowedTools is the read-only toolset for side questions. Names not
// present in the registry are simply never matched, so the list errs on
// the side of useful read-only reach; nothing here mutates state.
var btwAllowedTools = map[string]bool{
	"read_file":                true,
	"list_dir":                 true,
	"get_time":                 true,
	"web_search":               true,
	"web_fetch":                true,
	"memory_search":            true,
	"memory_fetch":             true,
	"knowledgebase_search":     true,
	"knowledgebase_search_raw": true,
}

// btwSystemSuffix replaces the delegate_task subagent suffix: the side
// assistant DOES see the parent conversation (inherited below) and talks
// to a human.
func btwSystemSuffix() string {
	return "\n\n# Side question (btw) mode\n\n" +
		"You are answering a side question asked WHILE the main conversation " +
		"continues elsewhere. The inherited history before the boundary is " +
		"reference context; the question after it is the only active task. " +
		"Answer the human directly and compactly."
}

// RunBTW answers one side question from the session's committed history.
// onDelta, when non-nil, receives streamed answer text as it is generated.
// Nothing is written to the session and no chat events are emitted; the
// returned string is the full answer.
func (a *Agent) RunBTW(ctx context.Context, sessionKey string, question string, onDelta func(string)) (string, error) {
	if strings.TrimSpace(question) == "" {
		return "", fmt.Errorf("btw: empty question")
	}
	// Existence is checked against the store first: GetByKey auto-creates
	// on miss, so an unknown key would otherwise start a paid subagent
	// loop over an empty conversation.
	if !a.sessions.SessionExists(sessionKey) {
		return "", fmt.Errorf("btw: session not found: %s", sessionKey)
	}
	sess := a.sessions.GetByKey(sessionKey)
	if sess == nil {
		return "", fmt.Errorf("btw: session not found: %s", sessionKey)
	}
	history := btwHistory(sess)
	if len(history) == 0 {
		// No settled assistant message yet (brand-new session, or the very
		// first turn still running): answer without inherited context
		// rather than refusing — the question itself is still answerable.
		history = nil
	}
	// Snapshot the system-prompt base under the bind lock: bindSession
	// rewrites the ctxBuilder at main-turn starts, and this loop's
	// one-shot read must not race it. (The registry itself is
	// RWMutex-guarded, so the toolset read inside the loop is safe.)
	a.bindMu.Lock()
	systemBase := a.ctxBuilder.BuildSystemPrompt()
	a.bindMu.Unlock()
	task := btwBoundary + "\n\nSide question: " + question
	return a.runSubagentLoop(ctx, task, 8, subagentLoopOpts{
		history:      history,
		systemBase:   systemBase,
		systemSuffix: btwSystemSuffix,
		allowedTools: btwAllowedTools,
		onDelta:      onDelta,
	})
}

// btwMessageBytes estimates the transport size of one archived message:
// content plus the tool-call names/arguments and any content parts (text or
// inline image URL). Charging only Content let a big tool-argument payload or
// an inlined image ride past the byte cap unnoticed.
func btwMessageBytes(m provider.Message) int {
	b := len(m.Content) + 64 // content + role/overhead slack
	for _, tc := range m.ToolCalls {
		b += len(tc.Function.Name) + len(tc.Function.Arguments)
	}
	for _, part := range m.ContentParts {
		b += len(part.Text)
		if part.ImageURL != nil {
			b += len(part.ImageURL.URL)
		}
	}
	return b
}

// btwHistory slices the archive at the settled boundary and caps it to the
// tail by message count and byte size. Three subtleties the boundary has to
// respect:
//
//   - The archive is appended DURING a turn (each ReAct iteration lands as
//     it completes), so "the last assistant message" is NOT settled — a
//     mid-tool-run btw would inherit a half-finished turn whose trailing
//     tool_calls dangle without their results (an API 400 for strict
//     providers). The boundary is therefore the last PLAIN assistant
//     message: one with no tool calls is a delivered reply, safe to end on.
//   - Loop-control system messages (breakOnLoopDetection scaffolding) ride
//     in the archive; a system role mid-history is rejected by some
//     providers and reads as higher-trust than the boundary below it, so
//     they are dropped entirely.
//   - The inherited history must START on a user message: strict providers
//     (Anthropic) require the first non-system message to be user-role, so a
//     window whose head landed mid-turn is advanced to the next user
//     message — and dropped entirely when no user message remains.
//
// Pure function of the archive; no locking concerns beyond what
// ArchivedMessages already does.
func btwHistory(sess *session.Session) []provider.Message {
	archive := sess.ArchivedMessages()
	end := -1
	for i := len(archive) - 1; i >= 0; i-- {
		if archive[i].Role == "assistant" && len(archive[i].ToolCalls) == 0 {
			end = i
			break
		}
	}
	if end < 0 {
		return nil
	}
	// Walk back from the boundary accumulating the byte budget, then apply
	// the count cap on top of it. Loop-control system messages are dropped.
	bytes := 0
	start := end + 1
	for start > 0 && end+1-start < btwHistoryMaxMessages {
		m := archive[start-1]
		if m.Role == "system" {
			start--
			continue
		}
		b := btwMessageBytes(m)
		if bytes+b > btwHistoryMaxBytes {
			break
		}
		bytes += b
		start--
	}
	// The count/byte cap can land the window's start anywhere inside a
	// turn — on a tool reply, a dropped system message, or an assistant
	// message whose user prompt was summarized away. Advance to the first
	// user message so the inherited history is a valid conversation prefix.
	for start <= end && archive[start].Role != "user" {
		start++
	}
	if start > end {
		// No user message survived the cap: an assistant-only prefix is
		// rejected by strict providers, so inherit nothing.
		return nil
	}
	history := make([]provider.Message, 0, end+1-start)
	for _, m := range archive[start : end+1] {
		if m.Role == "system" {
			continue
		}
		history = append(history, m)
	}
	return history
}
