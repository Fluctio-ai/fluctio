package agent

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/fluctio-ai/fluctio/internal/kb"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

// HookPoint identifies where in the agent loop a hook fires.
type HookPoint int

const (
	BeforeSystemPrompt HookPoint = iota
	AfterSystemPrompt
	BeforeModelCall
	AfterModelCall
	BeforeToolCall
	AfterToolCall
	PostTurn // fires after a complete agent turn (response + all tool calls)
)

// SyntheticToolCall carries a tool_call/tool_result pair a hook injects
// into the session history. The pair is recorded so the model sees both the
// call and its result when it next looks at the transcript. kb.AutoQueryHook
// uses this to surface knowledgebase_search results as a real tool exchange.
type SyntheticToolCall struct {
	Name   string
	Args   string
	Result string
}

// newSyntheticCallID mints the call_id for a synthetic tool_call/tool_result
// pair injected into the transcript (regex hooks, auto-query injections). It
// must be unique per injection, not just per tool name: one session can
// inject the same tool on several turns, and the Responses API rejects
// replayed history that reuses a call_id.
func newSyntheticCallID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// HookContext carries data available to hooks at each hook point.
type HookContext struct {
	AgentName     string
	Point         HookPoint
	Messages      []provider.Message
	ToolName      string // for tool-related hooks
	ToolArgs      string // for BeforeToolCall
	ToolResult    string // for AfterToolCall
	Response      *provider.Response
	Error         error
	StartTime     time.Time // set at BeforeModelCall/BeforeToolCall for timing
	TurnCount     int       // incremented each agent turn (for PostTurn)
	ToolCallCount int       // total tool calls in this turn (for PostTurn)
	Workspace     string    // agent workspace path (for PostTurn)
	UserID        string    // owning user ID for multi-user namespace isolation
	ChatID        string    // used by the plugin hook adapter
	// Channel + AccountID complete the bus routing triple. Plugins
	// reading these in a hook.fire payload can echo them back to
	// chat.send so a follow-up message reaches the same chat that
	// just got the agent's reply.
	Channel   string
	AccountID string
	// Source mirrors bus.InboundMessage.Source so PostTurn hooks can
	// distinguish a real user turn from a cron / heartbeat / sub-agent
	// / goal-context turn. Empty means user. Hooks that should only
	// fire on user-originated turns (notably the goal trigger) gate
	// on this.
	Source string

	// GoalSessionKey is the persistent session_key for the in-flight
	// turn. The goal-accounting hook reads it to look up the active
	// goal (if any) for this session. Empty when the turn happened
	// outside a chat context.
	GoalSessionKey string

	// IsPlanMode reports whether this turn ran in plan-mode (model
	// emits a plan, doesn't act). Goal trigger hooks gate on this so
	// a plan-only turn doesn't auto-fire a continuation behind the
	// user's back — plan mode exists precisely to let the user review
	// before more work happens.
	IsPlanMode bool

	// ChatOnly reports whether this turn runs in pure-conversation
	// mode (session chat_only flag): only the read-only recall tools
	// are sent to the LLM. The KB auto-recall hook reads it to degrade
	// its lanes from "always" to keyword-triggered, so quiet
	// brainstorming turns don't get memory injections while an
	// explicit keyword still recalls.
	ChatOnly bool

	// SessionKey is the persistent session key of the in-flight turn.
	// The KB auto-recall hook keys its per-session cross-turn injection
	// reuse state (C2) on it; empty collapses sessions (tests).
	SessionKey string

	// KB auto-query hook outputs (consumed by the agent loop).
	// SkipLLM: the hook precomputed a response — skip the LLM call and
	// emit PrebuiltContent directly.
	// SyntheticToolCalls: synthetic tool_call/result pairs to record into
	// the transcript. The existing Messages field above is the rewrite
	// target — the hook overwrites it with the KB-injected slice, so the
	// loop must use hc.Messages (not its pre-hook copy) after hooks.Run.
	SkipLLM            bool
	PrebuiltContent    string
	SyntheticToolCalls []SyntheticToolCall
	// KnowledgeSources carries the [K#]-numbered KB sources for this
	// turn's retrieval; the loop attaches them to the assistant message
	// so the web UI can render citations as clickable badges.
	KnowledgeSources []kb.KnowledgeSource
}

