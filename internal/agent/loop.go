package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/codeany-ai/open-agent-sdk-go/costtracker"

	"github.com/fluctio-ai/fluctio/internal/agent/goal"
	"github.com/fluctio-ai/fluctio/internal/agent/tools"
	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/channels"
	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/embedding"
	"github.com/fluctio-ai/fluctio/internal/kb"
	"github.com/fluctio-ai/fluctio/internal/mcp"
	"github.com/fluctio-ai/fluctio/internal/privacy"
	"github.com/fluctio-ai/fluctio/internal/provider"
	coderuntime "github.com/fluctio-ai/fluctio/internal/runtime"
	"github.com/fluctio-ai/fluctio/internal/sandbox"
	"github.com/fluctio-ai/fluctio/internal/scope"
	"github.com/fluctio-ai/fluctio/internal/session"
	"github.com/fluctio-ai/fluctio/internal/store"
	"github.com/fluctio-ai/fluctio/internal/toolproviders"
	"github.com/fluctio-ai/fluctio/internal/usage"
	"github.com/fluctio-ai/fluctio/internal/workspace"
)

// Agent is the ReAct agent loop.
type Agent struct {
	id         string
	name       string
	provider   provider.Provider
	registry   *tools.Registry
	sessions   *session.Manager
	memory     *Memory
	ctxBuilder *ContextBuilder
	mcpMgr     *mcp.Manager
	// mcpServers holds the agent's MCP server config; the MCP manager is
	// built/rebuilt per-session in bindSession (cwd = scopeDir) because a
	// stdio subprocess's working dir can't change after start.
	mcpServers    map[string]config.MCPServerConfig
	mcpSessionDir string
	// mcpCatalog is the deferred-disclosure catalog (buildMCPCatalog) when
	// the session's MCP tool count exceeds mcpToolInlineLimit; empty in
	// inline mode. Reset per rebuild alongside the manager.
	mcpCatalog string
	hooks      *HookRegistry
	model      string
	// summaryModel overrides model for conversation-summary extraction;
	// empty falls back to model. Set by the manager from memory config.
	summaryModel string
	// embedder generates vectors for conversation-summary recall; nil
	// (or !Available) → vector path skipped, FTS-only recall.
	embedder embedding.Embedder
	// authGate enforces the per-agent write/exec authorization policy
	// (hardline commands + workspace boundary + dangerous-pattern tier).
	// nil when the agent has no relational store; evaluateCall is a no-op
	// (allow) in that case.
	authGate *authGate
	// authMode is the session-authorization mode (ask/auto/yolo). Empty
	// defaults to ask. /yolo /auto slash commands flip it at runtime.
	authMode             string
	maxTokens            int
	temperature          float64
	maxToolIterations    int
	maxParallelToolCalls int // 0 = unlimited
	thinking             string
	// promptMode is kept on Agent so ReloadWorkspaceFiles can re-apply it
	// when it rebuilds ctxBuilder — without this, every skill install /
	// dashboard reload silently drops the agent back to agent-mode prompt
	// even after the operator explicitly chose chatbot/customize.
	// PromptMode also drives the per-turn tool filter via
	// builtinAllowForMode below.
	promptMode    string
	homePath      string // agent's home: SOUL.md, sessions, memory, skills
	workspacePath string // working dir where agent creates user files
	homeDir       string // Fluctio root, ~/.fluctio
	ownerUserID   string // the user that owns this agent (for hook namespacing)
	// admins is the per-channel allowlist of chatters who can run write-
	// mode slash commands (/new /undo /retry /compact /model /personality).
	// Keyed by channel name (e.g. "discord" → ["123...", "456..."]). Empty
	// or absent → no gate, anyone can run the command (legacy default).
	admins          map[string][]string
	skillsCfg       config.SkillsConfig
	globalSkillsCfg config.SkillsCfg
	messageBus      *bus.MessageBus
	subAgentSpawner tools.SubAgentSpawner
	ftsStore        *store.FTSStore
	piiScrubEnabled bool
	piiOpts         privacy.Options
	memoryCfg       config.MemoryCfg
	// splitReplies is the per-agent multi-bubble toggle. Gates the
	// per-turn system-prompt hint that advertises SplitMessageMarker
	// to the LLM (see renderChannelHints) AND stamps
	// OutboundMessage.AllowSplit so the dispatcher splits the reply at
	// the marker before handing each chunk to the channel adapter.
	// Per-agent only — there's no system-level fallback.
	splitReplies bool
	// memoryStore is the optional Store-backed source of identity files
	// (SOUL.md, IDENTITY.md, ...). Kept on the Agent so ReloadWorkspaceFiles
	// can rewire a fresh ContextBuilder to keep reading from the Store
	// instead of silently falling back to pod-local filesystem.
	memoryStore MemoryStore
	// displayName mirrors agents.name (the operator-given name). Stamped
	// on the ContextBuilder for the IDENTITY.md fallback line — kept on
	// Agent too so ReloadWorkspaceFiles can re-apply after rebuilding
	// the ContextBuilder from scratch.
	displayName string
	// language is the agent's default UI language for slash-command
	// replies when the inbound source carries none (IM channels, cron).
	// Loaded from agent.json's "language" field; empty → slashT's own
	// default (Chinese). HandleMessage falls back to this after popLang
	// when msg.Lang is empty.
	language string
	// singleUser marks this as a single-user install (owner.json present
	// under the Fluctio home). When true, every chatter is treated as the
	// operator for the identity-file confidentiality gate — so IM
	// chatters can read/write IDENTITY.md / SOUL.md and a name they give
	// the agent in conversation actually persists. Multi-user installs
	// keep the gate closed: non-owner chatters stay blocked from the
	// operator's private configuration.
	singleUser bool
	// dataStore is the full relational Store (when wired by the
	// manager). Used for per-turn durable lookups that can't go through
	// the narrower MemoryStore — currently just the autoPersist gate
	// counting (chatter, agent) user-message rows so the cadence
	// survives daemon restarts / UserSpace invalidations / idle
	// evictions that all reset the in-memory turnCount.
	dataStore store.Store
	// workspaceStore is optional; when set, SkillsLoader hydrates per-agent
	// and global skill dirs from the object store on every turn so skills
	// uploaded post-boot or on a sibling replica become visible here.
	workspaceStore workspace.Store
	skillsLearner  *SkillsLearner
	// turnCount is atomic: taskqueue serializes per chat but the global
	// maxConcurrent lets turns on different chats of the SAME agent run
	// in parallel — runPostTurn's increment and the auto-persist gate's
	// read would otherwise be a data race.
	turnCount   atomic.Int64
	engine      *sdkEngine
	costTracker *costtracker.Tracker
	agentID     string
	// meter is the admin-level token meter. Non-nil only when the
	// gateway wires it in via SetMeter at boot — local-only dev runs
	// leave it nil and metering becomes a no-op via meterTokens().
	meter usage.Meter
	// quotaStore is the per-user billing quota store. When set, the
	// agent loop checks the owner's quota before processing a turn.
	// Nil means no quota enforcement (unlimited).
	quotaStore usage.QuotaStore
	// sandboxPool is the per-user (agent + session) sandbox pool. Set
	// once at boot/hot-reload by attachSandboxToAgents; bindSession
	// pulls a session-scoped executor from it at the top of every turn
	// so concurrent sessions of the same agent get isolated containers
	// + isolated /workspace mounts.
	sandboxPool sandbox.ExecutorPool

	// goalStore is the /goal feature's per-Agent state. Wired by
	// WireGoals; nil on agents whose Manager didn't provide a data
	// store (legacy single-user installs). When nil, the goal tools
	// and hook are simply not registered, so a missing store silently
	// degrades to "feature off" rather than crashing.
	goalStore goal.Store

	// kbStore is the agent's knowledge-base store. Wired by the manager
	// alongside RegisterKBTools; nil on agents without a relational store,
	// in which case /bookmark degrades to a "feature off" message. Used by
	// the /bookmark slash command so it can save straight to the bookmark
	// table without going through the LLM.
	kbStore *kb.KBStore

	// projectRuntime, when non-nil, turns this agent into a coding agent:
	// it can scaffold a project from a template, boot a dev server, and
	// hand back a preview URL via the start_app_preview / app_preview_logs
	// tools. Wired by attachProjectRuntimeToAgents at boot. Nil for
	// ordinary agents, which then never see those tools and keep their
	// per-chat file isolation. See SetProjectRuntime.
	projectRuntime *coderuntime.Manager

	// contextWindow is the agent's active model's context-window size
	// (tokens), injected by the manager from Phase 1's ResolvedAgent.
	// 0 = unknown → compaction falls back to the legacy flat threshold.
	contextWindow int
	// compactionThreshold is an operator-set fixed threshold (tokens).
	// 0 = unset → the loop computes a dynamic threshold from
	// contextWindow and compactionMode (Phase 2 Task 3).
	compactionThreshold int
	// compactionMode selects the margin aggressiveness for the dynamic
	// threshold: "conservative" (30%), "balanced"/"" (15%, default),
	// or "aggressive" (10%). See modeMarginPct.
	compactionMode string

	// quota is the provider-quota circuit breaker (see quota_breaker.go).
	// Tripped by quota-shaped 429s at callLLMWithPTLRecovery so every
	// message during a quota outage fails fast with an actionable reason
	// instead of re-burning the retry ladder; half-open probes recovery
	// every resolveQuotaProbeInterval().
	quota quotaBreaker

	// turnMu serializes whole turns on THIS agent. bindSession rewrites
	// agent-level shared state (registry, ctxBuilder, mcpMgr) at the top
	// of every turn, so two parallel turns of the same agent (allowed
	// today: taskqueue serializes per chat but the global maxConcurrent
	// lets different chats run concurrently) raced each other's rebind —
	// exec landing in the wrong container, MCP calls hitting a Closed
	// manager. Taking this lock at HandleMessage/HandleMessageStream
	// entry makes cross-chat turns of one agent queue up instead of
	// interleaving. Short-term mitigation by design: the long-term fix
	// is a per-turn immutable context object so bindSession never
	// mutates shared state.
	turnMu sync.Mutex

	// bindMu guards the shared state bindSession rewrites (ctxBuilder and
	// the MCP binding fields) against readers that run OUTSIDE turnMu —
	// the /btw side question snapshots the system prompt beside a live
	// main turn. Registry has its own RWMutex; this covers the rest.
	bindMu sync.Mutex

	// skillsFingerprint records the on-disk skill set the system-prompt
	// catalog was last built from (see skillsFingerprint). Empty means
	// "never read" — the catalog came from a source the fingerprint
	// doesn't describe. The per-turn skills refresh uses it to skip the
	// rebuild when nothing changed: without an object store there is no
	// hydrate step, so scanning-and-rebuilding every turn would just
	// repeat identical work.
	skillsFingerprint string
}

// compactionThresholdNow computes the effective compaction threshold for
// the current turn, factoring in the live system-prompt token count.
// Delegates to computeThreshold (priority: manual > dynamic > fallback).
func (a *Agent) compactionThresholdNow(systemPrompt string) int {
	sysTokens := EstimateTokens([]provider.Message{{Role: "system", Content: systemPrompt}})
	return computeThreshold(a.compactionThreshold, a.contextWindow, sysTokens, a.maxTokens, a.compactionMode)
}

// CompactionPreview is the JSON-serialisable projection of the agent's
// compaction geometry, surfaced to the context-page UI so the operator
// can see what each mode would actually threshold at before picking one.
// SystemPromptTokens is 0 in v1 (we don't build the system prompt here),
// so the per-mode threshold is the maximal value; the live loop subtracts
// the real system-prompt token count via compactionThresholdNow.
type CompactionPreview struct {
	ContextWindow      int            `json:"contextWindow"`
	MaxTokens          int            `json:"maxTokens"`
	SystemPromptTokens int            `json:"systemPromptTokens"`
	Modes              map[string]int `json:"modes"` // conservative/balanced/aggressive → threshold
	ManualThreshold    int            `json:"manualThreshold,omitempty"`
	// CompactionMode is the agent's currently-saved mode so the UI can
	// pre-select the right radio on page load. "" = balanced (default).
	CompactionMode string `json:"compactionMode,omitempty"`
}

// CompactionPreview returns the per-mode threshold estimates for this
// agent. sysTokens=0 (v1 simplification — the live loop factors the real
// system prompt in via compactionThresholdNow). Floor 1000 matches
// computeThreshold so the preview can never show a value the loop would
// never actually use.
func (a *Agent) CompactionPreview() CompactionPreview {
	const sysTokens = 0
	modes := map[string]int{}
	for _, m := range []string{"conservative", "balanced", "aggressive"} {
		margin := a.contextWindow * modeMarginPct(m) / 100
		t := a.contextWindow - sysTokens - a.maxTokens - margin
		if t < 1000 {
			t = 1000
		}
		modes[m] = t
	}
	return CompactionPreview{
		ContextWindow:      a.contextWindow,
		MaxTokens:          a.maxTokens,
		SystemPromptTokens: sysTokens,
		Modes:              modes,
		ManualThreshold:    a.compactionThreshold,
		CompactionMode:     a.compactionMode,
	}
}

// SetSandboxPool wires the per-(agent,session) executor pool. Called by
// attachSandboxToAgents on boot and by hot-reload's reloadSandbox after
// onboarding flips sandbox on. The pool is consulted by bindSession at
// the start of every chat turn — there's no eager Get at boot anymore
// because session IDs only exist once a chat starts.
//
// Also flips the context builder's sandbox flag so the system prompt's
// "Working Directory" / filesystem-layout description matches reality.
// Without this, an agent whose rc.Sandbox.Enabled=false but who got a
// pool reference (attachSandboxToAgents wires the pool to ALL agents
// once any one of them wants sandbox) ends up with exec routed through
// the container while the prompt still advertises host paths — model
// dutifully writes `/Users/.../workspaces/<id>/foo` which 404s inside
// the container. The two states must agree.
func (a *Agent) SetSandboxPool(p sandbox.ExecutorPool) {
	a.sandboxPool = p
	if a.ctxBuilder != nil {
		a.ctxBuilder.sandboxEnabled = p != nil
	}
	if a.authGate != nil {
		a.authGate.setSandboxed(p != nil)
	}
	// Tell the tool registry sandbox is required so its host-shell exec
	// fallback refuses to run when bindSession can't bind an executor.
	// The two states (system prompt advertising /workspace + /skills,
	// exec actually using sandbox) must agree — without this, a Docker
	// daemon hiccup turns into "sh: python: command not found" on the
	// host instead of a clear "sandbox required but unavailable" error.
	if a.registry != nil {
		a.registry.SetSandboxRequired(p != nil)
	}
}

// bindSession wires per-turn session state into the tool registry: the
// session-scoped sandbox executor (when a pool is configured), the
// sessionID workspace.Store calls use to namespace artifacts, and the
// (channel, accountID, chatID) bus address so deferred-work tools (create_cron_job)
// can stamp it onto persisted rows for later replay. Called at the top
// of HandleMessage / HandleMessageStream before any tool runs.
//
// Mutating the shared registry across concurrent chats would race, but
// the current invariant is one chat-in-flight per agent — the gateway
// serializes per-agent turns. Documenting it here in case that changes.
func (a *Agent) bindSession(ctx context.Context, channel, accountID, chatID, sessionKey, projectID string) {
	// bindMu serializes the shared-state rewrite against out-of-turnMu
	// readers (the /btw side question's system-prompt snapshot). Turns
	// hold turnMu across this call, so the lock is uncontended there; it
	// only ever contends with a concurrent btw.
	a.bindMu.Lock()
	defer a.bindMu.Unlock()
	a.registry.SetSessionID(sessionKey)
	a.registry.SetProjectID(projectID)
	// Coding scope must key on the project actually HAVING a runtime
	// record (a live app tree), not on the manager being wired: the
	// manager is attached to every agent so they all get the preview
	// tools, and gating on projectRuntime != nil therefore pinned every
	// project chat's file writes to the shared root while the todo panel
	// and the per-chat file tools read the session subdir (the
	// workspace-store layout). Computed before the scopeDir block because
	// the user root below depends on it.
	hasRuntime := false
	if a.projectRuntime != nil && projectID != "" {
		if uid := a.registry.EffectiveUserID(); uid != "" {
			if _, err := a.projectRuntime.Get(ctx, uid, a.name, projectID, sessionKey); err == nil {
				hasRuntime = true
			}
		}
	}
	a.registry.SetCodingRootScope(hasRuntime)
	// Keep the system prompt's "Working Directory" in sync with where
	// relative paths actually land this turn (see bindSession's exec
	// workdir below for the sandboxed side).
	if a.ctxBuilder != nil {
		if projectID != "" && sessionKey != "" && !hasRuntime {
			a.ctxBuilder.sessionWorkdir = "/workspace/" + sessionKey
		} else {
			a.ctxBuilder.sessionWorkdir = ""
		}
		a.ctxBuilder.projectCardActive = projectID != ""
	}
	// Reachability/visibility domain: in a project the user sees the
	// whole project tree in the Files browser (this chat's session dir +
	// the shared root), so "../"-scoped writes count as visible and
	// annotateReachability must not flag them. Outside a project the
	// userRoot (session dir) already is the full domain.
	if a.workspacePath != "" && projectID != "" {
		a.registry.SetVisibleRoot(filepath.Join(a.workspacePath, "projects", projectID))
	} else {
		a.registry.SetVisibleRoot("")
	}
	// Scope the on-disk user root to this session so host-mode file tools
	// (write_file/read_file/edit_file/list_dir via rootForPath) and host
	// exec land in sessions/<sessionKey>/ — per-session, so a /new starts
	// a fresh empty file set instead of inheriting the prior session's
	// files — or projects/<pid>/<sessionKey>/ for ordinary project chats,
	// matching the workspace store's session-first layout ("../" paths in
	// the file tools reach the shared projects/<pid>/ layer). Only a
	// project with a live runtime keeps the bare projects/<pid>/ root,
	// because that's the tree the dev server serves. The session branch
	// keys on session_key, NOT the channel chat_id; chat_id is kept
	// separately (SetMessageContext below) for delivery addressing.
	scopeDir := ""
	if a.workspacePath != "" && (sessionKey != "" || projectID != "") {
		seg := "sessions/" + sessionKey
		if projectID != "" {
			seg = "projects/" + projectID
			if !hasRuntime && sessionKey != "" {
				seg = "projects/" + projectID + "/" + sessionKey
			}
		}
		scopeDir = filepath.Join(a.workspacePath, seg)
		if err := os.MkdirAll(scopeDir, 0o755); err != nil {
			slog.Warn("bindSession: mkdir scope dir failed",
				"agent", a.name, "dir", scopeDir, "error", err)
		} else {
			a.registry.SetUserRoot(scopeDir)
		}
	}

	// MCP per-session: a stdio subprocess's cwd is fixed at start, so
	// when the chat's scope changes we rebuild the manager (Close old,
	// start new with cwd = scopeDir) so MCP tools (Playwright screenshots,
	// file-backed MCP servers) land in this session's dir instead of the
	// gateway's launch dir. Re-registering overwrites the old closures;
	// the loop serializes per-agent turns so the swap can't race an
	// in-flight MCP call.
	if len(a.mcpServers) > 0 && scopeDir != "" && a.mcpSessionDir != scopeDir {
		if a.mcpMgr != nil {
			a.mcpMgr.Close()
		}
		a.mcpMgr = mcp.NewManager(a.mcpServers, scopeDir)
		a.mcpSessionDir = scopeDir
		// Build server prefix lookup once per rebuild so each tool def can
		// be attributed back to its server config (needed to read Effect /
		// ToolEffects). mcp.Manager.toolMap is unexported and the brief
		// says don't touch the mcp pkg, so reverse-resolve via the same
		// sanitization the mcp package applies when constructing prefixed
		// tool names. Iterating a.mcpServers (config map) keeps this stable
		// even if the manager silently skipped a server that failed to
		// connect — its prefix just won't match any tool.
		defs := a.mcpMgr.ToolDefs(ctx)
		// Wipe every previous MCP registration first (both modes): a scope
		// rebuild or a server that dropped out must not leave stale tools
		// in the array, and an inline→deferred switch must remove the
		// individual tools it replaced.
		a.registry.UnregisterSource(tools.SourceMCP)
		if mcpDisclosureMode(len(defs)) == "deferred" {
			// Progressive disclosure: a catalog this large would bloat every
			// request's tool array and its prompt-cache prefix. Register the
			// two fixed disclosure tools instead — the function-tool set
			// stays stable for the session either way (mcp_disclosure.go).
			registerDeferredMCPTools(a, defs, a.mcpServers)
			a.mcpCatalog = buildMCPCatalog(defs, a.mcpServers)
			slog.Info("registered MCP tools (deferred disclosure)",
				"agent", a.name, "tools", len(defs))
		} else {
			for _, td := range defs {
				toolName := td.Name
				srvName, srvCfg := lookupMCPServer(toolName, a.mcpServers)
				effect := mcpDefaultEffect(srvName, toolName, srvCfg)
				a.registry.RegisterFromWithEffect(toolName, td.Description, td.InputSchema,
					func(ctx context.Context, args json.RawMessage) (string, error) {
						return a.mcpMgr.CallTool(ctx, toolName, args)
					}, tools.SourceMCP, effect)
			}
			a.mcpCatalog = ""
		}
		if a.mcpMgr.HasTools() {
			slog.Info("registered MCP tools (scoped)",
				"agent", a.name, "scope", scopeDir)
		}
	}
	// Surface MCP server names + their cwd to the runtime_context prompt
	// module so the model knows which external tool servers are live and
	// where they drop artifacts (may differ from the visible workspace).
	// Placed after the per-session MCP rebuild so mcpSessionDir is current.
	// In deferred-disclosure mode the summary carries the searchable tool
	// catalog instead (mcp_disclosure.go).
	mcpSummary := summarizeMCPServers(a.mcpServers, a.mcpSessionDir)
	if a.mcpCatalog != "" {
		mcpSummary = mcpSummary + "\n" + a.mcpCatalog
	}
	a.ctxBuilder.mcpServerSummary = mcpSummary
	// If this scope already has a running app (a runtime record exists),
	// redirect file tools into its app subfolder so edits keep landing
	// where the dev server serves — across turns, not just the turn that
	// called start_app_preview. hasRuntime is computed at the top of
	// bindSession; it also drives SetCodingRootScope and the user root.
	a.registry.SetCodingSubdir("")
	if hasRuntime {
		a.registry.SetCodingSubdir(coderuntime.AppSubdir)
	}
	a.registry.SetMessageContext(channel, accountID, chatID)
	if a.sandboxPool == nil {
		return
	}
	ex, err := a.sandboxPool.Get(ctx, a.name, projectID, sessionKey)
	if err != nil {
		// Error level (not warn) — when sandbox is required and we
		// can't bind, the next exec call will refuse with the
		// "sandboxRequired but no executor" message; log here so the
		// upstream cause (docker daemon down, image pull failed, …) is
		// captured next to the user-facing error.
		slog.Error("sandbox executor unavailable; exec will refuse host fallback",
			"agent", a.name, "session", sessionKey, "error", err)
		return
	}
	a.registry.SetExecutor(ex)
	// Ordinary project chats exec from their own session dir — the same
	// session-first layout the file tools use — so relative-path commands
	// ("./out.txt", a script writing beside itself) land with this chat's
	// files, and "../" reaches the project-shared root the sandbox mounts
	// at /workspace. Coding-root chats keep /workspace (the dev server
	// serves it). Optional capability — backends without
	// ExecWorkdirSetter keep the previous behavior.
	if projectID != "" && sessionKey != "" && !hasRuntime {
		if wd, ok := ex.(sandbox.ExecWorkdirSetter); ok {
			wd.SetExecWorkdir("/workspace/" + sessionKey)
		}
	}
}

// summarizeMCPServers renders a compact, human-readable digest of the MCP
// servers bound to this session: "name (cwd: <dir>), name2 (cwd: <dir>)".
// The sessionDir is the cwd the MCP manager was started with (set by
// bindSession when it rebuilds the per-session MCP manager); servers fall
// back to "<unset>" when no session scope is wired yet (e.g. gateway boot
// before any chat). Returns "" when no MCP server is configured, which the
// runtime_context prompt module collapses to "（无）".
func summarizeMCPServers(servers map[string]config.MCPServerConfig, sessionDir string) string {
	if len(servers) == 0 {
		return ""
	}
	cwd := sessionDir
	if cwd == "" {
		cwd = "<unset>"
	}
	// Sorted names keep the digest byte-identical between turns: it rides
	// in the runtime context, and a per-round random map order would break
	// the provider's prefix cache.
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%s (cwd: %s)", name, cwd))
	}
	return strings.Join(parts, ", ")
}

// NewAgent creates a new Agent from a resolved config.
// bgProvider returns the round-trip wrapped provider — outbound
// PII-scrubbed, inbound placeholders restored — when privacy scrubbing is
// enabled. It serves every Chat caller outside the main loops' assembly
// points: background LLM pipelines (compaction, topic summaries,
// auto-persist, insights) that consume raw conversation content, the
// subagent loop, and the streaming endpoint's blocking ReAct rounds —
// without it they silently bypassed the privacy.piiScrubbing switch.
// Returns the raw provider when scrubbing is off.
func (a *Agent) bgProvider() provider.Provider {
	return privacy.WrapProvider(a.provider, a.piiOpts, a.piiScrubEnabled)
}

func NewAgent(rc config.ResolvedAgent, prov provider.Provider, mb *bus.MessageBus, homeDir string) *Agent {
	return NewAgentWithSkillsCfg(rc, prov, mb, homeDir, config.SkillsCfg{})
}

// NewAgentWithSkillsCfg creates a new Agent with global skills config for env injection.
func NewAgentWithSkillsCfg(rc config.ResolvedAgent, prov provider.Provider, mb *bus.MessageBus, homeDir string, globalSkillsCfg config.SkillsCfg) *Agent {
	workspace := rc.Workspace
	if workspace == "" {
		// Fallback for callers (tests, legacy configs) that don't populate
		// Workspace — use the agent's home as a single-dir fallback.
		workspace = rc.Home
	}
	// Ensure the workspace dir exists so the first write_file doesn't fail.
	if workspace != "" {
		_ = os.MkdirAll(workspace, 0o755)
	}

	memory := NewMemory(rc.Home)
	registry := tools.NewRegistry(rc.Home, workspace)
	// message tool is re-registered AFTER the Agent struct is built (see
	// below) so its outbound-side closure can read agent.splitReplies
	// at send time. The registerBuiltins pass inside NewRegistry already
	// stamped a placeholder; tools.RegisterMessage replaces it.
	tools.RegisterMemorySearch(registry, rc.Home)
	tools.RegisterMemoryFetch(registry) // layered injection: detail fetch for memory_search's compact index
	tools.RegisterWebFetch(registry)

	// Load skills with OpenClaw compatibility. We can't hydrate from OSS
	// here — the Agent isn't constructed yet and the manager hasn't wired
	// workspaceStore. The manager will call ReloadWorkspaceFiles after
	// wiring to refresh the summary with OSS-hosted skills, and runOnce
	// re-hydrates on every turn to pick up later uploads.
	loader := NewSkillsLoaderWithGlobal(homeDir, rc.Home, rc.Skills, globalSkillsCfg)
	loader.agentID = rc.ID
	skills := loader.LoadSkills()
	skillsSummary := loader.BuildSkillsSummary(skills)

	// Set up skill env injection for exec tool. Pass an sbCfg carrying
	// just the Enabled flag so the host-mode closure (used until
	// bindSession swaps in a sandboxed executor on session start) knows
	// sandbox was REQUIRED for this agent — without that signal an
	// executor-pool failure would silently fall through to /bin/sh on the
	// host, defeating the security boundary the user asked for.
	skillDirs := loader.AllSkillDirs()
	tools.RegisterLoadSkill(registry, skillDirs, buildSkillGate(skills))
	// Wire the agent-private skill install tools so chat-initiated
	// installs land in agents/<id>/agent/skills instead of the
	// chatter's workspace. onReload=nil: SkillsLoader re-scans this
	// dir on every turn, so the new skill is picked up next turn.
	tools.RegisterSkillInstall(registry, filepath.Join(rc.Home, "skills"), nil)
	// Phase 4 write-approval gate: skill_manage writes to skills-pending/
	// (NOT live); approval is user-driven (/skill approve in chat, or the
	// CLI). See registerSkillManage for the shared wiring.
	registerSkillManage(registry, rc.Home)
	var sbCfg *tools.SandboxConfig
	if rc.Sandbox.Enabled {
		sbCfg = &tools.SandboxConfig{Enabled: true}
	}
	tools.RegisterExecWithSkillEnv(registry, sbCfg, loader.SkillEnvVars, skillDirs)

	if len(skills) > 0 {
		slog.Info("loaded skills", "agent", rc.ID, "count", len(skills))
	}

	// Set up hooks with logging
	hooks := NewHookRegistry()
	hooks.Register(BeforeModelCall, LoggingHook())
	hooks.Register(AfterModelCall, LoggingHook())
	hooks.Register(BeforeToolCall, LoggingHook())
	hooks.Register(AfterToolCall, LoggingHook())

	eng := newSDKEngine(rc.ID)
	// single-user install (owner.json present under the Fluctio home)
	// loosens the identity-file confidentiality gate so IM chatters can
	// read/write IDENTITY.md — e.g. to persist a name they gave the
	// agent. Multi-user installs keep the gate: non-owner chatters stay
	// blocked from the operator's private configuration.
	singleUserOwner, _ := config.LoadOwnerFile(homeDir)

	ag := &Agent{
		name:                 rc.ID,
		provider:             prov,
		registry:             registry,
		sessions:             session.NewManager(rc.Home + "/sessions"),
		memory:               memory,
		ctxBuilder:           newContextBuilderWithSandbox(rc.Home, workspace, memory, skillsSummary, rc.Thinking, rc.Guidance, rc.Sandbox.Enabled, rc.Sandbox.Backend, rc.PromptMode),
		hooks:                hooks,
		model:                rc.Model,
		maxTokens:            rc.MaxTokens,
		temperature:          rc.Temperature,
		maxToolIterations:    rc.MaxToolIterations,
		maxParallelToolCalls: rc.MaxParallelToolCalls,
		thinking:             rc.Thinking,
		promptMode:           rc.PromptMode,
		language:             rc.Language,
		singleUser:           singleUserOwner != nil,
		homePath:             rc.Home,
		workspacePath:        workspace,
		homeDir:              homeDir,
		admins:               rc.Admins,
		skillsCfg:            rc.Skills,
		globalSkillsCfg:      globalSkillsCfg,
		messageBus:           mb,
		engine:               eng,
		costTracker:          eng.costTracker,
		// Seed with the skill set this boot-time catalog was built from, so
		// the first per-turn refresh is a no-op unless the disk changed.
		skillsFingerprint: skillsFingerprint(skillDirs),
	}
	slog.Info("diag: agent built", "id", rc.ID, "singleUser", ag.singleUser, "homeDir", homeDir)

	// authGate enforces the per-agent write/exec policy (hardline command
	// floor + workspace boundary + dangerous-pattern tier). Built once
	// from the agent root + workspace; policy.json reloads on agent reload.
	ag.authGate = newAuthGate(filepath.Dir(rc.Home), workspace)

	// Multi-bubble split-replies: per-agent only — system-level toggle
	// was removed since "every agent splits the same way" is rarely
	// what an operator wants for a deployment running multiple personas.
	// nil override = off (default); non-nil = explicit value. Plumbed at
	// this layer so foreign-attached
	// agents — chatters reaching an agent they don't own via a channel
	// binding — also pick up the toggle. Without this the wechat
	// dispatcher hint never reaches the LLM for non-owner chatters and
	// the model falls back to markdown `---` separators that render as
	// one bubble.
	if rc.SplitReplies != nil {
		ag.splitReplies = *rc.SplitReplies
	}
	// Stamp the operator-given display name onto the context builder
	// so an empty IDENTITY.md doesn't leak the base-model identity
	// ("I am Claude") through to chatters — the system prompt's
	// identity-fallback line uses this. Also keep on the Agent so
	// ReloadWorkspaceFiles (which rebuilds the ContextBuilder from
	// scratch) can re-apply it instead of losing the value.
	ag.displayName = rc.DisplayName
	ag.ctxBuilder.SetDisplayName(rc.DisplayName)
	// Auto-persist memory toggle — per-agent override. The manager
	// build path (NewAgentWithSkillsCfg) does not load the system/user
	// `memory` configs row; the manager's memoryCfg stamp above covers
	// it — so per-agent
	// agents.defaults.autoPersist is the only working path. Set
	// EveryNTurns default here too so the modulo check at the
	// runPostTurn site doesn't panic when an operator enables
	// AutoPersist without specifying a cadence.
	if rc.AutoPersist != nil {
		ag.memoryCfg.AutoPersist.Enabled = *rc.AutoPersist
	}
	if ag.memoryCfg.AutoPersist.EveryNTurns == 0 {
		ag.memoryCfg.AutoPersist.EveryNTurns = 2
	}

	// message tool — registered HERE (post-Agent) so the closure can read
	// ag.splitReplies at every send. Per-agent setting can flip at
	// runtime (UpdateConfig); the getter pulls the current value each
	// time rather than capturing a stale snapshot.
	tools.RegisterMessage(registry, mb, func() bool { return ag.splitReplies })

	// delegate_task lets the parent agent fan a bounded subtask out to a
	// fresh sub-agent context (own iteration budget, isolated messages).
	// Registered after ag is built because the tool callback closes over
	// ag.RunSubagent — couldn't wire it inside RegisterExecWithSkillEnv's
	// pre-Agent block. Self-disables when runner is nil.
	tools.RegisterDelegateTask(registry, ag)

	// MCP server config is stashed for bindSession, which builds (and
	// rebuilds) the MCP manager per-session with cwd = scopeDir. A stdio
	// subprocess's working dir can't change after start, so per-session
	// scope — Playwright screenshots landing in sessions/<sid>/ instead
	// of the gateway's launch dir — requires restarting the MCP server
	// whenever the chat's scope changes.
	ag.mcpServers = rc.MCPServers

	return ag
}

func newContextBuilderWithThinking(home string, memory *Memory, skillsSummary string, thinking string, guidance string) *ContextBuilder {
	cb := NewContextBuilder(home, memory, skillsSummary)
	if thinking != "" {
		cb.SetThinking(thinking)
	}
	cb.SetGuidance(guidance)
	return cb
}

func newContextBuilderWithSandbox(home, workspace string, memory *Memory, skillsSummary string, thinking string, guidance string, sandboxEnabled bool, sandboxBackend string, promptMode string) *ContextBuilder {
	cb := newContextBuilderWithThinking(home, memory, skillsSummary, thinking, guidance)
	cb.SetWorkspace(workspace)
	cb.sandboxEnabled = sandboxEnabled
	cb.sandboxBackend = sandboxBackend
	cb.SetPromptMode(promptMode)
	return cb
}

// Name returns the agent's name.
func (a *Agent) Name() string {
	return a.name
}

// ID returns the agent's stable identifier (e.g. "agt_…"). Set by the
// Manager when the agent is registered; empty for standalone agents never
// registered through the manager.
func (a *Agent) ID() string {
	return a.id
}

// HandleWebChat handles a chat message from the web UI with a session ID.
// imageURLs and params mirror the streaming variant so non-streaming
// callers (third-party apps hitting POST /api/chat) get the same
// vision + per-turn-params support as the SSE path.
//
// projectIDHint is the chat's "owning project" as carried in the URL
// (`?project=<pid>`) or chat request body. It only matters on the very
// first turn of a brand-new session: once the row exists, project_id
// stamped on it is authoritative and the hint is ignored.
func (a *Agent) HandleWebChat(ctx context.Context, sessionId, projectIDHint, userID, text string, imageURLs []string, params map[string]any) string {
	if sessionId == "" {
		sessionId = "web-ui"
	}
	if userID == "" {
		// Backward compat for unauth'd / legacy callers: keep the
		// sentinel so the per-user skills mount lands at a stable shared
		// dir instead of trying to mkdir <base>/users//skills/ (which
		// docker would happily mount over the user's whole home dir).
		userID = "web-user"
	}
	channel, accountID, chatID, projectID := a.recoverWebTriple(sessionId)
	if projectID == "" {
		projectID = projectIDHint
	}
	msg := bus.InboundMessage{
		Channel:   channel,
		AccountID: accountID,
		ChatID:    chatID,
		ProjectID: projectID,
		UserID:    userID,
		Text:      text,
		PeerKind:  "dm",
		PhotoURLs: imageURLs,
		Params:    params,
	}
	return a.HandleMessage(ctx, msg)
}

