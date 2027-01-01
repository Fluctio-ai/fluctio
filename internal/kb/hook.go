package kb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/fluctio-ai/fluctio/internal/memtrust"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

// HookContext is a subset of the agent's HookContext that KB needs.
type HookContext struct {
	Messages []provider.Message
	Source   string
	// SessionKey identifies the conversation this request belongs to. The
	// cross-turn injection-reuse bookkeeping (C2) keys its per-session
	// state on it; empty collapses all sessions onto one state (tests).
	SessionKey string
	// ChatOnly mirrors the session's pure-conversation flag: when true,
	// "always" recall lanes degrade to keyword-triggered (disabled lanes
	// stay disabled) so brainstorming turns stay quiet unless the user
	// explicitly names something recallable.
	ChatOnly           bool
	SkipLLM            bool
	PrebuiltContent    string
	SyntheticToolCalls []SyntheticToolCall
	// KnowledgeSources carries the [K#]-numbered sources for this turn's
	// retrieval so the agent loop can attach them to the assistant message
	// and the web UI can render citations as clickable badges.
	KnowledgeSources []KnowledgeSource
}

// SyntheticToolCall mirrors agent.SyntheticToolCall without importing agent.
type SyntheticToolCall struct {
	Name   string
	Args   string
	Result string
}

// AutoQueryCfg is the config the auto-query hook reads. Mirrors the
// fields from config.KBCfg to avoid importing the config package.
type AutoQueryCfg struct {
	// Wiki auto-recall group.
	Enabled    bool
	AutoMode   string
	Keywords   []string
	MaxResults int
	Threshold  float64
	// Flash/todo auto-recall group (independent trigger/limit/threshold).
	FlashTodoEnabled    bool
	FlashTodoAutoMode   string
	FlashTodoKeywords   []string
	FlashTodoMaxResults int
	FlashTodoThreshold  float64
	// Memory auto-recall group — conversation summaries, lexical FTS only.
	// Empty MemoryAutoMode = "always" (default ON); "disabled" opts out.
	MemoryAutoMode   string
	MemoryKeywords   []string
	MemoryMaxResults int
	// QueryRewrite runs the shared query-rewrite step before any lane
	// searches (see QueryRewriter). Mirrors AgentKBCfg.QueryRewrite with
	// the nil-default resolved to true by the wiring layer.
	QueryRewrite bool
	// Shared.
	SearchMode  string // "augment" (default), "strict"
	EmptyAction string // "llm" (default), "stop"
}

// MemoryRecallHit is one conversation-summary memory surfaced by the
// auto-recall memory lane. kb must not import the store package (agent
// wires this from DBStore), so the hit is a local projection.
type MemoryRecallHit struct {
	ID      int64
	Topic   string
	Summary string
	// SessionKey + Segments are the fetch_messages pointer back to the
	// verbatim messages behind the summary. Empty → no pointer rendered
	// (legacy producers / tests that only care about the summary).
	SessionKey string
	Segments   [][2]int
	// Trust + time labels (07/08, 拍板 2026-12-31): Basis is the raw
	// stored value ('' = legacy → user_stated); Kind is "durable" /
	// "episodic"; UpdatedAt is the incremental-rewrite time (zero → the
	// renderer skips the date). assistant_inferred entries are filtered
	// out of the [MEM] lane entirely by the hook (07-2).
	Basis     string
	Kind      string
	UpdatedAt time.Time
}

// FactHit is one current-value scalar for the [MEM] block's deterministic
// fact lane (06A 召回: [MEM] 多一路"当前生效事实"). Facts render as
// [FACT] key = value lines AFTER the summary items — current values beat
// narrative for scalar questions.
type FactHit struct {
	Key       string
	Scope     string
	Value     string
	Basis     string
	UpdatedAt time.Time
}

// MemoryAutoSearcher recalls conversation summaries for the memory lane.
// The agent manager wires this over the store's FTS path (precise lexical
// match; superseded rows filtered inside the store).
type MemoryAutoSearcher func(ctx context.Context, agentID, query string, limit int) ([]MemoryRecallHit, error)

// FactsSearcher recalls the 06A current-value scalars for the [MEM] block's
// deterministic fact lane. Optional (variadic in AutoQueryHook); nil/unset
// keeps the pre-facts behavior.
type FactsSearcher func(ctx context.Context, agentID, query string, limit int) ([]FactHit, error)

// QueryRewriter judges and rewrites the raw last-user-message before any
// auto-recall lane searches: one cheap LLM call returns whether the
// message is retrieval-worthy at all (need=false — the "smart" lanes'
// skip signal) and, when it is, the standalone query with pronouns
// resolved against recent context and filler dropped. Wired by the agent
// manager over a background LLM call (summary model, no thinking, JSON
// mode). The contract is total: on ANY failure (error, timeout, unusable
// output) the implementation returns the input query with need=true —
// the rewrite only improves quality, and the verdict only ever narrows
// lanes that opted into it, never blocks recall outright. On need=false
// the searchQuery return is UNSPECIFIED (a compliant producer returns
// the raw message, but consumers must not rely on it) — the consumer
// normalizes to the raw message itself, so lanes that still search
// (always/keyword hits, which ignore the verdict) never query with a
// meaningless rewrite.
type QueryRewriter func(ctx context.Context, messages []provider.Message, query string) (searchQuery string, need bool)

