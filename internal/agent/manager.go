package agent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/fluctio-ai/fluctio/internal/agent/tools"
	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/embedding"
	"github.com/fluctio-ai/fluctio/internal/kb"
	"github.com/fluctio-ai/fluctio/internal/provider"
	"github.com/fluctio-ai/fluctio/internal/privacy"
	"github.com/fluctio-ai/fluctio/internal/scope"
	"github.com/fluctio-ai/fluctio/internal/session"
	"github.com/fluctio-ai/fluctio/internal/store"
	"github.com/fluctio-ai/fluctio/internal/usage"
	"github.com/fluctio-ai/fluctio/internal/wiki"
	"github.com/fluctio-ai/fluctio/internal/workspace"
)

// providerForAgent picks an LLM provider for a single agent. Resolution:
//
//  1. Parse `rc.Model` as "<providerKey>/<modelId>".
//  2. Look up `rc.Providers[providerKey]`. `Providers` is the merged view
//     (global ← agent.json), so agent-exclusive providers shadow global
//     ones with the same key.
//  3. Fall back to the shared provider (the one the Manager/UserSpace
//     picked from global defaults) so old deployments without per-agent
//     providers keep working.
//
// This is what makes per-agent credentials real at runtime — each agent
// builds its own provider.Provider from its own API key+base, not the
// user-space-wide one.
func providerForAgent(rc config.ResolvedAgent, shared provider.Provider) provider.Provider {
	parts := strings.SplitN(rc.Model, "/", 2)
	if len(parts) == 2 {
		if pc, ok := rc.Providers[parts[0]]; ok && pc.APIKey != "" {
			return provider.NewProvider(pc.APIKey, pc.APIBase, pc.APIType)
		}
	}
	return shared
}

// ManagerOption configures optional Manager behavior.
type ManagerOption func(*managerOpts)

type managerOpts struct {
	sessionStore    session.SessionStore
	memoryStore     MemoryStore
	workspaceStore  workspace.Store
	dataStore       store.Store
	meter           usage.Meter
	quotaStore      usage.QuotaStore
	userID          string
	globalSkillsCfg config.SkillsCfg
}

func WithSessionStore(st session.SessionStore) ManagerOption {
	return func(o *managerOpts) { o.sessionStore = st }
}

func WithMemoryStore(st MemoryStore) ManagerOption {
	return func(o *managerOpts) { o.memoryStore = st }
}

// WithUserID tags every agent the Manager loads with the owning user, so
// store-backed Memory + Session calls scope rows by user_id. UserSpace
// passes the resolved user; local-mode gateway uses config.DefaultUserID.
func WithUserID(userID string) ManagerOption {
	return func(o *managerOpts) { o.userID = userID }
}

// WithWorkspaceStore installs a durable blob store on every agent's tool
// registry so file operations (write_file / read_file / list_dir) land in
// shared storage instead of pod-local filesystem.
func WithWorkspaceStore(ws workspace.Store) ManagerOption {
	return func(o *managerOpts) { o.workspaceStore = ws }
}

// WithDataStore exposes the platform's relational store to agents. The
// cron tool needs it to persist scheduled jobs that the cron.Scheduler
// later picks up; without it create_cron_job is omitted from the
// agent's tool list and time-bound requests fall back to natural-
// language reminders in HEARTBEAT.md (which only get a lazy 30-minute
// review and are wrong for short-fuse reminders).
func WithDataStore(st store.Store) ManagerOption {
	return func(o *managerOpts) { o.dataStore = st }
}

// WithMeter installs the admin-level token meter on every agent so each
// provider.Chat / ChatStream call records into token_usage_daily. Omit
// to disable metering (tests, single-user dev runs).
func WithMeter(m usage.Meter) ManagerOption {
	return func(o *managerOpts) { o.meter = m }
}

// WithQuotaStore installs per-user billing quota enforcement on every
// agent. The agent loop checks the owner's quota before processing a
// turn — when exceeded, the user gets a friendly rejection and no LLM
// tokens are burned. Omit to disable quota enforcement.
func WithQuotaStore(qs usage.QuotaStore) ManagerOption {
	return func(o *managerOpts) { o.quotaStore = qs }
}