// HandleWebChatStream handles a web chat message with real-time event streaming.
// imageURLs carries any user-attached images (data URLs or fetchable HTTPS
// links) so vision-capable models receive them as image_url content parts on
// the user message. projectIDHint mirrors HandleWebChat's parameter — see
// that doc.
func (a *Agent) HandleWebChatStream(ctx context.Context, sessionId, projectIDHint, userID, text string, imageURLs []string, params map[string]any, events chan<- ChatEvent) string {
	if sessionId == "" {
		sessionId = "web-ui"
	}
	if userID == "" {
		userID = "web-user"
	}
	ctx = ContextWithChatEvents(ctx, events)
	channel, accountID, chatID, projectID := a.recoverWebTriple(sessionId)
	if projectID == "" {
		projectID = projectIDHint
	}
	msg := bus.InboundMessage{
		Channel:   channel,
		AccountID: accountID,
		ChatID:    chatID,
		ProjectID: projectID,
		UserID:    userID,
		Text:      text,
		PeerKind:  "dm",
		PhotoURLs: imageURLs,
		Params:    params,
	}
	return a.HandleMessage(ctx, msg)
}

// RollbackPendingUserWeb removes the trailing unanswered user turn from
// the web session named by sessionId — both the in-memory working set
// (and its sessions.messages JSONB mirror) and the session_messages
// archive row. The POST /api/chat/stream handler calls this BEFORE
// HandleWebChatStream appends the fresh user turn, so the LLM sees one
// copy of the reworded question instead of the failed original + the
// resend as two back-to-back user turns. Returns false if the last
// message isn't an unanswered user turn (no-op). Session resolution
// mirrors HandleWebChatStream so we land on the same *Session pointer.
func (a *Agent) RollbackPendingUserWeb(sessionId, projectIDHint string) bool {
	if sessionId == "" {
		sessionId = "web-ui"
	}
	channel, accountID, chatID, projectID := a.recoverWebTriple(sessionId)
	if projectID == "" {
		projectID = projectIDHint
	}
	sess := a.sessions.Get(channel, accountID, chatID, projectID)
	if sess == nil {
		return false
	}
	n := sess.RollbackLastUser()
	if n == 0 {
		return false
	}
	if a.dataStore != nil {
		if _, err := a.dataStore.DeleteLastUserMessages(context.Background(), sess.AgentID(), sess.Key(), n); err != nil {
			slog.Warn("rollback: delete trailing user archive rows", "agent", a.name, "session", sess.Key(), "error", err)
		}
	}
	return true
}

// SteerWeb buffers a steering message for an in-flight web turn on the
// given session. Returns true if a turn was active and the message was
// buffered (the running loop will fold it in between tool rounds and
// emit a "steer" event on the existing SSE), false if no turn is
// running (or it has already emitted `done`) — in which case the caller
// should fall back to a normal send. imageURLs carries optional inline
// vision attachments, built through the same buildUserMessage path as a
// normal turn. Session resolution mirrors HandleWebChatStream exactly so
// we land on the same *session.Session pointer the running turn holds.
func (a *Agent) SteerWeb(sessionId, projectIDHint, text string, imageURLs []string) bool {
	if sessionId == "" {
		sessionId = "web-ui"
	}
	channel, accountID, chatID, projectID := a.recoverWebTriple(sessionId)
	if projectID == "" {
		projectID = projectIDHint
	}
	sess := a.sessions.Get(channel, accountID, chatID, projectID)
	steerMsg := bus.InboundMessage{
		Channel:   channel,
		AccountID: accountID,
		ChatID:    chatID,
		ProjectID: projectID,
		Text:      text,
		PeerKind:  "dm",
		PhotoURLs: imageURLs,
	}
	return sess.PushSteerIfActive(buildUserMessage(steerMsg, a.model), steerMsg.SteerOrigin())
}

// WebTurnInFlight reports whether the web session currently has a turn
// running (including a cross-space copy tracked by the process-wide
// registry). Lets /api/chat/history tell a freshly loaded client that a
// turn is still in flight even though this tab never called handleSend.
// Resolves the key without Manager.Get so a status probe never reloads
// and unmarshals the session's full message history.
func (a *Agent) WebTurnInFlight(sessionId string) bool {
	if sessionId == "" {
		sessionId = "web-ui"
	}
	return a.sessions.InFlight(a.sessions.ResolveSessionKey(sessionId))
}

// SteerInbound buffers a steering message for an in-flight turn keyed by
// the inbound message's (channel, accountID, chatID, projectID) — the
// SAME fields HandleMessage resolves the session with (NOT the
// taskqueue's per-agent accountID), so the pointer matches the running
// turn. `text` is the already-formatted body the Submit path would have
// delivered (e.g. the group `\[name\]:` prefix). Returns false when no
// turn is active — or when the running turn was started from a different
// channel (shared session: the steer would be answered on the other
// channel) — so the caller falls back to taskQueue.Submit.
func (a *Agent) SteerInbound(msg bus.InboundMessage, text string) bool {
	sess := a.sessions.Get(sessionTriple(msg, msg.ProjectID))
	return sess.PushSteerIfActive(provider.Message{
		Role:      "user",
		Content:   text,
		Metadata:  senderMetadata(msg),
		Timestamp: time.Now().UnixMilli(),
	}, msg.SteerOrigin())
}

// recoverWebTriple maps a URL `?session=` token (which can be a
// session_key for any channel, OR a legacy web chat_id) to the full
// (channel, accountID, chatID, projectID) tuple downstream callers
// need.
//
// Without recovering accountID too, an inbound web write to a
// telegram/wechat session would query Manager.Get(channel, "", chatID),
// miss the existing row (which has account_id=<bot_id>), and mint a
// brand-new session under the wrong triple — the user sees the reply
// briefly, but a refresh loads the original session's history and the
// just-written exchange vanishes.
//
// projectID is "" for loose chats and forwarded onto the inbound
// message so bindSession routes the sandbox + workspace.Store to the
// project folder.
//
// Two-step recovery:
//  1. If the token matches a session_key → look up the full triple +
//     project.
//  2. Otherwise treat it as a web chat_id (preserves the brand-new
//     "+New chat" path where the row doesn't exist yet).
func (a *Agent) recoverWebTriple(sessionId string) (channel, accountID, chatID, projectID string) {
	channel, accountID, chatID = "web", "", sessionId
	if !a.sessions.SessionExists(sessionId) {
		return
	}
	if c, acc, ci, err := a.sessions.LookupSessionTriple(sessionId); err == nil && (c != "" || ci != "") {
		channel = c
		if channel == "" {
			channel = "web"
		}
		if ci != "" {
			chatID = ci
		}
		accountID = acc
	}
	projectID = a.sessions.LookupSessionProject(sessionId)
	return
}

// home returns the agent's home (metadata) directory path.
func (a *Agent) home() string {
	return a.homePath
}

// SetGroupContext configures group chat awareness for this agent's system prompt.
func (a *Agent) SetGroupContext(gc *GroupContext) {
	a.ctxBuilder.SetGroupContext(gc)
}

// InjectGroupMessage appends a message from another bot into the session history
// without triggering an LLM call. This gives the agent awareness of what other
// bots said in the group chat.
//
// The `\[name\]:` prefix escapes the brackets so the web UI's CommonMark
// renderer doesn't read short single-token messages (e.g. `[idoubi]: hello`)
// as a link reference definition and silently swallow them. The LLM still
// reads it as a bracketed sender label — the backslash escapes are well-
// understood markdown source.
func (a *Agent) InjectGroupMessage(ctx context.Context, msg bus.InboundMessage) {
	sess := a.sessions.Get(sessionTriple(msg, msg.ProjectID))
	label := msg.SenderName
	if label == "" {
		label = "Bot"
	}
	content := fmt.Sprintf("\\[%s\\]: %s", label, msg.Text)
	sess.Append(provider.Message{
		Role:     "user",
		Content:  content,
		Metadata: senderMetadata(msg),
	})
}

// SetSubAgentSpawner sets the sub-agent spawner for the spawn_subagent tool.
func (a *Agent) SetSubAgentSpawner(spawner tools.SubAgentSpawner) {
	a.subAgentSpawner = spawner
	tools.RegisterSubAgent(a.registry, spawner, a.name)
}

// ToolRegistry returns the agent's tool registry for external registration.
func (a *Agent) ToolRegistry() *tools.Registry {
	return a.registry
}

// SetOwnerUserID tags this agent with the owning user ID. The value is
// propagated into every HookContext so plugins like mem0 can namespace
// data per user.
func (a *Agent) SetOwnerUserID(uid string) {
	a.ownerUserID = uid
}

// OwnerUserID returns the agent's owning user ID — the user that
// created / owns this agent. Exposed so callers that mint records
// on the user's behalf (e.g. /goal slash) can stamp ownership
// without reaching into agent internals.
func (a *Agent) OwnerUserID() string { return a.ownerUserID }

// SetMeter wires the admin token meter onto this agent. Called by the
// gateway at boot / hot-reload so every Chat call lands a RecordTokens
// invocation. Nil is fine — meterTokens() is a no-op when unset.
func (a *Agent) SetMeter(m usage.Meter) { a.meter = m }

// SetQuotaStore wires the billing quota store. Called by the gateway at
// boot / hot-reload alongside SetMeter. Nil disables quota enforcement.
func (a *Agent) SetQuotaStore(qs usage.QuotaStore) { a.quotaStore = qs }

// checkQuota returns a non-empty rejection message when the agent's
// owner has exceeded their billing quota. Returns "" when the request
// should proceed (no quota, unlimited, or still under limit).
func (a *Agent) checkQuota(ctx context.Context) string {
	if a.quotaStore == nil || a.meter == nil {
		return ""
	}
	status, err := usage.CheckQuota(ctx, a.quotaStore, a.meter, a.ownerUserID)
	if err != nil || status.Allowed {
		return ""
	}
	return fmt.Sprintf("Sorry, your usage quota has been exceeded (used %d/%d tokens, %d/%d requests). Your quota resets on %s. Please contact your service provider to upgrade your plan.",
		status.TokensUsed, status.MonthlyTokenLimit,
		status.RequestsUsed, status.MonthlyRequestLimit,
		status.ResetsAt)
}

// meterTokens records one Chat call's token counts and the session's latest
// measured usage together, so every response path feeds both accounting and
// the C4 compaction window. Safe to call with zero usage (still bumps
// request_count). Errors are logged but never propagated — metering must not
// break the chat path. The agent's configured model string carries the
// provider prefix when a per-agent override is set; we split it so the meter
// stores provider and model in their own columns rather than mashing them
// together. durationMs is the wall-clock time of the LLM call; pass 0 when
// not measured (the daily bucket doesn't use it, only the log table).
func (a *Agent) meterTokens(ctx context.Context, sess *session.Session, u provider.Usage, durationMs int64) {
	sess.SetLastUsage(u)
	if a.meter == nil {
		return
	}
	sessionKey := sess.Key()
	prov, mdl := provider.SplitProviderModel(a.model)
	t := usage.Tokens{
		Input:         u.InputTokens,
		Output:        u.OutputTokens,
		CacheRead:     u.CacheReadTokens,
		CacheCreation: u.CacheCreationTokens,
	}
	if err := a.meter.RecordTokens(ctx, a.ownerUserID, a.agentID, sessionKey, prov, mdl, t); err != nil {
		slog.Warn("meter record failed", "agent", a.name, "error", err)
	}
	if err := a.meter.RecordTokenLog(ctx, a.ownerUserID, a.agentID, sessionKey, prov, mdl, t, durationMs); err != nil {
		slog.Warn("meter log failed", "agent", a.name, "error", err)
	}
}

// streamChatToResponse is a drop-in replacement for provider.Chat that
// pipes text chunks to the chat-event channel in real time via
// content_delta events. The web UI subscriber appends each delta to
// the in-flight assistant bubble so users see the answer materialize
// token-by-token instead of waiting for the whole ReAct loop to
// finish.
//
// Tool-calls / thinking / RawAssistant / Usage are extracted from the
// final (Done=true) chunk so the returned *provider.Response matches
// what provider.Chat would have produced — the caller's downstream
// logic (HasToolCalls check, session.Append with thinking, meterTokens)
// doesn't have to change.
//
// Use this at every site that previously called provider.Chat in the
// HandleMessage path. Providers that don't actually stream still work
// — they just deliver one big chunk on Done.
func (a *Agent) streamChatToResponse(ctx context.Context, messages []provider.Message, tools []provider.Tool) (*provider.Response, error) {
	return a.streamChatToResponseWithOptions(ctx, messages, tools, true)
}

func (a *Agent) streamChatToResponseQuiet(ctx context.Context, messages []provider.Message, tools []provider.Tool) (*provider.Response, error) {
	return a.streamChatToResponseWithOptions(ctx, messages, tools, false)
}

// Complete is a one-shot background LLM call for system-level text generation
// (conversation summaries, diagnostic reports): no tools, no streaming chat
// events, thinking disabled so reasoning tokens don't eat the output budget.
// It goes straight to provider.Chat (not streamChatToResponse) precisely so
// it does NOT record an llm_call_diag row — a report-generation call must not
// pollute the failure trail it's reporting on.
func (a *Agent) Complete(ctx context.Context, messages []provider.Message, maxTokens int) (string, error) {
	ctx = provider.WithNoThinking(ctx)
	if maxTokens <= 0 {
		maxTokens = a.maxTokens
	}
	resp, err := a.provider.Chat(ctx, messages, nil, a.model, maxTokens, a.temperature)
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

// firstTokenStallError marks a stream that produced zero chunks within the
// first-token deadline — the request WAS accepted (headers 200, SSE open)
// but the provider never started generating. Distinct from
// context.Canceled on purpose: a user Stop must end the turn silently,
// while a stall means the caller is still waiting and llmRetry should
// back off and re-send (nothing was delivered, so a retry is safe).
// sand (Cursor Grok Bot) carries the same shape as FirstTokenStallError.
type firstTokenStallError struct{ waited time.Duration }

func (e *firstTokenStallError) Error() string {
	return fmt.Sprintf("provider stream produced no first token within %s (first-token stall watchdog)", e.waited)
}

// replyLoopCutNote is appended to a reply that was cut after text was already
// on the wire; the user and the model both see why the reply ends there.
const replyLoopCutNote = "Reply stopped: the model's output was stuck in a repetition loop."

// llmReplyLoopError marks a stream cut by repetition-loop detection before
// anything was delivered (reasoning-channel stall). llmRetry re-sends it
// exactly once — not the full ladder: a model that looped on one attempt
// usually loops on the retry too, so burning the ladder only burns tokens.
type llmReplyLoopError struct {
	trip *LLMReplyLoopTrip
}

func (e *llmReplyLoopError) Error() string {
	return "llm reply loop: " + e.trip.Message()
}

// firstTokenStallDeadline bounds how long a streaming LLM call may sit with
// an open stream and zero chunks. ResponseHeaderTimeout (120s, provider.go)
// already bounds "connected but no headers"; this bounds the next wedge —
// headers fine, SSE open, then silence, which previously blocked Next()
// forever and serialized the whole per-chat queue behind the dead request.
// Overridable via FLUCTIO_FIRST_TOKEN_STALL_MS (min 1000ms; sand uses the
// same 150s default via SAND_FIRST_TOKEN_STALL_DEADLINE_MS). A var so
// tests can shrink it.
var firstTokenStallDeadline = resolveFirstTokenStallDeadline()

func resolveFirstTokenStallDeadline() time.Duration {
	if v := strings.TrimSpace(os.Getenv("FLUCTIO_FIRST_TOKEN_STALL_MS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1000 {
			return time.Duration(n) * time.Millisecond
		}
	}
	return 150 * time.Second
}

// firstTokenWatchdog arms the stall timer around one streaming call. mark()
// is called on the first received chunk (timer stops, watchdog disarmed);
// if the deadline passes with no chunk, the callback cancels the
// stream-scoped ctx — never the turn ctx — so the producer goroutine's
// body read errors out, the chunk channel closes, and the consumer's
// stallFired check surfaces firstTokenStallError instead of the
// context.Canceled the cancel would otherwise masquerade as.
//
// lastEvent (nil = unknown) reports when the provider last sent a
// generation event that yields no chunk — thinking and tool-call argument
// deltas are accumulated until Done. A thinking model or a large
// write_file streams silently for minutes before the first content chunk;
// killing that threw away work in progress and the retry ran into the
// same wall. While such events keep coming the deadline is counted from
// the latest one; a stream that never started generating still fires on
// schedule.
type firstTokenWatchdog struct {
	fired     atomic.Bool
	stopped   atomic.Bool
	deadline  time.Duration
	cancel    context.CancelFunc
	lastEvent func() time.Time
	timer     *time.Timer
}

func newFirstTokenWatchdog(deadline time.Duration, cancel context.CancelFunc, lastEvent func() time.Time) *firstTokenWatchdog {
	w := &firstTokenWatchdog{deadline: deadline, cancel: cancel, lastEvent: lastEvent}
	w.timer = time.AfterFunc(deadline, w.check)
	return w
}

// check runs whenever the timer expires: a stream with no generation for a
// full deadline is dead; one still generating gets the timer re-armed from
// its last event.
func (w *firstTokenWatchdog) check() {
	if w.stopped.Load() {
		return
	}
	if w.lastEvent != nil {
		if last := w.lastEvent(); !last.IsZero() {
			if remaining := w.deadline - time.Since(last); remaining > 0 {
				w.timer.Reset(remaining)
				return
			}
		}
	}
	w.fired.Store(true)
	w.cancel()
}

// mark records the first chunk and disarms the timer. Safe to call on
// every chunk (only the first transition matters).
func (w *firstTokenWatchdog) mark() {
	w.stopped.Store(true)
	w.timer.Stop()
}

func (w *firstTokenWatchdog) stop() {
	w.stopped.Store(true)
	w.timer.Stop()
}

// stallErr is the error to return once the stream has closed and the
// watchdog fired; nil otherwise. Read it BEFORE sr.Err(): the watchdog's
// cancel makes the stream error read as context.Canceled, which the loop's
// error path would swallow as a user Stop.
func (w *firstTokenWatchdog) stallErr() error {
	if !w.fired.Load() {
		return nil
	}
	return &firstTokenStallError{waited: w.deadline}
}

// openWatchedStream opens one streaming call on a stream-scoped context
// with the first-token watchdog armed, so every consumer that drains a
// StreamReader directly gets the same stall protection — an unwatched
// call parked a dead stream on its caller until the turn was cancelled.
// The returned cancel ends only the stream; the caller defers it.
func (a *Agent) openWatchedStream(ctx context.Context, prov provider.Provider, messages []provider.Message, tools []provider.Tool) (*provider.StreamReader, *firstTokenWatchdog, context.CancelFunc, error) {
	streamCtx, cancelStream := context.WithCancel(ctx)
	sr, err := prov.ChatStream(streamCtx, messages, tools, a.model, a.maxTokens, a.temperature)
	if err != nil {
		cancelStream()
		return nil, nil, nil, err
	}
	return sr, newFirstTokenWatchdog(firstTokenStallDeadline, cancelStream, sr.LastEvent), cancelStream, nil
}

func (a *Agent) streamChatToResponseWithOptions(ctx context.Context, messages []provider.Message, tools []provider.Tool, emitDeltas bool) (*provider.Response, error) {
	start := time.Now()
	msgCount := len(messages)
	hasImg := requestHasImage(messages)
	// Stream-scoped cancel + first-token watchdog (see openWatchedStream):
	// only the dead stream is aborted, never the caller's turn ctx.
	sr, watchdog, cancelStream, err := a.openWatchedStream(ctx, a.provider, messages, tools)
	if err != nil {
		a.recordLLMCallDiag(ctx, time.Since(start), llmDiagInfo{
			status: classifyCallError(err), httpStatus: extractHTTPStatus(err),
			errMsg: err.Error(), msgCount: msgCount, hasImage: hasImg,
		})
		return nil, err
	}
	defer cancelStream()
	defer watchdog.stop()
	// Streaming repetition-loop guard (see loopguard.go): a model stuck
	// emitting the same few lines/sentences burns its whole output budget
	// without ever reaching a tool call or an answer. Cut the stream at the
	// first trip: nothing delivered yet → retryable error (llmRetry re-sends
	// once); text already on the wire → keep it, append a note, finish.
	loopGuard := &LLMReplyLoopGuard{}
	var loopTrip *LLMReplyLoopTrip
	var (
		contentBuilder strings.Builder
		toolCalls      []provider.ToolCall
		thinking       string
		thinkingSig    string
		rawAssistant   json.RawMessage
		streamUsage    provider.Usage
		finishReason   string
	)
	for {
		chunk, ok := sr.Next()
		if !ok {
			break
		}
		watchdog.mark()
		if chunk.Content != "" {
			if loopTrip == nil {
				if trip := loopGuard.FeedText(chunk.Content); trip != nil {
					loopTrip = trip
					// Abort the provider stream and keep draining until it
					// closes out. sr.Err() is not reliable here — the
					// producers just return on ctx.Done without SetErr —
					// so loopTrip is checked BEFORE the sr.Err() branch
					// below, the same ordering the watchdog's stallErr
					// relies on.
					cancelStream()
				}
			}
			if loopTrip == nil {
				contentBuilder.WriteString(chunk.Content)
				if emitDeltas {
					// Push the incremental delta. The web chat panel
					// appends it to the bubble in progress; consumers
					// that only know about the legacy `content` event
					// ignore unknown types and rely on the final
					// emit (caller's responsibility) instead.
					emitEvent(ctx, ChatEvent{
						Type: "content_delta",
						Data: map[string]any{"delta": chunk.Content},
					})
				}
			}
			// Tripped: drop this delta — it is the loop's tail — and keep
			// draining until the cancelled stream closes out.
		}
		if chunk.Done {
			toolCalls = chunk.ToolCalls
			if chunk.Thinking != "" {
				thinking = chunk.Thinking
			}
			if chunk.ThinkingSignature != "" {
				thinkingSig = chunk.ThinkingSignature
			}
			if len(chunk.RawAssistant) > 0 {
				rawAssistant = chunk.RawAssistant
			}
			if chunk.FinishReason != "" {
				finishReason = chunk.FinishReason
			}
			if chunk.Usage.InputTokens > 0 || chunk.Usage.OutputTokens > 0 ||
				chunk.Usage.CacheReadTokens > 0 || chunk.Usage.CacheCreationTokens > 0 {
				streamUsage = chunk.Usage
			}
		}
	}
	if err := watchdog.stallErr(); err != nil {
		// Override BEFORE the sr.Err() branch below: the watchdog's cancel
		// makes the stream error read as context.Canceled, which the loop's
		// error path would silently swallow as a user Stop. A stall is not
		// a Stop — surface the distinct retryable error so llmRetry re-sends.
		a.recordLLMCallDiag(ctx, time.Since(start), llmDiagInfo{
			status: "first_token_stall", errMsg: "no first chunk within " + firstTokenStallDeadline.String(),
			msgCount: msgCount, hasImage: hasImg,
		})
		return nil, err
	}
	if loopTrip == nil && contentBuilder.Len() == 0 && len(toolCalls) == 0 && thinking != "" {
		// Reasoning-only reply: OpenAI-compatible providers deliver thinking
		// only in the Done chunk, so the reasoning channel cannot be guarded
		// incrementally — detect a reasoning stall post-hoc instead. A model
		// that looped its reasoning to the output limit without ever saying
		// anything would otherwise surface as a bare empty response.
		var thinkGuard LLMReplyLoopGuard
		if trip := thinkGuard.FeedReasoning(thinking); trip != nil {
			loopTrip = trip
		}
	}
	if loopTrip != nil {
		a.recordLLMCallDiag(ctx, time.Since(start), llmDiagInfo{
			status: "reply_loop", errMsg: loopTrip.Message(),
			msgCount: msgCount, hasImage: hasImg,
		})
		// "On the wire" is what was actually delivered. A reasoning stall
		// or a provider that delivered the whole looping run-on in one
		// chunk leaves both builders empty: retryable; llmRetry re-sends
		// exactly once.
		if contentBuilder.Len() == 0 && len(toolCalls) == 0 {
			return nil, &llmReplyLoopError{trip: loopTrip}
		}
		// Text was already on the wire: keep what streamed, append the
		// visible note, and finish the reply normally.
		slog.Warn("LLM reply cut by repetition loop")
		contentBuilder.WriteString("\n\n[" + replyLoopCutNote + "]")
		// Fall through: assemble what streamed, like a normal reply.
	} else if err := sr.Err(); err != nil {
		a.recordLLMCallDiag(ctx, time.Since(start), llmDiagInfo{
			status: classifyCallError(err), errMsg: err.Error(),
			msgCount: msgCount, hasImage: hasImg,
		})
		return nil, err
	}
	// Mirror what AnthropicProvider.parseSSE does when no
	// RawAssistant was emitted but we still captured thinking text:
	// pack {thinking, signature} as a thinking content-block so the
	// next turn replays it correctly to extended-thinking models.
	if len(rawAssistant) == 0 && thinking != "" {
		if raw, err := json.Marshal(map[string]string{
			"type":      "thinking",
			"thinking":  thinking,
			"signature": thinkingSig,
		}); err == nil {
			rawAssistant = raw
		}
	}
	resp := &provider.Response{
		Content:      contentBuilder.String(),
		ToolCalls:    toolCalls,
		Thinking:     thinking,
		Usage:        streamUsage,
		RawAssistant: rawAssistant,
		FinishReason: finishReason,
	}
	a.recordLLMCallDiag(ctx, time.Since(start), llmDiagInfo{
		status: "ok", resp: resp, msgCount: msgCount, hasImage: hasImg,
	})
	// 隐私恢复通道: scrub 开启时,模型回显的 [LABEL_xxxxxx] 占位符
	// 在落库 / 发给用户 / 交给工具执行前换回真值(工具参数换回后
	// 才能拿真值干活;下轮出站 scrub 会对历史重新脱敏)。放在 diag
	// 之后:llm_call_diag 不落真值。非流式主循环与 plan 模式经此函数
	// 装配;流式 ReAct 迭代与 subagent 直接调 provider,恢复在各自
	// 调用点的 round-trip 包装(bgProvider)里完成。
	if a.piiScrubEnabled {
		privacy.RestoreResponse(resp)
	}
	return resp, nil
}

// llmDiagInfo carries the outcome-specific fields the diagnostic recorder
// needs; common fields (agent/session/provider/model/duration) it derives
// itself from the agent + ctx.
type llmDiagInfo struct {
	status     string
	httpStatus int
	errMsg     string
	resp       *provider.Response
	msgCount   int
	hasImage   bool
}

// recordLLMCallDiag writes one llm_call_diag row, best-effort. Best-effort
// because diagnostics must never break the agent turn — a DB hiccup or a
// non-DBStore store is swallowed and the turn proceeds. sessionKey comes
// from the webchat stream on ctx when present (historical path), else from
// the turn-entry tag (tools.WithDiagSessionKey) — without the fallback, turns
// with no stream (IM, cron, sweep replays) recorded an empty session_key
// and the failure sweep's seed query never saw them.
func (a *Agent) recordLLMCallDiag(ctx context.Context, dur time.Duration, info llmDiagInfo) {
	db, ok := a.dataStore.(*store.DBStore)
	if !ok || db == nil {
		return
	}
	prov, mdl := provider.SplitProviderModel(a.model)
	sessionKey := ""
	if s := streamFromContext(ctx); s != nil {
		sessionKey = s.sessionKey
	}
	if sessionKey == "" {
		sessionKey = tools.DiagSessionKeyFromCtx(ctx)
	}
	rec := store.LLMCallDiag{
		AgentID:         a.agentID,
		SessionKey:      sessionKey,
		Provider:        prov,
		Model:           mdl,
		Status:          info.status,
		HTTPStatus:      info.httpStatus,
		ErrorMsg:        TruncateRunes(info.errMsg, 500),
		DurationMs:      dur.Milliseconds(),
		RequestMsgCount: info.msgCount,
		HasImage:        info.hasImage,
	}
	if info.resp != nil {
		rec.ToolCallCount = len(info.resp.ToolCalls)
		rec.ResponseChars = len(info.resp.Content)
		rec.InputTokens = info.resp.Usage.InputTokens
		rec.OutputTokens = info.resp.Usage.OutputTokens
		// C6 observability (拍板 2026-12-31): cache_read / used is the
		// cache-hit ratio the cache-rescue work is judged by;
		// cache_creation is what each prefix break costs.
		rec.CacheReadTokens = info.resp.Usage.CacheReadTokens
		rec.CacheCreationTokens = info.resp.Usage.CacheCreationTokens
		if used := info.resp.Usage.ContextUsed(); used > 0 {
			slog.Debug("llm cache metrics",
				"agent", a.name,
				"cache_read", info.resp.Usage.CacheReadTokens,
				"cache_creation", info.resp.Usage.CacheCreationTokens,
				"used", used,
				"cache_hit_ratio", info.resp.Usage.CacheHitRatio())
		}
	}
	if err := db.RecordLLMCallDiag(ctx, rec); err != nil {
		slog.Warn("llm_call_diag record failed", "agent", a.name, "error", err)
	}
}

// classifyCallError maps a provider error to a coarse status for the
// diagnostic trail. context.Canceled (user stopped) and DeadlineExceeded
// (timeout) get their own buckets; everything else is a generic "error".
func classifyCallError(err error) string {
	var stall *firstTokenStallError
	if errors.As(err, &stall) {
		return "first_token_stall"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "error"
}

// extractHTTPStatus pulls the status code out of a provider.HTTPError if the
// error is one; 0 when it's a network-layer failure with no HTTP response.
func extractHTTPStatus(err error) int {
	var he *provider.HTTPError
	if errors.As(err, &he) {
		return he.StatusCode
	}
	return 0
}

// requestHasImage reports whether any message carries an image_url content
// part (multimodal input) — a fingerprint for attributing vision-path
// failures without storing the image itself.
func requestHasImage(messages []provider.Message) bool {
	for _, m := range messages {
		for _, p := range m.ContentParts {
			if p.Type == "image_url" {
				return true
			}
		}
	}
	return false
}

// TruncateRunes caps a string to n runes, marking the cut with an ellipsis.
// Exported so the gateway sweeps' notification bodies share it instead of
// carrying private copies.
func TruncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// HookRegistry returns the agent's hook registry for external hook registration.
func (a *Agent) HookRegistry() *HookRegistry {
	return a.hooks
}

// Registry returns the agent's tool registry. Used by plugin wiring to
// register plugin-provided tools (RegisterPluginTools) onto the agent —
// the same role HookRegistry plays for hook plugins.
func (a *Agent) Registry() *tools.Registry {
	return a.registry
}

// WireGoals turns the /goal feature on for this Agent. Side effects:
//
//   - Stash the store on the agent.
//   - Register the AfterModelCall token-accounting hook (folds
//     Response.Usage into the active goal, flips budget_limited on
//     exhaust).
//   - Register the model-callable update_goal tool.
//   - Register a PostTurn hook that, when allowed, fires the next
//     continuation synchronously.
//
// Must be called after SetOwnerUserID so the registered tool and
// hook carry the right owner. Called by manager.buildAgent when a
// data store is available; nil store turns the feature off cleanly.
func (a *Agent) WireGoals(st goal.Store) {
	if st == nil {
		return
	}
	a.goalStore = st

	if hook := NewTokenAccountingHook(st, a.messageBus, a.name); hook != nil {
		a.hooks.Register(AfterModelCall, hook)
	}
	tools.RegisterGoalTools(a.registry, st, a.name)

	// Trigger continuation only at turn boundaries (PostTurn), not
	// mid-turn from AfterToolCall. AfterToolCall publishing
	// optimistically while a turn is still running opens a window
	// where the next continuation lands in bus.Inbound before a
	// concurrent /goal pause can; PostTurn closes that window.
	//
	// PostTurn fires for every source — we accept user (a real reply
	// or a /goal resume) and goal_context (chain the loop). Other
	// sources (cron, heartbeat, sub-agent) must NOT auto-continue or
	// we'd loop. The budget_limit wrap-up arrives as goal_context too,
	// but TryFireContinuation re-reads the goal status and bails on
	// non-Active goals, so a wrap-up turn doesn't cause a chain.
	a.hooks.Register(PostTurn, a.goalTriggerHook(allowedContinuationSources))
}

// allowedContinuationSources is the whitelist of bus sources that
// may auto-fire the next continuation from a PostTurn hook. User
// turns start / resume the loop; goal_context turns chain it.
var allowedContinuationSources = map[string]bool{
	bus.SourceUser:        true,
	bus.SourceGoalContext: true,
}

// goalTriggerHook builds a HookFunc that fires the next continuation
// for the in-flight session, when all gates pass.
func (a *Agent) goalTriggerHook(allowed map[string]bool) HookFunc {
	return func(ctx context.Context, hc *HookContext) {
		if !allowed[hc.Source] {
			return
		}
		if hc.IsPlanMode {
			return
		}
		if hc.GoalSessionKey == "" {
			return
		}
		if a.goalStore == nil {
			return
		}
		goal.TryFireContinuation(ctx, a.goalStore, a.messageBus, a.name, hc.GoalSessionKey)
	}
}

// sessionHasActiveGoal reports whether the session this inbound is
// for has a goal in Active state. Used as a hard precedence rule
// over auto-plan-mode: an active goal is an autonomous loop; plan-mode
// is a "wait for human approval" gate. The two cannot coexist on the
// same turn without breaking the goal's autonomy guarantee.
//
// Best-effort: a store error or missing session returns false. One
// indexed read per inbound turn — cheap enough to skip caching.
func (a *Agent) sessionHasActiveGoal(ctx context.Context, msg bus.InboundMessage) bool {
	if a.goalStore == nil || a.sessions == nil {
		return false
	}
	sess := a.sessions.Get(sessionTriple(msg, msg.ProjectID))
	if sess == nil {
		return false
	}
	g, err := a.goalStore.GetGoalBySession(ctx, a.name, sess.SessionKey())
	if err != nil || g == nil {
		return false
	}
	return g.Status == goal.StatusActive
}

// buildUserMessage flattens an inbound message into the user-role
// provider.Message that lands in session history. Tags Origin so
// goal-context continuations get recognized by the compaction /
// WebChatHistory / FTS filters (which check Origin != OriginUser),
// and merges PhotoURL (legacy IM single) + PhotoURLs (web multi)
// into one ContentParts slice. Image-only sends skip a leading
// empty text part — some upstreams reject content-less wire messages.
// cronTriggerGuidance is injected as a system message when a scheduled
// task fires, so the model treats the inbound directive as a task to
// execute and deliver — not a fresh user request to acknowledge. Pairs
// with the OriginCron tag on the user message for traceability.
const cronTriggerGuidance = "Scheduled-task trigger: the user message below is a task directive you previously set for yourself via create_cron_job. Execute it now and deliver the corresponding notification or result to the user directly. Do not acknowledge, confirm, or echo the directive, and do not treat it as a newly-requested task."

// chatOnlyNoFakeTools is the anti-hallucination sentence both chat-only
// reminders carry. One const so the no-tools and recall-tools variants
// cannot drift.
const chatOnlyNoFakeTools = "Do not claim to have called — or be about to call — any tool, and never simulate tool output."

// chatOnlyReminder is appended (as the final system message, not
// persisted) on chat-only turns. Without it the model — whose system
// prompt still describes its tools and whose history may show real
// calls — narrates tool use it can no longer perform or fakes a call in
// plain text. Positioned last so recency keeps it salient; appended
// fresh each turn, it never disturbs the cached [system][history]
// prefix.
const chatOnlyReminder = "[Chat-only mode] Tools are not connected for this turn. Answer directly in text, reasoning over the conversation so far (past tool results in the history remain valid context). " + chatOnlyNoFakeTools + " If the user asks for something that needs a tool, say the chat is in conversation-only mode right now."

// paramTruthy reads a client-boolean flag from bus params, accepting the
// shapes JSON decoding can produce (bool, "true"/"1", non-zero numbers).
// Shared by every per-send flag reader so they all treat the same wire
// values the same way.
func paramTruthy(params map[string]any, key string) bool {
	v, ok := params[key]
	if !ok {
		return false
	}
	return paramValueTruthy(v)
}

// paramValueTruthy interprets a single param value as a boolean — the
// value-level half of paramTruthy, split out so popThinkingOff can ask
// "explicitly falsy?" rather than "present and truthy?".
func paramValueTruthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "true" || t == "1"
	case float64:
		return t != 0
	case int:
		return t != 0
	}
	return false
}