// AutoQueryHook returns a function suitable for use as a BeforeModelCall
// hook. The cfgFn callback reads the agent's current KB config on each
// call so changes take effect without restart. rewriter may be nil (no
// rewrite; the raw message searches directly) — the wiring layer passes
// nil when the agent has no provider.
//
// The returned closure holds a per-agent cache of the last query it ran
// for. Within a ReAct loop the same user message drives every iteration,
// so without this cache the hook would re-search the FTS index, re-emit
// a synthetic knowledgebase_search tool_call/result pair, and re-inject
// a [KB] context message on every model call — once per loop iteration,
// even though the previous iteration's results are already in the
// session. The cache short-circuits repeat iterations so the work runs
// exactly once per distinct user query.
//
// Staleness tradeoff: the cache is keyed by query string only. If the
// agent calls a knowledgebase_ingest_* tool mid-loop with the same user
// query, auto-query will NOT pick up the new content until the user
// sends a different message. The LLM still sees the ingest result in
// its tool-result stream and can call knowledgebase_search explicitly
// to refresh — auto-query is a convenience layer, not the only path.
//
// Across turns, consecutive identical recalls are deduped: if the block
// this turn would inject is byte-identical to one already in the request,
// the injection and its synthetic tool pair are skipped — the model
// already sees that content, the request prefix stays byte-stable
// (prompt-cache friendly), and the history stops accumulating duplicate
// synthetic pairs. The skip is an exact-content match against the request
// itself (no bookkeeping to drift), so a changed recall or a block
// removed by compaction simply fails to match and injects as before.
// Strict mode never injects a block and stays exempt.
//
// C2 cross-turn reuse (拍板 2026-12-31), layered on that dedup: when the
// block matches the IMMEDIATELY previous turn's injection and that turn's
// synthetic pair is still visible in history, a one-line "沿用上一轮注入"
// notice replaces the full block — once per identical stretch, never
// twice in a row. Independently, a synthetic pair is persisted only for a
// changed recall batch (memory lane: summary ids; KB lane: result
// digest), so re-recalling the same hits never grows the history.
func AutoQueryHook(store *KBStore, agentID string, cfgFn func() AutoQueryCfg, memSearch MemoryAutoSearcher, rewriter QueryRewriter, factsSearcher ...FactsSearcher) func(context.Context, *HookContext) {
	var lastQuery string
	// lastQueryEmpty/lastMemQueryEmpty track "this query was already run and
	// returned zero hits" — a zero-hit lane injects no [KB]/[MEM] message, so
	// the prefix-presence check below can never see it and the memo would
	// never fire. Invalidated whenever the query text changes.
	var lastQueryEmpty bool
	var lastMemQuery string
	var lastMemQueryEmpty bool
	// Rewrite memo: keyed by the raw query, independent of whether any lane
	// produced an injection (see the call site). The need verdict memoizes
	// with it, so ReAct iterations of a need=false turn never re-pay the
	// judge call.
	var lastRewriteQuery, lastRewriteResult string
	var lastRewriteNeed bool
	// C2 per-session injection states (digests, reuse flags, persisted
	// pair identities). Scoped to this hook closure — one agent, all its
	// sessions.
	states := &injectStateRegistry{states: map[string]*sessionInjectState{}}
	return func(ctx context.Context, hc *HookContext) {
		cfg := cfgFn()
		slog.Debug("kb auto-query hook", "agent", agentID, "enabled", cfg.Enabled, "mode", cfg.AutoMode, "store_nil", store == nil, "source", hc.Source)
		if hc.Source != "" {
			return
		}

		query := extractLastUserMessage(hc.Messages)
		if query == "" {
			return
		}

		// Layer 0, before any lane gate: whole-message acknowledgements
		// ("好的" / "嗯嗯" / "ok") short-circuit every mode, always
		// included — nothing in them is retrieval-worthy, so no mode (not
		// even "always") should pay the judge call, let alone a search.
		// Whole-match only, so "好的，那 X 再整理一下" falls through.
		if isPureAckMessage(query) {
			return
		}

		// Chat-only turns degrade proactive recall: "always" AND "smart"
		// lanes become keyword-triggered so a quiet brainstorming turn
		// injects nothing (and pays no judge call), while an explicit
		// keyword still recalls. "disabled" stays off, and the wiki/flash
		// "" (off) modes are untouched — degrading "" would silently turn
		// lanes on.
		if hc.ChatOnly {
			cfg.AutoMode = degradeAutoModeForChatOnly(cfg.AutoMode)
			cfg.FlashTodoAutoMode = degradeAutoModeForChatOnly(cfg.FlashTodoAutoMode)
		}

		// Each group triggers independently, in three states. gateFire:
		// search now (always mode, or keyword/smart with a keyword hit —
		// hits bypass the judge). gateNeedsLLM: "smart" with no keyword
		// hit — the shared judge call below decides. gateSkip: off or not
		// triggered (laneGateFor's default branch covers "disabled" and
		// every unknown mode). KB lanes need the KBStore; the memory lane
		// only needs its own searcher.
		wikiGate := gateSkip
		if store != nil && cfg.Enabled {
			wikiGate = laneGateFor(cfg.AutoMode, query, cfg.Keywords)
		}
		ftGate := gateSkip
		if store != nil && cfg.FlashTodoEnabled {
			ftGate = laneGateFor(cfg.FlashTodoAutoMode, query, cfg.FlashTodoKeywords)
		}
		// Memory lane defaults ON: empty mode = "always". The trigger-gap
		// fix only works if recall fires without the LLM choosing to ask.
		memMode := cfg.MemoryAutoMode
		if memMode == "" {
			memMode = "always"
		}
		if hc.ChatOnly {
			memMode = degradeAutoModeForChatOnly(memMode)
		}
		memGate := gateSkip
		if memSearch != nil {
			memGate = laneGateFor(memMode, query, cfg.MemoryKeywords)
		}
		if wikiGate == gateSkip && ftGate == gateSkip && memGate == gateSkip {
			return
		}

		// Cache hit: same query already processed AND either the injection
		// it produced is still in hc.Messages (prefix check) or it returned
		// zero hits (empty-state flag — a zero-hit lane injects nothing, so
		// the prefix check alone never short-circuits it). Per-lane caches:
		// a KB lane checks its [KB] injection, the memory lane its [MEM] one.
		kbDone := wikiGate == gateSkip && ftGate == gateSkip ||
			lastQuery == query && (lastQueryEmpty || messagesContainPrefixed(hc.Messages, "[KB]"))
		memDone := memGate == gateSkip ||
			lastMemQuery == query && (lastMemQueryEmpty || messagesContainPrefixed(hc.Messages, "[MEM]"))
		if kbDone && memDone {
			return
		}

		// Query rewrite: one shared judge+rewrite call serves every lane
		// that is about to search, and only when at least one lane will
		// actually search (the lane gates above run on the RAW message —
		// trigger semantics belong to the user's own words, not to a
		// rewritten paraphrase). It answers need (does this message
		// warrant a search at all?) and the rewritten query in the same
		// call. Memoized by raw query on its own key rather than riding
		// the injection caches above: those require a "[KB]"/"[MEM]"
		// marker, which a zero-hit lane never produces — so without this
		// memo the common "always mode, nothing relevant" turn would
		// re-pay the LLM call on every ReAct iteration. Best-effort by
		// contract: any failure returns (raw, need=true).
		searchQuery, need := query, true
		if rewriter != nil && cfg.QueryRewrite {
			if lastRewriteQuery == query {
				searchQuery, need = lastRewriteResult, lastRewriteNeed
			} else {
				searchQuery, need = rewriter(ctx, hc.Messages, query)
				lastRewriteQuery, lastRewriteResult, lastRewriteNeed = query, searchQuery, need
			}
		}
		// The judge's verdict only narrows lanes that deferred to it
		// ("smart", gateNeedsLLM). always/keyword lanes fired
		// deterministically and search regardless — with the raw query,
		// normalized here: a need=false reply carries no usable rewrite
		// (the contract leaves its query field empty), so the hook never
		// trusts it for the lanes that still search.
		if !need {
			searchQuery = query
		}
		// gateSkip → off; gateFire → search; gateNeedsLLM → search only
		// when the judge approved.
		wikiOn := wikiGate == gateFire || (wikiGate == gateNeedsLLM && need)
		ftOn := ftGate == gateFire || (ftGate == gateNeedsLLM && need)
		memOn := memGate == gateFire || (memGate == gateNeedsLLM && need)
		if !wikiOn && !ftOn && !memOn {
			return
		}

		// Memory lane runs first and unconditionally of the KB branches
		// below — its injection must not be skipped by a KB early return
		// (e.g. strict-mode SkipLLM).
		if !memDone {
			memLimit := cfg.MemoryMaxResults
			if memLimit <= 0 {
				memLimit = 3
			}
			// Hard cap: each hit injects up to ~300 bytes (per-item clip
			// in renderMEMBlock), so an unclamped config (e.g. 50)
			// would push 15KB of [MEM] context into every qualifying
			// turn. 10 matches the memory_search tool's own hard cap.
			if memLimit > 10 {
				memLimit = 10
			}
			memHits, memErr := memSearch(ctx, agentID, searchQuery, memLimit)
			// Memoize BEFORE branching on results so an empty result also
			// short-circuits later iterations (same rationale as lastQuery).
			// A failed search is not memoized as empty — later iterations
			// should retry it.
			lastMemQuery = query
			if memErr == nil {
				// 07-2 (拍板 2026-12-31): assistant_inferred entries NEVER
				// ride the automatic [MEM] lane — an unconfirmed inference
				// injected proactively is how memory hallucinations start.
				// They stay visible via explicit memory_search, labeled.
				confirmed := memHits[:0:0]
				for _, h := range memHits {
					if !memtrust.IsAssistantInferred(h.Basis) {
						confirmed = append(confirmed, h)
					}
				}
				memHits = confirmed
				lastMemQueryEmpty = len(memHits) == 0
			} else {
				lastMemQueryEmpty = false
			}
			if memErr != nil {
				slog.Debug("kb auto-query memory lane failed", "agent", agentID, "error", memErr)
			} else if len(memHits) > 0 {
				// 06A fact lane: fetched only when a [MEM] block will render;
				// empty or failed summary searches have no facts consumer.
				var facts []FactHit
				if len(factsSearcher) > 0 && factsSearcher[0] != nil {
					if got, ferr := factsSearcher[0](ctx, agentID, searchQuery, 3); ferr == nil {
						facts = got
					}
				}
				// C1/C2 injection decision (拍板 2026-12-31). Three cases:
				//
				// 1. Within-turn dedup: the block this turn already injected
				//    is still in the request (ReAct iteration 2+) — skip.
				//    Exact-content match needs no bookkeeping: a changed
				//    recall or a block removed by compaction fails to match.
				// 2. Cross-turn reuse (once, immediately previous turn
				//    only): the block renders byte-identical to the last
				//    injection AND the persisted synthetic memory_search
				//    pair is still visible in history — send a one-line
				//    "沿用上一轮注入" notice instead of the full block.
				// 3. Full injection. The synthetic pair is Append'ed only
				//    when the recall batch (summary ids) changed — the same
				//    batch never duplicates its pair in history (C2: 只记
				//    一次); the ephemeral full block keeps the model covered.
				block := renderMEMBlock(memHits, facts)
				digest := blockDigest(block)
				st := states.stateFor(hc.SessionKey)
				switch st.mem.decide(hc.Messages, block, digest, true) {
				case injectDuplicate:
					slog.Debug("kb auto-query memory lane dedup", "agent", agentID, "query", searchQuery, "hits", len(memHits))
				case injectReuse:
					insertContextMessage(hc, "[MEM]", fmt.Sprintf(
						"[MEM] （本轮召回的 %d 条记忆与上一轮注入完全相同，沿用上一轮内容与 fetch_messages 指针，不再重复列出。）", len(memHits)))
					st.mem.reused = true
					slog.Info("kb auto-query memory lane reuse", "agent", agentID, "query", searchQuery, "hits", len(memHits), "reuse_count", states.countReuse("mem"))
				default:
					insertContextMessage(hc, "[MEM]", block)
					if ids := memHitIDsKey(memHits); st.mem.batchKey != ids {
						st.mem.batchKey = ids
						st.mem.pairText = buildMemoryResultSummary(memHits)
						hc.SyntheticToolCalls = append(hc.SyntheticToolCalls,
							syntheticSearchCall("memory_search", searchQuery, memLimit, st.mem.pairText))
					}
					st.mem.markInjected(digest)
				}
				slog.Info("kb auto-query memory lane", "agent", agentID, "query", searchQuery, "hits", len(memHits))
			}
		}

		if kbDone {
			return
		}
		// Neither KB lane is on (judge rejected the query on a "smart" turn
		// whose memory lane still ran above): skip the KB search entirely.
		// Running SearchSplit with 0/0 limits would return empty and, under
		// EmptyAction=stop, hijack a plain chit-chat turn into a canned
		// "[KB] nothing found" reply instead of a normal LLM response.
		if !wikiOn && !ftOn {
			return
		}

		if cfg.SearchMode == "" {
			cfg.SearchMode = "augment"
		}
		if cfg.EmptyAction == "" {
			cfg.EmptyAction = "llm"
		}

		wikiLimit := 0
		if wikiOn {
			wikiLimit = cfg.MaxResults
			if wikiLimit <= 0 {
				wikiLimit = 5
			}
			// Hard cap, same rationale as the memory lane's memLimit: each
			// KB hit injects up to ~500 bytes, so an unclamped config would
			// push tens of KB into every qualifying turn.
			if wikiLimit > 10 {
				wikiLimit = 10
			}
		}
		ftLimit := 0
		if ftOn {
			ftLimit = cfg.FlashTodoMaxResults
			if ftLimit <= 0 {
				ftLimit = 3
			}
			if ftLimit > 10 {
				ftLimit = 10
			}
		}
		wikiThreshold := cfg.Threshold
		if wikiThreshold <= 0 || wikiThreshold > 1 {
			wikiThreshold = 0.45
		}
		ftThreshold := cfg.FlashTodoThreshold
		if ftThreshold <= 0 || ftThreshold > 1 {
			ftThreshold = 0.6
		}

		results, err := store.SearchSplit(ctx, agentID, searchQuery, wikiLimit, wikiThreshold, ftLimit, ftThreshold)
		if err != nil {
			// A failed search isn't memoized: later iterations should retry.
			slog.Warn("kb auto-query failed", "agent", agentID, "query", searchQuery, "error", err)
			return
		}
		slog.Info("kb auto-query search", "agent", agentID, "query", searchQuery, "results", len(results))

		// Mark the query as cached BEFORE branching on results so a
		// search that returned 0 hits is also memoized — otherwise
		// an empty-result query in "always" mode would re-search on
		// every iteration. lastQueryEmpty is what makes the empty case
		// actually short-circuit (a zero-hit lane injects no [KB] block).
		lastQuery = query
		lastQueryEmpty = len(results) == 0

		if len(results) > 0 {
			// Results found — number them as [K#] citation sources and
			// attach to the hook so the loop can carry them on the
			// assistant message for the web UI's clickable badges.
			citations, sources := numberKBResults(results)
			hc.KnowledgeSources = sources

			// C1/C2 injection decision, mirroring the memory lane (拍板
			// 2026-12-31): within-turn exact dedup (strict exempt), then
			// the one-shot cross-turn reuse ("沿用上一轮注入"), then full
			// injection with the synthetic pair persisted only for a changed
			// result batch — identical results never duplicate their
			// knowledgebase_search pair in history.
			block := renderKBBlock(results, citations)
			digest := blockDigest(block)
			st := states.stateFor(hc.SessionKey)
			strict := cfg.SearchMode == "strict"
			switch st.kb.decide(hc.Messages, block, digest, !strict) {
			case injectDuplicate:
				slog.Debug("kb auto-query dedup", "agent", agentID, "query", searchQuery, "results", len(results))
			case injectReuse:
				insertContextMessage(hc, "[KB]", fmt.Sprintf(
					"[KB] （本轮检索到的 %d 条结果与上一轮注入完全相同，沿用上一轮内容与 [K#] 引用编号，不再重复列出。）", len(results)))
				st.kb.reused = true
				slog.Info("kb auto-query reuse", "agent", agentID, "query", searchQuery, "results", len(results), "reuse_count", states.countReuse("kb"))
			default:
				// Strict mode never injects a [KB] block (the prebuilt
				// answer below is the whole response) — only the pair.
				if !strict {
					insertContextMessage(hc, "[KB]", block)
				}
				if st.kb.digest != digest {
					pairText := buildToolResultSummary(results, citations)
					st.kb.pairText = pairText
					hc.SyntheticToolCalls = append(hc.SyntheticToolCalls,
						syntheticSearchCall("knowledgebase_search", searchQuery, wikiLimit+ftLimit, pairText))
				}
				st.kb.markInjected(digest)
			}
			if strict {
				content := buildKBAnswer(results, searchQuery)
				hc.PrebuiltContent = content
				hc.SkipLLM = true
			}
			return
		}

		// No results — apply emptyAction.
		if cfg.EmptyAction == "stop" {
			content := indicatorNotFoundMsg()
			hc.PrebuiltContent = content
			hc.SkipLLM = true
		}
	}
}

