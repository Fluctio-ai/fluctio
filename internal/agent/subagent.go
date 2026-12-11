package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/fluctio-ai/fluctio/internal/privacy"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

// subagentDefaultTimeout caps the wall time one subagent can spend on
// its loop, independent of how long the parent's overall turn has left.
// Big enough for ~15-20 camoufox-cli-driven iterations including cold-
// start. Smaller than agentTurnTimeout so a parallel fan-out where one
// subagent goes slow doesn't take the rest down with it; parent ctx
// cancel still propagates so a genuinely killed parent kills every
// subagent.
const subagentDefaultTimeout = 15 * time.Minute

// RunSubagent implements tools.SubagentRunner so the delegate_task tool
// can call back into the Agent without creating an import cycle.
//
// Always emits a `subagent_progress` event with phase="done" on exit
// (success, error, or panic-via-defer) so the frontend's "currently
// delegating" indicator can clear cleanly between serial sub-agent
// runs — even when the next sub-agent doesn't start immediately or
// the parent decides to handle the result before issuing another
// delegate_task.
func (a *Agent) RunSubagent(ctx context.Context, task string, maxIterations int) (out string, err error) {
	defer func() {
		emitEvent(ctx, ChatEvent{Type: "subagent_progress", Data: map[string]any{
			"phase": "done",
		}})
	}()
	return a.runSubagentLoop(ctx, task, maxIterations, subagentLoopOpts{emitProgress: true})
}

// subagentLoopOpts tunes runSubagentLoop for callers other than
// delegate_task. Zero value = the delegate_task behavior.
type subagentLoopOpts struct {
	// systemBase, when non-empty, replaces a.ctxBuilder.BuildSystemPrompt()
	// as the system prompt head. /btw precomputes it under the agent's bind
	// lock so the loop's one-shot read cannot race a concurrent bindSession
	// rewriting the ctxBuilder mid-turn — the loop itself then never calls
	// BuildSystemPrompt on that path.
	systemBase string
	// systemSuffix replaces subagentSystemSuffix when set.
	systemSuffix func() string
	// history, when set, is inserted between the system prompt and the
	// task's user message — inherited context for callers that seed the
	// sub-agent with a conversation prefix (the /btw side question).
	// delegate_task leaves it nil: its task is self-contained.
	history []provider.Message
	// allowedTools restricts the visible toolset to these names (nil =
	// everything except delegate_task).
	allowedTools map[string]bool
	// emitProgress forwards heartbeat events to the parent chat stream.
	// Research node turns run outside any chat stream, so they skip it.
	emitProgress bool
	// onText, when set, streams each Chat call and receives that call's
	// accumulated content after a chunk containing a fence marker (the
	// research-node early-summary contract). nil keeps the non-streaming
	// Chat path (delegate_task).
	onText func(string)
	// onDelta, when set, streams each Chat call and receives every content
	// chunk as it arrives — the /btw side question's UI feed. Takes
	// priority over onText when both are set (btw never sets both).
	onDelta func(string)
}