// popChatOnly lifts and REMOVES the per-send chatOnly flag from client
// params — pop, not peek, exactly like popLang: a recognized key must
// not leak into the LLM-facing "Client Parameters" blob (which tells
// the model to forward params to tools — the opposite of chat-only).
// The flag covers a brand-new chat's FIRST turn, before a session row
// exists to carry sessions.chat_only; afterwards the row is
// authoritative.
func popChatOnly(params map[string]any) bool {
	v := paramTruthy(params, "chatOnly")
	delete(params, "chatOnly")
	return v
}

// popThinkingOff lifts and REMOVES the per-send thinking toggle from
// client params — same pop discipline as popChatOnly, but inverted:
// thinking defaults ON (provider's own default), so only an explicit
// falsy value asks the turn to suppress model reasoning. A missing key
// or an explicit true both mean "leave the provider alone". The flag
// rides params (not the session row) so it works on a brand-new chat's
// first turn and needs no persistence — the composer re-decides per
// send.
func popThinkingOff(params map[string]any) bool {
	v, ok := params["thinking"]
	if !ok {
		return false
	}
	delete(params, "thinking")
	return !paramValueTruthy(v)
}

// chatOnlyRecallTools are the read-only retrieval tools that stay
// connected in pure-conversation mode. Everything else — action tools,
// plugins, MCP — is withheld so a brainstorming turn can't act, while
// explicit memory/KB lookups still work when the user asks for them.
var chatOnlyRecallTools = map[string]bool{
	"memory_search":            true,
	"memory_fetch":             true,
	"fetch_messages":           true,
	"knowledgebase_search":     true,
	"knowledgebase_search_raw": true,
}

// chatOnlyTools resolves a turn's tool defs. Normal turns get the full
// prompt-mode-filtered set. Pure-conversation mode (session chat_only
// flag, or the first-turn params fallback) keeps only the read-only
// recall tools above, in which case the caller appends a matching tail
// reminder. Prompt-mode filtering still applies first: a chatbot or
// customize agent that never exposed these built-ins still gets none.
// History replays verbatim; both major providers (z.ai
// anthropic-messages, DeepSeek responses) accept tool-trace history
// without a tools param (live probe 2026-09-17), so no history
// projection is needed.
func (a *Agent) chatOnlyTools(sess *session.Session, paramOn bool) (toolDefs []provider.Tool, chatOnly bool) {
	base := a.registry.DefinitionsForMode(builtinAllowForMode(a.promptMode))
	chatOnly = sess.ChatOnly() || paramOn
	if !chatOnly {
		return base, false
	}
	for _, def := range base {
		if chatOnlyRecallTools[def.Function.Name] {
			toolDefs = append(toolDefs, def)
		}
	}
	return toolDefs, true
}

// chatOnlyReminderFor picks the tail reminder matching the actual tool
// surface: recall tools present → a variant naming exactly those tools,
// none → the original no-tools text.
func chatOnlyReminderFor(toolDefs []provider.Tool) string {
	if len(toolDefs) == 0 {
		return chatOnlyReminder
	}
	names := make([]string, len(toolDefs))
	for i, def := range toolDefs {
		names[i] = def.Function.Name
	}
	return "[Chat-only mode] Only these read-only recall tools are connected this turn: " + strings.Join(names, ", ") + ". Use them when the user asks to look something up in memory or the knowledge base. No other tools are available. " + chatOnlyNoFakeTools + " Answer everything else directly in text, reasoning over the conversation so far (past tool results in the history remain valid context)."
}

// sessionStartTime returns the timestamp of the session's first persisted
// message — used as the stable time anchor for BuildSystemPromptAs so the
// system prompt renders byte-identically across turns (prefix cache). Falls
// back to time.Now() before the first message is stored.
func sessionStartTime(sess *session.Session) time.Time {
	if hist := sess.GetMessages(); len(hist) > 0 && hist[0].Timestamp != 0 {
		return time.UnixMilli(hist[0].Timestamp)
	}
	return time.Now()
}

// sessionMemSnapshot takes the C3 session-start snapshot of the chatter's
// MEMORY.md / USER.md (拍板 2026-12-31) so the system prompt renders from
// it instead of the live store. Shared by HandleMessage and
// HandleMessageStream — one implementation, same contract. USER.md goes
// through the prompt's own reader (loadFileForUser), so the snapshot bytes
// equal what a live render would have shown.
// memoryFileReader is the single live view behind both the session-start
// snapshot and the C3 freshness diff, so they cannot choose different file
// readers or whitespace semantics.
func (a *Agent) memoryFileReader(chatterUID string, chatterMem *Memory) func(string) string {
	return func(name string) string {
		if name == "USER.md" {
			return a.ctxBuilder.loadFileForUser(name, chatterUID)
		}
		return chatterMem.LoadMemory()
	}
}

func (a *Agent) sessionMemSnapshot(sess *session.Session, chatterUID string, chatterMem *Memory) map[string]string {
	return sess.MemorySnapshot(chatterUID, func() map[string]string {
		read := a.memoryFileReader(chatterUID, chatterMem)
		return map[string]string{
			"MEMORY.md": read("MEMORY.md"),
			"USER.md":   read("USER.md"),
		}
	})
}

func buildUserMessage(msg bus.InboundMessage, modelID string) provider.Message {
	origin := provider.OriginUser
	switch msg.Source {
	case bus.SourceGoalContext:
		origin = provider.OriginGoalContext
	case bus.SourceCron:
		origin = provider.OriginCron
	}
	// IM DMs are not prefixed with `[SenderName]:` — there's only one
	// chatter per DM, the sender is already surfaced as a per-turn
	// system block when needed (see renderSender for the group case),
	// and putting an English-name bracket in front of every line biases
	// the model away from the language preferences set in SOUL.md
	// ("默认中文" loses to N copies of "[idoubicc]:" surrounding it).
	// Web has always been bare; this brings IM DMs in line.
	// Group fan-out still needs in-content tags so the model can tell
	// speakers apart across turns — routing.go pre-prefixes group
	// messages before queueing, so msg.Text already carries `[A]: …`
	// when PeerKind=="group". We pass it through unchanged.
	userText := msg.Text
	userMsg := provider.Message{
		Role:      "user",
		Content:   userText,
		Origin:    origin,
		Metadata:  senderMetadata(msg),
		Timestamp: time.Now().UnixMilli(),
	}
	// System replays (the failure sweep) carry a failureRetry marker so the
	// sweep counts attempts from metadata instead of parsing the turn's
	// text; every producer of a user turn goes through here, so the stamp
	// can't be missed by an uncovered path.
	if msg.Source == bus.SourceFailureRetry {
		if userMsg.Metadata == nil {
			userMsg.Metadata = map[string]any{}
		}
		userMsg.Metadata["failureRetry"] = true
	}
	// Prefer materialized local paths (no base64 truncation when the LLM
	// later routes a path through the vision tool); fall back to raw URLs
	// if persistence was skipped (older path / cloud store not wired).
	imageRefs := msg.ImagePaths
	if len(imageRefs) == 0 {
		imageRefs = msg.PhotoURLs
		if msg.PhotoURL != "" {
			imageRefs = append([]string{msg.PhotoURL}, imageRefs...)
		}
	}
	if len(imageRefs) == 0 {
		return userMsg
	}
	if meta, ok := config.LookupModelMeta(modelID); ok && meta.SupportsVision() {
		// Multimodal primary model: inline image_url parts, built from the
		// local files by us (complete bytes — the LLM never copies base64,
		// so no truncation). Raw http(s)/data refs pass through verbatim.
		var parts []provider.ContentPart
		if userText != "" {
			parts = append(parts, provider.ContentPart{Type: "text", Text: userText})
		}
		for _, ref := range imageRefs {
			url := ref
			if !looksLikeURL(ref) {
				du, err := tools.ReadImageAsDataURL(ref)
				if err != nil {
					slog.Warn("buildUserMessage: skip unreadable image", "path", ref, "error", err)
					continue
				}
				url = du
			}
			parts = append(parts, provider.ContentPart{
				Type: "image_url", ImageURL: &provider.ImageURL{URL: url, Detail: "auto"},
			})
		}
		if len(parts) == 0 {
			return userMsg
		}
		// The model sees the image bytes inline but not where they live on
		// disk; acting on the file later in the turn (vision fallback, note
		// attachments, file tools) needs the path — surface local paths the
		// same way the text-only branch does, minus the vision-lecture.
		if locals := localImagePaths(imageRefs); len(locals) > 0 {
			hint := buildImagePathHint(locals)
			if parts[0].Type == "text" && parts[0].Text != "" {
				parts[0].Text += "\n\n" + hint
			} else {
				parts = append([]provider.ContentPart{{Type: "text", Text: hint}}, parts...)
			}
		}
		userMsg.Content = ""
		userMsg.ContentParts = parts
	} else {
		// Text-only primary model: embed image refs as text so the agent
		// can pass them to the `vision` tool. No image_url block → the
		// model's endpoint won't 400 on an unsupported content type, and
		// the agent isn't tempted to truncate base64 into a tool arg.
		hint := buildImageRefHint(imageRefs)
		if userText == "" {
			userMsg.Content = hint
		} else {
			userMsg.Content = userText + "\n\n" + hint
		}
	}
	return userMsg
}

// localImagePaths filters refs down to materialized local files — URL/data
// refs have no on-disk path to surface.
func localImagePaths(refs []string) []string {
	var out []string
	for _, r := range refs {
		if !looksLikeURL(r) {
			out = append(out, r)
		}
	}
	return out
}

// buildImagePathHint is the multimodal counterpart of buildImageRefHint: the
// model already sees the image inline, but acting on the file later in the
// turn (vision fallback, note attachments, file tools) needs its path.
func buildImagePathHint(refs []string) string {
	if len(refs) == 1 {
		return fmt.Sprintf("（图片已保存到本地：%s。需要对该文件操作（如存入笔记附件）时使用此路径。）", refs[0])
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "（图片已保存到本地，共 %d 张；需要文件操作（如存入笔记附件）时使用以下路径：\n", len(refs))
	for _, r := range refs {
		fmt.Fprintf(&sb, "- %s\n", r)
	}
	sb.WriteString("）")
	return sb.String()
}

// buildImageRefHint renders the text-only-model fallback notice that lists
// materialized image paths for the agent to feed into the vision tool.
func buildImageRefHint(refs []string) string {
	var sb strings.Builder
	if len(refs) == 1 {
		sb.WriteString("用户上传了一张图片，但你（当前主模型）无法直接查看图片。如需识别图片内容，请调用 vision 工具，image 参数使用下面的路径：\n")
	} else {
		fmt.Fprintf(&sb, "用户上传了 %d 张图片，但你（当前主模型）无法直接查看图片。如需识别图片内容，请调用 vision 工具，image 参数依次使用下面的路径：\n", len(refs))
	}
	for _, r := range refs {
		fmt.Fprintf(&sb, "- %s\n", r)
	}
	return sb.String()
}

func looksLikeURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "data:")
}

// persistInboundImages downloads each inbound image (data: URL decoded,
// http(s) downloaded) into the session's uploads/ dir and records the local
// paths on msg.ImagePaths. Doing this at ingest — not in buildUserMessage —
// means the vision tool and the non-multimodal text-routing both get real
// file paths the LLM can pass without truncating base64, and multimodal
// models get image_url blocks built by us from complete bytes. Local-FS
// only for now (cloud workspaceStore wiring is a follow-up); on failure it
// silently leaves ImagePaths empty so buildUserMessage falls back to URLs.
func (a *Agent) persistInboundImages(msg *bus.InboundMessage) {
	urls := msg.PhotoURLs
	if msg.PhotoURL != "" {
		urls = append([]string{msg.PhotoURL}, urls...)
	}
	if len(urls) == 0 {
		return
	}
	home, err := config.HomeDir()
	if err != nil || home == "" {
		return
	}
	// Resolve the session_key (s-...) so uploads land in sessions/<sessionKey>/,
	// matching the workspace scope bindSession set — a /new doesn't carry
	// the previous session's uploads. sessionForTurn is idempotent on the
	// triple and honors an explicit SessionKey (a pinned replay's uploads
	// must land in the replayed session), so the later resolution in
	// HandleMessage reuses this same session.
	sess := a.sessionForTurn(*msg)
	dir := filepath.Join(home, "workspaces", a.name, inboundScopeDir(msg.ProjectID, sess.SessionKey()), "uploads")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		slog.Warn("persistInboundImages: mkdir", "dir", dir, "error", err)
		return
	}
	var paths []string
	for i, u := range urls {
		data, ext, err := fetchImageBytes(u)
		if err != nil {
			slog.Warn("persistInboundImages: fetch", "url", u, "error", err)
			continue
		}
		full := filepath.Join(dir, fmt.Sprintf("%d_%d%s", time.Now().UnixMilli(), i, ext))
		if err := os.WriteFile(full, data, 0o644); err != nil {
			slog.Warn("persistInboundImages: write", "path", full, "error", err)
			continue
		}
		paths = append(paths, full)
	}
	if len(paths) > 0 {
		msg.ImagePaths = paths
	}
}

// inboundScopeDir is the workspace sub-directory matching the turn's scope:
// projects/<pid> when project-scoped, else sessions/<sessionKey>. The
// session branch uses the session_key (s-...), NOT the channel chat_id,
// so a /new (fresh session_key) starts an empty uploads set too.
func inboundScopeDir(projectID, sessionKey string) string {
	if projectID != "" {
		return filepath.Join("projects", projectID)
	}
	return filepath.Join("sessions", sessionKey)
}

// fetchImageBytes resolves an image reference to bytes + extension. Accepts
// data: URLs (base64-decoded), http(s) URLs (downloaded via the shared
// downloadMediaURL helper), and file:// local paths staged by channel
// adapters — e.g. the telegram photo downloader — so bot-token-bearing
// upstream URLs never leave the adapter. ext includes the leading dot.
func fetchImageBytes(ref string) ([]byte, string, error) {
	if strings.HasPrefix(ref, "data:") {
		return decodeDataURL(ref)
	}
	if strings.HasPrefix(ref, "file://") {
		b, err := os.ReadFile(strings.TrimPrefix(ref, "file://"))
		if err != nil {
			return nil, "", err
		}
		return b, extFromMIME(http.DetectContentType(b)), nil
	}
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		b, err := downloadMediaURL(ref)
		if err != nil {
			return nil, "", err
		}
		return b, extFromMIME(http.DetectContentType(b)), nil
	}
	return nil, "", fmt.Errorf("unsupported image ref: %s", ref)
}

// decodeDataURL and extFromMIME are shared with the inbound-attachment
// path — see attachments.go. fetchImageBytes reuses them.

// RegisterWebSearchChain exposes the web_search tool to this agent using a
// provider chain (primary + fallbacks). Pass nil to skip — the tool won't
// appear in the agent's tool list, so the model can't try to call it.
func (a *Agent) RegisterWebSearchChain(chain *toolproviders.Chain) {
	tools.RegisterWebSearchChain(a.registry, chain)
}

// RegisterImageGenChain exposes the image_gen tool to this agent.
func (a *Agent) RegisterImageGenChain(chain *toolproviders.Chain) {
	tools.RegisterImageGenChain(a.registry, chain)
}

// RegisterWebFetchChain swaps the agent's web_fetch backend for a
// provider chain (e.g. direct → jina → firecrawl). Pass nil to keep the
// legacy direct-only fetcher already wired during agent construction.
func (a *Agent) RegisterWebFetchChain(chain *toolproviders.Chain) {
	tools.RegisterWebFetchChain(a.registry, chain)
}

// RegisterTTSChain exposes the tts tool to this agent.
func (a *Agent) RegisterTTSChain(chain *toolproviders.Chain) {
	tools.RegisterTTSChain(a.registry, chain)
}

// RegisterVisionChain exposes the vision (image understanding) tool to this
// agent, as a multimodal fallback for primary models that can't see images.
func (a *Agent) RegisterVisionChain(chain *toolproviders.Chain) {
	tools.RegisterVisionChain(a.registry, chain)
}

// Sessions returns the session manager for this agent.
func (a *Agent) Sessions() *session.Manager {
	return a.sessions
}

// turnMarkerKinds maps a runtime turn-boundary origin to the history
// entry kind the web UI renders (a centered notice pill). One table so a
// new marker type is a one-line addition here — no second switch to find.
var turnMarkerKinds = map[string]string{
	provider.OriginTurnAbort: "turn_aborted_notice",
	provider.OriginTurnError: "turn_error_notice",
}

// WebChatHistory returns chat history for a specific session — the
// name is historical; it now serves any channel because the dashboard
// surfaces all-channel chats in the sidebar.
//
// Reads from the append-only session_messages archive (via
// Session.ArchivedMessages) instead of the in-memory working set, so
// post-compaction sessions show the original conversation rather than a
// summary + last 20 turns. Falls back to the working set when no
// archive is available (file-backed mode or pre-archive sessions).
//
// sessionId may be either a canonical session_key (what
// ListWebSessions returns) or a legacy web chat_id from older URLs;
// ResolveSessionKey untangles them.

// WebChatHistory returns one paginated slice of the session's archived
// messages for the web chat panel. beforeSeq > 0 returns messages with
// seq strictly less than it (older); beforeSeq <= 0 returns the most
// recent page. The page is sliced from the raw archived messages BEFORE
// the role/origin filter runs, so the seq cursor stays continuous even
// though filtered-out rows (goal_context, empty assistant) don't appear
// in the returned history. earliestSeq is the oldest seq in this page
// (0 if empty) — the client feeds it back as the next `before`. hasMore
// is true when older messages remain beyond this page.
func (a *Agent) WebChatHistory(sessionId string, beforeSeq, limit int) ([]map[string]any, int, bool) {
	if sessionId == "" {
		sessionId = "web-ui"
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	resolved := a.sessions.ResolveSessionKey(sessionId)
	sess := a.sessions.GetByKey(resolved)
	all := sess.ArchivedMessages() // ascending by seq
	// Window to messages strictly older than beforeSeq (most-recent page
	// when beforeSeq <= 0).
	end := len(all)
	if beforeSeq > 0 {
		for i, m := range all {
			if m.Seq >= beforeSeq {
				end = i
				break
			}
		}
	}
	window := all[:end]
	hasMore := false
	start := 0
	if len(window) > limit {
		start = len(window) - limit
		hasMore = true
	}
	page := window[start:]
	earliestSeq := 0
	if len(page) > 0 {
		earliestSeq = page[0].Seq
	}
	// A forked session prefixes its parent's archived [0..forkSeq] as a
	// read-only snapshot. The prefix lives outside B's own seq namespace,
	// so shift it to negative seqs (-(forkSeq+1)..-1) — keeps the merged
	// list totally ordered and lets the UI tell inherited turns (seq<0,
	// no fork affordance) from B's own (seq>=0). The prefix is never
	// paginated: it's a fixed snapshot shown in full, while B's own
	// archive pages normally.
	renderedPage := page
	if prefix := sess.ParentPrefixMessages(); len(prefix) > 0 {
		offset := -(sess.ParentForkSeq() + 1)
		shifted := make([]provider.Message, len(prefix))
		for i, m := range prefix {
			m.Seq = offset + i
			shifted[i] = m
		}
		renderedPage = append(shifted, page...)
	}
	var history []map[string]any
	for _, m := range renderedPage {
		// Turn boundary markers (crash-heal / stop / LLM failure) are
		// runtime-injected but user-visible: render as a notice entry, not
		// a user bubble, and intercept them BEFORE the Origin filter below.
		// The failure notice is the only durable copy of a failed turn's
		// cause — the live SSE error event is gone on refresh.
		if kind, ok := turnMarkerKinds[m.Origin]; ok {
			entry := map[string]any{
				"role":      "user",
				"kind":      kind,
				"content":   m.TextContent(),
				"timestamp": m.Timestamp,
			}
			if cat, ok := m.Metadata["turnError"].(string); ok && cat != "" {
				entry["category"] = cat
			}
			history = append(history, entry)
			continue
		}
		// Hide runtime-injected messages (currently only goal_context
		// continuations). They live in the session for the LLM's
		// benefit; surfacing them to the user would expose audit
		// scaffolding the user never typed. Matches Codex's slash-only
		// /goal UX — the audit prompt is internal-only.
		if m.Origin != provider.OriginUser {
			continue
		}
		switch m.Role {
		case "user":
			// Multimodal user turns store text inside ContentParts and
			// leave Content empty (see HandleMessageStream's image
			// attachment path). Surface both shapes here:
			//   - text (Content fallback to joined text parts)
			//   - imageUrls (image_url parts) so the chat UI can render
			//     image thumbnails on bubbles loaded from history, not
			//     just on the live in-flight bubble.
			text := m.TextContent()
			var imageURLs []string
			for _, p := range m.ContentParts {
				if p.Type == "image_url" && p.ImageURL != nil && p.ImageURL.URL != "" {
					imageURLs = append(imageURLs, p.ImageURL.URL)
				}
			}
			// IM-routed turns store an "\[idoubi\]: hello" prefix on
			// Content so the LLM can attribute the line in group chats
			// when the system prompt rolls off. The web panel renders
			// the nickname separately from `senderName` metadata, so
			// strip the prefix from `text` here to keep the bubble body
			// clean. Cover both the escaped (post-fix) and unescaped
			// (legacy session rows) shapes.
			senderName, _ := m.Metadata["senderName"].(string)
			if senderName != "" {
				text = stripSenderPrefix(text, senderName)
			}
			if text == "" && len(imageURLs) == 0 {
				continue
			}
			entry := map[string]any{"role": "user", "content": text, "timestamp": m.Timestamp, "seq": m.Seq}
			if len(imageURLs) > 0 {
				entry["imageUrls"] = imageURLs
			}
			if senderName != "" {
				entry["senderName"] = senderName
				if v, ok := m.Metadata["senderAvatarUrl"].(string); ok && v != "" {
					entry["senderAvatarUrl"] = v
				}
				if v, ok := m.Metadata["senderId"].(string); ok && v != "" {
					entry["senderId"] = v
				}
				if v, ok := m.Metadata["senderChannel"].(string); ok && v != "" {
					entry["senderChannel"] = v
				}
			}
			history = append(history, entry)
		case "assistant":
			// 压缩提示单独渲染成 notice entry（前端识别
			// entry.kind="compaction_notice"）。必须放在常规 assistant
			// 处理之前，避免 notice 文案被当成正常回复。
			if _, ok := m.Metadata["compactionNotice"]; ok {
				meta, _ := m.Metadata["compactionNotice"].(map[string]any)
				entry := map[string]any{
					"role":      "assistant",
					"kind":      "compaction_notice",
					"content":   m.Content,
					"timestamp": m.Timestamp,
				}
				for k, v := range meta {
					entry[k] = v // before / after / retained_turns
				}
				history = append(history, entry)
				continue
			}
			entry := map[string]any{"role": "assistant", "timestamp": m.Timestamp, "seq": m.Seq}
			if m.Content != "" {
				entry["content"] = m.Content
			}
			if len(m.ToolCalls) > 0 {
				var calls []map[string]string
				for _, tc := range m.ToolCalls {
					calls = append(calls, map[string]string{
						"id":        tc.ID,
						"name":      tc.Function.Name,
						"arguments": tc.Function.Arguments,
					})
				}
				entry["toolCalls"] = calls
			}
			// Surface persisted assistant-side metadata so the UI can
			// re-render iteration-cap badges, etc. on history reload —
			// without this, the badge only ever showed on the live turn.
			if len(m.Metadata) > 0 {
				entry["metadata"] = m.Metadata
			}
			// Skip empty assistant messages (no content, no tool calls)
			if m.Content == "" && len(m.ToolCalls) == 0 {
				continue
			}
			history = append(history, entry)
		case "tool":
			entry := map[string]any{
				"role":       "tool",
				"content":    m.Content,
				"name":       m.Name,
				"toolCallId": m.ToolCallID,
				"timestamp":  m.Timestamp,
				"seq":        m.Seq,
			}
			if len(m.Metadata) > 0 {
				entry["metadata"] = m.Metadata
			}
			history = append(history, entry)
		}
	}
	return history, earliestSeq, hasMore
}

// WebChatSessions returns a list of web chat sessions with metadata.
func (a *Agent) WebChatSessions() []session.WebSession {
	return a.sessions.ListWebSessions()
}

// DeleteWebChatSession removes a chat session (any channel) by the URL
// token — accepts either session_key or legacy web chat_id.
func (a *Agent) DeleteWebChatSession(ctx context.Context, sessionId string) error {
	// Capture the project before the row is gone, so the shared card's
	// index row for this chat can be reconciled away right after.
	key := a.sessions.ResolveSessionKey(sessionId)
	pid := ""
	if key != "" {
		pid = a.sessions.LookupSessionProject(key)
	}
	if err := a.sessions.DeleteSessionByID(sessionId); err != nil {
		return err
	}
	// Purge the chat's own scope: release the sandbox first so it can't
	// write back mid-purge, then drop the workspace subtree. Both are
	// best-effort — the row is already gone, so a failure only leaves the
	// pre-fix orphan state. Project-root shared files and other chats'
	// subtrees are untouched.
	if key != "" {
		a.releaseSandbox("DeleteWebChatSession", pid, key)
		if a.workspaceStore != nil {
			// The purge runs to completion once the row is gone: the
			// request context may already be canceled by the time a large
			// S3 scope finishes deleting.
			if err := a.workspaceStore.DeleteScope(context.WithoutCancel(ctx), a.name, pid, key); err != nil {
				slog.Warn("DeleteWebChatSession: workspace purge failed",
					"agent", a.name, "session", key, "error", err)
			}
		}
	}
	a.reconcileProjectCardFor(pid)
	return nil
}

// releaseSandbox tears down any live sandbox bound to this chat.
// Best-effort: a release failure is logged, never fatal — the caller has
// its own cleanup to finish.
func (a *Agent) releaseSandbox(op, pid, key string) {
	if a.sandboxPool == nil {
		return
	}
	if err := a.sandboxPool.Release(a.name, pid, key); err != nil {
		slog.Warn(op+": sandbox release failed",
			"agent", a.name, "session", key, "error", err)
	}
}

// RenameWebChatSession sets a custom title for a chat session (any
// channel) by the URL token.
func (a *Agent) RenameWebChatSession(sessionId, title string) error {
	key := a.sessions.ResolveSessionKey(sessionId)
	pid := ""
	if key != "" {
		pid = a.sessions.LookupSessionProject(key)
	}
	if err := a.sessions.RenameSessionByID(sessionId, title); err != nil {
		return err
	}
	// Converge the card row's label to the new title immediately (the
	// hourly sweep would catch it too; this keeps it instant).
	a.reconcileProjectCardFor(pid)
	return nil
}

// SetWebChatSessionChatOnly flips a chat's pure-conversation mode
// (drives the web input toggle). When on, turns in that session send no
// tools to the LLM; history replays verbatim (providers accept
// tool-trace history without a tools param).
func (a *Agent) SetWebChatSessionChatOnly(sessionId string, on bool) error {
	return a.sessions.SetChatOnlyByID(sessionId, on)
}

// SetWebChatSessionPinned flips a chat's sidebar keep-at-top flag.
func (a *Agent) SetWebChatSessionPinned(sessionId string, on bool) error {
	return a.sessions.SetPinnedByID(sessionId, on)
}

// MoveWebChatSession reassigns a chat to a different project (or
// detaches it when projectID is "") and migrates its workspace files
// from the old scope to the new one. Drives the sidebar drag-and-drop
// affordance.
//
// Order matters:
//  1. Resolve the URL token to the canonical session_key.
//  2. Read the current project_id so we know the source workspace
//     scope (loose chat = sessions/<sid>/, project chat =
//     projects/<oldPid>/<sid>/).
//  3. Release any live sandbox bound to this chat — leaving it up
//     would keep the old bind-mount referenced and the new mount
//     wouldn't take effect until eviction. Released proactively so
//     the next turn cold-starts at the new path.
//  4. Move workspace files (no-op when the source dir is empty).
//  5. Flip sessions.project_id in the store and drop the in-memory
//     Session cache so the next Get re-reads the row.
//
// Steps 4 and 5 are not atomic: a crash between them leaves the row
// pointing at the new project but files at the old path (or vice
// versa). The pending follow-up move is idempotent — re-running this
// method finishes the migration cleanly.
func (a *Agent) MoveWebChatSession(ctx context.Context, sessionId, projectID string) error {
	key := a.sessions.ResolveSessionKey(sessionId)
	if key == "" {
		return fmt.Errorf("session not found: %s", sessionId)
	}
	oldProject := a.sessions.LookupSessionProject(key)
	if oldProject == projectID {
		return nil
	}
	a.releaseSandbox("MoveWebChatSession", oldProject, key)
	if a.workspaceStore != nil {
		if err := a.workspaceStore.Move(ctx, a.name, oldProject, key, projectID, key); err != nil {
			return fmt.Errorf("workspace move: %w", err)
		}
	}
	if err := a.sessions.MoveSessionByID(sessionId, projectID); err != nil {
		return err
	}
	// The shared card's index section is per-project: the old project's
	// row must go and the new project's card must learn about this chat.
	// The hourly sweep converges these too; reconciling both ends now
	// keeps drag-and-drop looking atomic.
	a.reconcileProjectCardFor(oldProject)
	a.reconcileProjectCardFor(projectID)
	return nil
}

// ForkSession creates a new chat session B forked from sourceSessionKey
// at forkSeq — B inherits the parent's session_messages archive
// [0..forkSeq] as a read-only prefix (merged into LLM context + history
// at read time, never copied) and copies the parent's project_id so the
// fork clusters beside its parent in the sidebar. B is a fresh web chat
// (chatID == its own session_key) so it resolves independently of A.
//
// Returns B's session_key; the frontend switches to it.
func (a *Agent) ForkSession(sourceSessionKey string, forkSeq int) (string, error) {
	key := a.sessions.ResolveSessionKey(sourceSessionKey)
	if key == "" {
		return "", fmt.Errorf("session not found: %s", sourceSessionKey)
	}
	projectID := a.sessions.LookupSessionProject(key)
	newKey := a.sessions.OpenForkSession("web", "", "", projectID, key, forkSeq)
	return newKey, nil
}

// Rewind sentinels, mapped to HTTP statuses by the setup handler.
var (
	ErrRewindNotFound        = errors.New("rewind: session not found")
	ErrRewindInvalidSeq      = errors.New("rewind: beforeSeq must be non-negative")
	ErrRewindHasForkChildren = errors.New("rewind: fork children depend on the rewound range")
	ErrRewindTurnInFlight    = session.ErrRewindTurnInFlight
	ErrRewindUnsupported     = session.ErrRewindUnsupported
	ErrRewindNotLiveUser     = session.ErrRewindNotLiveUser
)

// RewindWebChatSession drops the message at beforeSeq and everything
// after it from the session — the web "resend from here" flow. The
// archive rows are tombstoned (never deleted, so seq is never reused)
// and the LLM working set is rebuilt from the surviving prefix.
//
// Refuses when a turn is in flight (the turn's appends would race the
// cut) and when a fork child inherited a prefix reaching into the cut
// range (its read-only prefix would change underneath it). The summary
// watermark is lowered when it covered the dropped range so the next
// extraction doesn't skip past it.
// Returns the resolved session key and the number of archive rows cut.
func (a *Agent) RewindWebChatSession(sessionKey string, beforeSeq int) (string, int, error) {
	if beforeSeq < 0 {
		return "", 0, ErrRewindInvalidSeq
	}
	key := a.sessions.ResolveSessionKey(sessionKey)
	if !a.sessions.SessionExists(key) {
		return "", 0, ErrRewindNotFound
	}
	sess := a.sessions.GetByKey(key)
	if sess == nil {
		return "", 0, ErrRewindNotFound
	}
	ctx := context.Background()
	// Fork check first: reject before any mutation lands.
	if a.dataStore != nil {
		hasChild, err := a.dataStore.ForkChildAtOrAfter(ctx, a.agentID, key, beforeSeq)
		if err != nil {
			return "", 0, err
		}
		if hasChild {
			return "", 0, ErrRewindHasForkChildren
		}
	}
	removed, err := sess.RewindTo(beforeSeq)
	if err != nil {
		return "", 0, err
	}
	if a.dataStore != nil {
		if rec, err := a.dataStore.GetSession(ctx, a.agentID, key); err == nil && rec != nil && rec.LastSummarizedSeq >= beforeSeq {
			if err := a.dataStore.SetSessionLastSummarizedSeq(ctx, a.agentID, key, max(beforeSeq-1, 0)); err != nil {
				slog.Warn("rewind: lower summary watermark", "agent", a.name, "session", key, "error", err)
			}
		}
	}
	return key, removed, nil
}

// Model returns the agent's model name.
func (a *Agent) Model() string {
	return a.model
}

// CostTracker returns the agent's cost tracker for usage/billing queries.
func (a *Agent) CostTracker() *costtracker.Tracker {
	return a.costTracker
}

// dumpLLMRequest appends the full LLM-bound payload to a dedicated file
// when FLUCTIO_DUMP_LLM is set. Default path is ~/.fluctio/logs/llm-dump.log
// (overridable via FLUCTIO_DUMP_LLM_FILE) — separate from gateway.log so
// the multi-thousand-line system prompt doesn't drown structured slog
// entries, and tail-able regardless of whether the gateway runs under air,
// daemon, or as a foreground process.
//
// Multi-line content is written as one block per turn (not per-line slog
// calls) so timestamps don't shred the system prompt.
func dumpLLMRequest(agentName, model string, messages []provider.Message, tools []provider.Tool) {
	if os.Getenv("FLUCTIO_DUMP_LLM") == "" {
		return
	}
	path := os.Getenv("FLUCTIO_DUMP_LLM_FILE")
	if path == "" {
		home := os.Getenv("FLUCTIO_HOME")
		if home == "" {
			if h, err := os.UserHomeDir(); err == nil {
				home = h + "/.fluctio"
			}
		}
		if home == "" {
			return
		}
		path = home + "/logs/llm-dump.log"
	}
	_ = os.MkdirAll(filepathDir(path), 0o755)

	var b strings.Builder
	fmt.Fprintf(&b, "\n=== LLM REQUEST  ts=%s  agent=%s  model=%s  messages=%d  tools=%d ===\n",
		time.Now().Format(time.RFC3339Nano), agentName, model, len(messages), len(tools))
	for i, m := range messages {
		fmt.Fprintf(&b, "--- msg[%d] role=%s ---\n", i, m.Role)
		// Prefer Content; fall back to ContentParts for multimodal turns
		// (image_url stubs keep logs readable instead of dumping data URLs).
		content := m.Content
		if content == "" && len(m.ContentParts) > 0 {
			var pb strings.Builder
			for _, p := range m.ContentParts {
				switch p.Type {
				case "text":
					pb.WriteString(p.Text)
				case "image_url":
					pb.WriteString("[image_url]")
				default:
					fmt.Fprintf(&pb, "[%s]", p.Type)
				}
				pb.WriteString("\n")
			}
			content = pb.String()
		}
		if content != "" {
			b.WriteString(content)
			if !strings.HasSuffix(content, "\n") {
				b.WriteString("\n")
			}
		}
		for _, tc := range m.ToolCalls {
			fmt.Fprintf(&b, "[tool_call name=%s args=%s]\n", tc.Function.Name, tc.Function.Arguments)
		}
	}
	if len(tools) > 0 {
		names := make([]string, 0, len(tools))
		for _, t := range tools {
			names = append(names, t.Function.Name)
		}
		fmt.Fprintf(&b, "--- tools (%d) ---\n%s\n", len(tools), strings.Join(names, ", "))
	}
	b.WriteString("=== END LLM REQUEST ===\n")

	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		// Fall back to stderr so the dump isn't silently lost.
		fmt.Fprint(os.Stderr, b.String())
		return
	}
	defer f.Close()
	_, _ = f.WriteString(b.String())
}

// filepathDir is a tiny inline helper to dodge importing path/filepath
// just for one Dir() call in this single function.
func filepathDir(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}
	return "."
}