func buildToolResultSummary(results []KBResult, citations []string) string {
	var sb strings.Builder
	for i, r := range results {
		fmt.Fprintf(&sb, "%d. **[%s] %s**", i+1, citations[i], r.SourceTitle)
		if len(r.Content) > 200 {
			sb.WriteString("\n" + softClipUTF8(r.Content, 200) + "...")
		} else {
			sb.WriteString("\n" + r.Content)
		}
		sb.WriteString("\n\n")
	}
	return strings.TrimSpace(sb.String())
}

// numberKBResults assigns each result a stable [K#] citation id by result
// order and builds the KnowledgeSource list the web UI renders as clickable
// badges. citations[i] aligns with results[i].
func numberKBResults(results []KBResult) (citations []string, sources []KnowledgeSource) {
	citations = make([]string, len(results))
	for i, r := range results {
		id := fmt.Sprintf("K%d", i+1)
		citations[i] = id
		sources = append(sources, KnowledgeSource{
			ID:       id,
			File:     r.SourceTitle,
			Kind:     r.SourceKind,
			PageType: r.PageType,
			Chunk:    r.ChunkIndex,
		})
	}
	return citations, sources
}

func extractLastUserMessage(msgs []provider.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		// Only genuine user turns drive the lanes. Runtime-injected
		// user-role messages ([MEM]/[KB] blocks, reuse notices) ride at the
		// request tail since C1 and would otherwise be picked up as the
		// "last user message" on the next ReAct iteration — the block text
		// is not a query.
		if m.Role == "user" && m.Origin == provider.OriginUser {
			return m.Content
		}
	}
	return ""
}