// runSubagentLoop is a self-contained ReAct loop used by delegate_task.
//
// What it shares with HandleMessage:
//   - the parent's provider, model, tool registry, and SDK engine
//   - the same loop-detection, all-failed-rounds-disable-tools, and
//     cap-reached forced-delivery patterns
//
// What it deliberately does NOT do (vs HandleMessage):
//   - no session persistence — the sub-agent's working messages live in
//     a private slice and never touch session_messages
//   - no chat-event emission — the parent's chat UI sees the
//     delegate_task tool call + final tool_result only, not the sub-
//     agent's intermediate steps
//   - no hooks, no skill-store refresh, no compaction, no runPostTurn
//   - no slash-command / plan-mode short-circuit (caller is the parent
//     model via the delegate_task tool, not a human composer)
//
// delegate_task itself is filtered out of the sub-agent's toolset so
// sub-agents can't spawn further sub-agents (v1 nesting limit).
//
// Return contract: the final synthesized text in all "we got something"
// cases — clean exit, cap-hit forced delivery, or loop-detection abort.
// A non-nil error is returned only for plumbing failures (no provider,
// transient API error during a Chat call); callers fold that into the
// tool_result so the parent agent can react.
func (a *Agent) runSubagentLoop(ctx context.Context, task string, maxIterations int, opts subagentLoopOpts) (string, error) {
	if a.provider == nil {
		return "", fmt.Errorf("agent has no provider configured")
	}
	if maxIterations <= 0 {
		maxIterations = a.maxToolIterations
	}
	if maxIterations <= 0 {
		maxIterations = 20
	}

	// Each subagent gets its own bounded ctx so a slow sibling can't
	// drain the rest of a parallel fan-out. Parent cancel still wins —
	// we're wrapping, not detaching.
	subCtx, cancel := context.WithTimeout(ctx, subagentDefaultTimeout)
	defer cancel()
	ctx = subCtx

	suffix := subagentSystemSuffix
	if opts.systemSuffix != nil {
		suffix = opts.systemSuffix
	}
	var systemBase string
	if opts.systemBase != "" {
		systemBase = opts.systemBase
	} else {
		systemBase = a.ctxBuilder.BuildSystemPrompt()
	}
	systemPrompt := systemBase + suffix()
	messages := []provider.Message{
		{Role: "system", Content: systemPrompt},
	}
	messages = append(messages, opts.history...)
	messages = append(messages, provider.Message{Role: "user", Content: task})

	// Filter delegate_task out of the sub-agent's toolset — no nesting
	// in v1. Other tools (web_fetch, exec, file ops, MCP, …) flow
	// through, filtered by the parent's prompt mode so the sub-agent
	// can't reach built-ins the mode excludes (same rule as the parent's
	// definition AND execution layers).
	modeAllow := builtinAllowForMode(a.promptMode)
	var toolDefs []provider.Tool
	for _, t := range a.registry.DefinitionsForMode(modeAllow) {
		if t.Function.Name == "delegate_task" {
			continue
		}
		if opts.allowedTools != nil && !opts.allowedTools[t.Function.Name] {
			continue
		}
		toolDefs = append(toolDefs, t)
	}

	// One call shape for all three loop sites: research opts into streaming
	// via onText (fence-triggered early summary); btw opts into streaming
	// via onDelta (per-chunk answer text); delegate_task stays on blocking
	// Chat.
	chat := func(msgs []provider.Message, tools []provider.Tool) (*provider.Response, error) {
		if opts.onDelta != nil {
			return a.chatStreamToResponse(ctx, msgs, tools, nil, opts.onDelta)
		}
		if opts.onText != nil {
			return a.chatStreamToResponse(ctx, msgs, tools, opts.onText, nil)
		}
		return a.bgProvider().Chat(ctx, msgs, tools, a.model, a.maxTokens, a.temperature)
	}

	type sig struct {
		name string
		hash [32]byte
	}
	var lastSig sig
	consecutiveCount := 0
	allFailedRounds := 0
	const failedRoundsLimit = 3

	for i := 0; i < maxIterations; i++ {
		slog.Info("subagent iteration",
			"agent", a.name,
			"iteration", i+1,
			"max", maxIterations,
		)
		// Heartbeat to the parent's chat stream so the UI can show
		// the user that a sub-agent is making progress and where it
		// is. Without this the delegate_task tool card looks frozen
		// for the entire sub-agent run (often 5-15 min). We emit at
		// the start of every iteration plus right before tool execution
		// (with the tool name) so the user sees both "thinking" and
		// "running web_search" phases.
		if opts.emitProgress {
			emitEvent(ctx, ChatEvent{Type: "subagent_progress", Data: map[string]any{
				"iteration": i + 1,
				"max":       maxIterations,
				"phase":     "thinking",
			}})
		}

		callTools := toolDefs
		llmMsgs := messages
		if allFailedRounds >= failedRoundsLimit {
			slog.Warn("subagent disabling tools after consecutive failed rounds",
				"agent", a.name, "failed_rounds", allFailedRounds)
			callTools = nil
			llmMsgs = append(llmMsgs, provider.Message{
				Role: "system",
				Content: fmt.Sprintf(
					"The last %d rounds of tool calls all failed (HTTP 4xx/5xx or empty results). Stop calling tools and produce the deliverable from what you already gathered, with explicit gaps marked.",
					allFailedRounds,
				),
			})
		}

		// bgProvider 是 round-trip 包装(出站 scrub + 返回 restore):子代理
		// 不经主循环的装配点,此前裸调 provider 让原始 PII 直接出网,工具
		// 参数也带着占位符写盘;双向都收进包装一处,不再手抄。
		resp, err := chat(llmMsgs, callTools)
		if err != nil {
			// Distinguish the three ctx exits: deadline (budget framing for
			// the parent), explicit cancel (research-node stop — callers
			// match this with errors.Is(err, context.Canceled)), and plain
			// request failure (wrapped for classification).
			if errors.Is(err, context.DeadlineExceeded) {
				return "", fmt.Errorf(
					"subagent ran out of its %s wall-time budget at iteration %d — task was too large; the parent should retry with a tighter scope or lower max_iterations",
					subagentDefaultTimeout, i+1)
			}
			if ctx.Err() != nil {
				return "", fmt.Errorf("subagent turn cancelled: %w", ctx.Err())
			}
			return "", fmt.Errorf("subagent chat failed at iteration %d: %w", i+1, err)
		}

		if !resp.HasToolCalls() {
			return resp.Content, nil
		}

		messages = append(messages, provider.Message{
			Role:         "assistant",
			Content:      resp.Content,
			ToolCalls:    resp.ToolCalls,
			Thinking:     resp.Thinking,
			RawAssistant: resp.RawAssistant,
		})

		// Loop detection: same shape as HandleMessage but on private state.
		loopDetected := false
		for _, tc := range resp.ToolCalls {
			s := sig{name: tc.Function.Name, hash: sha256.Sum256([]byte(tc.Function.Arguments))}
			if s.name == lastSig.name && s.hash == lastSig.hash {
				consecutiveCount++
			} else {
				consecutiveCount = 1
				lastSig = s
			}
			if consecutiveCount >= 3 {
				slog.Warn("subagent tool-loop detected", "agent", a.name, "tool", tc.Function.Name)
				messages = append(messages, provider.Message{
					Role:    "system",
					Content: "Loop detected: same tool with same arguments 3 times. Stop and produce the deliverable from what you have.",
				})
				loopDetected = true
				break
			}
		}
		if loopDetected {
			break
		}

		// Second heartbeat: tools are about to run. Surface their names
		// so the UI can show "running web_search" / "running exec
		// (camoufox-cli open …)" instead of just a spinner.
		toolNames := make([]string, 0, len(resp.ToolCalls))
		for _, tc := range resp.ToolCalls {
			toolNames = append(toolNames, tc.Function.Name)
		}
		if opts.emitProgress {
			emitEvent(ctx, ChatEvent{Type: "subagent_progress", Data: map[string]any{
				"iteration": i + 1,
				"max":       maxIterations,
				"phase":     "running",
				"tools":     toolNames,
			}})
		}

		// Authorization gate: the subagent inherits the parent's registry,
		// so without this check every ask/auto/dangerous/hardline rule the
		// parent turn went through is bypassed here. Prompt-tier decisions
		// collapse to block — a subagent has no session and no /yes channel
		// to answer a prompt. Results stay paired by tool_use id.
		toExec, blocked := a.filterSubagentCalls(resp.ToolCalls)
		// Execution-time enforcement of the caller's tool allowlist
		// (e.g. /btw's read-only set): the catalog filter at loop start
		// only HIDES tools from the model — a hallucinated call, or one
		// echoing a tool name from the inherited history, must be refused
		// here too, not executed behind the catalog's back.
		if opts.allowedTools != nil {
			toExec = applyToolAllowlist(toExec, blocked, opts.allowedTools)
		}
		execResults := a.engine.executeToolsConcurrently(ctx, a.registry, toExec, a.workspacePath, modeAllow)
		resultsByID := make(map[string]toolCallResult, len(resp.ToolCalls))
		for _, r := range execResults {
			resultsByID[r.toolCallID] = r
		}

		roundAllFailed := true
		for _, tc := range resp.ToolCalls {
			r, ok := resultsByID[tc.ID]
			if !ok {
				r = blocked[tc.ID]
			}
			// Mirror the streaming exit (loop.go ~:3443-3455):
			// keep meta, annotate outside-root artifacts so the subagent
			// learns to call deliver_file, and tag genuinely failed
			// results with a structured category. Subagent internal
			// tool results never return to the parent (by design), so
			// the subagent MUST self-annotate.
			resultContent, meta := extractToolMeta(r.result)
			resultContent = annotateReachability(r.toolName, resultContent, a.registry)
			if isFailedToolResult(r.err, resultContent) {
				if cat, hint := classifyToolError(resultContent); cat != "" {
					resultContent = resultContent + "\n[失败类别: " + cat + "] [可恢复: " + hint + "]"
				}
			} else {
				roundAllFailed = false
			}
			messages = append(messages, provider.Message{
				Role:       "tool",
				Content:    resultContent,
				ToolCallID: tc.ID,
				Name:       r.toolName,
				Metadata:   meta,
			})
		}
		if roundAllFailed {
			allFailedRounds++
		} else {
			allFailedRounds = 0
		}
	}

	// Cap reached — forced-delivery turn with tools off. Same nudge as
	// HandleMessage; the system message reads naturally in both contexts.
	slog.Warn("subagent max iterations reached — forcing final delivery",
		"agent", a.name, "max", maxIterations)
	if opts.emitProgress {
		emitEvent(ctx, ChatEvent{Type: "subagent_progress", Data: map[string]any{
			"iteration": maxIterations,
			"max":       maxIterations,
			"phase":     "final-delivery",
		}})
	}
	finalMessages := append(messages, capReachedNudge(maxIterations))
	finalResp, err := chat(finalMessages, nil)
	if err != nil {
		return "", fmt.Errorf("subagent forced final delivery failed: %w", err)
	}
	if finalResp.Content == "" {
		return fmt.Sprintf("[subagent reached %d-iteration limit without producing a final answer]", maxIterations), nil
	}
	return finalResp.Content, nil
}