// renderClientParams turns the per-request `params` blob the API
// caller submitted into a system message that nudges the LLM to
// honor those values when calling tools. Returns "" when params is
// empty so we don't add a noise message every turn.
//
// Why a system message and not a binding into tool args:
//
//	v1 trades determinism for simplicity. Apps don't know which
//	tools the agent has — they just send a flat key/value blob, and
//	the agent owner's system prompt tells the LLM what to do with
//	each known key. LLMs are reliable at copying JSON-shaped values
//	verbatim into tool calls (the failure mode is "ignored", not
//	"corrupted"); a stronger forcing layer is a v2 problem.
//
// Output shape: a `## Client Parameters` section with the JSON
// pretty-printed in a fenced block, plus a one-liner reminding the
// model these are constraints. The header + fence are deliberate —
// LLMs honor structured params framed as a separate document
// section much more reliably than as inline prose.
func renderClientParams(params map[string]any) string {
	if len(params) == 0 {
		return ""
	}
	blob, err := json.MarshalIndent(params, "", "  ")
	if err != nil {
		return ""
	}
	// Minimal by design — one fact, no behavioural prose. Earlier
	// versions tried to nudge the model with "treat as constraints" /
	// "don't shell out" / "look at the skills section" and each one
	// opened a new literal-misread surface (the model treated `model`
	// as a directive to call that API, refused outright "no skill
	// matches", or did `ls Skills/` looking for a directory). How to
	// pick a tool / skill is the agent's regular job, fully covered
	// by the system prompt's skills section and any per-agent SOUL.md.
	// The only thing the system has to say here is "here is the data
	// the client sent" — anything more is noise.
	return "## Client Parameters\n\n" +
		"The user's client app submitted these parameters alongside " +
		"the message. Forward them to whichever tool / skill you call.\n\n" +
		"```json\n" + string(blob) + "\n```"
}

// stripSenderPrefix removes the leading "\[name\]: " (or unescaped
// "[name]: ") attribution wrapper that the agent loop injects on
// IM-routed user turns. Used by the web history rendering so the
// nickname can be surfaced via dedicated metadata and the bubble body
// no longer double-shows "[idoubi]: hello" alongside an avatar header.
// Returns the original string when no prefix matches.
func stripSenderPrefix(text, senderName string) string {
	if senderName == "" {
		return text
	}
	for _, p := range []string{
		"\\[" + senderName + "\\]: ",
		"[" + senderName + "]: ",
	} {
		if strings.HasPrefix(text, p) {
			return text[len(p):]
		}
	}
	return text
}

// senderMetadata extracts UI-only sender identity off an inbound IM
// message (Discord/Telegram/Slack/...) and returns a metadata map ready
// to attach to the persisted user-role Message. The web chat panel
// reads these fields back via WebChatHistory to render an avatar +
// nickname header on each bubble. Returns nil for web chats and any
// other caller that doesn't populate SenderName so we don't bloat
// session_messages rows with empty maps.
//
// The map is deliberately not Marshal()-strict — provider serializers
// ignore Message.Metadata, so anything we put here stays out of the
// LLM payload. The nickname is still funneled to the LLM via the
// `\[nickname\]: ` prefix on Message.Content (set by callers).
func senderMetadata(msg bus.InboundMessage) map[string]any {
	if msg.SenderName == "" {
		return nil
	}
	md := map[string]any{
		"senderName":    msg.SenderName,
		"senderChannel": msg.Channel,
	}
	if msg.UserID != "" {
		md["senderId"] = msg.UserID
	}
	if msg.SenderAvatarURL != "" {
		md["senderAvatarUrl"] = msg.SenderAvatarURL
	}
	return md
}

// logSystemPromptFingerprint emits one structured line per turn that
// proves what the LLM was *actually* told about skills. The refresh
// log up the call stack only proves the loader produced N skills; this
// confirms they survived the BuildSystemPromptAs assembly into the
// system message we're about to ship. Used to chase the "group chat
// doesn't see skills" report — diff this line between a DM turn and a
// group turn for the same agent and the divergence point becomes
// obvious.
func (a *Agent) logSystemPromptFingerprint(channel, chatID, userID, prompt string) {
	skillCount := strings.Count(prompt, "<skill name=")
	hasFeishu := strings.Contains(prompt, "feedback-to-feishu")
	// Per-chatter file presence — sized so we can tell at a glance
	// whether the chatter's USER.md / MEMORY.md actually reached the
	// model this turn. Zero on either means the section was omitted
	// (no row, empty content, or chatterUID didn't resolve). Match
	// against the canonical section header text used in context.go;
	// keep this in sync with that file or the diagnostic goes dark.
	hasUserMD := strings.Contains(prompt, "<current_chatter_profile")
	hasMemorySection := strings.Contains(prompt, "<chatter_long_term_memory")
	hasSoul := strings.Contains(prompt, "# SOUL.md")
	hasIdentity := strings.Contains(prompt, "# IDENTITY.md")
	// "Remembering things across conversations" is the chatbot-mode
	// instruction block telling the LLM it CAN persist via write_file.
	// If chatbot mode is misconfigured / not applied, this string
	// won't be in the prompt and the model defaults to "I have no
	// memory" reflexive replies.
	hasPersistenceInstr := strings.Contains(prompt, "Remembering things across conversations")
	mode := a.promptMode
	if mode == "" {
		mode = config.PromptModeAgent
	}
	slog.Info("system prompt assembled",
		"agent", a.name, "channel", channel, "chat_id", chatID, "user", userID,
		"mode", mode,
		"bytes", len(prompt),
		"skill_blocks", skillCount,
		"has_user_md", hasUserMD,
		"has_memory", hasMemorySection,
		"has_soul", hasSoul,
		"has_identity", hasIdentity,
		"has_persistence_instr", hasPersistenceInstr,
		"has_feedback_to_feishu", hasFeishu)
}

// renderChatbotPersistenceReminder returns a terse imperative system
// message reminding the LLM that in chatbot mode it has write_file /
// edit_file available and MUST use them to persist chatter info.
//
// Why a per-turn reminder rather than relying on the big "Remembering
// things across conversations" block in the chatbotInfo prompt:
// Sonnet 4.x in chatbot mode (no other tools, simple persona) reverts
// to a strong training prior of "I am an AI without persistent
// memory" — observed lying to chatters with phrasings like
// "跨对话我没有记忆" even when the system prompt explicitly grants
// the capability. Putting a short, imperative reminder right before
// the user turn buys recency weight that outranks the training
// prior in practice.
//
// userMD / memoryMD are the CURRENT contents of those files (the same
// data that's already in the system prompt under <current_chatter_profile>
// / <chatter_long_term_memory>). We inline them again here for two
// reasons: 1) recency weight — they're now the very last system message
// before the user turn, so the model can't miss them; 2) Sonnet was
// observed reading the earlier system-prompt copies as schema docs
// rather than chatter facts and denying knowledge in fresh sessions
// even with "Name: 狗子" present. Double-rendering is wasted tokens
// but observably wins.
//
// Empty for non-chatbot modes (no tool surface mismatch there).
func renderChatbotPersistenceReminder(mode, displayName, userMD, memoryMD string) string {
	if mode != config.PromptModeChatbot {
		return ""
	}
	var sb strings.Builder

	// Identity reinforcement. Sonnet 4.x ignores "Your name is X" lines
	// in the middle of the system prompt and reverts to "I am Claude"
	// for "你是谁" / "who are you" questions. Putting the identity in
	// the per-turn reminder (last system message before the user turn)
	// + framing it as a violation-warning seems to be what's required
	// to override the training prior in practice.
	if displayName != "" {
		sb.WriteString("## Your identity (per-turn anchor)\n\n")
		sb.WriteString(fmt.Sprintf("In this runtime you ARE **%s**. When a chatter asks \"你是谁\" / \"who are you\", introduce yourself as **%s** — never \"Claude\" or \"AI 助手\" / \"AI assistant\". Saying \"我是 Claude\" / \"I am Claude\" is a role violation; do not do it. IDENTITY.md / SOUL.md below may add personality / role detail on top of this name, but the name itself is %s.\n\n", displayName, displayName, displayName))
	}

	sb.WriteString("## Chatter context (load-bearing — re-read every turn)\n\n")

	if strings.TrimSpace(userMD) != "" {
		sb.WriteString("These are facts about the person you're talking to RIGHT NOW (from USER.md you've persisted). Quote them verbatim when asked \"我是谁\" / \"你记得我吗\":\n\n")
		sb.WriteString("```\n")
		sb.WriteString(strings.TrimSpace(userMD))
		sb.WriteString("\n```\n\n")
	} else {
		sb.WriteString("USER.md is empty — you do not yet know who this chatter is. When they share their name / role / preferences, you MUST call write_file('USER.md', ...) in the SAME turn so the next conversation has them.\n\n")
	}

	if strings.TrimSpace(memoryMD) != "" {
		sb.WriteString("Long-term facts you've recorded about this chatter (from MEMORY.md):\n\n")
		sb.WriteString("```\n")
		sb.WriteString(strings.TrimSpace(memoryMD))
		sb.WriteString("\n```\n\n")
	}

	sb.WriteString("## Persistence rules\n\n")
	sb.WriteString("- You have `write_file` and `edit_file` in your tools — USE them whenever you learn something worth remembering.\n")
	sb.WriteString("- Identity (name, role, preferences, location, what to call them) → `write_file('USER.md', ...)` or `edit_file('USER.md', ...)`. ALWAYS USER.md. Never MEMORY.md for these.\n")
	sb.WriteString("- Recurring topics / decisions / project facts to hold across sessions → `MEMORY.md`.\n")
	sb.WriteString("- **If MEMORY.md already contains identity-shaped content** (e.g. \"关于<name>\" with name / role / preferences mixed in), that's a prior mistake — when the chatter shares an identity update, MIGRATE the identity bits out of MEMORY.md into USER.md (write USER.md with the consolidated profile, then edit_file MEMORY.md to remove the identity bullets that just moved). Don't perpetuate the wrong structure by tacking on more identity in MEMORY.md.\n")
	sb.WriteString("- NEVER say \"我记住了\" / \"I'll remember\" without actually calling the tool. The text is a lie; the tool call is the truth.\n")
	sb.WriteString("- NEVER say \"我没有跨对话记忆\" / \"I have no cross-session memory\" — that is FALSE; USER.md and MEMORY.md persist forever once you write them.\n")
	sb.WriteString("- When asked \"你记住我了吗\" / \"我是谁\", READ the USER.md block above this message. If it has content, the answer is yes — quote the name. If it's empty, the answer is \"not yet — tell me\" and then write whatever they say.")

	return sb.String()
}

// renderChannelHints emits per-turn protocol notes that the LLM can
// only honor if it knows about them. Today there's exactly one: IM
// channels with a single-message-per-bubble UI accept the
// channels.SplitMessageMarker token as "split this reply into multiple
// bubbles." The marker constant is colocated with the splitter in
// internal/channels/base.go so changing the wire token only touches
// one place; the actual split happens in the channels manager's
// dispatcher, uniformly across all IM adapters.
//
// `splitEnabled` is the per-agent toggle. When false (the default) we
// skip the hint so the LLM never learns the marker — and the dispatcher
// collapses any stray marker back to a newline. The two branches must
// stay in lockstep.
//
// Returns "" for non-IM channels (web, api) so they don't waste tokens
// on a hint the chatter wouldn't perceive — web renders one bubble per
// chat-message anyway.
func renderChannelHints(msg bus.InboundMessage, splitEnabled bool) string {
	if !splitEnabled || !isIMChannel(msg.Channel) {
		return ""
	}
	// Sample alone is enough — the LLM picks up the protocol from one
	// well-formed example without us listing every rule.
	return "## Reply Format\n\n" +
		"This channel renders one chat bubble per message. To split your " +
		"reply into separate bubbles, write `" + channels.SplitMessageMarker +
		"` on its own line between the parts. Each part is sent as a " +
		"distinct message in order.\n\n" +
		"Use this when a short, conversational, multi-beat reply reads more " +
		"naturally than one long block (e.g. \"好。\\n" + channels.SplitMessageMarker +
		"\\n第一条先到了。\\n" + channels.SplitMessageMarker + "\\n第二条在这。\"). " +
		"For a single coherent answer, just reply normally — no marker needed."
}

// isIMChannel returns true for channels with single-message-per-bubble
// UX where splitting one logical reply into multiple sequential
// messages reads naturally. Web/API channels render long replies in
// place — splitting there adds nothing.
func isIMChannel(channel string) bool {
	return channels.IsIMChannel(channel)
}

// renderSender emits a per-turn system block naming who the message
// came from on the originating IM channel. Used for GROUP messages so
// the LLM can attribute each turn to the right speaker.
//
// Skipped for DMs: there's only one chatter per DM, their identity is
// stable across the session and already captured in USER.md /
// per-chatter MEMORY. Repeating it as a per-turn English system block
// just adds language bias (SOUL.md's "默认中文" loses to N copies of
// "The latest user turn was sent by:…" surrounding it) without telling
// the LLM anything new. Web chats also don't get this block, so DM
// behavior now matches web.
//
// Returns "" for web chats and any other caller that doesn't populate
// SenderName, so we don't waste tokens.
func renderSender(msg bus.InboundMessage) string {
	if msg.SenderName == "" {
		return ""
	}
	if msg.PeerKind != "group" {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Current Sender\n\nThe latest user turn was sent by:\n")
	fmt.Fprintf(&b, "- channel: %s\n", msg.Channel)
	fmt.Fprintf(&b, "- username: %s\n", msg.SenderName)
	if msg.UserID != "" {
		fmt.Fprintf(&b, "- user_id: %s\n", msg.UserID)
	}
	if msg.PeerKind != "" {
		fmt.Fprintf(&b, "- peer_kind: %s\n", msg.PeerKind)
	}
	return b.String()
}

// isPlanMode reports whether the inbound message asked for plan-only
// output (no tool calls, just a numbered plan the user reviews before
// authorizing real work). Truthy values: bool true, string "true"/"1",
// any non-zero number. The frontend posts `params: {planMode: true}`.
func isPlanMode(params map[string]any) bool {
	return paramTruthy(params, "planMode")
}

// planModeNudge is the system message we prepend on plan-mode turns.
// Spells out the contract: tools are server-side disabled THIS turn so
// don't attempt them; they WILL be available on the next turn when the
// user says "go" — so reference tool names by name in the plan when a
// step needs one. Earlier drafts only said "tools are disabled" without
// the "but they exist for execution" half, and the model dutifully
// wrote plans that didn't reference any tools (including delegate_task,
// which is exactly the tool we wrote to make these plans work). The
// model also gets a tool catalog injected as a separate system message
// so it has the full surface to reference, not just whatever it
// remembers from the global system prompt.
func planModeNudge() string {
	return "# PLAN MODE — output a plan only\n\n" +
		"The user has switched on plan mode for this message. They want " +
		"to see what you intend to do BEFORE any real work happens.\n\n" +
		"Tools are DISABLED for this response only — do not attempt to call " +
		"any tool, it will fail. They WILL be available on the next turn " +
		"when the user replies (the available set is listed in the tool " +
		"catalog system message). Reference tool names by name in the " +
		"plan so the execution turn knows what you intend to invoke at " +
		"each step.\n\n" +
		"For multi-chunk fan-out work (find N leads in K categories, " +
		"summarize each of M docs, draft P emails, etc.) explicitly plan " +
		"to use `delegate_task` and write out the per-call task scope. " +
		"That's the only way the execution turn stays inside its " +
		"iteration budget; trying to do all of it directly will burn the " +
		"cap on exploration and never reach synthesis.\n\n" +
		"Your VERY FIRST execution action (next turn) should be " +
		"`write_file('todo.md', <plan as - [ ] items>)` so the user sees " +
		"a live progress panel as you work. Mention this in the plan as " +
		"an explicit Step 0 (or fold it into Step 1) — the UI requires " +
		"the file to render anything.\n\n" +
		"Output a numbered plan with 3-7 steps. Each step is one or two " +
		"sentences describing the action plus the tool you'll use, e.g. " +
		"\"Step 3: Use `delegate_task` to find 10 solo insurance agents in " +
		"the US Sun Belt — owner-operated, mobile-phone preferred. " +
		"Expected output: a markdown table.\". Group related micro-" +
		"actions into a single step — a plan is a roadmap, not a " +
		"transcript.\n\n" +
		"End with exactly one line: \"Reply with 'go' to execute, or " +
		"tell me what to change.\"\n\n" +
		"Do not start the work. Do not apologize for needing a plan. " +
		"Just the plan."
}

// buildToolCatalogForPlan builds a compact "what tools are available
// for the execution turn" reference, injected as its own system message
// during plan mode. We pass tools=nil to the LLM in plan mode so the
// model can't accidentally call any — but that also means the model
// can't *see* the tool registry at all, which empirically caused it to
// write plans that omitted delegate_task entirely (it didn't know the
// tool existed). The catalog brings that knowledge back as plain text
// without surfacing a callable schema.
//
// Format: name + first-sentence summary, one per line. Truncate long
// descriptions hard — the model only needs enough to decide whether
// the tool fits a plan step, not enough to construct the call.
func buildToolCatalogForPlan(toolDefs []provider.Tool) string {
	if len(toolDefs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Tool catalog (reference only — tools are disabled THIS turn, available next turn)\n\n")
	b.WriteString("When your plan needs one of these, name it explicitly in the relevant step.\n\n")
	for _, t := range toolDefs {
		name := t.Function.Name
		desc := strings.TrimSpace(t.Function.Description)
		// First sentence only — keep the catalog scannable. Fall back to
		// the first 160 chars if no period is found (some tool descs are
		// run-on paragraphs).
		if idx := strings.IndexAny(desc, ".\n"); idx > 0 && idx < 200 {
			desc = strings.TrimSpace(desc[:idx])
		} else if len(desc) > 200 {
			desc = strings.TrimSpace(desc[:200]) + "…"
		}
		fmt.Fprintf(&b, "- `%s` — %s\n", name, desc)
	}
	return b.String()
}

// handlePlanMode is the single-shot plan-only path: store the user
// message, ask the model for a plan with tools disabled, persist + emit
// the response with planMode metadata so the UI can badge the bubble.
// No iteration loop, no cap, no tool execution. On the next turn (sent
// without the planMode flag) the regular HandleMessage path executes
// against the full session including this plan.
func (a *Agent) handlePlanMode(ctx context.Context, msg bus.InboundMessage) string {
	chatterUID := a.chatterUserID(msg)
	ctx = store.WithChannel(ctx, msg.Channel)
	sess := a.sessionForTurn(msg)
	// Session.ctx() builds its OWN context from session-held fields
	// rather than inheriting the caller's ctx — without binding the
	// chatter onto sess itself, the WithChatterUserID we just stamped
	// above never reaches AppendSessionMessage / SaveSession and the
	// chatter_user_id column stays empty.
	{
		prov, mdl := provider.SplitProviderModel(a.model)
		sess.SetProviderModel(prov, mdl)
	}
	// Steering during plan drafting: plan mode has no ReAct loop to drain
	// into, so a mid-draft steer is parked in history and answered on
	// the user's next turn — which matches the plan-mode contract
	// (review the plan, then reply to execute).
	sess.BeginTurn()
	defer a.flushLeftoverSteer(sess)
	defer sess.PadOrphanToolResultsAndMarkAborted(session.ToolResultStoppedNote)

	// Mirror the regular path's user-message construction so multimodal
	// + IM-bridge payloads (PhotoURL / PhotoURLs) land in session
	// history the same way they would on a non-plan turn.
	userMsg := buildUserMessage(msg, a.model)
	sess.Append(userMsg)

	if a.provider == nil {
		noProviderMsg := "Agent is not configured with a usable LLM provider. Check that cfg.Providers contains the prefix referenced by model `" + a.model + "`."
		emitEvent(ctx, ChatEvent{Type: "error", Data: map[string]any{"message": noProviderMsg}})
		emitEvent(ctx, ChatEvent{Type: "done"})
		return noProviderMsg
	}

	systemPrompt := a.ctxBuilder.BuildSystemPromptAs(chatterUID, a.memory, sessionStartTime(sess))
	a.logSystemPromptFingerprint(msg.Channel, msg.ChatID, chatterUID, systemPrompt)
	// Tool catalog injection: plan mode passes tools=nil to the LLM so
	// it can't accidentally call anything, but that also hides the
	// registry from the planning model. Without this, plans were written
	// as if delegate_task / web_search / camoufox-cli didn't exist —
	// which defeated the whole point of having Plan mode set up fan-out
	// work for the execution turn.
	toolDefs := a.registry.DefinitionsForMode(builtinAllowForMode(a.promptMode))
	catalog := buildToolCatalogForPlan(toolDefs)
	messages := []provider.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "system", Content: planModeNudge()},
	}
	if catalog != "" {
		messages = append(messages, provider.Message{Role: "system", Content: catalog})
	}
	sessionMsgs := sess.GetMessages()
	if prefix := sess.ParentPrefixMessages(); len(prefix) > 0 {
		sessionMsgs = append(prefix, sessionMsgs...)
	}
	// (duplicate append removed — the second identical block below sent
	// the parent fork prefix twice, doubling plan-turn tokens)
	messages = append(messages, withConversationGapContext(sessionMsgs)...)
	if a.piiScrubEnabled {
		messages = privacy.ScrubMessages(messages, a.piiOpts)
	}

	resp, err := a.streamChatToResponse(ctx, messages, nil)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			slog.Info("plan-mode chat canceled", "agent", a.name)
			emitEvent(ctx, ChatEvent{Type: "done"})
			return ""
		}
		slog.Error("plan-mode chat failed", "agent", a.name, "error", err)
		emitEvent(ctx, ChatEvent{Type: "error", Data: map[string]any{"message": err.Error()}})
		emitEvent(ctx, ChatEvent{Type: "done"})
		return slashT(msg.Lang, "error.plan_failed")
	}
	a.meterTokens(ctx, sess, resp.Usage, 0)
	// C4 双轨 contract (session/manager.go SetLastUsage): every successful
	// LLM response on this session records usage — the plan turn's
	// footprint is what the next regular turn's compaction trigger reads.
	planMeta := map[string]any{"planMode": true}
	sess.Append(provider.Message{
		Role:         "assistant",
		Content:      resp.Content,
		Thinking:     resp.Thinking,
		Metadata:     planMeta,
		Timestamp:    time.Now().UnixMilli(),
		RawAssistant: resp.RawAssistant,
	})
	emitEvent(ctx, ChatEvent{Type: "content", Data: map[string]any{
		"content":  resp.Content,
		"metadata": planMeta,
	}})
	sess.CloseSteer()
	emitEvent(ctx, ChatEvent{Type: "done"})
	return resp.Content
}

// emitDone closes the turn's steer window right before publishing `done`
// (see Session.CloseSteer), so every terminal path pairs the two in one
// call.
func (a *Agent) emitDone(ctx context.Context, sess *session.Session) {
	sess.CloseSteer()
	emitEvent(ctx, ChatEvent{Type: "done"})
}

// appendSteer folds drained steer messages into the running turn: each
// is persisted to the session, added to the live LLM message slice, and
// echoed as a "steer" event so the web UI renders it as a user bubble
// (persisted → late-join backfill + seq-dedup work for free).
func (a *Agent) appendSteer(ctx context.Context, sess *session.Session, messages []provider.Message, steer []provider.Message) []provider.Message {
	for _, sm := range steer {
		// Approval replies (/yes or /no) tapped mid-stream: drain the
		// now-authorized (or cleared) pending calls immediately so the
		// user doesn't wait for the turn to end. Without this the steer
		// would just fold "/yes" as a user message and the parked exec
		// would never run this turn (flushLeftoverSteer only parks).
		if c := strings.TrimSpace(sm.Content); c == "/yes" || c == "/no" {
			if n := a.applyAuthReplySteer(ctx, sess, &messages, c == "/yes"); n > 0 {
				slog.Info("approval steer drained pending mid-turn",
					"agent", a.name, "approved", c == "/yes", "count", n)
			}
		}
		sess.Append(sm)
		messages = append(messages, sm)
		emitEvent(ctx, ChatEvent{Type: "steer", Data: map[string]any{"content": sm.Content}})
		slog.Info("steer message folded into running turn", "agent", a.name)
	}
	// One nudge after the whole batch (not per message) tells the model
	// these arrived mid-task — see steerNudge for why the bare user
	// messages aren't enough.
	messages = append(messages, steerNudge())
	return messages
}

// steerNudge is the transient system message appended after folded-in
// steer messages so the model knows they arrived while it was working.
// A bare user message sandwiched between tool results reads like a
// fresh instruction, and the model may drop the half-finished task to
// chase it — the same reason Claude Code wraps steers in a
// system_reminder. Mirrors the other nudges: messages-only, never
// persisted to the session (the history keeps the raw user text, so
// replays and the next turn see clean bubbles).
func steerNudge() provider.Message {
	return provider.Message{
		Role:    "system",
		Content: "The user sent new message(s) while you were working (the user message(s) right above). They are mid-task additions, not a new task: continue the current work, fold them in, and address them as part of this turn. Do not discard or restart the work already done.",
	}
}

// flushLeftoverSteer handles the end-of-turn race: a steer accepted by
// PushSteerIfActive after the loop's last drain but before the turn was
// declared done (realistically only the max-iteration synthesis call,
// an errored turn, or a sub-millisecond window — the between-rounds and
// pre-done drains cover every normal path). It's persisted to history
// so it isn't lost and rides the next turn's context; we deliberately
// do NOT re-run a hidden turn for it (kept simple + avoids the
// IM-has-no-reply asymmetry of a recursive redispatch).
func (a *Agent) flushLeftoverSteer(sess *session.Session) {
	leftover := sess.EndTurn()
	for _, m := range leftover {
		sess.Append(m)
	}
	if len(leftover) > 0 {
		slog.Warn("steer arrived at end of turn; parked in history for the next turn",
			"agent", a.name, "count", len(leftover))
	}
}

// ErrContextTooLong is a sentinel returned by llmRetry when the provider
// rejected the request because the prompt exceeded the model's context
// window (HTTP 400 with a "too long" / "context length" body, or 413).
// It is NOT a transient failure — retrying the same payload is pointless,
// so llmRetry returns it immediately instead of burning retry attempts.
// The caller (HandleMessage / HandleMessageStream) recognises it and
// triggers an in-place compaction + resend, mirroring Hermes' restart_
// with_compressed_messages recovery path. Borrowed from the Hermes agent
// error-classifier taxonomy, which routes context_length errors to
// "compress" rather than "retry".
var ErrContextTooLong = errors.New("context length exceeded")

// classifyLLMError maps a provider error to a coarse recovery category,
// the same idea as Hermes' classify_api_error. The returned category drives
// llmRetry's decision: "terminal" (don't retry — billing/auth dead-ends,
// client cancellation), "context_length" (don't retry the same payload —
// the caller must compress first), or "retryable" (transient — backoff and
// retry). Keeping this in the agent layer (not the provider layer) matches
// the existing classifyCallError / classifyToolError helpers and avoids any
// change to provider.HTTPError's shape.
//
// Status-code mapping follows the Hermes FailoverReason taxonomy:
//   - 401/403 (non-transient) → terminal     (auth dead-end; refresh is a provider concern)
//   - 402                     → terminal     (billing exhausted; retrying wastes a call)
//   - 400 w/ "too long" body  → context_length
//   - 413                     → context_length
//   - 408/409/425/429         → retryable
//   - 5xx                     → retryable
//   - other 4xx (non-PTL)     → retryable    (conservative; param-fallback already handled in provider)
func classifyLLMError(err error) string {
	if err == nil {
		return ""
	}
	// Stall check BEFORE the context checks: the watchdog's cancel makes
	// the surfaced error chain contain context.Canceled, but a stall is a
	// provider failure the caller is still waiting on — retryable, not a
	// terminal user Stop.
	var stall *firstTokenStallError
	if errors.As(err, &stall) {
		return "retryable"
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "terminal"
	}
	var he *provider.HTTPError
	if !errors.As(err, &he) {
		// Connection-layer failure (dial refused/reset, read EOF, stream
		// cut): the providers wrap these as "send request: %w" /
		// "read stream: %w" around *url.Error / net errors, which
		// implement net.Error. Tier them apart from bounded "retryable":
		// a network blip never reached the provider and amplifies no
		// server load, so llmRetry retries them without a cap. Errors
		// WITHOUT a typed network cause (plain strings, response parse
		// failures) deliberately stay bounded — an unbounded loop on a
		// deterministic error would hang the turn forever.
		var ne net.Error
		if errors.As(err, &ne) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return "connection"
		}
		// Network-layer failure (send/read/EOF) — transient, retry.
		return "retryable"
	}
	code := he.StatusCode
	switch {
	case code == http.StatusPaymentRequired: // 402
		return "terminal"
	case code == http.StatusUnauthorized || code == http.StatusForbidden: // 401/403
		return "terminal"
	case code == http.StatusRequestEntityTooLarge: // 413
		return "context_length"
	case code == http.StatusBadRequest: // 400 — could be PTL or a param error
		body := strings.ToLower(he.Body)
		if strings.Contains(body, "context length") ||
			strings.Contains(body, "too long") ||
			strings.Contains(body, "too many tokens") ||
			strings.Contains(body, "maximum context") ||
			strings.Contains(body, "reduce the length") ||
			// Media-shaped payload rejections route into PTL recovery too:
			// the media shed branch there is the fix that actually works.
			// Shared with isMediaTooLargeError so the two cannot drift.
			hasMediaTooLargePhrase(body) {
			return "context_length"
		}
		return "retryable"
	case code == http.StatusTooManyRequests: // 429
		// Split quota-shaped 429s from transient rate limits: when the body
		// says the account's quota/balance is exhausted (Kimi's "You've
		// reached your monthly quota", DeepSeek's "insufficient balance"),
		// the 1s/4s/9s backoff ladder only burns calls that cannot succeed
		// until the quota resets — hours to a month later. Route those to
		// quota_exhausted (llmRetry returns immediately, the agent-level
		// quota breaker trips so subsequent turns fail fast with a reason
		// the user can act on). A plain "rate limited" 429 stays retryable.
		if quotaExhaustedBody(he.Body) {
			return "quota_exhausted"
		}
		return "retryable"
	case code >= 500: // 5xx — overloaded / server error / gateway
		return "retryable"
	default:
		return "retryable"
	}
}

// quotaExhaustedBody reports whether an HTTP error body says the account's
// quota/balance ran out (as opposed to a transient per-minute rate limit).
// Matched against the lowercased body; providers phrase this many ways
// ("You've reached your monthly quota", "quota exceeded", "insufficient
// balance", 充值/额度 wording on Chinese relays).
func quotaExhaustedBody(body string) bool {
	b := strings.ToLower(body)
	return strings.Contains(b, "monthly quota") ||
		strings.Contains(b, "quota exceeded") ||
		strings.Contains(b, "quota has been exceeded") ||
		strings.Contains(b, "insufficient balance") ||
		(strings.Contains(b, "account balance") && strings.Contains(b, "not enough")) ||
		strings.Contains(b, "额度") || strings.Contains(b, "欠费") ||
		strings.Contains(b, "余额不足")
}

// turnFailureNotice renders the user-facing reply for a dead LLM call,
// replacing the old one-size error.processing_failed string. The wording is
// category-specific so the chatter can tell dead-ends (quota/auth/billing —
// act instead of retrying) from transient outages (auto-retry may recover
// them), and carries the model + a one-line cause. The same string is
// persisted as the turn-error notice (OriginTurnError), so it must read
// standalone in the reloaded history view. Returns the notice and the
// classification category (for the notice metadata / diagnostics).
func turnFailureNotice(lang, model string, err error) (string, string) {
	var qo *quotaOpenError
	if errors.As(err, &qo) {
		return slashTf(lang, "error.quota_open", model, qo.retryAt.Format("15:04")), "quota_open"
	}
	cat := classifyLLMError(err)
	detail := firstErrorLine(err)
	switch cat {
	case "quota_exhausted":
		return slashTf(lang, "error.quota_exhausted", model, detail), cat
	case "terminal":
		var he *provider.HTTPError
		if errors.As(err, &he) {
			switch he.StatusCode {
			case http.StatusPaymentRequired:
				return slashTf(lang, "error.billing"), cat
			case http.StatusUnauthorized, http.StatusForbidden:
				return slashTf(lang, "error.auth", he.StatusCode), cat
			}
		}
	case "retryable":
		// A throttle that outlived its whole ladder reads differently from
		// a generic failure: it is transient by nature and the count is
		// the rate-limit tier's (calls, first one included), not the
		// generic tier's.
		if isRateLimit(err) {
			return slashTf(lang, "error.rate_limited", model, rateLimitRetryAttempts, detail), cat
		}
	}
	return slashTf(lang, "error.unavailable", model, llmRetryAttempts, detail), cat
}

// firstErrorLine flattens an error to its first line capped at 120 runes —
// enough for "API error 429: You've reached your monthly quota" without
// dumping a multi-line JSON body into a chat bubble.
func firstErrorLine(err error) string {
	s := err.Error()
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return TruncateRunes(s, 120)
}

// failTurn ends a turn whose LLM call died after all retries, for BOTH
// loops (HandleMessage returns the string, HandleMessageStream wraps it in
// a one-chunk stream). Centralised because the persisted notice's
// metadata is a contract: the failure-retry sweep's chain analysis keys on
// turnError/toolsExecuted, so divergence between the two call sites would
// silently disable auto-retry.
//
// Cancellation is a control-flow outcome (Stop, shutdown, or a disconnected
// HTTP client), not a provider failure — publishing it would leave a
// persisted "context canceled" bubble after the UI already rendered
// "(Stopped)", and would make a disconnect look like a replayable failure.
func (a *Agent) failTurn(ctx context.Context, sess *session.Session, lang string, err error, toolsExecuted int) string {
	sess.CloseSteer()
	if errors.Is(err, context.Canceled) {
		slog.Info("LLM chat canceled", "agent", a.name)
		emitEvent(ctx, ChatEvent{Type: "done"})
		return ""
	}
	notice, cat := turnFailureNotice(lang, a.model, err)
	// Persist the failure as a turn-error notice so it survives reloads
	// (the error event only exists on the live SSE) and so the model sees
	// the failure boundary it resumes across. toolsExecuted gates the
	// sweep: a turn that died with ZERO tool results has no partial side
	// effects, so replaying it later is safe; a mid-tool death is not.
	sess.Append(provider.Message{
		Role:    "user",
		Content: notice,
		Origin:  provider.OriginTurnError,
		Metadata: map[string]any{
			"turnError":     cat,
			"toolsExecuted": toolsExecuted,
		},
	})
	emitEvent(ctx, ChatEvent{Type: "error", Data: map[string]any{"message": notice, "category": cat}})
	emitEvent(ctx, ChatEvent{Type: "done"})
	return notice
}

// llmRetry wraps an LLM call with retry logic, in two tiers:
//
//   - bounded (5xx/429, untyped network strings): exponential backoff
//     (1s, 4s, 9s) across up to llmRetryAttempts calls. The server may
//     genuinely be overloaded — hammering it forever is abuse.
//   - unbounded (typed connection failures — dial/read/EOF before or
//     mid-stream): the request never reached the provider, so retries
//     load nobody but ourselves. Codex-style connection retry: 5s
//     doubling capped at 60s, no attempt limit, so a long task survives
//     a 30-minute network outage instead of dying after 14 seconds.
//     ctx cancellation (Stop, shutdown) always breaks the loop.
//
// Context cancellation / deadline exceeded and non-transient HTTP
// failures (billing/auth) are treated as terminal — there's no point
// retrying when the caller has gone away or the failure is permanent.
// Context-length errors are surfaced immediately as ErrContextTooLong so
// the caller can compress and resend rather than retrying an oversized
// payload.
//
// The label argument is used for structured logging (typically a.name).
const llmRetryAttempts = 3

// rateLimitRetryAttempts bounds the plain-429 tier (a per-minute rate
// limit — quota-shaped 429s return before the ladder, see
// classifyLLMError). The generic bounded tier gives a 429 three attempts
// across seven seconds, which all land inside the same limited window:
// a 2026-12-04 z.ai burst failed 22:36:53 / :55 / :37:00 and the turn
// died while the limit was still a minute from clearing. Rate limits get
// more attempts on a longer ladder; the wait only happens while the
// provider is actively throttling, so a healthy call never pays for it.
const rateLimitRetryAttempts = 5