// WithGlobalSkillsCfg propagates cfg.Skills (entries + agentEntries
// holding skill apiKey/env per skill or per (agent,skill)) into agents
// the manager constructs. Without this, buildAgent → NewAgent passes a
// zero-value SkillsCfg and SkillsLoader.SkillEnvVars sees empty
// entries — every skill runs without its configured FAL_KEY /
// REPLICATE_API_TOKEN regardless of what's saved in the DB.
func WithGlobalSkillsCfg(cfg config.SkillsCfg) ManagerOption {
	return func(o *managerOpts) { o.globalSkillsCfg = cfg }
}

// Manager loads and manages all agent instances.
type Manager struct {
	// mu guards agents + defaultAgent: EnsureAgent (hot path) writes the
	// map while request handling reads it concurrently — an unguarded
	// concurrent map read/write is a process-level fatal, not a data
	// race to recover from.
	mu           sync.RWMutex
	agents       map[string]*Agent
	defaultAgent *Agent
	// opts is retained so AddAgent (hot-reload after onboard / agent
	// create) can apply the same store wiring the constructor did.
	// Without this the freshly-added agent's tool registry never gets
	// SetSystemFileStore, so read_file falls through to host FS and
	// 404s on identity files (SOUL/IDENTITY/...) that live only in DB.
	opts managerOpts
	uid  string
}

// NewManager creates agents from resolved configs.
func NewManager(resolved []config.ResolvedAgent, prov provider.Provider, mb *bus.MessageBus, opts ...ManagerOption) (*Manager, error) {
	m := &Manager{
		agents: make(map[string]*Agent),
	}
	for _, o := range opts {
		o(&m.opts)
	}

	if _, err := config.HomeDir(); err != nil {
		return nil, err
	}

	m.uid = m.opts.userID
	if m.uid == "" {
		return nil, fmt.Errorf("agent.NewManager: WithUserID is required")
	}
	for _, rc := range resolved {
		ag := m.buildAgent(rc, prov, mb)
		m.agents[rc.ID] = ag

		slog.Info("loaded agent",
			"id", rc.ID,
			"model", rc.Model,
			"home", rc.Home,
			"workspace", rc.Workspace,
		)
	}

	// If only one agent, make it the default
	if len(m.agents) == 1 {
		for _, ag := range m.agents {
			m.defaultAgent = ag
		}
	}

	return m, nil
}

// buildAgent constructs an Agent and wires every store the Manager
// was configured with. Shared between NewManager's bootstrap loop and
// AddAgent's hot-reload path so a freshly-onboarded agent picks up the
// same DB-backed identity / memory / workspace plumbing.
func (m *Manager) buildAgent(rc config.ResolvedAgent, prov provider.Provider, mb *bus.MessageBus) *Agent {
	return m.buildAgentWithSkillsCfg(rc, prov, mb, m.opts.globalSkillsCfg)
}