// chatStreamToResponse runs one streaming Chat call under the background
// privacy wrapper and assembles the full response. onText receives the
// accumulated RAW content after a chunk that contains a fence marker (the
// early summary lives in a fenced block) — other chunks skip the callback,
// avoiding a whole-answer scan per token. The final content is restored
// once below. The call is under the first-token watchdog: a dead stream
// used to park here until the subagent's whole wall-time budget ran out
// and got reported as "task was too large".
func (a *Agent) chatStreamToResponse(ctx context.Context, messages []provider.Message, tools []provider.Tool, onText func(string), onDelta func(string)) (*provider.Response, error) {
	sr, watchdog, cancelStream, err := a.openWatchedStream(ctx, a.bgProvider(), messages, tools)
	if err != nil {
		return nil, err
	}
	defer cancelStream()
	defer watchdog.stop()
	var content strings.Builder
	out := &provider.Response{}
	for {
		chunk, ok := sr.Next()
		if !ok {
			break
		}
		watchdog.mark()
		if chunk.Content != "" {
			content.WriteString(chunk.Content)
			if onDelta != nil {
				onDelta(chunk.Content)
			}
			if onText != nil && strings.Contains(chunk.Content, "`") {
				onText(content.String())
			}
		}
		if chunk.Done {
			out.ToolCalls = chunk.ToolCalls
			out.Thinking = chunk.Thinking
			out.Usage = chunk.Usage
			if len(chunk.RawAssistant) > 0 {
				out.RawAssistant = chunk.RawAssistant
			}
		}
	}
	if err := watchdog.stallErr(); err != nil {
		return nil, err
	}
	if err := sr.Err(); err != nil {
		return nil, err
	}
	out.Content = privacy.Restore(content.String())
	return out, nil
}