// messagesContainPrefixed reports whether any message in msgs starts with
// the given lane marker ("[KB]" / "[MEM]"). Every injection carries its
// lane's marker as its prefix, so a prefix
// scan is enough to confirm the previously injected context is still in
// scope for the current conversation.
func messagesContainPrefixed(msgs []provider.Message, prefix string) bool {
	for _, m := range msgs {
		if strings.HasPrefix(m.Content, prefix) {
			return true
		}
	}
	return false
}

// messagesContainExact reports whether any message in msgs carries exactly
// the given content — the skip test for the consecutive-turn dedup. The
// injection builders are deterministic in their inputs, so an identical
// block already in the request proves the model has this content; a stale
// or compacted-away block fails the match and re-injects as usual.
func messagesContainExact(msgs []provider.Message, content string) bool {
	for _, m := range msgs {
		if m.Content == content {
			return true
		}
	}
	return false
}

// insertContextMessage appends a runtime-injected message carrying content
// at the END of the request — after the current turn's user message —
// replacing any previous injection carrying the same marker (context
// blocks never stack across ReAct iterations).
//
// C1 (cache rescue, 拍板 2026-12-31): the block rides at the tail instead
// of after the system prompt. The volatile part of every request is the
// injection's content (recall results change turn to turn); parked at
// index 1 it invalidated the messages-layer prefix on every turn. At the
// tail, everything before the block (system + persisted history) stays
// byte-stable across turns, so the provider's prefix cache covers the
// whole conversation and only the tail message re-pays full price.
func insertContextMessage(hc *HookContext, marker, content string) {
	var filtered []provider.Message
	for _, m := range hc.Messages {
		if !strings.HasPrefix(m.Content, marker) {
			filtered = append(filtered, m)
		}
	}
	// Runtime injection, not a user turn: keeps the block out of web
	// history, the FTS index, the diary, and the auto-persist /
	// auto-title turn counts. The synthetic search pair emitted alongside
	// it is the visible form.
	hc.Messages = append(filtered, provider.Message{
		Role:    "user",
		Content: content,
		Origin:  provider.OriginInjected,
	})
}