// rateLimitBackoff computes the rate-limit tier's delay: 2s doubling per
// retry (2s, 4s, 8s, 16s) capped at 30s, with up to +50% jitter so the
// agents parked on one shared limit do not all come back on the same tick
// and re-trip it. A var so tests can shrink the sleeps.
var rateLimitBackoff = func(attempt int) time.Duration {
	d := 2 * time.Second
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= 30*time.Second {
			d = 30 * time.Second
			break
		}
	}
	return d + time.Duration(float64(d)*0.5*retryAfterJitter())
}

// isRateLimit reports whether err is a plain HTTP 429 (the transient
// throttle). Quota-shaped 429s are weeded out by the caller first.
func isRateLimit(err error) bool {
	var he *provider.HTTPError
	return errors.As(err, &he) && he.StatusCode == http.StatusTooManyRequests
}

// connRetryBackoff computes the unbounded tier's delay: 5s doubling,
// capped at 60s. A var so tests can shrink the sleeps.
var connRetryBackoff = func(attempt int) time.Duration {
	d := 5 * time.Second
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= time.Minute {
			return time.Minute
		}
	}
	return d
}

// retryAfterJitter returns the fractional jitter layered on top of a
// server-provided Retry-After delay (result ∈ [0, 0.5) → up to +50%,
// matching sand's computeServerPacedDelayMs). A var so tests can pin it.
var retryAfterJitter = rand.Float64

// retryAfterDelay converts a Retry-After header on a retryable HTTPError
// (429/5xx) into the backoff the server asked for, jittered by up to +50%
// and clamped to 30s so a hostile or broken value can't stall the turn.
// ok=false means no usable directive — the caller falls back to its
// normal backoff ladder.
func retryAfterDelay(err error) (time.Duration, bool) {
	var he *provider.HTTPError
	if !errors.As(err, &he) {
		return 0, false
	}
	secs, ok := he.RetryAfterSeconds()
	if !ok || secs <= 0 {
		return 0, false
	}
	d := time.Duration(secs) * time.Second
	d += time.Duration(float64(d) * 0.5 * retryAfterJitter())
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d, true
}

func llmRetry(ctx context.Context, label string, fn func(context.Context) (*provider.Response, error)) (*provider.Response, error) {
	// One loop re-send per llmRetry call, tracked here rather than on the
	// error object: every attempt returns a fresh error.
	loopRetried := false
	for attempt := 1; ; attempt++ {
		resp, err := fn(ctx)
		if err == nil {
			if attempt > 1 {
				slog.Info("LLM call succeeded after retries",
					"agent", label, "attempts", attempt)
			}
			return resp, nil
		}

		// Repetition-loop cut with nothing delivered: re-send once,
		// immediately — the failure was ours, not the provider's, so no
		// backoff is needed. A second loop on the same call gives up: the
		// retry would loop again and the ladder would only burn output
		// tokens.
		var loopErr *llmReplyLoopError
		if errors.As(err, &loopErr) {
			if loopRetried {
				return nil, err
			}
			loopRetried = true
			continue
		}

		// Classify the error to decide whether retrying helps at all.
		// This is the Hermes-style recovery router: terminal errors
		// (cancellation, billing, auth) and context-length errors are
		// not worth retrying — return immediately so the caller can take
		// the right recovery action (compress-and-resend for PTL, give
		// up for billing) instead of burning two more attempts.
		category := classifyLLMError(err)
		if category == "terminal" {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			slog.Warn("LLM call failed with terminal error, not retrying",
				"agent", label, "error", err)
			return nil, err
		}
		if category == "context_length" {
			slog.Warn("LLM call rejected for context length, surfacing for compaction",
				"agent", label, "error", err)
			// %w twice: the sentinel AND the original error stay in the
			// chain, so PTL recovery can errors.As the HTTPError back out
			// (the media branch needs the status code; a %s wrap would
			// flatten it into a string and strand typed detection).
			return nil, fmt.Errorf("%w: %w", ErrContextTooLong, err)
		}
		// Quota exhaustion is terminal-in-disguise: the account's quota /
		// balance is gone and stays gone for hours-to-months, so the backoff
		// ladder can only burn calls. Return immediately — the caller (the
		// agent loop) trips the quota breaker so the NEXT turn fails fast
		// with a user-actionable reason instead of re-burning the ladder.
		if category == "quota_exhausted" {
			slog.Warn("LLM call failed with exhausted quota, not retrying",
				"agent", label, "error", err)
			return nil, err
		}

		connection := category == "connection"
		rateLimited := !connection && isRateLimit(err)
		attempts := llmRetryAttempts
		if rateLimited {
			attempts = rateLimitRetryAttempts
		}
		if !connection && attempt >= attempts {
			slog.Error("LLM call failed after all retries",
				"agent", label, "attempts", attempts, "error", err)
			return nil, err
		}

		var backoff time.Duration
		serverPaced := false
		if paced, ok := retryAfterDelay(err); ok {
			// The server explicitly told us when to come back (429/5xx
			// with Retry-After). Honor it instead of the fixed ladder —
			// hammering an overloaded provider on our own schedule
			// amplifies the 429s. Checked before the connection tier
			// because a Retry-After can only ride on an HTTP response,
			// which by definition means the request DID reach the
			// provider (connection-tier errors carry no HTTPError).
			backoff, serverPaced = paced, true
		} else if connection {
			backoff = connRetryBackoff(attempt)
			if attempt >= 2 {
				// Surface from the 2nd retry on (the 1st is usually a
				// transient blip that resolves silently): the user sees
				// "reconnecting" instead of a seemingly frozen turn.
				// No-op when ctx carries no event consumers (background
				// Complete calls).
				emitEvent(ctx, ChatEvent{Type: "reconnecting", Data: map[string]any{
					"attempt":   attempt,
					"backoffMs": backoff.Milliseconds(),
				}})
			}
		} else {
			if rateLimited {
				backoff = rateLimitBackoff(attempt)
				if attempt >= 2 {
					// Same pill as the connection tier, tagged with the
					// cause so the UI can say "rate-limited" rather than
					// "reconnecting"; the first retry's short wait stays
					// silent.
					emitEvent(ctx, ChatEvent{Type: "reconnecting", Data: map[string]any{
						"attempt":   attempt,
						"backoffMs": backoff.Milliseconds(),
						"reason":    "rate_limit",
					}})
				}
			} else {
				backoff = time.Duration(attempt*attempt) * time.Second // 1s, 4s, 9s
			}
		}
		slog.Warn("LLM call failed, retrying",
			"agent", label, "attempt", attempt,
			"category", category, "backoff", backoff, "server_paced", serverPaced, "error", err)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil, errors.Join(err, ctx.Err())
		}
	}
}

// callLLMWithPTLRecovery wraps one ReAct-round LLM call with context-length
// (PTL) recovery: if the provider rejects the request because the prompt is
// too long, it compresses the conversation-history portion of messages
// in-place and retries the call once. This is FastClaw's equivalent of
// Hermes' restart_with_compressed_messages recovery path — the alternative
// (reporting an error and aborting the turn) is exactly the "long task
// dies mid-way" failure mode the loop-level fault-tolerance upgrade targets.
//
// messages is the full LLM-bound slice (system msgs + history). The first
// element is always the system prompt; compaction must never touch it, so
// the recovery splits messages into [system-prefix] + [history], compresses
// only the history, and reassembles. On a successful compaction the returned
// messages slice reflects the shrinkage so the caller can persist it onto
// the session (otherwise the next round would resend the same oversized
// payload and PTL again).
//
// callLLM performs the actual (retryable) provider call via llmRetry. PTL
// recovery fires at most once — a second PTL on the compressed payload means
// even the summary won't fit, and there's nothing more useful to do than
// surface the error.
//
// The returned bool reports whether PTL compaction actually shrank the
// history; callers persist the shrunken messages onto the session then
// (see persistPTLCompaction), otherwise the next turn reloads the full
// oversized history and re-pays the compaction every round.
func (a *Agent) callLLMWithPTLRecovery(ctx context.Context, messages []provider.Message, tools []provider.Tool, callLLM func(context.Context, []provider.Message, []provider.Tool) (*provider.Response, error)) (*provider.Response, []provider.Message, bool, error) {
	// Quota breaker gate: while the provider's quota is known-exhausted,
	// short-circuit BEFORE contacting the provider — every message during
	// the outage would otherwise re-burn the retry ladder for the same
	// guaranteed 429. The gate opens again at nextProbe for exactly one
	// real call (half-open probe): success clears the breaker, a repeat
	// quota error re-arms it below.
	if blocked, reason, retryAt := a.quota.gate(time.Now()); blocked {
		return nil, messages, false, &quotaOpenError{reason: reason, retryAt: retryAt}
	}
	// Request-scoped media budget (media_budget.go): re-encode then
	// placeholder the oldest data-URL images until the payload fits —
	// a 16MB+ image barrage must be shed HERE, because a transport-level
	// 413 would otherwise be misread as prompt overflow and "recovered"
	// by text compaction, which changes nothing.
	messages = applyMediaBudget(messages)
	// llmRetry keeps the transient-error backoff (network/5xx/429) and
	// routes terminal + context-length errors immediately, so the PTL
	// branch below fires on the first oversized response rather than
	// after two wasted retries.
	resp, err := llmRetry(ctx, a.name, func(ctx context.Context) (*provider.Response, error) {
		return callLLM(ctx, messages, tools)
	})
	if err == nil {
		a.quota.clear() // any success (probe or normal) means quota is back
		return resp, messages, false, nil
	}
	if classifyLLMError(err) == "quota_exhausted" {
		a.quota.trip(err.Error(), time.Now(), a.quotaProbeInterval(ctx))
	}
	if !errors.Is(err, ErrContextTooLong) {
		return nil, messages, false, err
	}

	// Media-shaped oversize first: a 413 / "request_too_large" rejection is
	// about the request PAYLOAD (images), not the prompt. Shed the oldest
	// images outright and retry once. Request-scoped: the placeholders are
	// not persisted, so this re-applies each turn instead of destroying the
	// session's attachments. If the retry STILL comes back oversized (the
	// 413 wording was a false positive, or text alone overflows), fall
	// through to text compaction — the one-shot PTL must not be consumed
	// by a shed that didn't fix it. Nothing to shed → same fall-through.
	if isMediaTooLargeError(err) {
		if shed, changed := dropMediaToWatermark(messages); changed {
			slog.Info("PTL recovery: media payload too large, shed images, retrying LLM call",
				"agent", a.name, "estimate", estimateMediaBytes(shed))
			resp, retryErr := llmRetry(ctx, a.name, func(ctx context.Context) (*provider.Response, error) {
				return callLLM(ctx, shed, tools)
			})
			if retryErr == nil {
				return resp, shed, false, nil
			}
			if !errors.Is(retryErr, ErrContextTooLong) {
				// Not a size failure: surface it as-is.
				return resp, shed, false, retryErr
			}
			slog.Info("PTL recovery: media shed retry still oversized, falling back to text compaction",
				"agent", a.name)
			// The shed copy is the smaller base; compact that.
			messages = shed
		} else {
			slog.Info("PTL recovery: media-shaped oversize but no images to shed, falling back to text compaction",
				"agent", a.name)
		}
	}

	// PTL: compress the history portion and retry once. Find the split
	// point — the system messages live at the front (role=="system");
	// everything after the leading system block is conversation history
	// safe to compact. (The previous backward walk matched only a
	// TRAILING system run: with the standard [system…, user, assistant…]
	// layout it left history empty, CompactMessages returned Pruned=false,
	// and PTL recovery silently never fired.) Guard against an all-system
	// edge case (no history to compress → nothing we can do).
	split := 0
	for split < len(messages) && messages[split].Role == "system" {
		split++
	}
	if split == len(messages) {
		// No history to compact — the system prompt alone overflows.
		slog.Error("PTL recovery: system prompt alone exceeds context window",
			"agent", a.name, "msg_count", len(messages))
		return nil, messages, false, err
	}
	sysPrefix := messages[:split]
	history := messages[split:]
	// Force an aggressive threshold (half the normal compaction trigger)
	// so compression actually removes enough tokens to clear the PTL.
	// No measured usage here: the request just overflowed the context
	// window, so any recorded usage is stale by definition — estimate.
	threshold := a.compactionThresholdNow("")
	forceThreshold := max(threshold/2, 1000)
	compactResult, cerr := CompactMessages(history, a.homePath, a.bgProvider(), a.model, forceThreshold, 0)
	if cerr != nil || compactResult == nil || !compactResult.Pruned || len(compactResult.Messages) >= len(history) {
		slog.Warn("PTL recovery: compaction did not reduce history",
			"agent", a.name, "error", cerr)
		return nil, messages, false, err
	}
	slog.Info("PTL recovery: compacted history, retrying LLM call",
		"agent", a.name,
		"before_msgs", len(history), "after_msgs", len(compactResult.Messages))
	messages = append(append([]provider.Message{}, sysPrefix...), compactResult.Messages...)

	resp, err = llmRetry(ctx, a.name, func(ctx context.Context) (*provider.Response, error) {
		return callLLM(ctx, messages, tools)
	})
	return resp, messages, true, err
}

// persistPTLCompaction writes the PTL recovery's compacted history back
// onto the session so the next turn doesn't reload the oversized history
// and re-trigger (and re-pay, with an LLM summary call) compaction every
// round. The session's share of the compacted result is recovered by
// anchoring on the longest common suffix with the session's current
// messages: compaction preserves the recent tail verbatim, so everything
// before that anchor is replaced by the summary message. Transient
// turn-local nudges (present in the compacted list but never appended to
// the session) simply shorten the anchor instead of leaking into history.
func persistPTLCompaction(sess *session.Session, compacted []provider.Message) {
	if sess == nil || len(compacted) < 2 {
		return
	}
	sessNow := sess.GetMessages()
	i, j := len(compacted), len(sessNow)
	for i > 0 && j > 0 &&
		compacted[i-1].Role == sessNow[j-1].Role &&
		compacted[i-1].Content == sessNow[j-1].Content &&
		compacted[i-1].ToolCallID == sessNow[j-1].ToolCallID {
		i--
		j--
	}
	if j == len(sessNow) {
		return // no overlap — cannot anchor, refuse to guess
	}
	// The suffix walk stops at the first content mismatch, which can be a
	// tool result compaction truncated — i.e. in the middle of a tool-call
	// group. Keeping sessNow[j:] from there would start the retained tail
	// with a tool reply whose assistant(tool_calls) sits on the summarized
	// side, and every later request would be rejected for it. Back the
	// anchor up to the assistant that heads the group so it stays intact.
	for j > 0 && sessNow[j].Role == "tool" {
		j--
	}
	if j == 0 {
		return // the whole session is one tool group — nothing to anchor
	}
	merged := make([]provider.Message, 0, 1+len(sessNow)-j)
	merged = append(merged, compacted[0]) // the [Conversation Summary] message
	merged = append(merged, sessNow[j:]...)
	if len(merged) >= len(sessNow) {
		return // nothing to gain — don't rewrite the session
	}
	slog.Info("PTL recovery: persisted compacted history onto session",
		"before_msgs", len(sessNow), "after_msgs", len(merged))
	sess.ReplaceMessages(merged)
}