// filterSubagentCalls runs the auth gate over subagent tool calls. The
// subagent shares the parent's registry, so without this check every
// ask/auto/dangerous/hardline rule the parent turn went through is
// bypassed here. A subagent has no session and no /yes channel, so
// prompt-tier decisions degrade to block — the denial text tells the
// sub-agent to fold the limitation into its deliverable instead of
// retrying. Hardline stays unconditional; yolo still allows everything
// (the operator opted into full trust for the whole turn).
func (a *Agent) filterSubagentCalls(calls []provider.ToolCall) (toExec []provider.ToolCall, blocked map[string]toolCallResult) {
	blocked = make(map[string]toolCallResult)
	if a.authGate == nil {
		return calls, blocked
	}
	mode := a.authMode
	if mode == "" {
		mode = AuthModeAsk
	}
	for _, tc := range calls {
		dec := a.authGate.evaluateCall(tc.Function.Name, tc.Function.Arguments, mode)
		switch dec.action {
		case authAllow:
			toExec = append(toExec, tc)
		case authPrompt:
			blocked[tc.ID] = toolCallResult{
				toolCallID: tc.ID,
				toolName:   tc.Function.Name,
				result: denyMessageBypass(dec.reason +
					" — subagents cannot request interactive authorization; " +
					"the parent agent must perform this action itself, or the session mode must allow it"),
			}
		default: // authBlock
			blocked[tc.ID] = toolCallResult{
				toolCallID: tc.ID,
				toolName:   tc.Function.Name,
				result:     denyMessageBypass(dec.reason),
			}
		}
	}
	return toExec, blocked
}