// memoryRecallDirective is the framing both memory surfaces share — the
// [MEM] context injection and the synthetic memory_search result below.
// Without it the model treats recalled items as background trivia instead
// of applying them (observed on sub-flagship models). One const, so the two
// renderings of the same hits in the same request cannot drift apart.
const memoryRecallDirective = "Entries that record how this user wants things done are durable preferences: apply them to your current work by default, unless the user's latest message overrides them."

// UnconfirmedMemoryDirective and the trust/time labels live in the shared
// leaf package memtrust so the [MEM] block, the memory_search tool and the
// system prompt all render the identical wording.

// renderMEMBlock renders the [MEM]-prefixed context message body for the
// recalled memories. Deterministic in hits — the property the dedup's
// exact-content match relies on.
func renderMEMBlock(hits []MemoryRecallHit, facts []FactHit) string {
	var sb strings.Builder
	sb.WriteString("[MEM] Memories recalled from past conversations with this user (summaries, not verbatim quotes). " +
		memoryRecallDirective + " " + memtrust.UnconfirmedMemoryDirective +
		" To read the exact messages behind an item, call fetch_messages with its session_key/segments pointer. If you need more memories, call memory_search.\n\n")
	// Total budget on top of the per-item clip: even clipped, a large hit
	// set can inject several KB into every qualifying turn. Stop at the
	// budget (always keeping at least one hit) and tell the model how to
	// see the rest. sb.Len()+len(item) matches fetch_messages.go's result
	// builder idiom; the budget includes the fixed header above.
	const memInjectBudgetBytes = 2048
	for i, h := range hits {
		content := h.Summary
		if len(content) > 300 {
			content = softClipUTF8(content, 300) + "..."
		}
		item := fmt.Sprintf("--- [M%d] %s ---\n%s\n", i+1, h.Topic, content)
		item += memtrust.BasisTimeLabel(h.Kind, h.Basis, h.UpdatedAt) + "\n"
		if p := memoryPointer(h); p != "" {
			item += p + "\n"
		}
		item += "\n"
		if sb.Len()+len(item) > memInjectBudgetBytes && i > 0 {
			fmt.Fprintf(&sb, "(+%d more memories not shown — call memory_search to see them.)\n", len(hits)-i)
			break
		}
		sb.WriteString(item)
	}
	// 06A deterministic fact lane: current values render after the summary
	// items, outside the per-item budget (facts are tiny and authoritative
	// for scalar questions).
	for _, f := range facts {
		sb.WriteString(memtrust.FactLine(f.Key, f.Value, f.Basis, f.Scope, f.UpdatedAt) + "\n")
	}
	return sb.String()
}