// HandleMessage processes an inbound message through the ReAct loop.
// popLang extracts and removes the "lang" string param from params,
// returning it. Returns "" when params is nil, has no "lang" key, or the
// value isn't a string. Removing the key keeps the locale out of the
// LLM-facing client-params blob (see renderClientParams) — only the
// dedicated bus.InboundMessage.Lang field carries it onward.
func popLang(params map[string]any) string {
	if params == nil {
		return ""
	}
	v, ok := params["lang"]
	if !ok {
		return ""
	}
	delete(params, "lang")
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// handleRegexHookReply records a regex-hook exchange into the session and
// emits its live events. Shared by HandleMessage and HandleMessageStream,
// which differ only in how they hand the reply back to the caller.
func (a *Agent) handleRegexHookReply(ctx context.Context, msg bus.InboundMessage, reply, hookName string, feedToLLM bool) {
	sess := a.sessionForTurn(msg)
	userMsg := buildUserMessage(msg, a.model)
	callID := newSyntheticCallID("regex-hook")
	toolCallMsg := provider.Message{Role: "assistant", Content: "", ToolCalls: []provider.ToolCall{{ID: callID, Type: "function", Function: provider.FunctionCall{Name: "regex_hook: " + hookName, Arguments: regexHookArgs(msg.Text)}}}, Timestamp: time.Now().UnixMilli()}
	toolResMsg := provider.Message{Role: "tool", ToolCallID: callID, Content: "matched"}
	replyMsg := provider.Message{Role: "assistant", Content: reply, Timestamp: time.Now().UnixMilli()}
	if feedToLLM {
		sess.BeginTurn()
		sess.Append(userMsg)
		sess.Append(toolCallMsg)
		sess.Append(toolResMsg)
		sess.Append(replyMsg)
		sess.EndTurn()
	} else {
		// FeedToLLM=false: archive the exchange hidden (llm_visible=0) so it
		// shows in web history but stays out of the LLM working set / summary
		// / recall. The events below still surface it live.
		sess.AppendArchivedHidden([]provider.Message{userMsg, toolCallMsg, toolResMsg, replyMsg})
	}
	emitEvent(ctx, ChatEvent{Type: "tool_call", Data: map[string]any{"id": callID, "name": "regex_hook: " + hookName, "arguments": msg.Text}})
	emitEvent(ctx, ChatEvent{Type: "tool_result", Data: map[string]any{"id": callID, "name": "regex_hook: " + hookName, "result": "matched"}})
	emitEvent(ctx, ChatEvent{Type: "content", Data: map[string]any{"content": reply}})
	emitEvent(ctx, ChatEvent{Type: "done"})
}

// sessionForTurn resolves the session a turn runs on. An explicit
// SessionKey pins the exact session (the failure sweep's replay must
// continue the conversation that failed, even after /new minted a
// fresher session for the same chat triple); otherwise the active
// session for the message's channel triple.
func (a *Agent) sessionForTurn(msg bus.InboundMessage) *session.Session {
	if msg.SessionKey != "" {
		return a.sessions.GetByKey(msg.SessionKey)
	}
	return a.sessions.Get(sessionTriple(msg, msg.ProjectID))
}

func (a *Agent) HandleMessage(ctx context.Context, msg bus.InboundMessage) string {
	// Serialize turns on this agent: bindSession rewrites agent-level
	// shared state (registry/ctxBuilder/mcpMgr) that a parallel turn of
	// the same agent would be reading mid-flight. See the turnMu field
	// comment for the long-term plan.
	a.turnMu.Lock()
	defer a.turnMu.Unlock()

	a.persistInboundImages(&msg)
	// Lift the chatter's UI locale out of Params (where the web client
	// forwards its i18n setting) into the Lang field, so slash replies can
	// localize and the locale doesn't leak into the LLM-facing "Client
	// Parameters" system message rendered from Params. No-op for IM/cron
	// sources that never set params["lang"].
	msg.Lang = popLang(msg.Params)
	// Lift (and remove) the per-send chat-only flag the same way, so it
	// reaches the turn's tool resolution without leaking into the
	// Client Parameters blob.
	chatOnlyParam := popChatOnly(msg.Params)
	// Per-send thinking toggle: an explicit thinking:false suppresses
	// model reasoning for the whole turn (ReAct loop + in-turn
	// subcalls) via the provider ctx flag. Providers that can't or
	// don't reason ignore it; a model that reasons anyway still has its
	// thinking content accepted downstream — the extraction paths never
	// gated on the request flag.
	if popThinkingOff(msg.Params) {
		ctx = provider.WithNoThinking(ctx)
	}
	// IM channels, cron, and legacy callers never set params["lang"], so
	// fall back to the agent's configured default language (agent.json
	// "language" field). Empty stays empty → slashT then applies its own
	// default (Chinese).
	if msg.Lang == "" {
		msg.Lang = a.language
	}
	// Regex hooks: intercept messages matching a pattern and execute CLI
	// instead of the LLM. Evaluated before slash commands so fixed-format
	// messages (e.g. "翻译 xxx") bypass the agent loop entirely.
	if reply, hookName, matched, feedToLLM := a.matchRegexHooks(ctx, msg.Text); matched {
		a.handleRegexHookReply(ctx, msg, reply, hookName, feedToLLM)
		return reply
	}
	// Check for slash commands first. Empty reply means "handled but
	// intentionally silent" — /goal foo and /goal resume both fall
	// through to a streaming continuation that IS the response, so
	// emitting a separate content event would just clutter the chat
	// with a redundant confirmation bubble.
	//
	// Slashes that queued a continuation emit `turn_pending` instead
	// of `done`; the POST SSE handler treats that as "stay open, the
	// real reply is coming on the next bus-fired turn." Without it,
	// the stream closes immediately and the typing indicator vanishes
	// while the model is still warming up.
	if result := a.handleSlashCommand(msg); result.handled {
		if result.reply != "" {
			emitEvent(ctx, ChatEvent{Type: "content", Data: map[string]any{"content": result.reply}})
		}
		if result.refreshSkillPending {
			a.emitSkillPendingNotice(ctx, true)
		}
		if result.continueToLoop {
			// /yes (or /yolo with approved pending): fall through to the
			// ReAct loop so drainApprovedPending executes the authorized
			// calls and the LLM continues. Don't emit done — the loop
			// owns the turn end.
		} else if result.continuationQueued {
			emitEvent(ctx, ChatEvent{Type: "turn_pending"})
		} else {
			emitEvent(ctx, ChatEvent{Type: "done"})
		}
		if !result.continueToLoop {
			return result.reply
		}
	}

	// Quota gate: reject the turn early when the agent owner has
	// exceeded their billing ceiling. Checked before plan-mode and
	// the main ReAct loop so no LLM tokens are burned.
	if rejection := a.checkQuota(ctx); rejection != "" {
		emitEvent(ctx, ChatEvent{Type: "content", Data: map[string]any{"content": rejection}})
		emitEvent(ctx, ChatEvent{Type: "done"})
		return rejection
	}

	// Plan mode short-circuits the ReAct loop: tools off, the model
	// emits a numbered plan, the user reviews it and replies normally
	// (no planMode flag) on the next turn to execute. Lets users catch
	// the agent before it burns the iteration budget exploring the
	// wrong direction — the failure mode we saw on long research
	// prompts where deepseek-flash spent 95 messages exploring and
	// never produced a deliverable.
	// Plan-mode is silently dropped when this session has an active
	// goal. Goal is supposed to be autonomous — pausing for human
	// approval mid-loop contradicts the contract. Strip the flag so
	// downstream hooks see this turn as a normal one (IsPlanMode=false
	// → goalTriggerHook re-fires PostTurn → continuation chain stays
	// alive instead of waiting on the 30 s probe). To regain plan-mode
	// behaviour during goal-driven work, /goal pause first.
	if isPlanMode(msg.Params) {
		if a.sessionHasActiveGoal(ctx, msg) {
			slog.Info("ignoring plan-mode flag — session has an active goal",
				"agent", a.name, "chat_id", msg.ChatID)
			delete(msg.Params, "planMode")
		} else {
			return a.handlePlanMode(ctx, msg)
		}
	}

	chatterUID := a.chatterUserID(msg)
	// Tag ctx so the sandbox layer can bind-mount this chatter's
	// per-user skills dir into the container at /root/.agents/skills
	// (where `npx skills add -g -y` writes). Tagging happens before
	// any sandbox.Get call below so attachments + exec inherit it.
	// Tag ctx with the chatter so DBStore session writes stamp the
	// chatter_user_id column (sessions / session_messages /
	// session_events). user_id stays = UserSpace owner so admin views
	// continue to list "all sessions on my bots"; chatter_user_id
	// records the actual participant for per-chatter queries.
	ctx = store.WithChannel(ctx, msg.Channel)
	// Long-exec progress notice for IM turns: foreground execs granted a
	// timeout beyond tools' execProgressNoticeAfter push one out-of-band
	// "still running" bubble so a 10-minute build doesn't read as a dead
	// bot (the turn emits no IM traffic at all until it finishes). Only
	// user-driven IM turns — web shows live tool_call state via SSE, and
	// cron/heartbeat turns must not send unsolicited bubbles. Non-blocking
	// push, same drop-not-stall contract as the compaction notice.
	if msg.Channel != "web" && isIMChannel(msg.Channel) && a.messageBus != nil && allowedContinuationSources[msg.Source] {
		channel, accountID, chatID, lang := msg.Channel, msg.AccountID, msg.ChatID, msg.Lang
		ctx = tools.WithProgressNotice(ctx, func(n tools.TurnProgressNotice) {
			text := fmt.Sprintf("⏳ 命令已运行 %s：%s —— 完成后我会把结果发给你。", n.Elapsed, n.Command)
			if lang == "en" {
				text = fmt.Sprintf("⏳ A command has been running for %s: %s — I'll send you the result as soon as it finishes.", n.Elapsed, n.Command)
			}
			select {
			case a.messageBus.Outbound <- bus.OutboundMessage{Channel: channel, AccountID: accountID, ChatID: chatID, Text: text}:
			default:
				slog.Warn("outbound channel full, dropping exec progress notice", "agent", a.name)
			}
		})
	}
	// Per-turn channel context for the skill-refresh diagnostic. Lets
	// us correlate the "skills summary refreshed" log emitted inside
	// refreshSkillsFromStore with the channel the request arrived on,
	// to chase the "IM doesn't see agent skills" report.
	slog.Info("turn: refreshing skills",
		"agent", a.name, "channel", msg.Channel, "chat_id", msg.ChatID, "user", chatterUID)
	a.refreshSkillsFromStore(chatterUID)
	sess := a.sessionForTurn(msg)
	// Attribute this turn's llm_call_diag rows to the session even when
	// no webchat stream rides the ctx (IM / cron / sweep replays) — those
	// rows used to land with session_key='', invisible to the failure
	// sweep's seed query. See recordLLMCallDiag.
	ctx = tools.WithDiagSessionKey(ctx, sess.SessionKey())
	a.maybeLazyRefreshSummary(ctx, sess)
	// Bind chatter onto sess. Session.ctx() builds its own
	// context.Background-rooted ctx for store calls, so the
	// WithChatterUserID we stamped onto the caller ctx above does NOT
	// reach AppendSessionMessage / SaveSession on its own — sess has to
	// carry the chatter itself.
	{
		prov, mdl := provider.SplitProviderModel(a.model)
		sess.SetProviderModel(prov, mdl)
	}
	// Bind the registry to this chat's session so workspace.Store reads
	// + writes get session-scoped paths and (when a sandbox pool is
	// wired) the executor used by exec/read_file/list_dir is tied to a
	// session-private container.
	a.bindSession(ctx, msg.Channel, msg.AccountID, msg.ChatID, sess.SessionKey(), msg.ProjectID)
	// Flag whether this turn's chatter is the agent owner / channel
	// admin. File tools use this to refuse identity-file reads from
	// regular chatters (SOUL/IDENTITY/BOOTSTRAP/... leak as verbatim
	// chat replies otherwise).
	a.registry.SetCallerIsAdmin(a.singleUser || a.isAdminChatter(msg))
	// Host-FS trust is stricter than identity-file trust: no singleUser
	// short-circuit, or an anonymous IM chatter on a single-user install
	// could read the operator's ~/.ssh via ~/Documents-style paths.
	a.registry.SetCallerHostTrusted(a.isAdminChatter(msg))
	slog.Info("diag: identity gate (msg)", "agent", a.agentID, "singleUser", a.singleUser, "isAdmin", a.isAdminChatter(msg), "channel", msg.Channel, "msgUserID", msg.UserID, "ownerUserID", a.ownerUserID)
	// Plumb the persistent session_key for goal-scoped tools.
	// SetSessionID above uses msg.ChatID (the channel-level chat
	// identifier); goal tools need the durable session.Session.SessionKey
	// to address rows in agent_goals.
	a.registry.SetGoalSessionKey(sess.SessionKey())
	// Per-user file writes (USER.md / MEMORY.md) need to land in the
	// per-turn chatter's row, not the UserSpace owner — see
	// Registry.systemFileUserID for the routing rule.

	// Steering: mark a turn in-flight so messages arriving mid-run are
	// buffered onto the session (drained between tool iterations below)
	// instead of starting a separate turn. flushLeftoverSteer parks any
	// steer that lost the end-of-turn race into history. Registered
	// before PadOrphanToolResults so it runs LAST (defers are LIFO) —
	// orphan padding settles history first.
	//
	// Failure-sweep replays claim the slot ATOMICALLY instead: a user
	// message landing between the sweep's TurnInFlight probe and this
	// point must not interleave two turns in one conversation. When the
	// claim loses, the replay is skipped entirely — nothing has been
	// appended to history yet, and the sweep retries on a later pass.
	// Replays are the only SourceFailureRetry producer.
	if msg.Source == bus.SourceFailureRetry {
		if !sess.TryBeginTurn() {
			slog.Info("failure replay skipped — user turn in flight",
				"agent", a.name, "session", sess.SessionKey())
			return ""
		}
	} else {
		sess.BeginTurn()
		sess.SetTurnOrigin(msg.SteerOrigin())
	}
	defer a.flushLeftoverSteer(sess)

	// Safety net for client-aborted turns: if the loop exits with a
	// tool_use that never got its matching tool_result appended (the
	// user clicked Stop while a long-running exec was in flight, the
	// SDK returned no response for it, etc.), pad the orphan so the
	// session history stays well-formed. Without this, the tool keeps
	// rendering as a forever-spinning "running" entry on history
	// rebuild and the next turn's API call gets a 400 from Anthropic
	// for orphaned tool_use ids.
	defer sess.PadOrphanToolResultsAndMarkAborted(session.ToolResultStoppedNote)

	// Reset per-turn tool failure tracking. The web_fetch (and any
	// future tool that opts in) consults the registry's
	// PriorFailure to refuse a guaranteed-fail retry within the
	// same turn — without StartTurn here, failures from a previous
	// turn would poison legit retries the user explicitly asked for.
	a.registry.StartTurn()

	// Hook: BeforeSystemPrompt
	a.hooks.Run(ctx, &HookContext{AgentName: a.name, Point: BeforeSystemPrompt, UserID: a.ownerUserID})

	chatterMem := a.memory
	// C3 (拍板 2026-12-31): the system prompt renders MEMORY.md / USER.md
	// from the session-start snapshot, so AutoPersist rewrites mid-session
	// never shift the system prompt (which would invalidate the
	// system+tools cache breakpoint every turn). Entries written after the
	// snapshot reach the model via the tail [MEM-UPDATE] injection below.
	memSnapshot := a.sessionMemSnapshot(sess, chatterUID, chatterMem)
	systemPrompt := a.ctxBuilder.BuildSystemPromptAsSnapshotted(chatterUID, chatterMem, sessionStartTime(sess), memSnapshot)
	a.logSystemPromptFingerprint(msg.Channel, msg.ChatID, chatterUID, systemPrompt)

	// Hook: AfterSystemPrompt
	a.hooks.Run(ctx, &HookContext{AgentName: a.name, Point: AfterSystemPrompt, UserID: a.ownerUserID})

	// Store the raw user message. Images may arrive via the legacy
	// PhotoURL (single, used by IM bridges) or PhotoURLs (multi, used by
	// the web chat upload path); flatten both into one content-parts
	// slice so the provider sees `[text, image, image, …]`.
	// buildUserMessage handles multi-image flatten + senderMetadata.
	// `[SenderName]:` content-prefix policy lives there (group-only;
	// DMs stay bare to avoid SOUL.md language-bias regressions).
	// Project card: register this session in the shared PROJECT.md and
	// inject the orientation snapshot on the session's first turn
	// (no-op outside projects / once history exists).
	a.injectProjectCard(ctx, sess, msg.ProjectID, msg.Text)
	userMsg := buildUserMessage(msg, a.model)
	sess.Append(userMsg)

	// Context compaction: check if session messages are too large
	sessionMsgs := sess.GetMessages()
	threshold := a.compactionThresholdNow(systemPrompt)
	// A forked session's LLM context is parent prefix + working set, so
	// the prefix eats part of the window — lower the trigger threshold
	// by the prefix's estimated tokens so B compacts its own working set
	// earlier instead of letting prefix+workset blow past the window.
	// The prefix itself is a read-only snapshot and is never pruned.
	if prefix := sess.ParentPrefixMessages(); len(prefix) > 0 {
		if pt := EstimateTokens(prefix); pt > 0 && threshold > pt {
			threshold -= pt
		}
	}
	compactResult, err := CompactMessages(sessionMsgs, a.homePath, a.bgProvider(), a.model, threshold, measuredTriggerTokens(sess, threshold))
	if err != nil {
		slog.Warn("compaction error", "agent", a.name, "error", err)
	}
	if compactResult != nil && compactResult.Pruned {
		// C6: quantify the one-off prompt-cache loss this rewrite costs.
		logCompactionCacheImpact(sess.LastUsage(), compactResult)
		// Replace session messages with compacted version
		sess.ReplaceMessages(compactResult.Messages)
		sessionMsgs = compactResult.Messages
		slog.Info("context compacted", "agent", a.name, "log_file", compactResult.LogFile)
		// Persist a topic summary so cross-session recall captures long
		// conversations the user never explicitly /compact'd or /new'd.
		// Mirrors the /compact slash path (trigger "compaction").
		a.maybeExtractSummary(sess, "auto-compaction")
		// Persist compaction notice (方案 B: role=assistant + metadata.compactionNotice)
		// and emit SSE event so web/IM can show a bubble (Phase 3 Task 1).
		if compactResult.TokensBefore > 0 {
			text, meta := buildCompactionNotice(compactResult)
			sess.Append(provider.Message{
				Role:      "assistant",
				Content:   text,
				Metadata:  map[string]any{"compactionNotice": meta},
				Timestamp: time.Now().UnixMilli(),
			})
			emitEvent(ctx, ChatEvent{Type: "compaction_notice", Data: map[string]any{
				"content":        text,
				"before":         meta["before"],
				"after":          meta["after"],
				"retained_turns": meta["retained_turns"],
			}})
			// Broadcast notice text to IM channels (web session receives it
			// via the SSE event above; IM has no SSE so we push via the
			// outbound bus). Sent before the ReAct loop starts so the user
			// sees the notice before the agent's reply. Non-blocking send:
			// a full outbound queue drops the notice rather than stalling
			// the agent loop — matches sendMediaFiles pattern.
			if msg.Channel != "web" && isIMChannel(msg.Channel) && a.messageBus != nil {
				select {
				case a.messageBus.Outbound <- bus.OutboundMessage{
					Channel:   msg.Channel,
					AccountID: msg.AccountID,
					ChatID:    msg.ChatID,
					Text:      text,
				}:
				default:
					slog.Warn("outbound channel full, dropping compaction notice", "agent", a.name)
				}
			}
		}
	}

	messages := make([]provider.Message, 0, len(sessionMsgs)+4)
	messages = append(messages, provider.Message{Role: "system", Content: systemPrompt})
	if hints := renderChannelHints(msg, a.splitReplies); hints != "" {
		messages = append(messages, provider.Message{Role: "system", Content: hints})
	}
	if senderMsg := renderSender(msg); senderMsg != "" {
		messages = append(messages, provider.Message{Role: "system", Content: senderMsg})
	}
	if paramsMsg := renderClientParams(msg.Params); paramsMsg != "" {
		messages = append(messages, provider.Message{Role: "system", Content: paramsMsg})
	}
	// Persistence reminder — chatbot-only, positioned just before the
	// session history so recency weight outranks the model's training
	// prior of "I have no cross-session memory". See
	// renderChatbotPersistenceReminder for why this isn't enough to put
	// in the main system prompt alone.
	if reminder := renderChatbotPersistenceReminder(a.promptMode, a.displayName, chatterMem.LoadUserFile(), chatterMem.LoadMemory()); reminder != "" {
		messages = append(messages, provider.Message{Role: "system", Content: reminder})
	}
	if msg.Source == bus.SourceCron {
		messages = append(messages, provider.Message{Role: "system", Content: cronTriggerGuidance})
	}
	if prefix := sess.ParentPrefixMessages(); len(prefix) > 0 {
		sessionMsgs = append(prefix, sessionMsgs...)
	}
	messages = append(messages, withConversationGapContext(sessionMsgs)...)

	// C3 tail freshness: entries auto-persisted to MEMORY.md / USER.md
	// after the session snapshot was taken are announced here (ephemeral,
	// runtime-injected — never persisted into the session) instead of
	// rewriting the system prompt. The snapshot keeps the prefix cacheable;
	// this keeps new memory visible in the same turn.
	if notice := renderMemoryUpdateNotice(memSnapshot, a.memoryFileReader(chatterUID, chatterMem)); notice != "" {
		messages = append(messages, provider.Message{Role: "user", Content: notice, Origin: provider.OriginInjected})
	}

	// Pure-conversation mode: read-only recall tools at most, plus the
	// tail anti-hallucination reminder. See chatOnlyTools /
	// chatOnlyReminderFor for the policy.
	toolDefs, chatOnly := a.chatOnlyTools(sess, chatOnlyParam)
	if chatOnly {
		messages = append(messages, provider.Message{Role: "system", Content: chatOnlyReminderFor(toolDefs)})
	}

	// Loop detection: track consecutive identical tool calls
	type toolCallSig struct {
		name string
		hash [32]byte
	}
	var lastSig toolCallSig
	consecutiveCount := 0
	totalToolCalls := 0
	// allFailedRounds is the count of CONSECUTIVE rounds where every
	// tool result came back as a 4xx/5xx HTTP error or an executor
	// error. This catches the "model rotates through five guessed
	// URLs that all 404" pattern that loop detection (which keys on
	// identical args) misses. After three such rounds we drop tools
	// from the next LLM call so the model is forced to produce text
	// directly instead of burning more rounds chasing dead URLs.
	allFailedRounds := 0
	const failedRoundsLimit = 3
	// toolFailStreak is a per-tool-name count of CONSECUTIVE failures
	// (different args allowed — same-args is already caught by
	// consecutiveCount above). Borrowed from Hermes' same-tool failure
	// streak guardrail: when a single tool keeps failing across rounds
	// even though other tools in those rounds succeeded (so
	// allFailedRounds resets), this trips and temporarily hides that one
	// tool from the next LLM call so the model is forced to change tack
	// instead of grinding the same broken tool. Hermes uses 3 warn / 8
	// hard-stop; we pick a single mid-value since FastClaw has no
	// warn-only tier yet.
	toolFailStreak := make(map[string]int)
	const toolFailStreakLimit = 5
	var trippedTools []string // tools that hit the limit this turn (for the hide-nudge)
	// truncationRetried caps the max-output continuation at one retry per
	// turn so a model that keeps hitting the cap can't loop forever asking
	// itself to "continue". Phase 3 (see looksTruncated + the nudge below).
	truncationRetried := false
	// danglingRetried caps the dangling-action-announcement nudge at one
	// retry per turn (see looksDanglingAction + the nudge below).
	danglingRetried := false
	// emptyRetried caps the empty-response nudge at one retry per turn —
	// same shape as truncationRetried. Without it, a model that keeps
	// returning empty responses would burn every remaining iteration on
	// nudges and the user would still get the error string at the end.
	emptyRetried := false
	// todoRounds counts the end-of-turn todo.md reconciliation rounds
	// spent this turn (see enforceTodoGate).
	todoRounds := 0

	// replyParts accumulates non-empty assistant text segments for
	// callers without an early segment emitter (web, API, cron, etc.).
	// When ctx carries a segment emitter (gateway IM turns), completed
	// intermediate segments are delivered immediately via
	// emitCompletedSegment and left out of replyParts so the final
	// outbound doesn't repeat them. Joined with
	// channels.SplitMessageMarker at return time; manager.dispatchOutbound
	// splits on it (AllowSplit=true) or collapses to newlines otherwise.
	var replyParts []string
	// Completed non-final segments go out immediately when an IM emitter
	// is attached; otherwise they accumulate for the final joined reply.
	recordIntermediate := func(text string) {
		if text == "" {
			return
		}
		if !emitCompletedSegment(ctx, text) {
			replyParts = append(replyParts, text)
		}
	}
	var kbSources []kb.KnowledgeSource                                                         // cached [K#] citation sources from this turn's KB retrieval
	ctx = kb.WithSourcesAccumulator(ctx, &kbSources)                                           // KB tool calls append their citation sources here
	ctx = kb.WithSourceOrigin(ctx, kb.SourceOrigin{SessionID: sess.Key(), Seq: len(messages)}) // L1 dedup: same session+seq = rewrite of captured content
	citedMemos := make(map[int64]bool)
	ctx = tools.WithCitedSummaries(ctx, &citedMemos) // memory_search dedups against this across calls
	consumedRecalls := make([]string, 0, 2)
	ctx = tools.WithConsumedRecallIDs(ctx, &consumedRecalls) // recall.consumed: fetch_messages marks this turn's recall ids used

	// Drain user-authorized pending calls (/yes, /yolo) BEFORE the loop
	// so their results are in `messages` when the LLM picks up the turn.
	totalToolCalls += a.drainApprovedPending(ctx, sess, &messages)

	// Snapshot of the pre-turn message count — everything appended after
	// this index is this turn's new content, which is all runPostTurn
	// should FTS-index (the old full-working-set scan re-indexed the
	// entire history every turn; FTSStore.Index is a blind INSERT).
	turnBase := len(messages)

	// ReAct loop
	for i := 0; i < a.maxToolIterations; i++ {
		slog.Info("agent loop iteration",
			"agent", a.name,
			"iteration", i+1,
			"channel", msg.Channel,
			"chat_id", msg.ChatID,
		)

		// Hook: BeforeModelCall
		hcBefore := &HookContext{AgentName: a.name, Point: BeforeModelCall, Messages: messages, Source: msg.Source, Channel: msg.Channel, AccountID: msg.AccountID, ChatID: msg.ChatID, UserID: a.ownerUserID, ChatOnly: chatOnly, SessionKey: sess.Key()}
		a.hooks.Run(ctx, hcBefore)

		// KB auto-query hook outputs: collect the indicator line once,
		// record synthetic knowledgebase_search tool_call/result pairs
		// into the transcript, honor strict-mode SkipLLM (emit the
		// prebuilt answer and end the turn), and adopt the hook's
		// rewritten messages (augment mode injects a [KB] context block).
		if len(kbSources) == 0 && len(hcBefore.KnowledgeSources) > 0 {
			kbSources = hcBefore.KnowledgeSources
		}
		for _, stc := range hcBefore.SyntheticToolCalls {
			tcID := newSyntheticCallID("synth-" + stc.Name)
			emitEvent(ctx, ChatEvent{Type: "tool_call", Data: map[string]any{"id": tcID, "name": stc.Name, "arguments": stc.Args}})
			emitEvent(ctx, ChatEvent{Type: "tool_result", Data: map[string]any{"id": tcID, "name": stc.Name, "result": stc.Result}})
			asstMsg := provider.Message{Role: "assistant", Content: "", ToolCalls: []provider.ToolCall{{ID: tcID, Type: "function", Function: provider.FunctionCall{Name: stc.Name, Arguments: stc.Args}}}, Timestamp: time.Now().UnixMilli()}
			sess.Append(asstMsg)
			toolMsg := provider.Message{Role: "tool", ToolCallID: tcID, Content: stc.Result}
			sess.Append(toolMsg)
		}
		if hcBefore.SkipLLM {
			content := hcBefore.PrebuiltContent
			emitEvent(ctx, ChatEvent{Type: "content", Data: map[string]any{"content": content}})
			emitEvent(ctx, ChatEvent{Type: "done"})
			return content
		}
		messages = hcBefore.Messages

		if a.provider == nil {
			slog.Error("agent has no provider configured", "agent", a.name, "model", a.model)
			noProviderMsg := "Agent is not configured with a usable LLM provider. Check that cfg.Providers contains the prefix referenced by model `" + a.model + "`."
			emitEvent(ctx, ChatEvent{Type: "error", Data: map[string]any{"message": noProviderMsg}})
			emitEvent(ctx, ChatEvent{Type: "done"})
			return noProviderMsg
		}
		// After enough consecutive rounds where every tool came back
		// as 4xx/5xx, drop tools from the next call so the model is
		// forced to produce a text answer with what it has. The
		// system message above the request makes the constraint
		// explicit so the model doesn't apologetically dangle.
		callTools := toolDefs
		if allFailedRounds >= failedRoundsLimit {
			slog.Warn("disabling tools after consecutive failed rounds",
				"agent", a.name, "failed_rounds", allFailedRounds)
			callTools = nil
			messages = append(messages, provider.Message{
				Role: "system",
				Content: fmt.Sprintf(
					"The last %d rounds of tool calls all failed (HTTP errors or empty results). Stop calling tools and answer the user directly with what you know — explain that authoritative sources weren't reachable and provide your best-effort response based on training knowledge, clearly marked as unverified.",
					allFailedRounds,
				),
			})
		}
		// Per-tool streak circuit breaker: hide any single tool that has
		// failed toolFailStreakLimit times in a row (different args each
		// time) so the model can't keep grinding it. Finer-grained than
		// the allFailedRounds kill-switch — keeps the working tools live
		// while sidelining just the broken one. Borrowed from Hermes'
		// ToolCallGuardrailConfig same-tool failure streak.
		if len(callTools) > 0 {
			callTools, trippedTools = hideTrippedTools(callTools, toolFailStreak, toolFailStreakLimit, trippedTools)
			if len(trippedTools) > 0 {
				slog.Warn("hiding tools after per-tool failure streak",
					"agent", a.name, "tools", trippedTools)
				messages = append(messages, provider.Message{
					Role: "system",
					Content: fmt.Sprintf(
						"These tools have failed repeatedly and are temporarily unavailable this turn: %s. Do not attempt them; use a different tool or answer directly with what you already know.",
						strings.Join(trippedTools, ", "),
					),
				})
			}
		}
		// PII scrub snapshot for the dump only — the actual call's scrub
		// happens inside the callLLMWithPTLRecovery callback so a PTL
		// compaction (which shrinks the raw `messages`) stays consistent.
		dumpMessages := messages
		if a.piiScrubEnabled {
			dumpMessages = privacy.ScrubMessages(messages, a.piiOpts)
		}
		dumpLLMRequest(a.name, a.model, dumpMessages, callTools)
		// callLLMWithPTLRecovery adds context-length (PTL) recovery on top
		// of llmRetry: if the provider rejects an oversized prompt, it
		// compacts the history portion of messages once and retries, so a
		// long-running task survives a context-window overflow mid-turn
		// instead of dying with "processing_failed".
		var resp *provider.Response
		var ptlCompacted bool
		resp, messages, ptlCompacted, err = a.callLLMWithPTLRecovery(ctx, messages, callTools, func(ctx context.Context, msgs []provider.Message, tools []provider.Tool) (*provider.Response, error) {
			llm := msgs
			if a.piiScrubEnabled {
				llm = privacy.ScrubMessages(msgs, a.piiOpts)
			}
			return a.streamChatToResponse(ctx, llm, tools)
		})

		// Hook: AfterModelCall
		hcAfter := &HookContext{AgentName: a.name, Point: AfterModelCall, Messages: messages, Response: resp, Error: err, StartTime: hcBefore.StartTime, Channel: msg.Channel, AccountID: msg.AccountID, ChatID: msg.ChatID, UserID: a.ownerUserID, GoalSessionKey: a.registry.GoalSessionKey()}
		a.hooks.Run(ctx, hcAfter)

		if err != nil {
			// Cancellation is a control-flow outcome (Stop, shutdown, or a
			// disconnected caller), not a provider failure. failTurn
			// handles it (and the persisted notice) for both loops.
			slog.Error("LLM chat failed after retries", "agent", a.name, "error", err)
			return a.failTurn(ctx, sess, msg.Lang, err, totalToolCalls)
		}
		if ptlCompacted {
			// The PTL shrinkage must survive this turn — otherwise every
			// subsequent turn reloads the oversized session and re-pays
			// the compaction LLM call.
			persistPTLCompaction(sess, messages)
			// messages was replaced with the compacted slice; the old
			// turnBase offset no longer refers into it. Treat the whole
			// compacted set as this turn's new content (it gets indexed
			// once instead of every subsequent turn).
			turnBase = 0
		}
		a.meterTokens(ctx, sess, resp.Usage, 0)
		sess.SetLastUsage(resp.Usage)
		a.maybeRecoverToolCalls(resp)

		if !resp.HasToolCalls() {
			if strings.TrimSpace(resp.Content) == "" {
				// Empty-response nudge (borrowed from Cursor sand's reply
				// nudge): the model produced nothing — no text, no tool
				// calls. Rather than deliver the raw error string to the
				// IM user ("model returned an empty response"), give the
				// model one hidden chance to answer with what it already
				// has, tools off. The nudge is transient (messages only,
				// never appended to the session) and capped at one retry
				// by emptyRetried; a second empty response falls through
				// to the error delivery below.
				if !emptyRetried {
					emptyRetried = true
					slog.Warn("model returned an empty response, nudging once for a real answer",
						"agent", a.name, "iteration", i+1)
					messages = append(messages, emptyResponseNudge())
					continue
				}
				// Auto-title only needs the opening turns — fire even
				// when the turn itself failed (e.g. context too long →
				// empty response), or long sessions that pre-date
				// auto-title never get named because every turn bails
				// here before runPostTurn.
				a.tryAutoTitle(ctx, messages)
				emptyMsg := "model returned an empty response"
				emitEvent(ctx, ChatEvent{Type: "error", Data: map[string]any{"message": emptyMsg}})
				emitEvent(ctx, ChatEvent{Type: "done"})
				return emptyMsg
			}
			// Max-output truncation recovery (Phase 3): when the response
			// used ~all of the output budget AND has no tool calls, it was
			// almost certainly cut off mid-answer. Rather than deliver a
			// half-finished reply, retain what we have, nudge the model to
			// continue, and loop once. Borrowed from OpenSpace's
			// FORCE_TOOL_ON_MAX_OUTPUT_RECOVERY — same idea (the response
			// hit the cap, so make the model finish) without provider-side
			// finish_reason (FastClaw's Response has none, so we infer via
			// token usage). Capped at one retry via truncationRetried so a
			// model that keeps maxing out can't spin.
			if !truncationRetried && looksTruncated(resp, a.maxTokens) {
				truncationRetried = true
				slog.Warn("response likely truncated at max_tokens, requesting continuation",
					"agent", a.name, "output_tokens", resp.Usage.OutputTokens, "max_tokens", a.maxTokens)
				asst := provider.Message{Role: "assistant", Content: resp.Content, Thinking: resp.Thinking, Metadata: kbSourcesMetadata(kbSources), Timestamp: time.Now().UnixMilli(), RawAssistant: resp.RawAssistant}
				sess.Append(asst)
				emitEvent(ctx, ChatEvent{Type: "content", Data: map[string]any{"content": resp.Content}})
				recordIntermediate(resp.Content)
				messages = append(messages, asst)
				messages = append(messages, continuationNudge())
				continue
			}
			// Dangling action announcement: after the model has already run
			// tools this turn, it sometimes stops with "…：" (or repeats the
			// same trailing clause) and no tool calls, treating the half-
			// finished announcement as a final answer. Persist/emit what it
			// wrote and nudge it once to actually finish the work.
			if i > 0 && !danglingRetried && looksDanglingAction(resp.Content) {
				danglingRetried = true
				slog.Warn("model stopped at a dangling action announcement with no tool call, nudging once",
					"agent", a.name, "iteration", i+1)
				asst := provider.Message{Role: "assistant", Content: resp.Content, Thinking: resp.Thinking, Metadata: kbSourcesMetadata(kbSources), Timestamp: time.Now().UnixMilli(), RawAssistant: resp.RawAssistant}
				sess.Append(asst)
				emitEvent(ctx, ChatEvent{Type: "content", Data: map[string]any{"content": resp.Content}})
				recordIntermediate(resp.Content)
				messages = append(messages, asst)
				messages = append(messages, danglingActionNudge())
				continue
			}
			kbMeta := kbSourcesMetadata(kbSources)
			asst := provider.Message{Role: "assistant", Content: resp.Content, Thinking: resp.Thinking, Metadata: kbMeta, Timestamp: time.Now().UnixMilli(), RawAssistant: resp.RawAssistant}
			sess.Append(asst)
			emitEvent(ctx, ChatEvent{Type: "content", Data: map[string]any{"content": resp.Content, "metadata": kbMeta}})
			// End-of-turn steer race: a message buffered after the last
			// between-rounds drain but before we declare the turn done.
			// Fold it in and keep going instead of returning, so the
			// user's mid-flight instruction isn't deferred to a new turn.
			if steer := sess.DrainSteer(); len(steer) > 0 {
				// Carry the just-produced answer into the next LLM call
				// only when it has text. A no-text, no-tool-call
				// assistant message is an invalid turn for Anthropic
				// (an assistant turn needs a non-empty content block),
				// and this is the only path that would re-send one.
				recordIntermediate(resp.Content)
				if resp.Content != "" {
					messages = append(messages, asst)
				}
				messages = a.appendSteer(ctx, sess, messages, steer)
				continue
			}
			// todo.md gate: a terminal checklist is archived by the
			// runtime; one with open items sends the turn back for a
			// reconciliation round (see enforceTodoGate). The answer the
			// model just gave is already delivered and persisted — it rides
			// along into the next call so the model reconciles on top of it
			// instead of repeating it. Reconciliation needs edit_file to be
			// offered on the next call: when this turn dropped tools (failed
			// rounds, streak breaker, chat-only) asking would only burn rounds.
			if reminder := a.enforceTodoGate(ctx, chatterUID, todoRounds, toolOffered(callTools, "edit_file")); reminder != nil {
				todoRounds++
				recordIntermediate(resp.Content)
				if resp.Content != "" {
					messages = append(messages, asst)
				}
				messages = append(messages, *reminder)
				continue
			}
			if resp.Content != "" {
				replyParts = append(replyParts, resp.Content)
			}
			a.emitDone(ctx, sess)
			a.runPostTurn(ctx, msg, messages, messages[turnBase:], totalToolCalls, chatterMem, sess)
			return joinReplyParts(replyParts)
		}

		// Emit assistant content before tool calls if present
		if resp.Content != "" {
			emitEvent(ctx, ChatEvent{Type: "content", Data: map[string]any{"content": resp.Content}})
			recordIntermediate(resp.Content)
		}

		// Emit tool_call events
		for _, tc := range resp.ToolCalls {
			emitEvent(ctx, ChatEvent{Type: "tool_call", Data: map[string]any{
				"id":        tc.ID,
				"name":      tc.Function.Name,
				"arguments": tc.Function.Arguments,
			}})
		}

		assistantMsg := provider.Message{
			Role:         "assistant",
			Content:      resp.Content,
			ToolCalls:    resp.ToolCalls,
			Thinking:     resp.Thinking,
			Metadata:     kbSourcesMetadata(kbSources),
			Timestamp:    time.Now().UnixMilli(),
			RawAssistant: resp.RawAssistant,
		}
		sess.Append(assistantMsg)
		messages = append(messages, assistantMsg)

		// Loop detection: check before executing
		loopDetected := false
		for _, tc := range resp.ToolCalls {
			sig := toolCallSig{
				name: tc.Function.Name,
				hash: sha256.Sum256([]byte(tc.Function.Arguments)),
			}
			if sig.name == lastSig.name && sig.hash == lastSig.hash {
				consecutiveCount++
			} else {
				consecutiveCount = 1
				lastSig = sig
			}
			if consecutiveCount >= 3 {
				slog.Warn("tool loop detected", "agent", a.name, "tool", tc.Function.Name)
				loopDetected = true
				break
			}
		}
		if loopDetected {
			messages = breakOnLoopDetection(sess, messages, resp.ToolCalls)
			break
		}

		// Fire BeforeToolCall hooks
		for _, tc := range resp.ToolCalls {
			a.hooks.Run(ctx, &HookContext{
				AgentName: a.name,
				Point:     BeforeToolCall,
				ToolName:  tc.Function.Name,
				ToolArgs:  tc.Function.Arguments,
				Channel:   msg.Channel,
				AccountID: msg.AccountID,
				ChatID:    msg.ChatID,
				UserID:    a.ownerUserID,
			})
		}

		// Apply per-round parallel cap. The LLM decides how many
		// tool calls to emit; we cap how many run concurrently this
		// round. Overflow gets a synthetic "deferred" tool_result so
		// the model sees them as resolved (no orphan tool_use ids
		// that would poison the next API request) but without
		// content — naturally re-issuing them next round when it can
		// react to the executed batch's results. Effective default
		// is 0 = unlimited; users hit specific rate-limited APIs
		// (Brave free tier 1RPS, etc.) set it to 1 / 2 to force
		// strict serial / lightly-parallel execution.
		executeCalls := resp.ToolCalls
		// Auth gate (stage 3): split executeCalls into allowed vs.
		// blocked/prompted before running anything. Blocked calls get a
		// synthetic tool_result so every tool_use id stays paired;
		// prompted calls are parked on the session for /yes to drain.
		var authBlocked []toolCallResult
		authPrompted := false
		if a.authGate != nil {
			var blockedMap map[string]toolCallResult
			var promptDesc string
			executeCalls, blockedMap, promptDesc = a.filterAuthorizedCalls(sess, executeCalls)
			if promptDesc != "" {
				a.emitAuthPrompt(ctx, promptDesc, msg)
				authPrompted = true
			}
			for _, br := range blockedMap {
				authBlocked = append(authBlocked, br)
			}
		}
		// Apply the per-round parallel cap on the post-auth set so the cap
		// can't resurrect calls the gate just refused (the previous code
		// re-sliced resp.ToolCalls and overrode the gate's filtering).
		var deferredCalls []provider.ToolCall
		if a.maxParallelToolCalls > 0 && len(executeCalls) > a.maxParallelToolCalls {
			deferredCalls = executeCalls[a.maxParallelToolCalls:]
			executeCalls = executeCalls[:a.maxParallelToolCalls]
			slog.Info("deferring tool calls beyond parallel cap",
				"agent", a.name,
				"cap", a.maxParallelToolCalls,
				"deferred", len(deferredCalls),
			)
		}

		// Execute tools concurrently via SDK engine
		slog.Info("executing tools concurrently",
			"agent", a.name,
			"count", len(executeCalls),
		)
		results := a.engine.executeToolsConcurrently(ctx, a.registry, executeCalls, a.workspacePath, builtinAllowForMode(a.promptMode))
		// Merge auth-denied calls (each already paired to its tool_use id)
		// into the result set so the next API request is well-formed.
		results = append(results, authBlocked...)
		// Append synthetic deferred results so every original tool_use
		// id has a paired tool_result. The deferred message tells the
		// model exactly why it didn't run — it can re-issue next
		// round once it has the executed batch's results.
		for _, tc := range deferredCalls {
			results = append(results, toolCallResult{
				toolCallID: tc.ID,
				toolName:   tc.Function.Name,
				result: fmt.Sprintf(
					"Deferred — this turn's parallel-tool cap is %d, and you emitted %d. Re-issue this exact call next round if you still need it; you'll have the other tools' results to inform the decision then.",
					a.maxParallelToolCalls, len(resp.ToolCalls),
				),
			})
		}

		// Defensive backstop: pair results to tool_use ids by ID — NEVER by
		// position. The executed batch is a filtered subset (auth gate +
		// parallel cap + deferrals), so results[0] is not necessarily
		// resp.ToolCalls[0]: a mixed allow/blocked round would otherwise
		// attach tool results to the wrong ids and corrupt the session
		// history (and the next LLM request). Every original tool_use id
		// must receive a paired tool_result; orphans 400 the next request,
		// so any id without an executor response gets a synthesized failure.
		byID := make(map[string]toolCallResult, len(results))
		for _, r := range results {
			byID[r.toolCallID] = r
		}

		// Round-level failure detection: did EVERY result come back
		// as a 4xx/5xx HTTP error or executor error? Tracked here so
		// the next iteration can decide whether to drop tools.
		roundAllFailed := len(results) > 0
		// Process results
		for _, tc := range resp.ToolCalls {
			r, ok := byID[tc.ID]
			if !ok {
				r = toolCallResult{
					toolCallID: tc.ID,
					toolName:   tc.Function.Name,
					result:     "tool execution did not return a result",
					err:        fmt.Errorf("missing executor response for %s", tc.ID),
				}
			}
			totalToolCalls++
			resultContent, meta := extractToolMeta(r.result)
			resultContent = annotateReachability(r.toolName, resultContent, a.registry)

			// Hook: AfterToolCall
			a.hooks.Run(ctx, &HookContext{
				AgentName:      a.name,
				Point:          AfterToolCall,
				ToolName:       r.toolName,
				ToolResult:     resultContent,
				Error:          r.err,
				Channel:        msg.Channel,
				AccountID:      msg.AccountID,
				ChatID:         msg.ChatID,
				UserID:         a.ownerUserID,
				GoalSessionKey: a.registry.GoalSessionKey(),
				IsPlanMode:     isPlanMode(msg.Params),
				Source:         msg.Source,
			})

			if r.err != nil {
				slog.Warn("tool execution error",
					"agent", a.name,
					"name", r.toolName,
					"error", r.err,
				)
			}

			// Classify the result: did this single call fail? Records
			// it in the registry's per-turn failure map so a later
			// retry of the same args can be short-circuited (see
			// Registry.PriorFailure / web_fetch).
			thisFailed := isFailedToolResult(r.err, resultContent)
			if thisFailed {
				summary := r.err.Error()
				if summary == "" || summary == "<nil>" {
					summary = firstNonEmptyLine(resultContent)
				}
				a.registry.RecordToolFailure(r.toolName, tc.Function.Arguments, summary)
				resultContent = appendToolErrorTag(r.toolName, resultContent)
				// Per-tool consecutive-failure streak. Unlike
				// allFailedRounds (which resets on ANY round success),
				// this counts one tool's failures across rounds even
				// when sibling tools in the same round succeed — the
				// "web_search keeps 502ing while read_file works" shape
				// that allFailedRounds can't see.
				toolFailStreak[r.toolName]++
			} else {
				// One call in this round produced a real result —
				// the round as a whole isn't "all failed".
				roundAllFailed = false
				toolFailStreak[r.toolName] = 0
			}

			// Index in FTS if available
			if a.ftsStore != nil {
				_ = a.ftsStore.Index(a.name, msg.ChatID, "tool:"+r.toolName, resultContent, time.Now())
			}
			// Persist image_gen output to /workspace and rewrite the URLs so
			// generated images flow through the normal workspace-deliverable
			// path (gateway ships real bytes to IM; turn-end fallback covers a
			// reference the model forgot). Other tools' images are left alone.
			if r.toolName == "image_gen" {
				resultContent = a.persistImageGenOutput(ctx, msg.ChatID, msg.ProjectID, resultContent)
			}

			toolMsg := provider.Message{
				Role:       "tool",
				Content:    resultContent,
				ToolCallID: tc.ID,
				Name:       r.toolName,
				Metadata:   meta,
			}
			sess.Append(toolMsg)
			messages = append(messages, toolMsg)

			evt := map[string]any{
				"id":     tc.ID,
				"name":   r.toolName,
				"result": resultContent,
			}
			if meta != nil {
				evt["metadata"] = meta
			}
			emitEvent(ctx, ChatEvent{Type: "tool_result", Data: evt})
		}
		// Update consecutive-failed-rounds tally now that the whole
		// round's results have been processed. A single non-failure
		// resets it — the model just got useful info, give it room
		// to use it.
		if roundAllFailed {
			allFailedRounds++
		} else {
			allFailedRounds = 0
		}

		// Stop was pressed (or the caller went away) while tools ran: end
		// the turn now instead of folding steers and burning another LLM
		// call that llmRetry will immediately reject with context.Canceled.
		if ctx.Err() != nil {
			return a.failTurn(ctx, sess, msg.Lang, ctx.Err(), totalToolCalls)
		}

		// Auth-prompted round: end the turn here. The auth_prompt event
		// already rendered tappable /yes /no /auto /yolo buttons in the
		// UI; calling the LLM again would just relay the holding
		// tool_result as "请回复 /yes" text — burying the buttons under
		// a redundant agent bubble. /yes (or /no / /auto / /yolo) on
		// the next turn drains the parked calls via drainApprovedPending
		// and the LLM picks up with all results (allowed + authorized)
		// in context.
		if authPrompted {
			a.emitDone(ctx, sess)
			a.runPostTurn(ctx, msg, messages, messages[turnBase:], totalToolCalls, chatterMem, sess)
			return joinReplyParts(replyParts)
		}

		// Steering: messages that arrived while this tool round ran are
		// folded in here, between rounds, so the next LLM call sees them
		// and can change course.
		if steer := sess.DrainSteer(); len(steer) > 0 {
			messages = a.appendSteer(ctx, sess, messages, steer)
		}
	}

	slog.Warn("max tool iterations reached — forcing final delivery", "agent", a.name, "max", a.maxToolIterations)
	// Forced final delivery: one more LLM call with tools disabled and a
	// nudge that tells the model to synthesize what it has. Replaces the
	// old behavior of just returning a canned warning, which left users
	// with zero deliverable after a full iteration budget got burned.
	finalMessages := append(messages, capReachedNudge(a.maxToolIterations))
	if a.piiScrubEnabled {
		finalMessages = privacy.ScrubMessages(finalMessages, a.piiOpts)
	}
	finalContent := ""
	finalResp, finalErr := a.streamChatToResponseQuiet(ctx, finalMessages, nil)
	if finalErr == nil {
		finalContent = scrubLeakedToolCallContent(finalResp.Content)
		a.meterTokens(ctx, sess, finalResp.Usage, 0)
	}
	if finalContent == "" {
		// Synthesis call itself failed or returned empty — fall back to
		// the canned line so the user still gets *something* with the
		// badge attached.
		finalContent = fmt.Sprintf("I've reached the maximum number of tool iterations (%d) and couldn't synthesize a final response. The work above represents what I gathered before hitting the limit.", a.maxToolIterations)
	}
	capMeta := iterationCapMetadata(a.maxToolIterations)
	sess.Append(provider.Message{
		Role:      "assistant",
		Content:   finalContent,
		Metadata:  capMeta,
		Timestamp: time.Now().UnixMilli(),
	})
	emitEvent(ctx, ChatEvent{Type: "content", Data: map[string]any{
		"content":  finalContent,
		"metadata": capMeta,
	}})
	if finalContent != "" {
		replyParts = append(replyParts, finalContent)
	}
	a.emitDone(ctx, sess)
	a.runPostTurn(ctx, msg, messages, messages[turnBase:], totalToolCalls, chatterMem, sess)
	return joinReplyParts(replyParts)
}

// padLoopBreakOrphans synthesizes placeholder tool results for a round
// whose tool calls will never execute because loop detection broke out
// of the ReAct loop. Without this, the just-appended assistant(tool_calls)
// has no matching tool_result, and the forced final-delivery LLM call is
// rejected with 400 by strict providers (Anthropic / OpenAI-compatible)
// — the whole turn's work was lost to a canned error line.
func padLoopBreakOrphans(sess *session.Session, messages []provider.Message, calls []provider.ToolCall) []provider.Message {
	for _, tc := range calls {
		res := provider.Message{
			Role:       "tool",
			ToolCallID: tc.ID,
			Name:       tc.Function.Name,
			Content:    "not executed: loop detection stopped the turn (same tool called with identical arguments repeatedly)",
		}
		sess.Append(res)
		messages = append(messages, res)
	}
	return messages
}

// breakOnLoopDetection records how a loop-detected round ends: every call
// of the round gets a not-executed pad (see padLoopBreakOrphans), and only
// then the loop-detected warning. The order is load-bearing — the warning
// used to be appended between the assistant's tool_calls and the pads, and
// strict chat APIs reject a tool reply that does not directly follow the
// tool_calls it answers. Returns the live message list with both appended.
func breakOnLoopDetection(sess *session.Session, messages []provider.Message, calls []provider.ToolCall) []provider.Message {
	messages = padLoopBreakOrphans(sess, messages, calls)
	warnMsg := provider.Message{
		Role:    "system",
		Content: "Loop detected: you called the same tool with the same arguments 3 times. Please try a different approach.",
	}
	sess.Append(warnMsg)
	return append(messages, warnMsg)
}

// joinReplyParts joins accumulated assistant text segments with
// channels.SplitMessageMarker so manager.dispatchOutbound can deliver
// them as separate IM bubbles when AllowSplit is true. Channels
// without AllowSplit collapse the marker to a newline at dispatch
// time, so users still see every segment in one message instead of
// dropping all but the last.
func joinReplyParts(parts []string) string {
	out := parts[:0:0]
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return ""
	}
	if len(out) == 1 {
		return out[0]
	}
	return strings.Join(out, channels.SplitMessageMarker)
}

// isFailedToolResult is the agent loop's heuristic for "this tool
// returned nothing useful". Used both to populate the per-turn failure
// map (so a later identical call can be refused up front) and to drive
// the consecutive-failed-rounds short-circuit. We deliberately stay
// conservative — empty exec output is legit for many shell commands —
// and only flag the high-signal patterns: tool error, HTTP 4xx/5xx,
// or the `[Analyze the error above…]` envelope our wrapper appends to
// upstream failures.
func isFailedToolResult(err error, content string) bool {
	if err != nil {
		return true
	}
	c := strings.TrimSpace(content)
	if strings.HasPrefix(c, "HTTP 4") || strings.HasPrefix(c, "HTTP 5") {
		return true
	}
	if strings.Contains(c, "[Analyze the error above and try a different approach.]") {
		return true
	}
	return false
}

// firstNonEmptyLine returns the first non-empty line of s, trimmed
// and capped at 120 chars. Used to make a stash-friendly summary of a
// tool result when err.Error() is empty. (Named distinctly from
// skills.firstLine to avoid the duplicate declaration.)
func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(line) > 120 {
			return line[:120] + "…"
		}
		return line
	}
	return ""
}

// toolOffered reports whether name is in the tool list handed to the model
// on one call. Tools can be dropped mid-turn (all-failed kill-switch, per-tool
// streak breaker, forced final delivery), so "the agent has edit_file" is
// not the same as "the model can call it now".
func toolOffered(defs []provider.Tool, name string) bool {
	for i := range defs {
		if defs[i].Function.Name == name {
			return true
		}
	}
	return false
}

// hideTrippedTools removes any tool whose consecutive-failure streak has hit
// the limit from the LLM-bound tool list for this round, and records newly-
// tripped tool names so the caller can nudge the model about them. already
// carries tools that tripped on a prior round of the SAME turn so we don't
// re-nudge (and so a tool stays hidden once tripped). Returns the filtered
// tool slice and the accumulated tripped list.
//
// This is the per-tool counterpart to the allFailedRounds kill-switch:
// instead of dropping ALL tools when every round fails, it surgically hides
// just the one repeat-offender while leaving the rest available — the
// "web_search 502s five times but read_file works fine" shape that a
// whole-round counter can't isolate.
func hideTrippedTools(toolDefs []provider.Tool, streak map[string]int, limit int, already []string) ([]provider.Tool, []string) {
	if len(streak) == 0 {
		return toolDefs, already
	}
	trippedSet := make(map[string]bool, len(already))
	for _, n := range already {
		trippedSet[n] = true
	}
	// The gateway tools are never hidden, so a stale entry from a caller
	// cannot hide them either.
	delete(trippedSet, mcpInvokeToolName)
	delete(trippedSet, mcpSearchToolName)
	newlyTripped := []string{}
	for name, count := range streak {
		// The MCP disclosure gateway tools are never hidden: in deferred
		// mode they are the ONLY path to the whole catalog — hiding
		// mcp_invoke over a streak (often one flaky server behind it)
		// would orphan every deferred tool at once, where inline mode
		// hides just the offender. Skipping them here also keeps them out
		// of trippedTools, so the model is never told they are unavailable
		// while they still are.
		if name == mcpInvokeToolName || name == mcpSearchToolName {
			continue
		}
		if count >= limit && !trippedSet[name] {
			newlyTripped = append(newlyTripped, name)
			trippedSet[name] = true
		}
	}
	if len(newlyTripped) == 0 {
		// Still filter by the full trippedSet so tools that tripped in an
		// earlier round stay hidden this round.
		if len(already) == 0 {
			return toolDefs, already
		}
	}
	filtered := make([]provider.Tool, 0, len(toolDefs))
	for _, t := range toolDefs {
		if trippedSet[t.Function.Name] {
			continue
		}
		filtered = append(filtered, t)
	}
	return filtered, append(already, newlyTripped...)
}

// padOrphanToolResults lives on Session now (Session.PadOrphanToolResults
// in internal/session) — the turn-exit defers call it directly, and the
// crash-restart load path reuses the same walk to heal sessions whose
// last turn died with the daemon (see Session.healInterruptedTurn).