// applyToolAllowlist moves every pending call whose tool is not in the
// allowlist into the blocked map with a denial result. Nil allowlist is a
// no-op (the delegate_task default: everything except delegate_task).
// Pure function; mutates only the blocked map it is given.
func applyToolAllowlist(toExec []provider.ToolCall, blocked map[string]toolCallResult, allowed map[string]bool) []provider.ToolCall {
	if allowed == nil {
		return toExec
	}
	kept := make([]provider.ToolCall, 0, len(toExec))
	for _, tc := range toExec {
		if allowed[tc.Function.Name] {
			kept = append(kept, tc)
			continue
		}
		blocked[tc.ID] = toolCallResult{
			toolCallID: tc.ID,
			toolName:   tc.Function.Name,
			result: denyMessageBypass(fmt.Sprintf(
				"tool %q is outside this run's allowed toolset (read-only run): the call was not executed",
				tc.Function.Name)),
		}
	}
	return kept
}

// subagentSystemSuffix is appended to the agent's normal system prompt
// when running under runSubagentLoop. Spells out the contract: the
// reply is a tool result for the parent, not chat with a human. Without
// this, sub-agents kept producing chatty "Hi! I'll help you find …"
// preambles that the parent then had to strip before splicing.
func subagentSystemSuffix() string {
	return "\n\n# Subagent mode\n\n" +
		"You are running as a delegated sub-agent invoked by a parent " +
		"agent via the `delegate_task` tool. Your reply is consumed as a " +
		"tool result, not displayed to a human as chat. Follow these " +
		"rules strictly:\n\n" +
		"- Output **only** the deliverable the task asks for. No " +
		"preamble (\"Sure, I'll help…\"), no reassurance, no follow-up " +
		"questions, no offers to continue.\n" +
		"- If the task specifies an output format (table, JSON, " +
		"markdown rows), produce exactly that format — the parent " +
		"splices your output into a larger result.\n" +
		"- If you can't complete the task, return a brief note " +
		"explaining what you got and what blocked you. Partial " +
		"structured output beats no output.\n" +
		"- You have the parent's full tool set except `delegate_task` " +
		"itself (no nesting). Use them as normal.\n" +
		"- You don't see the parent's prior conversation. Everything " +
		"you need to do this task is in the user message below."
}