// memoryPointer renders a hit's fetch_messages pointer, or "" when the
// producer supplied none. Mirrors the (session_key, segments) shape
// memory_search puts in its tool results.
func memoryPointer(h MemoryRecallHit) string {
	if h.SessionKey == "" || len(h.Segments) == 0 {
		return ""
	}
	parts := make([]string, len(h.Segments))
	for i, s := range h.Segments {
		parts[i] = fmt.Sprintf("%d-%d", s[0], s[1])
	}
	return fmt.Sprintf("[session_key=%s segments=%s]", h.SessionKey, strings.Join(parts, ","))
}

// blockDigest is the C2 reuse key: sha256 of the exact bytes the model
// would see. Deterministic renderers make equal digests mean equal content.
func blockDigest(block string) string {
	sum := sha256.Sum256([]byte(block))
	return hex.EncodeToString(sum[:])
}

// syntheticSearchCall builds the persisted search pair shared by the MEM and
// KB lanes. json.Marshal keeps untrusted query text valid for strict providers.
func syntheticSearchCall(name, query string, limit int, result string) SyntheticToolCall {
	args, _ := json.Marshal(struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}{query, limit})
	return SyntheticToolCall{Name: name, Args: string(args), Result: result}
}

// memHitIDsKey renders the recall batch identity: the summary row ids whose
// synthetic memory_search pair is already persisted in history. Same ids →
// the pair is never Append'ed again (C2: 只记一次), no matter how many
// turns re-recall the same batch.
func memHitIDsKey(hits []MemoryRecallHit) string {
	parts := make([]string, len(hits))
	for i, h := range hits {
		parts[i] = fmt.Sprint(h.ID)
	}
	return strings.Join(parts, ",")
}