// buildAgentWithSkillsCfg is buildAgent with an explicit skills cfg —
// the override is a parameter, never a temporary swap of m.opts, so
// concurrent builds can't observe (or keep) another agent's one-shot
// override.
func (m *Manager) buildAgentWithSkillsCfg(rc config.ResolvedAgent, prov provider.Provider, mb *bus.MessageBus, skillsCfg config.SkillsCfg) *Agent {
	homeDir, _ := config.HomeDir()
	// Pass the SkillsCfg through so SkillsLoader sees the
	// admin-UI-configured per-skill apiKey + env (and the per-agent
	// override map). Plain NewAgent constructs the loader with a
	// zero-value SkillsCfg, which is why FAL_KEY / REPLICATE_API_TOKEN
	// were never reaching the sandbox.
	ag := NewAgentWithSkillsCfg(rc, providerForAgent(rc, prov), mb, homeDir, skillsCfg)
	ag.id = rc.ID
	// Inject Phase 2 compaction fields onto the agent so
	// compactionThresholdNow can compute a model-aware threshold.
	ag.contextWindow = rc.ContextWindow
	ag.compactionMode = rc.CompactionMode
	ag.compactionThreshold = rc.CompactionThreshold
	ag.SetOwnerUserID(m.uid)
	// m.uid tags the registry's owner for systemFileStore keying
	// (identity files live under the owner). Skill routing no longer
	// depends on it — chat-time `skills/...` writes land in the agent
	// layer regardless of chatter.
	if m.uid != "" {
		ag.registry.SetOwnerUserID(m.uid)
	}
	if m.opts.sessionStore != nil {
		ag.sessions = session.NewManagerWithStoreForUser(rc.Home+"/sessions", m.opts.sessionStore, m.uid, rc.ID)
	}
	if m.opts.memoryStore != nil {
		ag.memory = NewMemoryWithStoreForUser(rc.Home, m.opts.memoryStore, m.uid, rc.ID)
		ag.ctxBuilder.store = m.opts.memoryStore
		ag.ctxBuilder.agentID = rc.ID
		ag.ctxBuilder.userID = m.uid
		ag.memoryStore = m.opts.memoryStore
		// Identity files (SOUL/IDENTITY/USER/...) share the same DB
		// store as memory so write_file from the agent ends up in
		// the same rows the admin UI's Customize page reads.
		ag.registry.SetSystemFileStore(m.opts.memoryStore, rc.ID)
		// Tag the chatter (m.uid) for per-user files (USER.md /
		// MEMORY.md) and the agent's owner (rc.UserID) for identity
		// files (SOUL.md / IDENTITY.md / BOOTSTRAP.md / ...). Without
		// the second call, the agent's BOOTSTRAP flow would write
		// SOUL/IDENTITY/BOOTSTRAP under the chatter and the Customize
		// page (keyed on the agent owner) would never see them.
		ag.registry.SetOwnerUserID(m.uid)
		ag.registry.SetAgentOwnerUserID(rc.UserID)
	}
	if m.opts.workspaceStore != nil {
		ag.registry.SetWorkspaceStore(m.opts.workspaceStore, rc.ID)
		// Also make the store available to SkillsLoader so object-store
		// skills (global + per-agent) are hydrated on every turn. Without
		// this, pods that didn't handle the original upload will never
		// see a new skill.
		ag.workspaceStore = m.opts.workspaceStore
		ag.agentID = rc.ID
		// Refresh skills now that workspaceStore is wired — the initial
		// NewAgent pass loaded only the filesystem, missing anything that
		// lives only in OSS.
		ag.ReloadWorkspaceFiles()
	}
	if m.opts.dataStore != nil {
		// Cron tools need the relational store to persist scheduled
		// jobs; the closure also reads channel/chatID off the registry
		// at execute time (bindSession stamps them per-turn) so the
		// fired message routes back to the originating chat.
		tools.RegisterCronTools(ag.registry, m.opts.dataStore, m.uid, rc.ID)
		// list_channels lets the agent discover its bound IM channels +
		// their chat IDs, so create_cron_job can target a channel other
		// than the current chat (e.g. deliver to WeChat while talking on QQ).
		tools.RegisterListChannelsTool(ag.registry, m.opts.dataStore, rc.ID)
		// set_timezone persists the chatter's IANA timezone into scope
		// prefs — the same rows the system-prompt date line and cron
		// scheduling resolve through. Needs the relational store, so it
		// rides the same guard as cron.
		tools.RegisterTimezoneTool(ag.registry, m.opts.dataStore)
		tools.RegisterGetTimeTool(ag.registry)
		tools.RegisterPreferenceTool(ag.registry, m.opts.dataStore)
		// share_file mints capability-limited public /f/{token} links to
		// workspace artifacts — how the agent hands generated audio/images
		// to consumers that can't log in (smart speakers, IM contacts).
		// Needs both stores: workspace resolves the scope-relative path,
		// relational persists the share row.
		if m.opts.workspaceStore != nil {
			tools.RegisterShareFileTool(ag.registry, m.opts.dataStore, rc.ID)
		}
		// /goal feature: token-accounting hook + update_goal tool, all
		// keyed on the agent's owner (set above by SetOwnerUserID).
		// Same dataStore guard as cron because both features need the
		// relational store; agents without one degrade quietly.
		ag.WireGoals(m.opts.dataStore)
		// Stamp on Agent too so runtime checks (e.g. the autoPersist
		// cadence gate that counts session_messages instead of relying
		// on an in-memory counter that restart-clears) can hit the
		// store directly without re-plumbing through Manager.
		ag.dataStore = m.opts.dataStore
		// Wire the relational store onto the tool registry so memory_search
		// + fetch_messages can query conversation_summaries / session_messages.
		// *store.DBStore satisfies the tools.Searcher interfaces implicitly.
		// reranker is hoisted out of the store block below so the [MEM]
		// lane's searcher shares the registry's instance (one reranker,
		// one place it's built).
		var reranker embedding.Reranker
		if db, ok := m.opts.dataStore.(*store.DBStore); ok {
			ag.registry.SetMessageFetcher(db)
			ag.registry.SetSummarySearcher(db)
			ag.registry.SetVectorSearcher(db)
			// Build embedder + reranker from the agent's merged memory config
			// (system→owner→agent). ProbeEmbedder pings once so a misconfigured
			// endpoint degrades to nilEmbedder (vector recall skipped) instead
			// of erroring every search.
			var mem config.MemoryCfg
			if err := scope.SettingInto(context.Background(), db, "memory", rc.ID, &mem); err == nil {
				// Stamp the merged memory config onto the agent so PostTurn
				// hooks read operator-set values. The build path
				// (NewAgentWithSkillsCfg) never loads fullCfg.Memory, so
				// without this stamp memoryCfg stays zero-valued and
				// every gate (autoTitle,
				// autoPersist default, ...) reads disabled. Re-apply
				// rc.AutoPersist afterwards so the per-agent override still
				// wins over the memory-config default.
				ag.memoryCfg = mem
				if rc.AutoPersist != nil {
					ag.memoryCfg.AutoPersist.Enabled = *rc.AutoPersist
				}
				if ag.memoryCfg.AutoPersist.EveryNTurns == 0 {
					ag.memoryCfg.AutoPersist.EveryNTurns = 2
				}
				ag.summaryModel = mem.SummaryModel
				// Vector config (embedding/reranker) lives under its own
				// "vectorization" namespace now, split out from memory.
				var vec config.VectorCfg
				_ = scope.SettingInto(context.Background(), db, "vectorization", rc.ID, &vec)
				if vec.Embedding.Enabled {
					ec := vec.Embedding
					emb := embedding.ProbeEmbedder(context.Background(),
						embedding.NewOpenAICompatEmbedder(ec.APIBase, ec.APIKey, ec.Model, ec.Dim, ec.DimEnabled))
					ag.embedder = emb
					ag.registry.SetEmbedder(emb)
				}
				if vec.Reranker.Enabled {
					rr := vec.Reranker
					reranker = embedding.NewJinaReranker(rr.APIBase, rr.APIKey, rr.Model)
					ag.registry.SetReranker(reranker)
				}
			}
			// Privacy scrubbing gate: the production path
			// (NewAgentWithSkillsCfg) never loads fullCfg.Privacy — same
			// reason as the memoryCfg stamp above. Read the scope-merged
			// row (system → owner → agent) so the UI toggle actually
			// reaches the loop's scrub points and bgProvider's wrap.
			var priv config.PrivacyCfg
			if err := scope.SettingInto(context.Background(), db, "privacy", rc.ID, &priv); err == nil {
				ag.piiScrubEnabled = priv.PIIScrubbing.Enabled
				// Options 由隐私包统一组装 (privacy.OptionsFor), 交互循环与
				// 后台管线 (ScopedProvider) 共用同一构造函数, 新选项不会漏接。
				ag.piiOpts = privacy.OptionsFor(rc.ID, priv)
			}
		}
		// KB auto-query hook + knowledgebase_* tools: the hook searches the
		// KB and injects results (augment) or short-circuits the LLM (strict);
		// it is registered below for any agent with a KB store or a memory
		// searcher. The knowledgebase_search/add/list/delete tools (inside the
		// KB gate below) let the model query the KB explicitly. Loop-side
		// consumption of the hook's outputs (SkipLLM/PrebuiltContent/
		// Messages rewrite) lands in slice 4b-2; until then the hook
		// populates HookContext fields the loop doesn't yet read.
		// Memory auto-recall searcher: conversation-summary lookup over
		// the relational store. Memory recall is a memory feature, not a
		// KB one, so it and the auto-query hook below sit outside the KB
		// gate — a KB-disabled agent still recalls conversation summaries.
		// The searcher is semantic when the agent has an embedder: FTS
		// gathers candidates, cosine re-ranks, injection floors drop the
		// unclear ones (silence over junk); FTS order stands only when
		// vectorization is off, where it is the designed path.
		var memSearch kb.MemoryAutoSearcher
		if db, ok := m.opts.dataStore.(*store.DBStore); ok && db != nil {
			memSearch = func(ctx context.Context, agentID, query string, limit int) ([]kb.MemoryRecallHit, error) {
				// Cross-encoder final cut is opt-in (kb.memoryRerank): one
				// extra rerank call per message buys better ordering among
				// the floor-survivors. rc.KB read per call so the toggle is
				// live without a rebuild.
				useRR := reranker
				var memFloor *float64
				if rc.KB != nil {
					if !rc.KB.MemoryRerank {
						useRR = nil
					}
					// Floor pointer rides the same per-call read; the
					// tighten-only clamp lives inside SemanticMemRecall.
					memFloor = rc.KB.MemoryThreshold
				}
				hits, err := tools.SemanticMemRecall(ctx, db, ag.embedder, useRR, agentID, m.uid, query, limit, memFloor, true)
				if err != nil {
					return nil, err
				}
				out := make([]kb.MemoryRecallHit, 0, len(hits))
				for _, h := range hits {
					// Carry the fetch_messages pointer: the injected [MEM]
					// block must be able to lead back to the verbatim
					// conversation, not just the summary. Legacy rows fall
					// back to the single seq range (same rule as
					// memory_search's formatter).
					segs := h.Segments
					if len(segs) == 0 {
						segs = [][2]int{{h.SeqStart, h.SeqEnd}}
					}
					out = append(out, kb.MemoryRecallHit{
						ID: h.ID, Topic: h.Topic, Summary: h.Summary,
						SessionKey: h.SessionKey, Segments: segs,
						Basis:     h.Basis,
						Kind:      h.Kind,
						UpdatedAt: h.UpdatedAt,
					})
				}
				return out, nil
			}
		}
		// kbStore stays nil for a KB-disabled agent: the auto-query hook
		// registered after this gate self-gates its KB lanes on store == nil,
		// so the memory recall lane no longer lives and dies with the KB.
		var kbStore *kb.KBStore
		if rc.KB != nil && rc.KB.Enabled {
			if dbs, ok := m.opts.dataStore.(*store.DBStore); ok {
				kbStore = kb.NewKBStore(dbs.DB(), dbs.Dialect())
				// Recall funnel tracing: bridge kb's trace events to the
				// store insert (kb must not import store, so the agent
				// layer wires the two — same boundary as MemoryAutoSearcher
				// below). Best-effort by contract: a tracing failure must
				// never break a recall.
				kbStore.SetRecallTracer(func(tctx context.Context, ev kb.TraceEvent) {
					// Type conversion lives at this single seam: kb and
					// store keep their own hit structs (kb must not import
					// store), the agent layer bridges them.
					hits := make([]store.RecallDebugHit, len(ev.Hits))
					for i, h := range ev.Hits {
						hits[i] = store.RecallDebugHit{
							ID: h.ID, Score: h.Score, HitType: h.HitType,
							Ranks: h.Ranks, Scores: h.Scores,
						}
					}
					_ = dbs.InsertRecallDebugEvent(tctx, store.RecallDebugEvent{
						AgentID:    ev.AgentID,
						Lane:       ev.Lane,
						Trigger:    ev.Trigger,
						Query:      ev.Query,
						Candidates: ev.Candidates,
						Gates:      ev.Gates,
						Params:     ev.Params,
						Hits:       hits,
					})
				})
				// Cascade wiki cleanup on delete so the agent-tool delete path
				// matches HTTP/MCP; lazy-build the wiki store per delete since
				// the agent package otherwise has no wiki handle.
				kbStore.SetOnDeleteSource(func(agentID, sourceID string) {
					ws := wiki.NewWikiStore(dbs.DB(), dbs.Dialect())
					_, _ = ws.DeletePagesBySource(context.Background(), agentID, sourceID)
				})
				// Wire dedup thresholds from the agent's live KB config so they're
				// tunable without redeploy; nil fields fall back to built-in defaults.
				kbStore.SetDedupCfgFn(func() kb.KBCfg {
					cfg := rc.KB
					if cfg == nil {
						return kb.KBCfg{}
					}
					deref := func(p *float64) float64 {
						if p != nil {
							return *p
						}
						return 0
					}
					return kb.KBCfg{
						ArticleDupHigh:    deref(cfg.ArticleDupHigh),
						ArticleDupMid:     deref(cfg.ArticleDupMid),
						FlashDupThreshold: deref(cfg.FlashDupThreshold),
					}
				})
				if ag.memoryCfg.KBEmbedding && ag.embedder != nil && ag.embedder.Available() {
					var rr embedding.Reranker
					if ag.memoryCfg.Reranker.Enabled {
						rc := ag.memoryCfg.Reranker
						rr = embedding.NewJinaReranker(rc.APIBase, rc.APIKey, rc.Model)
					}
					kbStore.SetRetriever(ag.embedder, rr)
				}
			}
			kbCfg := rc.KB
			// Insights output budget: per-agent kb.insightMaxTokens override,
			// else the package default (16384 — the old 8192 truncated
			// long-article JSON mid-string and failed every parse).
			insightMaxTokens := kb.DefaultInsightMaxTokens
			if kbCfg != nil && kbCfg.InsightMaxTokens > 0 {
				insightMaxTokens = kbCfg.InsightMaxTokens
			}
			// Register KB tools so the agent can search/add/list/delete
			// knowledge-base entries during chat turns.
			if kbStore != nil {
				ag.kbStore = kbStore
				kb.RegisterKBTools(ag.registry, kbStore, rc.ID, func() float64 {
					if kbCfg.WikiRatio != nil {
						return *kbCfg.WikiRatio
					}
					return 0.5
				}, func() float64 {
					// The KB-config Threshold is the single recall gate — one
					// home: the Knowledge tab's advanced thresholds group. The
					// vectorization page's wikiThreshold is generation-only
					// (wiki autogen), never a recall knob.
					if kbCfg.Threshold != nil {
						return *kbCfg.Threshold
					}
					return 0.45
				}, kb.InsightInvoker(func(ctx context.Context, messages []provider.Message) (string, error) {
					return wiki.InvokeWithRetry(ctx, func(ctx context.Context, msgs []provider.Message) (string, error) {
						// Use ag's own provider (from providerForAgent, e.g. its
						// ccw/glm-5.2 instance) — NOT the buildAgent `prov` arg,
						// which is the shared default provider and doesn't recognize a
						// per-agent model like glm-5.2 (returns "Unsupported model").
						// bgProvider: insights consume raw article/conversation
						// content, so they must honor the PII scrubbing switch.
						// JSON mode: insight payloads embed article quotes, where
						// unescaped quotes are likeliest to break the parse.
						resp, err := ag.bgProvider().Chat(provider.WithJSONMode(ctx), msgs, nil, rc.Model, insightMaxTokens, 0.3)
						if err != nil {
							return "", err
						}
						return resp.Content, nil
					}, messages, 4)
				}), rc.Model, insightMaxTokens)
			}
		}
		// Auto-query hook: the KB lanes when kbStore is wired, the memory
		// recall lane when memSearch is. Registered once, outside the KB
		// gate — each lane self-gates inside kb.AutoQueryHook (store == nil
		// / cfg.Enabled), so a KB-disabled agent still recalls conversation
		// summaries. Registering a no-op hook when neither is wired would
		// only cost a config lookup per model call.
		if kbStore != nil || memSearch != nil {
			// rewriteModel: the KB config's model override for the shared
			// query-rewrite call ("" = summary-model chain). Snapshot at
			// build time like every other rc.KB field.
			rewriteModel := rc.KB.QueryRewriteOverride()
			hookFn := kb.AutoQueryHook(kbStore, rc.ID, func() kb.AutoQueryCfg {
				kbCfg := rc.KB
				// QueryRewrite is ON by default and resolved through one
				// nil-safe accessor, so the no-KB-config agent (memory lane
				// only) and the configured one share a single default.
				queryRewrite := kbCfg.QueryRewriteEnabled()
				if kbCfg == nil {
					// No KB config: memory lane only, at its defaults.
					return kb.AutoQueryCfg{QueryRewrite: queryRewrite}
				}
				threshold := 0.45
				if kbCfg.Threshold != nil {
					threshold = *kbCfg.Threshold
				}
				ftThreshold := 0.6
				if kbCfg.FlashTodoThreshold != nil {
					ftThreshold = *kbCfg.FlashTodoThreshold
				}
				return kb.AutoQueryCfg{
					Enabled:             kbCfg.Enabled,
					AutoMode:            kbCfg.AutoMode,
					Keywords:            kbCfg.Keywords,
					MaxResults:          kbCfg.MaxResults,
					Threshold:           threshold,
					FlashTodoEnabled:    kbCfg.FlashTodoEnabled,
					FlashTodoAutoMode:   kbCfg.FlashTodoAutoMode,
					FlashTodoKeywords:   kbCfg.FlashTodoKeywords,
					FlashTodoMaxResults: kbCfg.FlashTodoMaxResults,
					FlashTodoThreshold:  ftThreshold,
					MemoryAutoMode:      kbCfg.MemoryAutoMode,
					MemoryKeywords:      kbCfg.MemoryKeywords,
					MemoryMaxResults:    kbCfg.MemoryMaxResults,
					QueryRewrite:        queryRewrite,
					SearchMode:          kbCfg.SearchMode,
					EmptyAction:         kbCfg.EmptyAction,
				}
			}, memSearch, ag.makeQueryRewriter(rewriteModel), func(ctx context.Context, agentID, query string, limit int) ([]kb.FactHit, error) {
				db, ok := m.opts.dataStore.(*store.DBStore)
				if !ok || db == nil {
					return nil, fmt.Errorf("facts lane requires sqlite store")
				}
				facts, ferr := db.ListFactsForQuery(ctx, agentID, query, limit)
				if ferr != nil {
					return nil, ferr
				}
				out := make([]kb.FactHit, 0, len(facts))
				for _, f := range facts {
					out = append(out, kb.FactHit{
						Key: f.Key, Scope: f.Scope, Value: f.Value,
						Basis: f.Basis, UpdatedAt: f.UpdatedAt,
					})
				}
				return out, nil
			})
			ag.hooks.Register(BeforeModelCall, func(ctx context.Context, hc *HookContext) {
				kbHC := &kb.HookContext{
					Messages:   hc.Messages,
					Source:     hc.Source,
					ChatOnly:   hc.ChatOnly,
					SessionKey: hc.SessionKey,
				}
				hookFn(ctx, kbHC)
				if kbHC.SkipLLM {
					hc.SkipLLM = true
					hc.PrebuiltContent = kbHC.PrebuiltContent
				}
				hc.Messages = kbHC.Messages
				for _, stc := range kbHC.SyntheticToolCalls {
					hc.SyntheticToolCalls = append(hc.SyntheticToolCalls, SyntheticToolCall{
						Name:   stc.Name,
						Args:   stc.Args,
						Result: stc.Result,
					})
				}
				hc.KnowledgeSources = kbHC.KnowledgeSources
			})
		}
		// Date line in the chatter's timezone — needs dataStore for the
		// scope-prefs lookup, hence wired here and re-applied by
		// ReloadWorkspaceFiles after every ctxBuilder rebuild.
		ag.ctxBuilder.SetTimezoneResolver(ag.chatterLocation)
	}
	// Stamp agentID even when no workspaceStore is wired (single-user
	// local mode), so usage metering can record per-agent rollups.
	ag.agentID = rc.ID
	if m.opts.meter != nil {
		ag.SetMeter(m.opts.meter)
		tools.RegisterBillingTools(ag.registry, m.opts.meter, m.opts.quotaStore)
	}
	if m.opts.quotaStore != nil {
		ag.SetQuotaStore(m.opts.quotaStore)
	}
	// deliver_file: let the LLM relocate artifacts that landed outside the
	// visible workspace (e.g. screenshot/exec outputs) so the user can see them.
	tools.RegisterDeliverTools(ag.registry)
	return ag
}