// kbSourcesMetadata wraps KB citation sources into the assistant message
// metadata shape the web UI reads ("knowledgeSources"). Returns nil when
// empty so the field is omitted entirely.
func kbSourcesMetadata(sources []kb.KnowledgeSource) map[string]any {
	if len(sources) == 0 {
		return nil
	}
	return map[string]any{"knowledgeSources": sources}
}

// HookFunc is a function that runs at a hook point.
// It can inspect and modify the HookContext.
type HookFunc func(ctx context.Context, hc *HookContext)

// HookRegistry stores registered hooks per hook point. Register and Run
// are synchronized: the gateway lazily attaches plugin-provided hooks
// (hook_adapter) while turns are in flight, so map writes can race
// concurrent Run iterations — an unprotected map access is a process-level
// fatal in Go.
type HookRegistry struct {
	mu    sync.RWMutex
	hooks map[HookPoint][]HookFunc
}

// NewHookRegistry creates a new hook registry.
func NewHookRegistry() *HookRegistry {
	return &HookRegistry{
		hooks: make(map[HookPoint][]HookFunc),
	}
}

// Register adds a hook function for the given hook point.
func (hr *HookRegistry) Register(point HookPoint, fn HookFunc) {
	hr.mu.Lock()
	defer hr.mu.Unlock()
	hr.hooks[point] = append(hr.hooks[point], fn)
}

// Run executes all hooks registered at the given point. Each hook is
// isolated behind a recover: a panicking hook (plugin-supplied code,
// regex hooks with bad user data) must not take down the whole gateway
// process — it logs and the turn continues without that hook's effects.
func (hr *HookRegistry) Run(ctx context.Context, hc *HookContext) {
	hr.mu.RLock()
	hooks := make([]HookFunc, len(hr.hooks[hc.Point]))
	copy(hooks, hr.hooks[hc.Point])
	hr.mu.RUnlock()
	for _, fn := range hooks {
		runHookSafely(ctx, hc, fn)
	}
}

func runHookSafely(ctx context.Context, hc *HookContext, fn HookFunc) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("hook panicked — skipped",
				"point", hc.Point,
				"agent", hc.AgentName,
				"panic", r,
				"stack", string(debug.Stack()))
		}
	}()
	fn(ctx, hc)
}

// LoggingHook returns a hook function that logs each hook point.
//
// Model-call timing works: loop.go bridges the BeforeModelCall StartTime
// into the AfterModelCall HookContext (`StartTime: hcBefore.StartTime`),
// so time.Since(hc.StartTime) is accurate. Tool-call timing does NOT:
// loop.go fires BeforeToolCall/AfterToolCall with separate HookContext
// instances and never bridges StartTime, so the After context's StartTime
// is the zero value — time.Since(time.Time{}) overflows int64 duration
// (~2025yr > ~292yr max) and logs a nonsense max-duration. Tool timing,
// when needed, must be bridged at the loop.go call site like Model.
func LoggingHook() HookFunc {
	return func(ctx context.Context, hc *HookContext) {
		switch hc.Point {
		case BeforeModelCall:
			hc.StartTime = time.Now()
			slog.Info("hook: before model call", "agent", hc.AgentName)
		case AfterModelCall:
			elapsed := time.Since(hc.StartTime)
			hasTools := hc.Response != nil && hc.Response.HasToolCalls()
			slog.Info("hook: after model call",
				"agent", hc.AgentName,
				"elapsed", elapsed,
				"has_tool_calls", hasTools,
			)
		case BeforeToolCall:
			slog.Info("hook: before tool call",
				"agent", hc.AgentName,
				"tool", hc.ToolName,
			)
		case AfterToolCall:
			slog.Info("hook: after tool call",
				"agent", hc.AgentName,
				"tool", hc.ToolName,
				"error", hc.Error,
			)
		case BeforeSystemPrompt:
			slog.Debug("hook: before system prompt", "agent", hc.AgentName)
		case AfterSystemPrompt:
			slog.Debug("hook: after system prompt", "agent", hc.AgentName)
		}
	}
}