// laneInjectState is one lane's C2 bookkeeping: what the previous turn
// injected (digest), whether the one-shot reuse was already spent, and
// which recall/search batch already has its synthetic pair persisted.
type laneInjectState struct {
	digest   string // digest of the last block injected
	batchKey string // batch identity of the last persisted synthetic pair ([MEM]: summary ids; [KB]: the digest)
	pairText string // exact synthetic pair result text (reuse visibility probe)
	reused   bool   // the one-consecutive-reuse allowance is spent
}

type laneInjectDecision int

const (
	injectFull laneInjectDecision = iota
	injectDuplicate
	injectReuse
)

// decide centralizes the C2 policy shared by the MEM and KB lanes. Strict KB
// responses disable dedup/reuse but still use the same full-injection path.
func (l *laneInjectState) decide(msgs []provider.Message, block, digest string, allowDedup bool) laneInjectDecision {
	if allowDedup && messagesContainExact(msgs, block) {
		return injectDuplicate
	}
	if allowDedup && l.canReuse(msgs, digest) {
		return injectReuse
	}
	return injectFull
}

// canReuse reports the one-shot cross-turn reuse: this turn's block renders
// byte-identical to the previous injection AND that turn's persisted pair
// is still visible in history. When this turn's recall renders byte-identical
// to the immediately previous turn's, the full block is not re-sent — the
// model reads the content from the persisted synthetic pair in history.
func (l *laneInjectState) canReuse(msgs []provider.Message, digest string) bool {
	return !l.reused && l.digest == digest && l.pairText != "" && messagesContainExact(msgs, l.pairText)
}

// markInjected records a full injection (or a strict-mode pair) of digest.
func (l *laneInjectState) markInjected(digest string) {
	l.digest = digest
	l.reused = false
}

// sessionInjectState is the per-session C2 state, one lane each.
type sessionInjectState struct {
	mem laneInjectState
	kb  laneInjectState
}

// injectStateRegistry holds the per-session C2 states for ONE AutoQueryHook
// closure (per agent). Hooks of different agents are independent; within an
// agent, distinct sessions may fire concurrently, so the map is
// mutex-guarded. State is process-local: a restart re-persists one
// duplicate pair at worst — the accepted tradeoff vs. persisting digests
// into the session.
type injectStateRegistry struct {
	mu     sync.Mutex
	states map[string]*sessionInjectState
	// C6 observability counters (拍板 2026-12-31): how often the reuse
	// notice replaced a full block. Emitted on each reuse event so the
	// count is greppable from logs alongside the llm_call_diag cache
	// metrics.
	memReuses int
	kbReuses  int
}

// maxTrackedSessions bounds the registry: a long-running agent would
// otherwise keep one state (holding the persisted pair texts) for every
// session key that ever fired a lane. Past the cap everything resets — an
// evicted session at worst re-persists one synthetic pair, the same trade
// a restart already makes.
const maxTrackedSessions = 256

// stateFor returns (creating if needed) the C2 state for a session key.
func (r *injectStateRegistry) stateFor(sessionKey string) *sessionInjectState {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.states[sessionKey]
	if !ok {
		if len(r.states) >= maxTrackedSessions {
			r.states = map[string]*sessionInjectState{}
		}
		st = &sessionInjectState{}
		r.states[sessionKey] = st
	}
	return st
}

// countReuse bumps and returns the lane's cumulative reuse count.
func (r *injectStateRegistry) countReuse(lane string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if lane == "kb" {
		r.kbReuses++
		return r.kbReuses
	}
	r.memReuses++
	return r.memReuses
}

// buildMemoryResultSummary renders the memory lane's synthetic
// memory_search result (UI visibility of the auto-recall).
func buildMemoryResultSummary(hits []MemoryRecallHit) string {
	var sb strings.Builder
	// Shared framing const rather than a second copy: the [MEM] injection
	// above and this tool_result are seen by the model in the same request,
	// and two hand-maintained directives would drift.
	sb.WriteString("Recalled from past conversations. " + memoryRecallDirective + "\n\n")
	for i, h := range hits {
		// Same 300-byte clip as the [MEM] injection: this renders into the
		// synthetic tool_result the model also sees, and it must not be the
		// unbounded copy of a bounded injection.
		content := h.Summary
		if len(content) > 300 {
			content = softClipUTF8(content, 300) + "..."
		}
		fmt.Fprintf(&sb, "%d. **%s** — %s", i+1, h.Topic, content)
		if p := memoryPointer(h); p != "" {
			sb.WriteString(" " + p)
		}
		if i < len(hits)-1 {
			sb.WriteString("\n")
		}
	}
	sb.WriteString("\n\nTo read the exact messages behind an item, call fetch_messages with its pointer.")
	return sb.String()
}