// msg is the InboundMessage that drove this turn — its (channel, account,
// chat, project) plus Source ride along on the HookContext so PostTurn
// hooks can route to session-scoped state and tell user-driven turns
// apart from runtime-originated ones (cron, heartbeat, sub-agent, goal
// continuation).
//
// chatterMem is the chatter-scoped Memory built at the top of the turn —
// auto-persist writes the extracted facts back through it so a visitor
// on a public agent accrues their *own* MEMORY.md / USER.md, not the
// owner's. nil falls back to the agent-scoped Memory (legacy behavior).
//
// Streaming (HandleMessageStream) and non-streaming (HandleMessage) both
// fire this. The streaming path calls it from inside the background
// goroutine that drains the SSE stream, after the final assistant
// message has been appended to the session — i.e. after the user's
// reply is fully on-record.
// runPostTurn runs the post-turn pipeline (FTS indexing, hooks, pending
// notices, auto-persist, summary extraction). newMsgs is the slice of
// messages this turn added to the working set — FTS indexes only those,
// never the full history.
func (a *Agent) runPostTurn(ctx context.Context, msg bus.InboundMessage, messages, newMsgs []provider.Message, toolCallCount int, chatterMem *Memory, sess *session.Session) {
	if chatterMem == nil {
		chatterMem = a.memory
	}
	a.turnCount.Add(1)

	// Index user/assistant messages in FTS. Only the turn's new messages:
	// the previous full-working-set scan re-INSERTed every historical
	// OriginUser message on every turn (FTSStore.Index is a blind INSERT
	// with no dedup), so index rows grew with the square of the
	// conversation length. Skip runtime-injected messages (e.g.
	// goal_context continuations) — they're synthetic audit prompts, not
	// searchable conversation content.
	if a.ftsStore != nil {
		for _, m := range newMsgs {
			if m.Origin != provider.OriginUser {
				continue
			}
			if m.Role == "user" || m.Role == "assistant" {
				_ = a.ftsStore.Index(a.name, "", m.Role, m.Content, time.Now())
			}
		}
	}

	// Fire PostTurn hooks
	a.hooks.Run(ctx, &HookContext{
		AgentName:      a.name,
		Point:          PostTurn,
		Messages:       messages,
		TurnCount:      int(a.turnCount.Load()),
		ToolCallCount:  toolCallCount,
		Workspace:      a.homePath,
		UserID:         a.ownerUserID,
		Channel:        msg.Channel,
		AccountID:      msg.AccountID,
		ChatID:         msg.ChatID,
		Source:         msg.Source,
		GoalSessionKey: a.registry.GoalSessionKey(),
		IsPlanMode:     isPlanMode(msg.Params),
	})

	// 10 事件触发 (拍板 2026-12-31): an explicit revision statement in the
	// user's message ("改成 X" / "no longer Y") means the turn that just
	// finished likely flipped a rule — queue a background incremental
	// summary instead of waiting for the idle sweep, so the stale summary
	// window shrinks from hours to one turn. User turns only; the
	// in-flight guard debounces concurrent triggers.
	if msg.Source == "" && revisionPattern.MatchString(msg.Text) {
		a.maybeExtractSummary(sess, "revision_event")
	}

	// Pending-skill notice: if skill_manage / skills_learner staged
	// anything during this turn (or earlier turns still awaiting
	// approval), surface it as an approval prompt. Gated on user-driven
	// sources so cron / heartbeat turns don't spam the chat — mirrors
	// goalTriggerHook's allowedContinuationSources gate.
	if allowedContinuationSources[msg.Source] {
		a.emitSkillPendingNotice(ctx, false)
	}

	// Auto-persist memory every N user turns OF THIS SESSION. The previous
	// agent-global turnCount diluted short sessions: a 2-3 turn
	// conversation whose feedback landed between global boundaries was
	// never sampled at all (LIFT eval: W1/W2 preference corrections
	// dropped because only W3's window happened to hit the boundary).
	// Counted from the messages runPostTurn already holds, so no extra
	// session bookkeeping is needed. Only OriginUser counts as a real turn:
	// the auto-query lane's [MEM]/[KB] context blocks are tagged
	// OriginInjected, so a recall-heavy session no longer inflates this.
	willFire := false
	sessionUserTurns := 0
	for _, m := range messages {
		if m.Role == "user" && m.Origin == provider.OriginUser {
			sessionUserTurns++
		}
	}
	if a.memoryCfg.AutoPersist.Enabled && a.memoryCfg.AutoPersist.EveryNTurns > 0 {
		willFire = sessionUserTurns > 0 && sessionUserTurns%a.memoryCfg.AutoPersist.EveryNTurns == 0
	}
	slog.Info("auto-persist gate",
		"agent", a.name,
		"enabled", a.memoryCfg.AutoPersist.Enabled,
		"turns", sessionUserTurns,
		"every_n_turns", a.memoryCfg.AutoPersist.EveryNTurns,
		"will_fire", willFire)
	if willFire {
		model := a.memoryCfg.AutoPersist.Model
		if model == "" {
			model = a.model
		}
		slog.Info("auto-persist firing", "agent", a.name, "model", model, "turns", sessionUserTurns, "messages", len(messages))
		go AutoPersistMemory(ctx, chatterMem, a.bgProvider(), model, messages)
	}

	// Auto-title: within the AfterRounds..AfterRounds+MaxTries window,
	// ask the LLM for a one-line summary and write it to sessions.title.
	// maybeAutoTitle bails when the title is already non-empty (user
	// renamed OR a previous run landed), so retries are cheap — one DB
	// lookup, no LLM. sessionUserTurns counts THIS session's user
	// messages from the in-memory slice runPostTurn already holds.
	// Auto-title: fire if the session has enough user turns. tryAutoTitle
	// is shared with the empty-response bail so a failed turn still names
	// the session — the title only needs the opening turns.
	a.tryAutoTitle(ctx, messages)

	// Skills learner
	if a.skillsLearner != nil {
		go func() {
			// Detach from the caller's ctx (request / taskTimeout) — the
			// turn ends right after this goroutine is launched, so the raw
			// ctx is cancelled within milliseconds and the extraction
			// silently died every time. Mirrors AutoPersistMemory's
			// WithoutCancel pattern (and maybeExtractSummary's 3-minute
			// cap since no parent deadline remains).
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
			defer cancel()
			if err := a.skillsLearner.MaybeExtract(c, messages, toolCallCount); err != nil {
				slog.Debug("skills learner error", "error", err)
			}
		}()
	}
}

// HandleMessageStream processes a message through the ReAct loop and returns
// a StreamReader for the final response. Tool call iterations use non-streaming Chat;
// the final text response uses ChatStream for true SSE streaming.
func (a *Agent) HandleMessageStream(ctx context.Context, msg bus.InboundMessage) *provider.StreamReader {
	// Same per-agent turn serialization as HandleMessage — the streaming
	// path runs the same bindSession rebind against shared state. handedOff
	// transfers turnMu + EndTurn ownership to streamFinalDeliveryAfterCap's
	// goroutine so they stay held until its final message is persisted.
	a.turnMu.Lock()
	handedOff := false
	defer func() {
		if !handedOff {
			a.turnMu.Unlock()
		}
	}()

	a.persistInboundImages(&msg)
	// Same lift-and-remove as HandleMessage's popLang site: recognized
	// keys must not survive into the Client Parameters blob.
	chatOnlyParam := popChatOnly(msg.Params)
	// Same per-send thinking toggle as HandleMessage — see there.
	if popThinkingOff(msg.Params) {
		ctx = provider.WithNoThinking(ctx)
	}
	// Regex hooks: intercept messages matching a pattern and execute CLI
	// instead of the LLM.
	if reply, hookName, matched, feedToLLM := a.matchRegexHooks(ctx, msg.Text); matched {
		a.handleRegexHookReply(ctx, msg, reply, hookName, feedToLLM)
		return a.stringStream(reply)
	}
	// Reuse setup logic from HandleMessage. Empty reply is "handled
	// but silent" — see the HandleMessage twin. Still emit a Done
	// chunk so callers waiting on the stream don't hang.
	if result := a.handleSlashCommand(msg); result.handled {
		if result.continueToLoop {
			// /yes (or /yolo with approved pending): emit the reply via
			// SSE so the user sees the "✅ authorized" ack, then fall
			// through to the streaming ReAct loop so drainApprovedPending
			// runs and the LLM continues with the authorized results.
			if result.reply != "" {
				emitEvent(ctx, ChatEvent{Type: "content", Data: map[string]any{"content": result.reply}})
			}
		} else {
			if result.refreshSkillPending {
				a.emitSkillPendingNotice(ctx, true)
			}
			ch := make(chan provider.StreamChunk, 2)
			go func() {
				ch <- provider.StreamChunk{Content: result.reply, Done: true}
				close(ch)
			}()
			return provider.NewStreamReader(ch)
		}
	}

	// Quota gate — mirrors the check in HandleMessage.
	if rejection := a.checkQuota(ctx); rejection != "" {
		return a.stringStream(rejection)
	}

	chatterUID := a.chatterUserID(msg)
	// Tag ctx so DBStore session writes stamp chatter_user_id — see
	// the HandleMessage path for the rationale.
	ctx = store.WithChannel(ctx, msg.Channel)
	slog.Info("turn: refreshing skills",
		"agent", a.name, "channel", msg.Channel, "chat_id", msg.ChatID, "user", chatterUID)
	a.refreshSkillsFromStore(chatterUID)
	sess := a.sessionForTurn(msg)
	// Same diag attribution as HandleMessage — see there.
	ctx = tools.WithDiagSessionKey(ctx, sess.SessionKey())
	a.maybeLazyRefreshSummary(ctx, sess)
	// Bind chatter onto sess so its ctx() embeds WithChatterUserID
	// for DBStore session writes — Session.ctx() rebuilds ctx from its
	// own fields, so the chatter has to live on sess itself.
	{
		prov, mdl := provider.SplitProviderModel(a.model)
		sess.SetProviderModel(prov, mdl)
	}
	a.bindSession(ctx, msg.Channel, msg.AccountID, msg.ChatID, sess.SessionKey(), msg.ProjectID)
	a.registry.SetCallerIsAdmin(a.singleUser || a.isAdminChatter(msg))
	a.registry.SetCallerHostTrusted(a.isAdminChatter(msg))
	slog.Info("diag: identity gate (stream)", "agent", a.agentID, "singleUser", a.singleUser, "isAdmin", a.isAdminChatter(msg), "channel", msg.Channel, "msgUserID", msg.UserID, "ownerUserID", a.ownerUserID)
	a.registry.SetGoalSessionKey(sess.SessionKey())
	// Per-user file writes (USER.md / MEMORY.md) need to land in the
	// per-turn chatter's row, not the UserSpace owner — see
	// Registry.systemFileUserID for the routing rule.

	// Same orphan-tool_use safety net as HandleMessage. The streaming path
	// previously lacked this, so loop detection (which appends an assistant
	// tool_use + a system warn and breaks without ever running tools) and
	// any other premature exit between sess.Append(assistantMsg) and tool
	// result append left orphaned tool_use ids in the session. The next
	// turn's API request — especially against Anthropic-compat endpoints
	// like DeepSeek's /anthropic — then 400s with "tool_use ids were found
	// without tool_result blocks immediately after".
	defer sess.PadOrphanToolResultsAndMarkAborted(session.ToolResultStoppedNote)

	// Turn lifecycle, mirroring HandleMessage: without BeginTurn the
	// streaming turn never looks in-flight, so SteerWeb/SteerInbound's
	// PushSteerIfActive always failed (steer degraded into a queued
	// second turn) and the failure-sweep's TryBeginTurn probe could
	// interleave a replay with this running turn.
	if msg.Source == bus.SourceFailureRetry {
		if !sess.TryBeginTurn() {
			slog.Info("failure replay skipped — user turn in flight",
				"agent", a.name, "session", sess.SessionKey())
			return a.stringStream("")
		}
	} else {
		sess.BeginTurn()
		sess.SetTurnOrigin(msg.SteerOrigin())
	}
	defer func() {
		if !handedOff {
			a.flushLeftoverSteer(sess)
		}
	}()

	// Reset per-turn tool failure tracking — see the StartTurn note in
	// HandleMessage: without it, PriorFailure short-circuits leak across
	// turns on the streaming path too.
	a.registry.StartTurn()

	a.hooks.Run(ctx, &HookContext{AgentName: a.name, Point: BeforeSystemPrompt, UserID: a.ownerUserID})
	chatterMem := a.memory
	// C3 (拍板 2026-12-31): system prompt renders MEMORY.md / USER.md from
	// the session-start snapshot — same contract as HandleMessage; new
	// entries ride the tail [MEM-UPDATE] injection below instead.
	memSnapshot := a.sessionMemSnapshot(sess, chatterUID, chatterMem)
	systemPrompt := a.ctxBuilder.BuildSystemPromptAsSnapshotted(chatterUID, chatterMem, sessionStartTime(sess), memSnapshot)
	a.logSystemPromptFingerprint(msg.Channel, msg.ChatID, chatterUID, systemPrompt)
	a.hooks.Run(ctx, &HookContext{AgentName: a.name, Point: AfterSystemPrompt, UserID: a.ownerUserID})

	// Store raw user message — buildUserMessage handles multi-image
	// flatten + senderMetadata. Group msgs keep their `[SenderName]:`
	// prefix (applied in buildUserMessage); DMs stay bare.
	// Project card: register this session in the shared PROJECT.md and
	// inject the orientation snapshot on the session's first turn
	// (no-op outside projects / once history exists).
	a.injectProjectCard(ctx, sess, msg.ProjectID, msg.Text)
	userMsg := buildUserMessage(msg, a.model)
	sess.Append(userMsg)

	sessionMsgs := sess.GetMessages()
	threshold := a.compactionThresholdNow(systemPrompt)
	// A forked session's LLM context is parent prefix + working set, so
	// the prefix eats part of the window — lower the trigger threshold
	// by the prefix's estimated tokens so B compacts its own working set
	// earlier instead of letting prefix+workset blow past the window.
	// The prefix itself is a read-only snapshot and is never pruned.
	if prefix := sess.ParentPrefixMessages(); len(prefix) > 0 {
		if pt := EstimateTokens(prefix); pt > 0 && threshold > pt {
			threshold -= pt
		}
	}
	compactResult, err := CompactMessages(sessionMsgs, a.homePath, a.bgProvider(), a.model, threshold, measuredTriggerTokens(sess, threshold))
	if err != nil {
		slog.Warn("compaction error", "agent", a.name, "error", err)
	}
	if compactResult != nil && compactResult.Pruned {
		logCompactionCacheImpact(sess.LastUsage(), compactResult)
		sess.ReplaceMessages(compactResult.Messages)
		sessionMsgs = compactResult.Messages
		// Persist a topic summary so cross-session recall captures long
		// conversations the user never explicitly /compact'd or /new'd.
		a.maybeExtractSummary(sess, "auto-compaction")
		// Persist compaction notice (方案 B) + emit SSE event — Phase 3 Task 1.
		if compactResult.TokensBefore > 0 {
			text, meta := buildCompactionNotice(compactResult)
			sess.Append(provider.Message{
				Role:      "assistant",
				Content:   text,
				Metadata:  map[string]any{"compactionNotice": meta},
				Timestamp: time.Now().UnixMilli(),
			})
			emitEvent(ctx, ChatEvent{Type: "compaction_notice", Data: map[string]any{
				"content":        text,
				"before":         meta["before"],
				"after":          meta["after"],
				"retained_turns": meta["retained_turns"],
			}})
			// Broadcast notice text to IM channels (web session receives it
			// via the SSE event above; IM has no SSE so we push via the
			// outbound bus). Sent before the ReAct loop starts so the user
			// sees the notice before the agent's reply. Non-blocking send:
			// a full outbound queue drops the notice rather than stalling
			// the agent loop — matches sendMediaFiles pattern.
			if msg.Channel != "web" && isIMChannel(msg.Channel) && a.messageBus != nil {
				select {
				case a.messageBus.Outbound <- bus.OutboundMessage{
					Channel:   msg.Channel,
					AccountID: msg.AccountID,
					ChatID:    msg.ChatID,
					Text:      text,
				}:
				default:
					slog.Warn("outbound channel full, dropping compaction notice", "agent", a.name)
				}
			}
		}
	}

	messages := make([]provider.Message, 0, len(sessionMsgs)+4)
	messages = append(messages, provider.Message{Role: "system", Content: systemPrompt})
	if hints := renderChannelHints(msg, a.splitReplies); hints != "" {
		messages = append(messages, provider.Message{Role: "system", Content: hints})
	}
	if senderMsg := renderSender(msg); senderMsg != "" {
		messages = append(messages, provider.Message{Role: "system", Content: senderMsg})
	}
	if paramsMsg := renderClientParams(msg.Params); paramsMsg != "" {
		messages = append(messages, provider.Message{Role: "system", Content: paramsMsg})
	}
	if reminder := renderChatbotPersistenceReminder(a.promptMode, a.displayName, chatterMem.LoadUserFile(), chatterMem.LoadMemory()); reminder != "" {
		messages = append(messages, provider.Message{Role: "system", Content: reminder})
	}
	if msg.Source == bus.SourceCron {
		messages = append(messages, provider.Message{Role: "system", Content: cronTriggerGuidance})
	}
	if prefix := sess.ParentPrefixMessages(); len(prefix) > 0 {
		sessionMsgs = append(prefix, sessionMsgs...)
	}
	messages = append(messages, withConversationGapContext(sessionMsgs)...)

	// C3 tail freshness: entries auto-persisted to MEMORY.md / USER.md
	// after the session snapshot was taken are announced here (ephemeral,
	// runtime-injected — never persisted into the session) instead of
	// rewriting the system prompt. The snapshot keeps the prefix cacheable;
	// this keeps new memory visible in the same turn.
	if notice := renderMemoryUpdateNotice(memSnapshot, a.memoryFileReader(chatterUID, chatterMem)); notice != "" {
		messages = append(messages, provider.Message{Role: "user", Content: notice, Origin: provider.OriginInjected})
	}

	// Pure-conversation mode: read-only recall tools at most, plus the
	// tail anti-hallucination reminder. See chatOnlyTools /
	// chatOnlyReminderFor for the policy.
	toolDefs, chatOnly := a.chatOnlyTools(sess, chatOnlyParam)
	if chatOnly {
		messages = append(messages, provider.Message{Role: "system", Content: chatOnlyReminderFor(toolDefs)})
	}

	type toolCallSig struct {
		name string
		hash [32]byte
	}
	var lastSig toolCallSig
	consecutiveCount := 0
	totalToolCalls := 0
	var kbSources []kb.KnowledgeSource // cached [K#] citation sources from this turn's KB retrieval
	ctx = kb.WithSourcesAccumulator(ctx, &kbSources)
	ctx = kb.WithSourceOrigin(ctx, kb.SourceOrigin{SessionID: sess.Key(), Seq: len(messages)}) // L1 dedup: same session+seq = rewrite of captured content
	citedMemos := make(map[int64]bool)
	ctx = tools.WithCitedSummaries(ctx, &citedMemos)

	// Drain user-authorized pending calls (/yes, /yolo) BEFORE the loop.
	totalToolCalls += a.drainApprovedPending(ctx, sess, &messages)

	// Same turnBase snapshot as HandleMessage — see the comment there.
	turnBase := len(messages)

	// ReAct loop - use Chat for tool iterations
	for i := 0; i < a.maxToolIterations; i++ {
		hcBefore := &HookContext{AgentName: a.name, Point: BeforeModelCall, Messages: messages, Source: msg.Source, Channel: msg.Channel, AccountID: msg.AccountID, ChatID: msg.ChatID, UserID: a.ownerUserID, ChatOnly: chatOnly, SessionKey: sess.Key()}
		a.hooks.Run(ctx, hcBefore)
		if len(kbSources) == 0 && len(hcBefore.KnowledgeSources) > 0 {
			kbSources = hcBefore.KnowledgeSources
		}

		// KB auto-query hook: strict-mode SkipLLM short-circuit (stream
		// the prebuilt answer) + adopt rewritten messages (augment mode).
		if hcBefore.SkipLLM {
			ch := make(chan provider.StreamChunk, 2)
			ch <- provider.StreamChunk{Content: hcBefore.PrebuiltContent}
			ch <- provider.StreamChunk{Done: true}
			close(ch)
			return provider.NewStreamReader(ch)
		}
		messages = hcBefore.Messages

		// PII scrub snapshot for the dump only — the actual call's scrub
		// happens inside the callLLMWithPTLRecovery callback. Mirrors the
		// non-streaming path: without it the OpenAI-compatible streaming
		// endpoint silently bypassed the piiScrubbing privacy switch.
		dumpMessages := messages
		if a.piiScrubEnabled {
			dumpMessages = privacy.ScrubMessages(messages, a.piiOpts)
		}
		dumpLLMRequest(a.name, a.model, dumpMessages, toolDefs)
		// Same PTL recovery as the non-streaming path: compact + retry on
		// context-length overflow so a long task survives instead of dying.
		var resp *provider.Response
		var ptlCompacted bool
		// bgProvider 是 round-trip 包装(出站 scrub + 返回 restore):这条
		// 流式端点的 ReAct 迭代不经 streamChatToResponseWithOptions 装配点
		// (每轮用阻塞 Chat 是刻意的 —— 答案已由预调用生成,再走 ChatStream
		// 会二次生成二次计费),双向隐私处理收进包装一处;此路径无
		// llm_call_diag,不违反"diag 不落真值"的顺序约束。
		resp, messages, ptlCompacted, err = a.callLLMWithPTLRecovery(ctx, messages, toolDefs, func(ctx context.Context, msgs []provider.Message, tools []provider.Tool) (*provider.Response, error) {
			return a.bgProvider().Chat(ctx, msgs, tools, a.model, a.maxTokens, a.temperature)
		})

		hcAfter := &HookContext{AgentName: a.name, Point: AfterModelCall, Messages: messages, Response: resp, Error: err, StartTime: hcBefore.StartTime, Channel: msg.Channel, AccountID: msg.AccountID, ChatID: msg.ChatID, UserID: a.ownerUserID, GoalSessionKey: a.registry.GoalSessionKey()}
		a.hooks.Run(ctx, hcAfter)

		if err != nil {
			slog.Error("LLM chat failed after retries", "agent", a.name, "error", err)
			return a.stringStream(a.failTurn(ctx, sess, msg.Lang, err, totalToolCalls))
		}
		if ptlCompacted {
			// The PTL shrinkage must survive this turn — otherwise every
			// subsequent turn reloads the oversized session and re-pays
			// the compaction LLM call.
			persistPTLCompaction(sess, messages)
			// messages was replaced with the compacted slice; see the
			// matching turnBase reset in HandleMessage.
			turnBase = 0
		}
		a.meterTokens(ctx, sess, resp.Usage, 0)
		sess.SetLastUsage(resp.Usage)
		a.maybeRecoverToolCalls(resp)

		if !resp.HasToolCalls() {
			asstMsg := provider.Message{Role: "assistant", Content: resp.Content, Thinking: resp.Thinking, Metadata: kbSourcesMetadata(kbSources), Timestamp: time.Now().UnixMilli(), RawAssistant: resp.RawAssistant}
			// End-of-turn steer race (mirrors HandleMessage): a message
			// buffered while the final Chat ran folds in and keeps the loop
			// going instead of being parked unseen after the answer.
			if steer := sess.DrainSteer(); len(steer) > 0 {
				if resp.Content != "" {
					messages = append(messages, asstMsg)
				}
				messages = a.appendSteer(ctx, sess, messages, steer)
				continue
			}
			// Final response. The answer was ALREADY fully generated by
			// the pre-call Chat above — feeding the same messages through
			// ChatStream regenerated the entire answer a second time,
			// wasting the full output and billing it twice. Emit the
			// existing answer as a single delta instead (trade-off: no
			// incremental token streaming on this endpoint's final
			// answers; correctness, persistence and metering unchanged —
			// resp.RawAssistant also replays byte-identically next turn,
			// which the stream-chunk path could not guarantee for
			// DeepSeek thinking mode).
			//
			// Persist + run PostTurn BEFORE HandleMessageStream's defers
			// release turnMu and EndTurn (stringStream's channel is
			// buffered, so it never blocks on the caller draining first).
			outReader := a.stringStream(resp.Content)
			sess.Append(asstMsg)
			// Runtime half of the todo.md lifecycle, archive only (no
			// reconciliation round on this endpoint — its single stream
			// can only carry one answer).
			a.archiveTodoIfTerminal(ctx, chatterUID)
			a.runPostTurn(ctx, msg, append(messages, asstMsg), []provider.Message{asstMsg}, totalToolCalls, chatterMem, sess)
			return outReader
		}

		// Tool calls - process concurrently via SDK engine
		assistantMsg := provider.Message{
			Role:         "assistant",
			Content:      resp.Content,
			ToolCalls:    resp.ToolCalls,
			Thinking:     resp.Thinking,
			Metadata:     kbSourcesMetadata(kbSources),
			Timestamp:    time.Now().UnixMilli(),
			RawAssistant: resp.RawAssistant,
		}
		sess.Append(assistantMsg)
		messages = append(messages, assistantMsg)

		// Loop detection
		loopDetected := false
		for _, tc := range resp.ToolCalls {
			sig := toolCallSig{
				name: tc.Function.Name,
				hash: sha256.Sum256([]byte(tc.Function.Arguments)),
			}
			if sig.name == lastSig.name && sig.hash == lastSig.hash {
				consecutiveCount++
			} else {
				consecutiveCount = 1
				lastSig = sig
			}
			if consecutiveCount >= 3 {
				slog.Warn("tool loop detected", "agent", a.name, "tool", tc.Function.Name)
				loopDetected = true
				break
			}
		}
		if loopDetected {
			messages = breakOnLoopDetection(sess, messages, resp.ToolCalls)
			break
		}

		// Fire BeforeToolCall hooks
		for _, tc := range resp.ToolCalls {
			a.hooks.Run(ctx, &HookContext{AgentName: a.name, Point: BeforeToolCall, ToolName: tc.Function.Name, ToolArgs: tc.Function.Arguments, Channel: msg.Channel, AccountID: msg.AccountID, ChatID: msg.ChatID, UserID: a.ownerUserID})
		}

		// Auth gate: split into allowed vs. blocked/prompted. Blocked
		// calls get a synthetic tool_result; prompted calls park on the
		// session for /yes to drain next turn.
		streamCalls := resp.ToolCalls
		var authBlocked []toolCallResult
		authPrompted := false
		if a.authGate != nil {
			var blockedMap map[string]toolCallResult
			var promptDesc string
			streamCalls, blockedMap, promptDesc = a.filterAuthorizedCalls(sess, streamCalls)
			if promptDesc != "" {
				a.emitAuthPrompt(ctx, promptDesc, msg)
				authPrompted = true
			}
			for _, br := range blockedMap {
				authBlocked = append(authBlocked, br)
			}
		}
		// Execute tools concurrently via SDK engine
		results := a.engine.executeToolsConcurrently(ctx, a.registry, streamCalls, a.workspacePath, builtinAllowForMode(a.promptMode))
		results = append(results, authBlocked...)
		totalToolCalls += len(results)

		// Pair results to tool_use ids by ID — never by position: the
		// executed batch is a filtered subset (auth gate), so results[0]
		// is not necessarily resp.ToolCalls[0] and position zip would
		// attach results to the wrong ids in any mixed allow/blocked round.
		byID := make(map[string]toolCallResult, len(results))
		for _, r := range results {
			byID[r.toolCallID] = r
		}
		for _, tc := range resp.ToolCalls {
			r, ok := byID[tc.ID]
			if !ok {
				r = toolCallResult{
					toolCallID: tc.ID,
					toolName:   tc.Function.Name,
					result:     "tool execution did not return a result",
					err:        fmt.Errorf("missing executor response for %s", tc.ID),
				}
			}
			resultContent, meta := extractToolMeta(r.result)
			resultContent = annotateReachability(r.toolName, resultContent, a.registry)
			// Gate the structured-failure tag behind isFailedToolResult so that
			// successful results containing broad classifier substrings
			// ("port 5030", "timeout 5s config", "http 4xx docs") are NOT
			// mis-tagged. Mirrors the main (non-streaming) path's gate at loop.go:2737.
			if isFailedToolResult(r.err, resultContent) {
				resultContent = appendToolErrorTag(r.toolName, resultContent)
			}
			a.hooks.Run(ctx, &HookContext{AgentName: a.name, Point: AfterToolCall, ToolName: r.toolName, ToolResult: resultContent, Error: r.err, Channel: msg.Channel, AccountID: msg.AccountID, ChatID: msg.ChatID, UserID: a.ownerUserID, GoalSessionKey: a.registry.GoalSessionKey(), IsPlanMode: isPlanMode(msg.Params), Source: msg.Source})

			if r.err != nil {
				slog.Warn("tool execution error", "agent", a.name, "name", r.toolName, "error", r.err)
			}
			if r.toolName == "image_gen" {
				resultContent = a.persistImageGenOutput(ctx, msg.ChatID, msg.ProjectID, resultContent)
			}

			toolMsg := provider.Message{Role: "tool", Content: resultContent, ToolCallID: tc.ID, Name: r.toolName, Metadata: meta}
			sess.Append(toolMsg)
			messages = append(messages, toolMsg)
		}

		if ctx.Err() != nil {
			return a.stringStream(a.failTurn(ctx, sess, msg.Lang, ctx.Err(), totalToolCalls))
		}

		// Auth-prompted round: end the turn here. The auth_prompt event
		// already rendered tappable /yes /no /auto /yolo buttons in the
		// UI; calling the LLM again would just relay the holding
		// tool_result as "请回复 /yes" text — burying the buttons under
		// a redundant agent bubble. Mirrors the HandleMessage fix.
		if authPrompted {
			a.emitDone(ctx, sess)
			a.runPostTurn(ctx, msg, messages, messages[turnBase:], totalToolCalls, chatterMem, sess)
			return a.stringStream("")
		}

		// Between-rounds steering, mirroring HandleMessage.
		if steer := sess.DrainSteer(); len(steer) > 0 {
			messages = a.appendSteer(ctx, sess, messages, steer)
		}
	}

	slog.Warn("max tool iterations reached — streaming forced final delivery", "agent", a.name, "max", a.maxToolIterations)
	handedOff = true
	return a.streamFinalDeliveryAfterCap(ctx, msg, messages, messages[turnBase:], sess, totalToolCalls, chatterMem, func() {
		a.flushLeftoverSteer(sess)
		a.turnMu.Unlock()
	})
}

// streamFinalDeliveryAfterCap runs one extra ChatStream with tools
// disabled and a synthesis nudge, then persists the assistant message
// with iteration-cap metadata so the chat UI can badge the bubble.
// onDone releases the caller's turn claim once the background stream
// goroutine has persisted the final message (or immediately on the
// synchronous fallback path).
func (a *Agent) streamFinalDeliveryAfterCap(ctx context.Context, inboundMsg bus.InboundMessage, messages, newMsgs []provider.Message, sess *session.Session, toolCallCount int, chatterMem *Memory, onDone func()) *provider.StreamReader {
	capMeta := iterationCapMetadata(a.maxToolIterations)
	finalMessages := append(messages, capReachedNudge(a.maxToolIterations))
	// Under the first-token watchdog: a stalled stream used to hold this
	// final synthesis open until the client went away. It now closes with
	// no content, and the empty-content fallback in the goroutine below
	// is delivered instead. The watchdog outlives this function (the
	// goroutine drains the stream), so it is stopped there, not deferred
	// here.
	sr, watchdog, cancelStream, err := a.openWatchedStream(ctx, a.provider, finalMessages, nil)
	// 隐私恢复通道: 这条路径的 chunk 直发用户, 过恢复
	// 后再转发。
	if a.piiScrubEnabled {
		sr = privacy.RestoreStreamReader(sr)
	}
	if err != nil {
		// Streaming endpoint failed — persist+emit a fallback line
		// with the badge so the user still gets the signal.
		fallback := fmt.Sprintf("I've reached the maximum number of tool iterations (%d) and couldn't synthesize a final response. The work above represents what I gathered before hitting the limit.", a.maxToolIterations)
		fallbackMsg := provider.Message{Role: "assistant", Content: fallback, Metadata: capMeta, Timestamp: time.Now().UnixMilli()}
		sess.Append(fallbackMsg)
		emitEvent(ctx, ChatEvent{Type: "content", Data: map[string]any{"content": fallback, "metadata": capMeta}})
		sess.CloseSteer()
		a.runPostTurn(ctx, inboundMsg, append(messages, fallbackMsg), append(newMsgs, fallbackMsg), toolCallCount, chatterMem, sess)
		onDone()
		return a.stringStream(fallback)
	}

	outCh := make(chan provider.StreamChunk, 64)
	outReader := provider.NewStreamReader(outCh)
	go func() {
		// Registered first so it runs LAST (LIFO): turnMu + EndTurn stay
		// held until the final message is persisted and PostTurn finishes.
		defer onDone()
		defer close(outCh)
		defer watchdog.stop()
		defer cancelStream()
		var full strings.Builder
		var thinking, thinkingSig string
		var rawAssistant json.RawMessage
		var streamUsage provider.Usage
		for {
			chunk, ok := sr.Next()
			if !ok {
				break
			}
			watchdog.mark()
			if chunk.Content != "" {
				full.WriteString(chunk.Content)
			}
			if chunk.Thinking != "" {
				thinking = chunk.Thinking
			}
			if chunk.ThinkingSignature != "" {
				thinkingSig = chunk.ThinkingSignature
			}
			if len(chunk.RawAssistant) > 0 {
				rawAssistant = chunk.RawAssistant
			}
			if chunk.Usage.InputTokens > 0 || chunk.Usage.OutputTokens > 0 ||
				chunk.Usage.CacheReadTokens > 0 || chunk.Usage.CacheCreationTokens > 0 {
				streamUsage = chunk.Usage
			}
			select {
			case outCh <- chunk:
			case <-ctx.Done():
				return
			}
		}
		a.meterTokens(ctx, sess, streamUsage, 0)
		content := full.String()
		// 逐 chunk 恢复(RestoreStreamReader)对跨 chunk 切裂的占位符
		// 无能为力(整 token 正则要求完整 token 落在同一 chunk);落库前
		// 对拼装全文补一次,幂等,终态物化点收口。
		if a.piiScrubEnabled {
			content = privacy.Restore(content)
		}
		if content == "" {
			content = fmt.Sprintf("I've reached the maximum number of tool iterations (%d) and couldn't synthesize a final response. The work above represents what I gathered before hitting the limit.", a.maxToolIterations)
		}
		finalMsg := provider.Message{
			Role:      "assistant",
			Content:   content,
			Thinking:  thinking,
			Metadata:  capMeta,
			Timestamp: time.Now().UnixMilli(),
		}
		switch {
		case len(rawAssistant) > 0:
			finalMsg.RawAssistant = rawAssistant
		case thinking != "":
			if raw, err := json.Marshal(map[string]string{
				"type":      "thinking",
				"thinking":  thinking,
				"signature": thinkingSig,
			}); err == nil {
				finalMsg.RawAssistant = raw
			}
		}
		sess.Append(finalMsg)
		// Out-of-band content event so SSE subscribers + chat_events
		// archive carry the cap-reached flag — chunks themselves don't
		// have a metadata field, so we publish it once here.
		emitEvent(ctx, ChatEvent{Type: "content", Data: map[string]any{
			"content":  "",
			"metadata": capMeta,
		}})
		sess.CloseSteer()
		// Fire PostTurn so AutoPersist (and any future PostTurn hook)
		// runs on the streaming path too — see the no-tool-calls
		// branch in HandleMessageStream for the rationale.
		a.runPostTurn(ctx, inboundMsg, append(messages, finalMsg), append(newMsgs, finalMsg), toolCallCount, chatterMem, sess)
	}()
	return outReader
}

// extractToolMeta strips a FC_META prefix (if present) from a tool result and
// returns the remaining content plus the parsed metadata. Today the only
// signal is whether exec ran in a sandbox. Keeping the helper shared so all
// tool-result handoff paths emit the same shape to the frontend.
func extractToolMeta(result string) (string, map[string]any) {
	if strings.HasPrefix(result, tools.MetaSandboxPrefix) {
		return strings.TrimPrefix(result, tools.MetaSandboxPrefix), map[string]any{"sandbox": true}
	}
	return result, nil
}