// AddAgent creates and registers a new agent dynamically (for hot-reload).
// m.mu is held across the whole body: the exists-check + write must be
// atomic against AgentByID readers and a concurrent add of the same ID.
func (m *Manager) AddAgent(rc config.ResolvedAgent, prov provider.Provider, mb *bus.MessageBus) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.agents[rc.ID]; exists {
		return fmt.Errorf("agent %q already exists", rc.ID)
	}
	m.agents[rc.ID] = m.buildAgent(rc, prov, mb)
	slog.Info("agent added dynamically", "id", rc.ID, "model", rc.Model)
	return nil
}

// AddAgentWithSkillsCfg is AddAgent + a one-shot skills cfg override that
// replaces the manager-level cfg for just this build. EnsureAgent (which
// injects a foreign agent into a different user's UserSpace) uses this so
// the SkillsLoader closure baked into the new agent picks up the agent's
// own agent-scope skill env (e.g. image-tool's REPLICATE_API_TOKEN) — the
// caller's UserSpace cfg doesn't carry it because the agent isn't owned
// by the caller.
//
// The override is passed to buildAgent as a parameter (no temporary swap
// of m.opts.globalSkillsCfg): any new caller entering without the UserSpace
// lock used to leak the override into every other agent's build, mismatching
// their skill apiKey/env. The agents-map access is guarded by m.mu (same as
// AddAgent).
func (m *Manager) AddAgentWithSkillsCfg(rc config.ResolvedAgent, prov provider.Provider, mb *bus.MessageBus, cfg config.SkillsCfg) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.agents[rc.ID]; exists {
		return fmt.Errorf("agent %q already exists", rc.ID)
	}
	m.agents[rc.ID] = m.buildAgentWithSkillsCfg(rc, prov, mb, cfg)
	slog.Info("agent added dynamically with override skills cfg", "id", rc.ID, "model", rc.Model)
	return nil
}