// laneGate is the three-state trigger verdict for one auto-recall group.
type laneGate uint8

const (
	gateSkip     laneGate = iota // off, or trigger conditions not met
	gateFire                     // search now — no judge call needed
	gateNeedsLLM                 // "smart" without a keyword hit — the shared judge call decides
)

// laneGateFor classifies one auto-recall group's trigger, given its
// AutoMode ("always" / "smart" / "keyword" / "disabled") and keywords.
// "smart": a keyword hit fires immediately (the deterministic fast
// path); a miss defers to the shared judge call's need verdict.
func laneGateFor(autoMode, query string, keywords []string) laneGate {
	switch autoMode {
	case "always":
		return gateFire
	case "smart":
		if containsAnyKeyword(query, keywords) {
			return gateFire
		}
		return gateNeedsLLM
	case "keyword":
		if containsAnyKeyword(query, keywords) {
			return gateFire
		}
		return gateSkip
	default:
		return gateSkip
	}
}

// degradeAutoModeForChatOnly maps "always" and "smart" to "keyword" and
// leaves every other mode untouched. Used by chat-only turns to silence
// proactive recall (and skip its judge calls) without turning off lanes
// the user configured, and without enabling lanes that were off (""
// stays "").
func degradeAutoModeForChatOnly(mode string) string {
	if mode == "always" || mode == "smart" {
		return "keyword"
	}
	return mode
}

// ackWords is the whole-message acknowledgement set for the layer-0
// short-circuit: pure reactions that never warrant a recall search, an
// injection, or the judge call itself. Whole-match only — checked by
// exact equality after trim/punctuation strip, never substring, so
// "好的，那 X 再整理一下" falls through to the normal gates.
var ackWords = map[string]bool{
	"好的": true, "好": true, "好嘞": true, "好吧": true,
	"嗯": true, "嗯嗯": true, "嗯呢": true, "哦": true, "噢": true,
	"ok": true, "okay": true, "行": true, "对": true, "是的": true,
	"收到": true, "明白": true, "知道了": true, "清楚了": true,
	"继续": true, "接着说": true, "那先这样": true, "先这样": true,
	"谢谢": true, "感谢": true, "辛苦了": true,
}

// isPureAckMessage reports whether s is nothing but an acknowledgement,
// optionally followed by trailing punctuation. Layer 0 of the trigger
// stack: cheaper than every other gate and applies to all modes.
func isPureAckMessage(s string) bool {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.TrimRight(s, "。！!？?，,、~～…;. ")
	// No re-trim needed: the cutset already contains the space, so nothing
	// can trail the stripped punctuation.
	return ackWords[s]
}

func containsAnyKeyword(text string, keywords []string) bool {
	lower := strings.ToLower(text)
	for _, kw := range keywords {
		if kw != "" && strings.Contains(lower, strings.ToLower(kw)) {
			return true
		}
	}
	return false
}

func buildKBAnswer(results []KBResult, query string) string {
	var sb strings.Builder
	for i, r := range results {
		fmt.Fprintf(&sb, "--- Source: %s (chunk %d) ---\n", r.SourceTitle, r.ChunkIndex)
		sb.WriteString(r.Content)
		if i < len(results)-1 {
			sb.WriteString("\n\n")
		}
	}
	return sb.String()
}

// renderKBBlock renders the [KB]-prefixed context message body for the
// search results and their [K#] citations. Deterministic in its inputs —
// the property the dedup's exact-content match relies on.
func renderKBBlock(results []KBResult, citations []string) string {
	var sb strings.Builder
	// Fixed [KB] marker prefix so messagesContainKBContext's cache-hit
	// check still recognizes this injection across ReAct iterations.
	sb.WriteString("[KB] The following information was retrieved from the knowledge base and may be relevant to the user's question. Use it to enhance your response if relevant.\n\n")
	for i, r := range results {
		fmt.Fprintf(&sb, "--- [%s] Source: %s (chunk %d) ---\n", citations[i], r.SourceTitle, r.ChunkIndex)
		content := r.Content
		if len(content) > 500 {
			content = softClipUTF8(content, 500) + "..."
		}
		sb.WriteString(content)
		sb.WriteString("\n\n")
	}
	switch {
	case len(citations) >= 2:
		sb.WriteString(fmt.Sprintf("When you use a fact from the sources above, cite it inline with the bracketed id, e.g. [%s]; if several sources support a point, cite all of them, e.g. [%s][%s].\n\n", citations[0], citations[0], citations[1]))
	case len(citations) == 1:
		sb.WriteString(fmt.Sprintf("When you use a fact from the sources above, cite it inline with the bracketed id, e.g. [%s].\n\n", citations[0]))
	default:
		sb.WriteString("When you use a fact from the sources above, cite it inline with the bracketed id.\n\n")
	}
	return sb.String()
}

func indicatorNotFoundMsg() string {
	return "[KB] 知识库中未找到相关信息。"
}