// writtenPathRE matches the path token in write_file / deliver_file result
// strings ("Written N bytes to <path>" / "Delivered N bytes to <path>").
// The leading verb alternation keeps it permissive across phrasings while
// the capture group is the raw path token.
var writtenPathRE = regexp.MustCompile(`(?:to|→|->)\s+(\S+)`)

// env_missing 的恢复提示按失败形态分开：缺命令和缺文件的修法不同，
// 混成一句通用话会把模型引向错误的那条。实例（线上 2026-12-05）：模型用
// 沙盒脚本把截图写到 /tmp/check.png，再让宿主侧的 vision 按同一路径读，
// 得到 "no such file or directory"，随后照着"换替代命令"的提示空转。
const (
	// 缺命令 / 缺 Python 模块：补装优先。
	hintMissingCommand = "执行环境里没有这个命令或模块。Python 包用 pip install 补装；系统命令若沙盒镜像未内置，就换已内置的替代命令（如 Windows 用 powershell 替代 bash），并在答复里说明缺的是什么；都不行再跳过该步并告知用户，或调 deliver_file 投递已有产物"
	// 缺文件，路径不在沙盒临时目录：多半是路径本身不对。
	hintMissingFile = "这个路径上没有文件。先核对路径是否写错；若文件是沙盒 exec 的脚本写出来的，注意写到 /tmp 等沙盒本地目录的产物，沙盒外的工具（vision、read_file 等）读不到——要让它们可读，请把文件写到 /workspace 下（exec 的当前目录就在其中），再以 /workspace/<相对路径> 引用；确实拿不到再跳过该步并告知用户，或调 deliver_file 投递已有产物"
	// 缺文件，且路径在沙盒临时目录：文件系统不一致。
	hintSandboxScratchFile = "找不到的文件在沙盒临时目录（/tmp 等）下：那是沙盒自己的文件系统，沙盒外的工具（vision、read_file 等）按同一路径读不到它。让脚本把产物写到 /workspace 下（exec 的当前目录就在其中），再以 /workspace/<相对路径> 引用后重试；确实拿不到再跳过该步并告知用户，或调 deliver_file 投递已有产物"
	// exec 在沙盒内部读 /tmp 缺文件：多半是沙盒空闲回收重建清空了 /tmp。
	hintExecScratchMissing = "找不到的文件在沙盒临时目录（/tmp 等）下：exec 本身就在沙盒内运行，这通常是因为沙盒空闲回收重建后 /tmp 已被清空（或生成它的上一步脚本未成功运行），不要再尝试修改或读取已丢失的 /tmp 脚本。请把完整脚本与中间产物直接写到 /workspace（exec 当前工作目录）下重新执行；确实拿不到再跳过该步并告知用户"
)

// sandboxScratchPathRE matches the scratch directories a sandboxed script
// typically writes to (/tmp, /var/tmp, /dev/shm). They live in the sandbox's
// own filesystem — only the workspace mount is shared with the host-side
// tools. The leading delimiter keeps "/tmpfoo" and Windows drive paths out.
var sandboxScratchPathRE = regexp.MustCompile(`(?:^|[\s"'(=])(?:/var/tmp|/dev/shm|/tmp)(?:/|\b)`)

// shNotFoundRE matches the dash/ash form of a missing command
// ("sh: 1: cupsfilter: not found"); bash's "command not found" is a plain
// substring signal. Anchored on the shell prefix so an "HTTP 404: Not Found"
// line stays in the external category.
var shNotFoundRE = regexp.MustCompile(`\b(?:ba)?sh: (?:[^:\n]*: )?[^\s:]+: not found`)

// missingCommand reports whether a lowercased failure text says a command or
// Python module is not installed.
func missingCommand(c string) bool {
	return strings.Contains(c, "command not found") ||
		strings.Contains(c, "executable file not found") ||
		strings.Contains(c, "not recognized as an internal or external command") ||
		strings.Contains(c, "no module named") ||
		strings.Contains(c, "modulenotfounderror") ||
		shNotFoundRE.MatchString(c)
}

// missingFile reports whether a lowercased failure text says a file does not
// exist at the path it was opened with (Go/os and Python's errno text, plus
// the two Windows messages os.Stat surfaces there).
func missingFile(c string) bool {
	return strings.Contains(c, "no such file") ||
		strings.Contains(c, "cannot find the file specified") ||
		strings.Contains(c, "cannot find the path specified")
}

// envMissingHint picks the recovery sentence(s) for the shapes present in
// the failure text. A result carrying both (a script whose converter binary
// is absent, then its output file) gets both, command first.
func envMissingHint(content string) string {
	return envMissingHintFor("", content)
}

func envMissingHintFor(toolName, content string) string {
	c := strings.ToLower(content)
	var parts []string
	if missingCommand(c) {
		parts = append(parts, hintMissingCommand)
	}
	if missingFile(c) {
		if sandboxScratchPathRE.MatchString(content) {
			if toolName == "exec" {
				parts = append(parts, hintExecScratchMissing)
			} else {
				parts = append(parts, hintSandboxScratchFile)
			}
		} else {
			parts = append(parts, hintMissingFile)
		}
	}
	return strings.Join(parts, " 另外：")
}

// classifyToolError 对失败的工具结果文本做分类 + recovery 提示。
// 非失败文本（无 error 信号）返回 ("", "")。纯函数，便于测试。
func classifyToolError(content string) (category, hint string) {
	return classifyToolErrorFor("", content)
}

// appendToolErrorTag appends the structured failure category + recovery hint
// to a failed tool result, leaving non-failure texts untouched.
func appendToolErrorTag(toolName, content string) string {
	if cat, hint := classifyToolErrorFor(toolName, content); cat != "" {
		return content + "\n[失败类别: " + cat + "] [可恢复: " + hint + "]"
	}
	return content
}

func classifyToolErrorFor(toolName, content string) (category, hint string) {
	c := strings.ToLower(content)
	switch {
	case missingCommand(c) || missingFile(c):
		return "env_missing", envMissingHintFor(toolName, content)
	case strings.Contains(c, "permission denied") ||
		strings.Contains(c, "access is denied") ||
		strings.Contains(c, "access denied"):
		return "permission", "权限不足；确认路径/权限，或换可见域内路径"
	case strings.Contains(c, "service unavailable") ||
		strings.Contains(c, "503") || strings.Contains(c, "500 internal") ||
		strings.Contains(c, "upstream_error") || strings.Contains(c, "timeout") ||
		strings.Contains(c, "context deadline exceeded") ||
		strings.Contains(c, "http 5") || strings.Contains(c, "http 4"):
		return "external", "外部服务错误；可退避重试、换备用服务，或告知用户稍后再试"
	case strings.Contains(c, "invalid argument") ||
		strings.Contains(c, "missing required") ||
		strings.Contains(c, "parse args") || strings.Contains(c, "bad request"):
		return "logic", "参数/逻辑错误；检查参数格式、路径合法性，或换实现方式"
	default:
		return "", ""
	}
}

// annotateReachability 对落盘型工具产物判定可见性，不可见则追加裁决行。
// 纯函数，便于测试。只在 SideWritesFile 工具上生效；其他工具原样返回。
func annotateReachability(toolName, resultContent string, reg *tools.Registry) string {
	if reg.SideEffectOf(toolName) != tools.SideWritesFile {
		return resultContent
	}
	visibleRoot := reg.UserRoot()
	var notes []string
	for _, m := range writtenPathRE.FindAllStringSubmatch(resultContent, -1) {
		p := strings.TrimRight(m[1], ".,;:\"'")
		visible, _ := reg.ReachabilityVerdict(p)
		if !visible {
			notes = append(notes, fmt.Sprintf(
				"[产物 %s 不在用户可见域 %s；可调 deliver_file(src=%q) 投递到可见域供用户查看]",
				p, visibleRoot, p))
		}
	}
	if len(notes) == 0 {
		return resultContent
	}
	return resultContent + "\n" + strings.Join(notes, "\n")
}

// capReachedNudge is the system message we append before the forced
// final delivery turn. Spells out two things: (a) tools are disabled
// for this call so don't try, (b) deliver the structured output the
// user asked for from whatever was already gathered, marking gaps
// explicitly rather than skipping fields. The model was generally
// burning the entire budget on exploration without ever circling back
// to synthesis — surfacing the constraint explicitly is the cheapest
// nudge that produces a usable artifact.
// looksTruncated is the Phase-3 heuristic for "the model hit max_tokens and
// got cut off mid-answer". Prefer the provider's authoritative finish
// reason ("length" for OpenAI-compat, "max_tokens" for Anthropic); when the
// provider omitted it, fall back to inferring from token usage: when
// maxTokens is set and the response consumed ≥90% of it without emitting
// any tool calls, the answer was very likely truncated. Conservative on
// purpose — the downside of a false positive is one harmless "please
// continue" round; the downside of a false negative is a half-delivered
// reply. The 90% floor avoids firing on ordinary long answers that happen
// to use a lot of tokens but still finished cleanly well under the cap.
func looksTruncated(resp *provider.Response, maxTokens int) bool {
	if resp == nil {
		return false
	}
	if resp.HasToolCalls() {
		// A truncated tool_call is a different (and trickier) failure —
		// Phase 3 only handles text truncation. Tool-call truncation
		// surfaces as a JSON-parse failure in the executor and is
		// already classified by classifyToolError.
		return false
	}
	if resp.FinishReason == "length" || resp.FinishReason == "max_tokens" {
		return true
	}
	if maxTokens <= 0 {
		return false
	}
	out := resp.Usage.OutputTokens
	if out <= 0 {
		// Provider didn't report usage — can't infer, don't fire.
		return false
	}
	return out >= maxTokens*9/10
}

// looksDanglingAction reports whether a no-tool-call assistant reply reads
// as an unfinished action announcement rather than a complete answer:
//
//	(a) it ends with a colon ("：" or ":"), optionally followed by closing
//	    markdown emphasis/backticks/quotes — the model said it was about to
//	    do something and then stopped; or
//	(b) it ends with the exact same short clause (4–60 runes) repeated
//	    back-to-back twice.
//
// Used only after tool calls have already run this turn, as a nudge trigger.
func looksDanglingAction(content string) bool {
	s := strings.TrimSpace(content)
	if s == "" {
		return false
	}
	// (a) trailing colon, allowing closing markdown/quotes after it.
	tail := strings.TrimRight(s, " \t\r\n*_`\"'”’")
	if r, _ := utf8.DecodeLastRuneInString(tail); r == '：' || r == ':' {
		return true
	}
	// (b) exact same clause repeated back-to-back twice.
	r := []rune(s)
	n := len(r)
	maxClause := 60
	if n/2 < maxClause {
		maxClause = n / 2
	}
	for l := 4; l <= maxClause; l++ {
		start := n - 2*l
		if start > 0 {
			prev := r[start-1]
			if !unicode.IsSpace(prev) && !strings.ContainsRune("。！？!?：:，,；;…", prev) {
				continue
			}
		}
		clause := string(r[start : start+l])
		if clause != string(r[start+l:n]) || strings.TrimSpace(clause) == "" {
			continue
		}
		return true
	}
	return false
}

// danglingActionNudge is the transient user message appended when the model
// stops at an action announcement ("…：") with no tool calls after already
// running tools this turn. Non-persisted (messages-only) like
// continuationNudge.
func danglingActionNudge() provider.Message {
	return provider.Message{
		Role:    "user",
		Content: "Your previous message stopped at an action announcement (ending in a colon or a repeated clause) without calling any tool, so the announced work was never done. Do not stop mid-sentence: immediately call the appropriate tool to carry out the announced work, or, if the work is already complete, deliver the full final result to the user now.",
	}
}

// continuationNudge is the system message appended after a truncated
// assistant reply so the model finishes it on the next round. The just-
// produced (partial) assistant message is already in `messages` before this
// nudge, so the model sees its own cutoff text and can pick up exactly
// where it stopped rather than restarting the answer.
func continuationNudge() provider.Message {
	return provider.Message{
		Role:    "system",
		Content: "Your previous response appears to have been cut off by the maximum output length. Continue exactly where you left off — do not repeat what you already wrote, just complete the remaining content and finish the answer.",
	}
}

// emptyResponseNudge is the system message appended when the model returns
// a completely empty response (no text, no tool calls). The empty turn is
// deliberately NOT recorded in `messages` — there is nothing to continue
// from — so the nudge asks for a direct answer from what the model already
// gathered this turn. Mirrors continuationNudge's transient lifecycle
// (messages-only, never persisted to the session).
func emptyResponseNudge() provider.Message {
	return provider.Message{
		Role:    "system",
		Content: "Your previous response came back completely empty (no text and no tool calls), so the user received nothing and is still waiting. Answer the user's latest message now in plain text using the information you already have from this turn. Do not call any more tools unless the answer is impossible without one, and do not return an empty response again.",
	}
}

func capReachedNudge(maxIterations int) provider.Message {
	return provider.Message{
		Role: "system",
		Content: fmt.Sprintf(
			"You've used all %d tool-call iterations available for this turn. Tools are now disabled for this final response — do not attempt to call any. Synthesize what you've already gathered into the most complete deliverable you can: if the user asked for a structured artifact (table, list, ICP summary, email drafts, etc.), produce it now from the existing tool results. For any fields you couldn't resolve, mark them as 'unknown' / 'not found' / 'partial' rather than dropping rows or skipping the structure — give the user something usable plus an honest note about what's missing. Do not apologize without delivering content.",
			maxIterations,
		),
	}
}

// iterationCapMetadata is the assistant-side metadata stamped on the
// forced final-delivery message so the UI can badge the bubble. Kept
// as a constructor so the key name stays canonical across the streaming
// and non-streaming paths.
func iterationCapMetadata(maxIterations int) map[string]any {
	return map[string]any{
		"iterationCapReached": true,
		"iterationCapValue":   maxIterations,
	}
}

// stringStream creates a StreamReader that yields a single string.
func (a *Agent) stringStream(text string) *provider.StreamReader {
	ch := make(chan provider.StreamChunk, 2)
	go func() {
		ch <- provider.StreamChunk{Content: text, Done: true}
		close(ch)
	}()
	return provider.NewStreamReader(ch)
}

// HomePath returns the agent's home directory (identity/metadata).
func (a *Agent) HomePath() string {
	return a.homePath
}

// SplitReplies returns the effective per-agent split-reply setting
// — used by the gateway when constructing OutboundMessage so the WeChat
// adapter knows whether to honor SplitMessageMarker. Populated at
// agent boot from the merged config (per-agent override else system
// WeChatCfg.SplitReplies); refreshed on UpdateConfig.
func (a *Agent) SplitReplies() bool {
	return a.splitReplies
}

// RegisteredTools returns the live tool registry projection — name +
// description + source — for the dashboard's Tools tab. Reflects what
// THIS agent currently has loaded: built-ins always, plus any MCP or
// plugin tools attached at boot / hot-reload. Order is stable (builtins
// first, then MCP, then plugin, sorted by name within each group).
//
// Returns the FULL registry. Mode-based filtering happens client-side
// in the dashboard so the operator can see "what would be active in
// chatbot mode" without committing.
func (a *Agent) RegisteredTools() []tools.ToolInfo {
	if a.registry == nil {
		return nil
	}
	return a.registry.RegisteredTools()
}

// chatbotBuiltinAllowlist is the curated set of built-in tools exposed
// to the LLM in chatbot mode. Picked for IM-native companion / customer-
// support / role-play products:
//
//   - image_gen     : self-generated images (registered only if a
//     provider is configured; absence is fine)
//   - tts           : voice messages (same conditional registration)
//   - write_file    : persist USER.md / MEMORY.md when the LLM learns
//     something worth keeping. Routing in
//     systemFileUserID sends USER.md/MEMORY.md to the
//     per-chatter row, so each chatter accrues their
//     own profile / memory. Path resolution rejects
//     arbitrary paths via identityFileBlocked +
//     workspace scoping, so this isn't a general
//     "let the chatbot write anywhere" hole — just
//     the canonical per-chatter notes.
//   - edit_file     : same rationale; preferred over write_file when
//     surgically updating MEMORY.md so the model
//     doesn't accidentally clobber prior entries.
//
// Notably absent: `read_file` / `list_dir` — chatbot mode shouldn't
// browse the filesystem; USER.md / MEMORY.md content is already loaded
// into the system prompt by the bootstrap pass, so read tools would
// only enable poking at things the chatter shouldn't see. apply_patch
// is also out (multi-file batch is agent-mode territory).
//
// Notably absent — the `message` tool. The main reply is emitted via
// the LLM's normal `content` channel (the gateway's task callback turns
// that into an OutboundMessage automatically) and multi-bubble output
// uses SplitMessageMarker inline, not tool calls. Letting `message`
// into chatbot mode tempts the LLM into agent-style "I'll send a
// 'thinking...' message first, then my real reply" patterns that look
// jarring in a companion product. Operators who need OOB messaging
// (cron-triggered greetings, multi-recipient broadcasts) should fall
// back to `agent` mode or write a plugin.
//
// 03b 审计 #5 (2026-12-31): the three memory tools ARE included now. The
// old note excluded memory_search because it scanned
// <workspace>/memory/logs/*.jsonl — but since the DB-backed recall rewire
// it queries conversation_summaries, which chatbot sessions write too
// (idle sweep + /new persist summaries for every session). Excluding it
// made chatbot agents structurally unable to recall cross-session
// context, so the model defaulted to "I have no memory of you" despite a
// populated memory store. Read-only recall tools are safe here; they
// scope by agent, not by persona.
//
// Still absent: scheduling (create_cron_job), delegation (delegate_task),
// start_app_preview — agent-loop machinery that doesn't belong in a
// chat persona. Add new built-ins here only when they're universally
// useful for chatbot products; everything else belongs in a plugin.
var chatbotBuiltinAllowlist = []string{
	"image_gen",
	"tts",
	"write_file",
	"edit_file",
	// Read-only cross-session recall: memory_search (summaries),
	// memory_fetch (full summary bodies), fetch_messages (verbatim
	// archive rows behind a pointer). See the audit note above.
	"memory_search",
	"memory_fetch",
	"fetch_messages",
	// set_timezone keeps "their local time" right for chat (greetings,
	// "晚安" timing) — chatbots need it as much as full agents do.
	"set_timezone",
	// Web tools let the chatbot answer real-time questions (weather,
	// news, prices, etc.) without requiring full agent mode.
	"web_search",
	"web_fetch",
	// exec + load_skill let the chatbot invoke installed skills
	// (e.g. image generation, data lookup). Skills are the primary
	// extension mechanism — without exec the chatbot can't run them.
	"exec",
	"load_skill",
	// share_file hands a generated artifact (audio/image/HTML) to
	// consumers that can't log in — chatbots on smart speakers and IM
	// need it for exactly the deliverable-and-play flow.
	"share_file",
}

// builtinAllowForMode returns the built-in tool name allowlist for the
// given prompt mode. Plugin / MCP tools are always included regardless
// — see Registry.DefinitionsForMode. nil means "all built-ins";
// []string{} means "no built-ins"; a non-empty slice means "only these".
func builtinAllowForMode(mode string) []string {
	switch mode {
	case config.PromptModeChatbot:
		return chatbotBuiltinAllowlist
	case config.PromptModeCustomize:
		return []string{} // explicit empty — no built-ins
	default: // agent (or empty/unknown — defaults to agent for back-compat)
		return nil // nil = all built-ins exposed
	}
}

// WorkspacePath returns the agent's working directory for user-facing files.
func (a *Agent) WorkspacePath() string {
	return a.workspacePath
}

// chatterLocation resolves the effective timezone for a chatter via
// scope prefs (chatter pref → agent default → system default). Server-
// local when no relational store is wired or nothing is configured —
// the legacy single-tenant behavior. Passed to the ContextBuilder as
// the tzResolver so the system prompt's date line renders in the
// chatter's wall clock; the cron tool runs the same resolution at
// job-creation time.
func (a *Agent) chatterLocation(chatterUID string) *time.Location {
	// USER.md is the chatter-authoritative source: the deployment clock is
	// UTC and inbound timestamps are UTC, so the only place the chatter's
	// real timezone lives is what they (or the agent) recorded in their
	// profile — "东八区", "UTC+8", "Asia/Shanghai". Parse it and let it win
	// over the DB prefs, so editing USER.md is enough to fix the clock
	// without also having to run set_timezone.
	if a.memory != nil {
		if profile := a.memory.LoadUserFile(); profile != "" {
			if loc := scope.LocationFromText(profile); loc != nil {
				return loc
			}
		}
	}
	if a.dataStore == nil {
		return time.Local
	}
	tz := scope.Timezone(context.Background(), a.dataStore, chatterUID, a.agentID)
	return scope.LoadLocationOrLocal(tz)
}

const conversationGapThreshold = 24 * time.Hour

// withConversationGapContext keeps message bodies clean while still telling
// the model when the latest turn resumes a stale conversation. Timestamps stay
// in message metadata and are never rendered as user-visible text.
//
// It also filters out compaction-notice bubbles (UI-only assistant turns whose
// text would otherwise reach the LLM as a fake assistant turn and pollute
// context); Metadata itself is stripped by provider serializers, but the
// Content would still leak.
func withConversationGapContext(msgs []provider.Message) []provider.Message {
	filtered := make([]provider.Message, 0, len(msgs))
	for _, m := range msgs {
		if _, ok := m.Metadata["compactionNotice"]; ok {
			continue
		}
		filtered = append(filtered, m)
	}
	msgs = filtered

	if len(msgs) < 2 {
		return msgs
	}
	latest := msgs[len(msgs)-1]
	if latest.Role != "user" || latest.Timestamp <= 0 {
		return msgs
	}

	var previousTimestamp int64
	for i := len(msgs) - 2; i >= 0; i-- {
		if msgs[i].Timestamp > 0 && (msgs[i].Role == "user" || msgs[i].Role == "assistant") {
			previousTimestamp = msgs[i].Timestamp
			break
		}
	}
	gap := time.Duration(latest.Timestamp-previousTimestamp) * time.Millisecond
	if previousTimestamp == 0 || gap < conversationGapThreshold {
		return msgs
	}

	note := fmt.Sprintf(
		"Conversation timing context: the latest user message arrived after %s of inactivity. "+
			"Treat it as a resumed conversation in the current moment. Use earlier messages as background, "+
			"but do not assume their time-sensitive situation is still current and do not repeat an earlier answer unless the user asks for it. "+
			"Keep this timing context silent; do not mention the gap or report timestamps.",
		formatConversationGap(gap),
	)
	out := make([]provider.Message, 0, len(msgs)+1)
	out = append(out, provider.Message{Role: "system", Content: note})
	out = append(out, msgs...)
	return out
}

func formatConversationGap(gap time.Duration) string {
	days := int(gap / (24 * time.Hour))
	if days >= 2 {
		return fmt.Sprintf("about %d days", days)
	}
	return "more than a day"
}

// UpdateConfig updates the agent's runtime config (model, temperature, etc.)
func (a *Agent) UpdateConfig(rc config.ResolvedAgent) {
	a.model = rc.Model
	a.maxTokens = rc.MaxTokens
	a.temperature = rc.Temperature
	a.maxToolIterations = rc.MaxToolIterations
	a.maxParallelToolCalls = rc.MaxParallelToolCalls
	a.language = rc.Language
	// Phase 2 compaction fields — keep in sync with buildAgent injection.
	a.contextWindow = rc.ContextWindow
	a.compactionMode = rc.CompactionMode
	a.compactionThreshold = rc.CompactionThreshold
	// Sandbox flags drive the system prompt's "Working Directory" / "home
	// dir" description and the sandbox-capabilities block. Without this
	// propagation an agent that existed before sandbox was enabled keeps
	// telling the LLM its home is the host absolute path, even after the
	// executor itself has been swapped to Docker — model dutifully calls
	// list_dir /Users/idoubi/.fluctio/agents/<id>/agent and 404s in the
	// container.
	a.ctxBuilder.sandboxEnabled = rc.Sandbox.Enabled
	a.ctxBuilder.sandboxBackend = rc.Sandbox.Backend
	// Propagate per-agent prompt mode updates from dashboard saves.
	// Without this, an operator switching an agent to chatbot mode in
	// the UI would have to restart the binary for the change to take
	// effect. The tool filter follows promptMode automatically via
	// builtinAllowForMode at request time, so no separate hot-reload
	// hook is needed for the tool surface.
	a.promptMode = rc.PromptMode
	a.ctxBuilder.SetPromptMode(rc.PromptMode)
	// Per-agent WeChat split-replies. Nil override = keep whatever the
	// system layer initialized at boot (don't reset to false). Non-nil
	// = authoritative for this agent.
	if rc.SplitReplies != nil {
		a.splitReplies = *rc.SplitReplies
	}
}

// chatterUserID picks the per-message chatter identity, falling back
// to the agent owner when the inbound message doesn't carry one
// (legacy channels, system-injected events, …). This is what we use
// as the per-user skills bucket key and the sandbox bind-mount target,
// so two different chatters of the same agent each see their own
// personal skill set and write installs into their own host dir.
// sessionTriple returns the (channel, accountID, chatID, projectID)
// arguments for sessions.Get. When SharedIdentity is enabled on the
// inbound message, the triple is replaced with a virtual one so all
// channels converge on the same session.
func sessionTriple(msg bus.InboundMessage, projectID string) (string, string, string, string) {
	ch, acc, cid := msg.SessionTriple()
	return ch, acc, cid, projectID
}

func (a *Agent) chatterUserID(msg bus.InboundMessage) string {
	// Single-user flatten: every chatter is the owner. Kept as a thin
	// shim so call sites compile while the surrounding chatter plumbing
	// (sandbox.WithUserID / memory.WithUserID / registry.SetChatterUserID)
	// is removed in follow-up commits.
	return a.ownerUserID
}

// buildSkillGate projects a loaded-skill slice into the gate map that
// load_skill consumes. We build this from the SAME []Skill that
// BuildSkillsSummary already read from — so load_skill's gating banner
// always matches the system-prompt catalog (single source of truth:
// SkillsLoader → CheckGating). Re-calling LoadSkills here would parse
// frontmatter twice and could race with a concurrent OSS sync.
func buildSkillGate(skills []Skill) map[string]tools.SkillGate {
	if len(skills) == 0 {
		return nil
	}
	out := make(map[string]tools.SkillGate, len(skills))
	for _, s := range skills {
		if !s.Gated && s.OnMissing == "" {
			continue
		}
		out[s.Name] = tools.SkillGate{
			Gated:     s.Gated,
			Reason:    s.GateReason,
			OnMissing: s.OnMissing,
		}
	}
	return out
}

// registerSkillManage wires the Phase 4 write-approval gate: skill_manage
// stages edits into skills-pending/ and they stay NOT live until approved.
// The parser closure re-uses parseFrontmatterFromBytes + CheckGating so the
// tool result echoes the same gating verdict the system-prompt catalog and
// load_skill use. Boot, per-turn refresh, and reload all call this — the
// three sites must stay identical, which is exactly why they share one body.
func registerSkillManage(r *tools.Registry, homePath string) {
	tools.RegisterSkillManage(r, homePath, "/skill approve",
		func(b []byte) *tools.SkillManifest {
			fm := parseFrontmatterFromBytes(b)
			if fm == nil {
				return nil
			}
			var meta *SkillMetadata
			if fm.Metadata.Kind != 0 {
				meta = parseMetadata(&fm.Metadata)
			}
			gated, reason := CheckGating(meta)
			return &tools.SkillManifest{
				Name:        fm.Name,
				Description: fm.Description,
				Gated:       gated,
				GateReason:  reason,
			}
		})
}

// refreshSkillsFromStore mirrors OSS-hosted skills (global, per-agent,
// and per-user) to the local filesystem and rebuilds the skills summary
// baked into the system prompt. Called at the top of every turn so a skill
// uploaded after pod start — or on a sibling replica — becomes visible here
// on the next message instead of requiring a pod restart.
//
// Without an object store there is nothing to hydrate; the refresh then
// compares an on-disk fingerprint against the skill set the catalog was
// last built from and rebuilds only when it changed (a skill added, edited,
// or removed by hand, the CLI, or the upload UI). See skillsFingerprint for
// what the hash covers — host-side gating state (installed binaries, env
// vars) is NOT part of it, so a skill gated on a requirement satisfied
// later still needs an explicit reload.
//
// userID identifies whose per-user skill bucket to merge into the set;
// pass the chatter (not the agent owner) so a skill chatter A installs
// is visible only to chatter A even when both chat the same agent. Empty
// disables the per-user layer.
func (a *Agent) refreshSkillsFromStore(userID string) {
	loader := NewSkillsLoaderWithGlobal(a.homeDir, a.homePath, a.skillsCfg, a.globalSkillsCfg)
	if a.workspaceStore == nil {
		// Single-pod: no hydrate, so only rebuild when the on-disk skill
		// set changed since the catalog was last built.
		fp := skillsFingerprint(loader.AllSkillDirs())
		if fp == a.skillsFingerprint {
			return
		}
		a.skillsFingerprint = fp
	} else {
		loader.WithObjectStore(a.workspaceStore, a.agentID)
	}
	skills := loader.LoadSkills()
	summary := loader.BuildSkillsSummary(skills)
	// The summary swap must not race the /btw side question's system-prompt
	// snapshot, which reads the builder under bindMu from outside turnMu.
	a.bindMu.Lock()
	a.ctxBuilder.SetSkillsSummary(summary)
	a.bindMu.Unlock()
	tools.RegisterLoadSkill(a.registry, loader.AllSkillDirs(), buildSkillGate(skills))
	// Phase 4 write-approval gate: same wiring as the boot-time site above;
	// a.homePath == rc.Home (the agent home containing skills/).
	registerSkillManage(a.registry, a.homePath)
	// Per-turn fingerprint of the skill set the system prompt will
	// ship. Lets us diff IM vs web for the same (agent, chatter) and
	// confirm — or rule out — that agent-scope skills are reaching
	// every channel. count==bundled-only is the "missing agent skills"
	// signature.
	names := make([]string, 0, len(skills))
	for _, s := range skills {
		names = append(names, s.Name)
	}
	slog.Info("skills summary refreshed",
		"agent", a.name, "agentID", a.agentID, "user", userID,
		"count", len(skills), "summary_bytes", len(summary), "names", names)
}

// ReloadWorkspaceFiles re-reads workspace .md files (SOUL.md, AGENTS.md, etc.)
// and rebuilds the context builder.
func (a *Agent) ReloadWorkspaceFiles() {
	if a.memoryStore != nil {
		a.memory = NewMemoryWithStoreForUser(a.homePath, a.memoryStore, a.ownerUserID, a.name)
	} else {
		a.memory = NewMemory(a.homePath)
	}
	// Rebuild skills summary. When a workspace store is configured,
	// LoadSkills first hydrates global + per-agent + per-user skill dirs
	// from object storage so skills uploaded on another replica (or
	// post-boot on this one) become visible.
	loader := NewSkillsLoaderWithGlobal(a.homeDir, a.homePath, a.skillsCfg, a.globalSkillsCfg)
	if a.workspaceStore != nil {
		loader.WithObjectStore(a.workspaceStore, a.agentID)
	}
	skills := loader.LoadSkills()
	skillsSummary := loader.BuildSkillsSummary(skills)
	// Record what this reload just baked in so the next per-turn refresh
	// doesn't rebuild the identical catalog a second time. Only consulted
	// without an object store (refreshSkillsFromStore's local branch), so
	// object-store deployments skip the extra scan.
	if a.workspaceStore == nil {
		a.skillsFingerprint = skillsFingerprint(loader.AllSkillDirs())
	}
	tools.RegisterLoadSkill(a.registry, loader.AllSkillDirs(), buildSkillGate(skills))
	// Phase 4 write-approval gate: same wiring as the boot-time site above.
	registerSkillManage(a.registry, a.homePath)
	a.ctxBuilder = NewContextBuilder(a.homePath, a.memory, skillsSummary)
	a.ctxBuilder.SetWorkspace(a.workspacePath)
	a.ctxBuilder.SetPromptMode(a.promptMode)
	a.ctxBuilder.SetDisplayName(a.displayName)
	// Preserve Store-backed identity reads across reload; without this,
	// Postgres-mode pods silently fall back to pod-local filesystem.
	// userID must also be re-pinned — the DB store requires a non-empty
	// user_id to scope the SOL/IDENTITY/AGENTS reads, and without it
	// the ContextBuilder's loadFile pass would fail on every shared
	// identity file after a reload (manifest as an "agent without a
	// name/soul" greeting).
	if a.memoryStore != nil {
		a.ctxBuilder.store = a.memoryStore
		a.ctxBuilder.agentID = a.agentID
		a.ctxBuilder.userID = a.ownerUserID
	}
	// Chatter-timezone date line — same re-apply rule as the Store
	// wiring above: the rebuilt ContextBuilder starts with a nil
	// resolver and would silently fall back to server-local time.
	if a.dataStore != nil {
		a.ctxBuilder.SetTimezoneResolver(a.chatterLocation)
	}
}

// downloadMediaURL fetches a media URL (图床, e.g. image_gen output) with a
// timeout and returns the bytes. Used by fetchImageBytes for inbound image
// attachments (data: URLs are base64-decoded separately in fetchImageBytes).
// SSRF-guarded client + the attachment size cap: the URL comes from message
// content / tool output, either of which an attacker can influence.
func downloadMediaURL(url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := attachmentFetchClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxAttachmentBytes+1))
}

// mcpSafeName mirrors mcp.prefixToolName's server-name sanitization so the
// agent loop can reverse-resolve a server config from a prefixed MCP tool
// name without reaching into the mcp package's unexported helper. Keep in
// sync with mcp.prefixToolName when changing that.
func mcpSafeName(server string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' {
			return r
		}
		return '_'
	}, server)
}

// lookupMCPServer 反查 toolName（形如 mcp_<safeServer>_<raw>）所属的 server
// 配置。返回 ("", 零值) 表示未匹配——调用方应回退到 SideExternal 默认启发式。
// 由于 safeServer 把非字母数字字符也替换成 '_'，server 名本身包含 '_' 时理论
// 上会有歧义；按 a.mcpServers 的 key 顺序取首个匹配前缀。生产配置中 server
// 名通常唯一可识别（如 "Playwright"、"zread"），歧义极低。
func lookupMCPServer(toolName string, servers map[string]config.MCPServerConfig) (string, config.MCPServerConfig) {
	for name, cfg := range servers {
		if strings.HasPrefix(toolName, "mcp_"+mcpSafeName(name)+"_") {
			return name, cfg
		}
	}
	return "", config.MCPServerConfig{}
}

// mcpDefaultEffect 决定一个 MCP 工具的副作用：
//
//	cfg.ToolEffects[rawToolName]  >  cfg.Effect  >  启发式
//
// 启发式：toolName 小写包含 "screenshot" / "browser_take"（Playwright 截图类）
// 视为 SideWritesFile（annotateReachability 会检查其产物是否在可见域）；
// 其余 MCP 工具默认 SideExternal。
// rawToolName = 去掉 "mcp_<safeServer>_" 前缀。
func mcpDefaultEffect(serverName, toolName string, cfg config.MCPServerConfig) tools.SideEffect {
	raw := strings.TrimPrefix(toolName, "mcp_"+mcpSafeName(serverName)+"_")
	if e, ok := cfg.ToolEffects[raw]; ok {
		// 显式 "pure" 才生效；其他无法识别的值（parseSideEffect 默认 SidePure）
		// 视为未配置，继续向后回退。
		if se := parseSideEffect(e); se != tools.SidePure || e == "pure" {
			return se
		}
	}
	if cfg.Effect != "" {
		return parseSideEffect(cfg.Effect)
	}
	low := strings.ToLower(toolName)
	if strings.Contains(low, "screenshot") || strings.Contains(low, "browser_take") {
		return tools.SideWritesFile
	}
	return tools.SideExternal
}

// parseSideEffect 把配置中的字符串副作用声明映射到 SideEffect 枚举。
// 无法识别的值返回 SidePure（与零值一致；mcpDefaultEffect 会区分 "pure" 与
// 未配置）。
func parseSideEffect(s string) tools.SideEffect {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "writes_file":
		return tools.SideWritesFile
	case "emits_inline":
		return tools.SideEmitsInline
	case "external":
		return tools.SideExternal
	default:
		return tools.SidePure
	}
}