// RemoveAgent unregisters an agent by ID. No-op if the agent is not loaded.
func (m *Manager) RemoveAgent(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.agents[id]; !ok {
		return
	}
	delete(m.agents, id)
	if m.defaultAgent != nil && m.defaultAgent.Name() == id {
		m.defaultAgent = nil
	}
	slog.Info("agent removed dynamically", "id", id)
}

// AgentByID returns an agent by its ID.
func (m *Manager) AgentByID(id string) *Agent {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.agents[id]
}

// DefaultAgent returns the default agent (set when only one agent exists).
func (m *Manager) DefaultAgent() *Agent {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.defaultAgent
}

// All returns all loaded agents.
func (m *Manager) All() []*Agent {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]*Agent, 0, len(m.agents))
	for _, ag := range m.agents {
		result = append(result, ag)
	}
	return result
}

// Names returns all agent IDs.
func (m *Manager) Names() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	names := make([]string, 0, len(m.agents))
	for name := range m.agents {
		names = append(names, name)
	}
	return names
}

// forEachAgentSafely invokes fn for every loaded agent, skipping work once
// ctx is done and isolating each panic so one agent can't take the sweep
// down with it. panicLog is the slog message for a recovered panic.
func (m *Manager) forEachAgentSafely(ctx context.Context, panicLog string, fn func(*Agent)) {
	for _, ag := range m.All() {
		if ctx.Err() != nil {
			return
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Warn(panicLog, "agent", ag.agentID, "error", r)
				}
			}()
			fn(ag)
		}()
	}
}

// SummarizeIdleSessions runs the idle-summary sweep across every agent in
// this manager. Called periodically by the gateway's idleSummaryTicker.
// Each agent is recovered independently so one panic doesn't kill the sweep.
func (m *Manager) SummarizeIdleSessions(ctx context.Context, idleAfter time.Duration, minMessages int) {
	m.forEachAgentSafely(ctx, "idle summary sweep panic", func(ag *Agent) {
		ag.summarizeIdleSessions(ctx, idleAfter, minMessages)
	})
}

// DrainShelvedRetries runs queued shelved-only retries across every agent
// in this manager. Called by the gateway sweep; the summary path no
// longer drains inline, so a session that never summarizes again cannot
// hold its queue forever. Each agent is recovered independently.
func (m *Manager) DrainShelvedRetries(ctx context.Context) {
	m.forEachAgentSafely(ctx, "shelved retry sweep panic", func(ag *Agent) {
		ag.drainShelvedRetries(ctx)
	})
}

// UpdateProvider replaces the LLM provider for all agents (hot-reload).
// Agents with their own per-agent provider override (agent.json providers
// shadowing the shared one) keep their dedicated provider — this call
// only affects agents that were using the shared instance.
func (m *Manager) UpdateProvider(prov provider.Provider) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ag := range m.agents {
		ag.provider = prov
	}
}

// UpdateProviderResolved is like UpdateProvider but aware of per-agent
// provider overrides. For each agent it rebuilds the provider using the
// same rule NewManager applied at construction: agent-level `providers`
// in agent.json shadow the shared fallback.
func (m *Manager) UpdateProviderResolved(shared provider.Provider, resolved []config.ResolvedAgent) {
	byID := make(map[string]config.ResolvedAgent, len(resolved))
	for _, rc := range resolved {
		byID[rc.ID] = rc
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for id, ag := range m.agents {
		if rc, ok := byID[id]; ok {
			ag.provider = providerForAgent(rc, shared)
		} else {
			ag.provider = shared
		}
	}
}
