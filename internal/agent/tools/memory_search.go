package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fluctio-ai/fluctio/internal/embedding"
	"github.com/fluctio-ai/fluctio/internal/store"
)

// citedSummariesKey carries a *map[int64]bool of conversation-summary IDs
// already surfaced this turn, so repeated memory_search calls don't re-feed
// the LLM the same summary.
type citedSummariesKey struct{}

func WithCitedSummaries(ctx context.Context, cited *map[int64]bool) context.Context {
	return context.WithValue(ctx, citedSummariesKey{}, cited)
}

func citedSummariesFromCtx(ctx context.Context) *map[int64]bool {
	m, _ := ctx.Value(citedSummariesKey{}).(*map[int64]bool)
	return m
}

// consumedRecallIDsKey carries a *[]string of recall ids minted this turn.
// fetch_messages / memory_fetch read it back and mark those events
// consumed — the recall.consumed adoption signal.
type consumedRecallIDsKey struct{}

func WithConsumedRecallIDs(ctx context.Context, ids *[]string) context.Context {
	return context.WithValue(ctx, consumedRecallIDsKey{}, ids)
}

func consumedRecallIDsFromCtx(ctx context.Context) *[]string {
	ids, _ := ctx.Value(consumedRecallIDsKey{}).(*[]string)
	return ids
}

// markRecallConsumed marks a just-minted recall id as "pending consumption
// attribution" on the turn's ctx (if wired) so a later fetch in the same
// turn can flag it consumed. No-op without the ctx value.
func markRecallConsumed(ctx context.Context, recallID string) {
	if ids := consumedRecallIDsFromCtx(ctx); ids != nil {
		*ids = append(*ids, recallID)
	}
}

// flushRecallConsumed promotes the turn's pending recall ids to consumed
// on the summary DB — the tools that can surface recalled memories after a
// search call this once their output is actually delivered. Best-effort;
// no-op without ids or a DB.
func flushRecallConsumed(ctx context.Context, r *Registry) {
	if ids := consumedRecallIDsFromCtx(ctx); ids != nil && len(*ids) > 0 && r.summaryDB != nil {
		_ = r.summaryDB.MarkRecallEventsConsumed(ctx, *ids)
	}
}

// FTSSearcher is the interface for FTS5-based memory search.
//
// SearchByAgent is the required path: the FTS index is shared across
// agents, so the unscoped Search would surface other agents'
// conversation bodies. Search stays on the interface only for callers
// that already hold agent-scoped rows; memory_search never calls it.
type FTSSearcher interface {
	Search(query string, limit int) ([]store.FTSResult, error)
	SearchByAgent(ctx context.Context, agentID, query string, limit int) ([]store.FTSResult, error)
}

// VectorSearcher is the subset of *store.DBStore needed for vector recall.
type VectorSearcher interface {
	SearchConversationSummariesVector(ctx context.Context, embedding []float32, limit int) ([]int64, error)
	SearchConversationSummariesVectorScored(ctx context.Context, embedding []float32, limit int) ([]store.VecSummaryHit, error)
	GetConversationSummariesByIDs(ctx context.Context, ids []int64) ([]store.ConversationSummary, error)
	GetActiveSummariesByIDs(ctx context.Context, agentID string, ids []int64) ([]store.ConversationSummary, error)
	GetConversationSummaryEmbeddings(ctx context.Context, ids []int64) (map[int64][]float32, error)
}

// Reranker is the local mirror of embedding.Reranker used by memory_search.
type Reranker interface {
	Rerank(ctx context.Context, query string, documents []string, topN int) ([]embedding.ScoredDocument, error)
	Available() bool
}

type memorySearchArgs struct {
	Query string `json:"query"`
	Limit int    `json:"limit,omitempty"` // default 10, clamped to memorySearchMaxLimit
}

// memorySearchMaxLimit is the hard cap on how many summaries one
// memory_search call may surface. 3-5 well-chosen hits answer a recall
// need; 15 floods the context with borderline-relevant session digests.
const memorySearchMaxLimit = 10

// memoryBudgetNote is appended to all three memory-tool descriptions so
// the per-turn call budget stays single-sourced.
const memoryBudgetNote = "Memory tools (memory_search / memory_fetch / fetch_messages) share a combined 3-call-per-turn budget."

type searchResult struct {
	File      string  `json:"file"`
	Line      int     `json:"line"`
	Content   string  `json:"content"`
	Timestamp string  `json:"timestamp,omitempty"`
	Score     float64 `json:"-"`
}

// SummarySearcher is the subset of *store.DBStore the memory_search
// tool needs. *store.DBStore satisfies this implicitly.
type SummarySearcher interface {
	SearchConversationSummariesFTS(
		ctx context.Context,
		agentID, query string,
		limit int,
	) ([]store.ConversationSummary, error)
	// IncrementConversationSummaryAccess is the reinforcement signal —
	// bump access_count + last_accessed for surfaced summaries so
	// frequently-recalled ones score higher on future queries.
	IncrementConversationSummaryAccess(ctx context.Context, ids []int64) error
	// GetAgentMMRLambda returns the agent's current best MMR lambda
	// (bandit-tuned; default 0.6 before any feedback).
	GetAgentMMRLambda(ctx context.Context, agentID string) (float64, error)
	// InsertRecallEvent records one recall so stage-2b feedback can be
	// attributed to the lambda that produced it.
	InsertRecallEvent(ctx context.Context, ev store.RecallEvent) error
	// InsertRecallDebugEvent records the recall funnel (per-lane ranks,
	// per-gate drop counts) for observability. Best-effort.
	InsertRecallDebugEvent(ctx context.Context, ev store.RecallDebugEvent) error
	// MarkRecallEventsConsumed flags recall ids as consumed (adoption
	// signal) when a later fetch follows the surfaced pointer.
	MarkRecallEventsConsumed(ctx context.Context, recallIDs []string) error
}

// RegisterMemorySearch registers the memory_search tool.
//
// Cross-session recall via conversation_summaries is enabled by calling
// SetSummarySearcher on the registry after Agent construction (the
// relational store isn't available at registration time). Until wired,
// the tool falls back to the legacy JSONL scan / FTS5 index.
func RegisterMemorySearch(r *Registry, workspace string, fts ...FTSSearcher) {
	var searcher FTSSearcher
	if len(fts) > 0 {
		searcher = fts[0]
	}

	// Serial registration: the tool writes the turn-shared
	// citedSummaries/consumedRecallIDs collections handed in via ctx
	// (plain map + slice). Two memory_search calls fanned out in the
	// same round would write them concurrently — a process-fatal
	// concurrent map write. RegisterSerial queues same-tool callers.
	r.RegisterSerial("memory_search",
		"Search through summaries of past conversations with this chatter across all sessions. "+
			"Returns each summary + keywords + a (session_key, seq_start, seq_end) pointer; "+
			"call fetch_messages() with the pointer to retrieve verbatim original messages. "+
			memoryBudgetNote+" "+
			"If repeated searches find nothing relevant, the information likely isn't in memory; answer from what you have.",
		map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"query": map[string]interface{}{
					"type":        "string",
					"description": StandaloneQueryHint,
				},
				"limit": map[string]interface{}{
					"type":        "integer",
					"description": "Maximum number of results to return (default 10, hard cap 10). 3-5 focused results are usually enough — a larger limit does not improve recall.",
				},
			},
			"required": []string{"query"},
		}, makeMemorySearch(r, workspace, searcher))
}

func makeMemorySearch(r *Registry, workspace string, fts FTSSearcher) ToolFunc {
	return func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
		var args memorySearchArgs
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", fmt.Errorf("parse args: %w", err)
		}

		if args.Query == "" {
			return "", fmt.Errorf("query is required")
		}

		limit := args.Limit
		if limit <= 0 {
			limit = 10
		}
		// Clamp: the LLM tends to over-fetch (observed limit=15 returning
		// 9/15 irrelevant hits); more results is not more recall — it just
		// floods the context and dilutes the feedback signal.
		if limit > memorySearchMaxLimit {
			limit = memorySearchMaxLimit
		}

		// Path A (preferred): conversation_summaries table — cross-session
		// recall scoped to the current chatter. Three-stage pipeline:
		//   A1. FTS/LIKE keyword search (always available)
		//   A2. Vector KNN (if embedder is configured)
		//   A3. Cross-encoder reranker (if configured)
		// A1+A2 merge into a pool; A3 re-ranks to top-K.
		if r != nil && r.summaryDB != nil {
			if r.agentID != "" {
				poolSize := limit * 3
				if poolSize < 30 {
					poolSize = 30
				}
				// queryEmb is filled by the vector-recall stage below and
				// reused by MMR; stays nil when the embedder is off.
				var queryEmb []float32
				// Recall funnel trace — observability only, never changes
				// behavior: per-lane ranks/scores per candidate and per-gate
				// drop counts, written on every Path A exit (including the
				// empty-result and fts-error ones, which are exactly the
				// silences the counters exist to explain).
				dbgGates := map[string]int{}
				dbgParams := map[string]any{"limit": limit, "pool_size": poolSize}
				ftsRank := map[int64]int{}
				vecRank := map[int64]int{}
				vecDist := map[int64]float64{}
				var dbgCos map[int64]float64
				dbgCandidates := 0
				var dbgHits []store.RecallDebugHit
				defer func() {
					_ = r.summaryDB.InsertRecallDebugEvent(ctx, store.RecallDebugEvent{
						AgentID:    r.agentID,
						Lane:       "memory_search",
						Trigger:    "tool",
						Query:      args.Query,
						Candidates: dbgCandidates,
						Gates:      dbgGates,
						Params:     dbgParams,
						Hits:       dbgHits,
					})
				}()
				hits, err := r.summaryDB.SearchConversationSummariesFTS(ctx, r.agentID, args.Query, poolSize)
				if err != nil {
					dbgGates["fts_failed"] = 1
					goto fallback
				}
				for i, h := range hits {
					ftsRank[h.ID] = i + 1
				}
				if len(hits) == 0 {
					dbgGates["fts_empty"] = 1
				}

				// Vector recall: embed query → KNN → fetch by ID → merge.
				// SearchConversationSummariesVectorScored is a GLOBAL KNN (vec0
				// can't filter by metadata), so the fetched rows MUST be
				// re-scoped to agent here — keep only this agent's summaries.
				// Gating happens downstream (relative floor, reranker): the raw
				// KNN distance is a scale-trap (1/(1+L2) vs cosine) and no
				// longer gates here.
				if r.vecDB != nil && r.embedder != nil && r.embedder.Available() {
					// Vectorization is configured, so the vector lane is a
					// first-class path, not an enhancement. A failed embed or
					// KNN fails the tool instead of silently degrading to
					// keyword-only results — silent degradation was the
					// junk-recall root cause (2026-10-09). Keyword recall is
					// the designed path only when no embedder is configured.
					vecFail := func(err error) (string, error) {
						return "", fmt.Errorf("vector recall unavailable, refusing keyword-only degradation: %w", err)
					}
					vecs, embErr := r.embedder.Embed(ctx, []string{args.Query})
					if embErr != nil || len(vecs) != 1 {
						if embErr == nil {
							embErr = fmt.Errorf("unexpected embedding count %d", len(vecs))
						}
						dbgGates["embed_failed"] = 1
						return vecFail(embErr)
					}
					queryEmb = vecs[0]
					vecScored, vecErr := r.vecDB.SearchConversationSummariesVectorScored(ctx, vecs[0], poolSize)
					if vecErr != nil {
						dbgGates["vec_failed"] = 1
						return vecFail(vecErr)
					}
					if len(vecScored) == 0 {
						dbgGates["vec_empty"] = 1
					}
					for i, sh := range vecScored {
						vecRank[sh.ID] = i + 1
						vecDist[sh.ID] = math.Round(sh.Distance*10000) / 10000
					}
					if len(vecScored) > 0 {
						scopedIDs := make([]int64, 0, len(vecScored))
						for _, sh := range vecScored {
							scopedIDs = append(scopedIDs, sh.ID)
						}
						if len(scopedIDs) > 0 {
							// Active-only fetch (agent + superseded filters live
							// in the store now): a state flip (installed→removed)
							// must not surface both sides as equally valid
							// memories.
							vecHits, fetchErr := r.vecDB.GetActiveSummariesByIDs(ctx, r.agentID, scopedIDs)
							if fetchErr == nil {
								if d := len(scopedIDs) - len(vecHits); d > 0 {
									dbgGates["scope_filtered"] = d
								}
								hits = mergeSummaryResults(hits, vecHits, poolSize)
							}
						}
					}
				}
				dbgCandidates = len(hits)

				// Drop summaries already surfaced earlier this turn so repeat
				// memory_search calls don't re-feed the LLM the same content.
				if cited := citedSummariesFromCtx(ctx); cited != nil {
					fresh := make([]store.ConversationSummary, 0, len(hits))
					for _, h := range hits {
						if !(*cited)[h.ID] {
							fresh = append(fresh, h)
						}
					}
					if d := len(hits) - len(fresh); d > 0 {
						dbgGates["cited_dedup"] = d
					}
					hits = fresh
				}

				if len(hits) == 0 {
					return "No matching conversation summaries found. Try different keywords, or call fetch_messages directly if you know the session_key.", nil
				}

				// Cross-encoder reranker: extract summaries as documents, rerank
				if r.reranker != nil && r.reranker.Available() && len(hits) > limit {
					docs := make([]string, len(hits))
					for i, h := range hits {
						docs[i] = h.Summary
					}
					scored, rerankErr := r.reranker.Rerank(ctx, args.Query, docs, limit)
					if rerankErr == nil {
						before := len(hits)
						hits = reorderByRerank(hits, scored)
						if d := before - len(hits); d > 0 {
							dbgGates["rerank_dropped"] = d
						}
					}
				}

				// MMR diversity rerank: when embeddings are available and
				// the pool still exceeds limit, pick a diversity-aware
				// top-K. Lambda is the agent's current bandit-tuned value
				// (default 0.6); ε-greedy occasionally explores a neighbor
				// so stage-2b feedback can discover better values. Each
				// recall is logged (recall_id + lambda + summary ids) for
				// that feedback linkage. Best-effort throughout.
				if queryEmb != nil && r.vecDB != nil && len(hits) > limit {
					embMap, mmrErr := r.vecDB.GetConversationSummaryEmbeddings(ctx, summaryIDs(hits))
					if mmrErr == nil && len(embMap) >= limit {
						lambda := store.DefaultMMRLambda
						if r.summaryDB != nil {
							if l, lErr := r.summaryDB.GetAgentMMRLambda(ctx, r.agentID); lErr == nil {
								lambda = l
							}
						}
						explored := false
						if rand.Float64() < mmrExploreEpsilon {
							if rand.Intn(2) == 0 {
								lambda += mmrExploreDelta
							} else {
								lambda -= mmrExploreDelta
							}
							lambda = clampLambda(lambda)
							explored = true
						}
						mmrHits := SelectMMR(hits, embMap, queryEmb, lambda, limit)
						if len(mmrHits) >= limit {
							// Per-hit relevance (cosine of query vs summary
							// embedding), stored with the recall event so the
							// surfaced set can be audited and thresholds
							// calibrated without re-running the search.
							scores := make(map[int64]float64, len(mmrHits))
							for _, h := range mmrHits {
								if v, ok := embMap[h.ID]; ok {
									scores[h.ID] = round4(cosineSim(queryEmb, v))
								}
							}
							dbgCos = scores
							dbgParams["lambda"] = lambda
							dbgParams["explored"] = explored
							// Relative floor (abstention): MMR's contract is
							// "fill the limit", which pads weak pools with
							// borderline hits. Surface only what is close
							// enough to this query's own best hit instead.
							beforeFloor := len(mmrHits)
							mmrHits = applyRelativeFloor(mmrHits, scores, recallRelFloorAlpha)
							if d := beforeFloor - len(mmrHits); d > 0 {
								dbgGates["rel_floor"] = d
							}
							hits = mmrHits
							if r.summaryDB != nil {
								recallID := newRecallID()
								_ = r.summaryDB.InsertRecallEvent(ctx, store.RecallEvent{
									RecallID:   recallID,
									AgentID:    r.agentID,
									UserID:     r.userID,
									SessionKey: r.bindState().sessionID,
									Query:      args.Query,
									Scores:     scores,
									Lambda:     lambda,
									Explored:   explored,
									SummaryIDs: summaryIDs(mmrHits),
								})
								// Register for consumption attribution: a
								// fetch_messages call in this same turn
								// marks the event consumed.
								markRecallConsumed(ctx, recallID)
							}
						}
					}
				}

				// Survivors carry per-lane attribution: which lanes surfaced
				// them ("both" is the strongest recall signal), at what rank,
				// and the raw per-lane scores for offline threshold tuning.
				for _, h := range hits {
					dh := store.RecallDebugHit{ID: strconv.FormatInt(h.ID, 10)}
					fr, inFTS := ftsRank[h.ID]
					vr, inVec := vecRank[h.ID]
					switch {
					case inFTS && inVec:
						dh.HitType = "both"
					case inVec:
						dh.HitType = "vector"
					default:
						dh.HitType = "fts"
					}
					dh.Ranks = map[string]int{}
					if inFTS {
						dh.Ranks["fts"] = fr
					}
					if inVec {
						dh.Ranks["vector"] = vr
					}
					dh.Scores = map[string]float64{}
					if d, ok := vecDist[h.ID]; ok {
						dh.Scores["vector"] = d
					}
					if dbgCos != nil {
						if c, ok := dbgCos[h.ID]; ok {
							dh.Scores["cosine"] = c
							dh.Score = c
						}
					}
					dbgHits = append(dbgHits, dh)
				}

				// Reinforcement: bump access_count for the surfaced
				// summaries so frequently-recalled ones score higher
				// (and refresh recency) on future queries. Best-effort.
				if len(hits) > 0 {
					_ = r.summaryDB.IncrementConversationSummaryAccess(ctx, summaryIDs(hits))
				}

				if cited := citedSummariesFromCtx(ctx); cited != nil {
					for _, h := range hits {
						(*cited)[h.ID] = true
					}
				}
				// Layered injection: a large hit set ships as a compact
				// id+topic index — the LLM pulls full detail (and the
				// session pointer for fetch_messages) via memory_fetch
				// only for the hits it actually uses.
				if len(hits) > memoryCompactThreshold {
					return formatSummaryCompact(hits, args.Query), nil
				}
				return formatSummaryResults(hits, args.Query), nil
			}
		}
	fallback:

		// Path B (legacy fallback): FTS5 index of memory/logs/*.jsonl.
		// Agent-scoped only (SearchByAgent, matching the agent_id dimension
		// Index writes): the index is shared across agents, so an unfiltered
		// search would read other agents' conversation bodies. Without an
		// agent identity on the turn, skip the lane entirely (fail closed)
		// and fall through to Path C, which scans this agent's own workspace.
		if fts != nil && r != nil && r.agentID != "" {
			ftsResults, err := fts.SearchByAgent(ctx, r.agentID, args.Query, limit)
			if err == nil && len(ftsResults) > 0 {
				return formatFTSResults(ftsResults, args.Query), nil
			}
		}

		// Path C (legacy last resort): raw file scan of memory/logs/*.jsonl
		results := searchMemoryLogs(workspace, args.Query, limit)
		if len(results) == 0 {
			return "No matching entries found.", nil
		}
		return formatLegacyResults(results, args.Query), nil
	}
}

// mergeSummaryResults unions the FTS and vector ranked lists for the
// memory_search pool.
func mergeSummaryResults(fts, vec []store.ConversationSummary, limit int) []store.ConversationSummary {
	return FuseSummariesRRF(fts, vec, limit)
}

// rrfK is the standard Reciprocal Rank Fusion damping constant. Large
// enough that rank 1 vs rank 2 differs mildly, not winner-take-all.
const rrfK = 60.0

// Exported aliases so the recallcheck harness (ablation grid, production
// marker) references these knobs instead of restating their values — a
// production tuning change must not silently mis-mark the reference row.
const (
	RRFK                 = rrfK
	MemorySearchMaxLimit = memorySearchMaxLimit
	RecallRelFloorAlpha  = recallRelFloorAlpha
)

// FuseSummariesRRF merges two ranked lists with Reciprocal Rank Fusion:
// score(d) = Σ 1/(rrfK + rank(d)) across the lists. Rank-based fusion
// sidesteps the incomparable metrics of the two lanes (FTS relevance vs
// embedding similarity) and promotes hits both lanes agree on — the FTS
// lane is precise for keyword-ish queries while the vector lane covers
// paraphrases, and a hit found by both is the strongest recall signal.
// Deterministic: ties break by summary ID. Returns at most `limit` (0 =
// no cap).
func FuseSummariesRRF(fts, vec []store.ConversationSummary, limit int) []store.ConversationSummary {
	score := make(map[int64]float64)
	byID := make(map[int64]store.ConversationSummary)
	add := func(list []store.ConversationSummary) {
		for i, s := range list {
			if _, dup := byID[s.ID]; !dup {
				byID[s.ID] = s
			}
			score[s.ID] += 1 / (rrfK + float64(i+1))
		}
	}
	add(fts)
	add(vec)
	ids := make([]int64, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(a, b int) bool {
		if score[ids[a]] != score[ids[b]] {
			return score[ids[a]] > score[ids[b]]
		}
		return ids[a] < ids[b]
	})
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	out := make([]store.ConversationSummary, 0, len(ids))
	for _, id := range ids {
		out = append(out, byID[id])
	}
	return out
}

// recallRelFloorAlpha is the relative relevance floor: a surfaced hit is
// dropped when its relevance < alpha × (the best hit's relevance).
// Absolute cosine thresholds barely discriminate on same-language corpora
// — embedding distances compress, so "小毛驴飞天图片" cleared a 0.45 gate
// for the query "芃芃 学习" (2026-08-18 audit). A floor relative to the
// query's own best hit adapts to each query's score distribution instead.
const recallRelFloorAlpha = 0.75

// applyRelativeFloor keeps hits scoring at or above alpha·max(score) of
// the set. The best hit always survives (alpha < 1), so the result is
// never empty; hits without a recorded score are kept (no evidence to
// drop them). This is the abstention semantic: recall fewer rather than
// pad the limit with borderline hits.
func applyRelativeFloor(hits []store.ConversationSummary, scores map[int64]float64, alpha float64) []store.ConversationSummary {
	if len(hits) <= 1 || len(scores) == 0 || alpha <= 0 || alpha >= 1 {
		return hits
	}
	best := 0.0
	for _, h := range hits {
		if s, ok := scores[h.ID]; ok && s > best {
			best = s
		}
	}
	if best <= 0 {
		return hits
	}
	floor := alpha * best
	out := make([]store.ConversationSummary, 0, len(hits))
	for _, h := range hits {
		if s, ok := scores[h.ID]; !ok || s >= floor {
			out = append(out, h)
		}
	}
	return out
}

// memInjectAbsFloor is the absolute cosine floor for the [MEM] auto-recall
// injection lane. Auto-recall is unrequested context: a hit must beat this
// floor AND the relative floor (recallRelFloorAlpha × best) to be injected
// at all — when nothing qualifies the lane stays silent (the owner's
// explicit preference: no junk over silence). 0.5 sits above the noise band
// the 2026-08-18 audit caught ("小毛驴飞天图片" cleared a 0.45 gate for
// "芃芃 学习") while keeping the genuine hits observed on bge-m3
// (0.53–0.65 for related query/summary pairs).
const memInjectAbsFloor = 0.5

// MemRecallFloor resolves the agent-configured absolute cosine floor for
// the [MEM] lane. Tighten-only: the built-in 0.5 is a hard minimum — a
// configured value can raise the floor but never lower it. The absolute
// floor is the lane's anti-junk guard on weak-best queries, exactly where
// the relative floor (0.75 × a low best) offers no protection. Inputs
// above 1 clamp to 1 (total silence).
func MemRecallFloor(p *float64) float64 {
	if p == nil {
		return memInjectAbsFloor
	}
	return min(1, max(memInjectAbsFloor, *p))
}

// ErrEmbeddingFailed marks "an embedder is configured but the call
// failed", so callers (the recall test box) can distinguish it from store
// failures and degrade transparently instead of surfacing a bare 500.
var ErrEmbeddingFailed = errors.New("embedding call failed")

// SemanticMemRecall is the [MEM] auto-recall lane's searcher. FTS gathers a
// broad candidate pool; when an embedder is configured the query embedding
// re-ranks candidates by cosine and the injection floors drop everything not
// clearly relevant. Survivors (up to 2× limit) then go through the
// cross-encoder when one is configured — the reranker picks the final top-K
// order, so the lane gets precision at the cost of one rerank call per
// message. absFloor is the lane's configured floor pointer
// (kb.memoryThreshold, nil = built-in 0.5); MemRecallFloor applies the
// tighten-only clamp here — the single enforcement point, so callers
// can't feed an unclamped value. Without an embedder, plain FTS order
// stands: vector off means lexical IS the designed path, not a
// degradation. Recall events are
// recorded on the semantic path (record=true) so the tuning page audits
// what the user actually sees injected; previews (the recall test box) pass
// record=false so a test query doesn't pollute the audit list.
func SemanticMemRecall(ctx context.Context, db *store.DBStore, emb embedding.Embedder, rr embedding.Reranker, agentID, userID, query string, limit int, absFloor *float64, record bool) ([]store.ConversationSummary, error) {
	poolLimit := limit * 3
	if poolLimit < 10 {
		poolLimit = 10
	}
	// Recall funnel trace — observability only. Always built, but written
	// only when record=true (the recall test box passes false so previews
	// don't pollute the audit stream). The defer writes on every exit,
	// including the empty/silent ones those counters exist to explain.
	dbgGates := map[string]int{}
	dbgParams := map[string]any{"limit": limit, "pool_size": poolLimit}
	dbgCandidates := 0
	var dbgHits []store.RecallDebugHit
	ftsRank := map[int64]int{}
	vecRank := map[int64]int{}
	if record && db != nil {
		defer func() {
			_ = db.InsertRecallDebugEvent(ctx, store.RecallDebugEvent{
				AgentID:    agentID,
				Lane:       "mem_inject",
				Trigger:    "auto",
				Query:      query,
				Candidates: dbgCandidates,
				Gates:      dbgGates,
				Params:     dbgParams,
				Hits:       dbgHits,
			})
		}()
	}
	hits, err := db.SearchConversationSummariesFTS(ctx, agentID, query, poolLimit)
	if err != nil {
		dbgGates["fts_failed"] = 1
		return nil, err
	}
	dbgCandidates = len(hits)
	for i, h := range hits {
		ftsRank[h.ID] = i + 1
	}
	if len(hits) == 0 {
		// FTS is the only candidate source — no pool means nothing to
		// rank, so skip the embed call entirely (common for fresh agents
		// or queries with no lexical overlap).
		dbgGates["no_pool"] = 1
		return nil, nil
	}
	if emb == nil || !emb.Available() {
		if len(hits) > limit {
			dbgGates["over_limit"] = len(hits) - limit
			hits = hits[:limit]
		}
		// No embedder: lexical FTS order is the designed path — mark it so
		// the funnel row doesn't read as an unexplained vector-lane silence.
		dbgGates["no_embedder"] = 1
		for _, h := range hits {
			dh := store.RecallDebugHit{
				ID:      strconv.FormatInt(h.ID, 10),
				HitType: "fts",
				Ranks:   map[string]int{},
			}
			if r, ok := ftsRank[h.ID]; ok {
				dh.Ranks["fts"] = r
			}
			dbgHits = append(dbgHits, dh)
		}
		return hits, nil
	}
	vecs, embErr := emb.Embed(ctx, []string{query})
	if embErr != nil || len(vecs) != 1 {
		// Vector is configured but the call failed: no silent lexical
		// degradation — return the error; the hook injects nothing.
		if embErr == nil {
			embErr = fmt.Errorf("unexpected embedding count %d", len(vecs))
		}
		dbgGates["embed_failed"] = 1
		return nil, fmt.Errorf("%w: %w", ErrEmbeddingFailed, embErr)
	}
	embMap, _ := db.GetConversationSummaryEmbeddings(ctx, summaryIDs(hits))
	type scoredHit struct {
		hit store.ConversationSummary
		cos float64
	}
	scored := make([]scoredHit, 0, len(hits))
	for _, h := range hits {
		// Summaries without embeddings can't be judged — drop rather than
		// inject unverified.
		if v, ok := embMap[h.ID]; ok && len(v) == len(vecs[0]) {
			scored = append(scored, scoredHit{h, cosineSim(vecs[0], v)})
		} else {
			dbgGates["missing_embedding"]++
		}
	}
	if len(scored) == 0 {
		return nil, nil
	}
	sort.Slice(scored, func(i, j int) bool { return scored[i].cos > scored[j].cos })
	for i, sh := range scored {
		vecRank[sh.hit.ID] = i + 1
	}
	floor := MemRecallFloor(absFloor)
	if rel := recallRelFloorAlpha * scored[0].cos; rel > floor {
		floor = rel
	}
	dbgParams["abs_floor"] = floor
	dbgParams["rel_floor_alpha"] = recallRelFloorAlpha
	// Survivors pass the floors; over-fetch 2× the limit so the reranker
	// (when configured) chooses the final cut from real alternatives
	// rather than ratifying cosine's first picks.
	overFetch := limit * 2
	// scored is sorted desc, so the first below-floor index bounds the
	// passing set — count gate drops without disturbing the loop below.
	nPass := 0
	for _, sh := range scored {
		if sh.cos < floor {
			break
		}
		nPass++
	}
	if d := len(scored) - nPass; d > 0 {
		dbgGates["below_floor"] = d
	}
	if d := nPass - overFetch; d > 0 {
		dbgGates["pool_cap"] = d
	}
	kept := make([]store.ConversationSummary, 0, overFetch)
	scores := make(map[int64]float64, overFetch)
	for _, sh := range scored {
		if sh.cos < floor {
			break
		}
		kept = append(kept, sh.hit)
		// Audit scores stay on the cosine scale (the floor's scale) even
		// when a reranker reorders — mixing scales in one column would
		// make threshold calibration meaningless.
		scores[sh.hit.ID] = round4(sh.cos)
		if len(kept) >= overFetch {
			break
		}
	}
	if len(kept) == 0 {
		return nil, nil
	}
	// Cross-encoder final cut: rerank the survivors, keep top `limit`.
	// Relevance was already gated by the cosine floors, so a rerank
	// failure degrades only the ORDER (fall back to cosine order), never
	// the silence guarantee.
	reranked := false
	if rr != nil && rr.Available() && len(kept) > 1 {
		docs := make([]string, len(kept))
		for i, h := range kept {
			docs[i] = h.Summary
		}
		if rerankedList, rerr := rr.Rerank(ctx, query, docs, limit); rerr == nil && len(rerankedList) > 0 {
			ordered := reorderByRerank(kept, rerankedList)
			if len(ordered) > limit {
				ordered = ordered[:limit]
			}
			if d := len(kept) - len(ordered); d > 0 {
				dbgGates["rerank_dropped"] = d
			}
			kept = ordered
			reranked = true
		}
	}
	if len(kept) > limit {
		dbgGates["over_limit"] = len(kept) - limit
		kept = kept[:limit]
	}
	for _, h := range kept {
		dh := store.RecallDebugHit{
			ID:    strconv.FormatInt(h.ID, 10),
			Ranks: map[string]int{},
		}
		if r, ok := ftsRank[h.ID]; ok {
			dh.Ranks["fts"] = r
		}
		if r, ok := vecRank[h.ID]; ok {
			dh.Ranks["vector"] = r
		}
		if c, ok := scores[h.ID]; ok {
			dh.Score = c
			dh.Scores = map[string]float64{"cosine": c}
		}
		if reranked {
			dh.HitType = "rerank"
		} else {
			dh.HitType = "vector"
		}
		dbgHits = append(dbgHits, dh)
	}
	// Audit only what was actually injected — built forward from kept
	// rather than pruned out of the survivor map. Lambda stays zero: this
	// lane has no MMR, so recording the default would pretend a knob was
	// in play (and its votes must not feed the tool lane's λ bandit).
	if record {
		injected := make(map[int64]float64, len(kept))
		for _, h := range kept {
			injected[h.ID] = scores[h.ID]
		}
		_ = db.InsertRecallEvent(ctx, store.RecallEvent{
			RecallID:   newRecallID(),
			AgentID:    agentID,
			UserID:     userID,
			Query:      query,
			Scores:     injected,
			SummaryIDs: summaryIDs(kept),
		})
	}
	return kept, nil
}

// reorderByRerank reorders hits according to the reranker's scored indices.
// Hits whose indices don't appear in scored are dropped.
func reorderByRerank(hits []store.ConversationSummary, scored []embedding.ScoredDocument) []store.ConversationSummary {
	out := make([]store.ConversationSummary, 0, len(scored))
	for _, s := range scored {
		if s.Index >= 0 && s.Index < len(hits) {
			out = append(out, hits[s.Index])
		}
	}
	if len(out) == 0 {
		return hits // fallback: keep original order
	}
	return out
}

// summaryIDs collects each summary's ID in order.
func summaryIDs(hits []store.ConversationSummary) []int64 {
	ids := make([]int64, len(hits))
	for i, h := range hits {
		ids[i] = h.ID
	}
	return ids
}

// memoryCompactThreshold is the hit count above which memory_search
// returns the compact index instead of full summaries. 3-5 full hits fit
// comfortably; beyond that the context cost outweighs the chance every
// hit is used, so the LLM fetches details on demand (memory_fetch).
const memoryCompactThreshold = 5

// formatSummaryCompact renders a large hit set as a one-line-per-hit
// index: id + topic + a clipped summary. Full bodies (and the
// session_key/segments pointers for fetch_messages) come from
// memory_fetch(ids=[...]) on demand.
func formatSummaryCompact(hits []store.ConversationSummary, query string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Found %d conversation summaries for %q (compact index — fetch details with memory_fetch):\n\n", len(hits), query)
	for i, h := range hits {
		line := h.Summary
		if len(line) > 100 {
			line = line[:100] + "…"
		}
		topic := h.Topic
		if topic == "" {
			topic = "(no topic)"
		}
		fmt.Fprintf(&sb, "[M%d] id=%d %s — %s\n", i+1, h.ID, topic, line)
	}
	sb.WriteString("\nCall memory_fetch(ids=[...]) with the ids you need the full content of (only the ones you will actually use).\n")
	return sb.String()
}

// formatSummaryResults renders conversation_summaries hits for the LLM.
// Each hit shows summary + keywords + a (session_key, seq_start, seq_end)
// pointer the LLM can pass to fetch_messages to retrieve verbatim
// original messages.
func formatSummaryResults(hits []store.ConversationSummary, query string) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Found %d conversation summaries for %q:\n\n", len(hits), query))
	for i, h := range hits {
		fmt.Fprintf(&sb, "--- Summary %d (session=%s, time=%s) ---\n",
			i+1, h.SessionKey, h.CreatedAt.Format("2006-01-02 15:04"))
		if h.Topic != "" {
			fmt.Fprintf(&sb, "Topic: %s\n", h.Topic)
		}
		sb.WriteString(h.Summary)
		if len(h.Keywords) > 0 {
			sb.WriteString("\n\nKeywords: ")
			sb.WriteString(strings.Join(h.Keywords, ", "))
		}
		fmt.Fprintf(&sb, "\n\n[session_key=%s segments=%s]\n\n",
			h.SessionKey, formatSegmentsPointer(h.Segments, h.SeqStart, h.SeqEnd))
	}
	sb.WriteString("\nTo retrieve the verbatim original messages of any summary above, call:\n")
	sb.WriteString("  fetch_messages(session_key=<value>, segments=<value>)\n")
	return sb.String()
}

// formatSegmentsPointer renders the segments pointer for memory_search
// output. Uses Segments when present (topic-segmented rows); falls back
// to a single seq_start-seq_end range for legacy rows.
func formatSegmentsPointer(segs [][2]int, seqStart, seqEnd int) string {
	if len(segs) == 0 {
		return fmt.Sprintf("%d-%d", seqStart, seqEnd)
	}
	parts := make([]string, len(segs))
	for i, s := range segs {
		parts[i] = fmt.Sprintf("%d-%d", s[0], s[1])
	}
	return strings.Join(parts, ",")
}

func formatLegacyResults(results []searchResult, query string) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Found %d results for %q:\n\n", len(results), query))
	for i, r := range results {
		fmt.Fprintf(&sb, "--- Result %d (file: %s, line: %d) ---\n", i+1, filepath.Base(r.File), r.Line)
		sb.WriteString(r.Content)
		sb.WriteString("\n\n")
	}
	return sb.String()
}

func formatFTSResults(results []store.FTSResult, query string) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Found %d results for %q:\n\n", len(results), query))
	for i, r := range results {
		sb.WriteString(fmt.Sprintf("--- Result %d (agent: %s, chat: %s, time: %s) ---\n",
			i+1, r.AgentID, r.ChatID, r.Timestamp.Format("2006-01-02 15:04")))
		if r.Snippet != "" {
			sb.WriteString(r.Snippet)
		} else {
			content := r.Content
			if len(content) > 500 {
				content = content[:500] + "..."
			}
			sb.WriteString(content)
		}
		sb.WriteString("\n\n")
	}
	return sb.String()
}

func searchMemoryLogs(workspace, query string, limit int) []searchResult {
	logDir := filepath.Join(workspace, "memory", "logs")
	files, err := filepath.Glob(filepath.Join(logDir, "*.jsonl"))
	if err != nil || len(files) == 0 {
		return nil
	}

	keywords := strings.Fields(strings.ToLower(query))
	if len(keywords) == 0 {
		return nil
	}

	now := time.Now()
	var results []searchResult

	for _, file := range files {
		fileResults := searchFile(file, keywords, now)
		results = append(results, fileResults...)
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].Score > results[j].Score
	})

	if len(results) > limit {
		results = results[:limit]
	}

	return results
}

// searchFileMaxBytes caps how much of each JSONL log one scan reads.
// The legacy fallback walks every line of every log with
// strings.Contains; without a budget an unbounded logs directory turns
// the fallback into an unbounded linear scan on the turn's critical path.
const searchFileMaxBytes = 8 << 20 // 8 MB per file

func searchFile(filePath string, keywords []string, now time.Time) []searchResult {
	f, err := os.Open(filePath)
	if err != nil {
		return nil
	}
	defer f.Close()

	fileAge := fileRecencyWeight(filePath, now)

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var results []searchResult
	lineNum := 0
	budget := int64(searchFileMaxBytes)

	for scanner.Scan() {
		lineNum++
		line := scanner.Text()
		budget -= int64(len(line))
		if budget <= 0 {
			// Byte budget exhausted — stop scanning this file rather
			// than reading it (and the rest of the directory) whole.
			break
		}
		lower := strings.ToLower(line)

		matchCount := 0
		for _, kw := range keywords {
			if strings.Contains(lower, kw) {
				matchCount++
			}
		}

		if matchCount == 0 {
			continue
		}

		score := float64(matchCount) / float64(len(keywords)) * fileAge

		content := line
		if len(content) > 500 {
			content = content[:500] + "..."
		}

		results = append(results, searchResult{
			File:    filePath,
			Line:    lineNum,
			Content: content,
			Score:   score,
		})
	}
	// A too-long line (>1MB buffer) aborts the scan with an error; the
	// old code dropped it silently, hiding partial results. At least log.
	if err := scanner.Err(); err != nil {
		slog.Warn("memory_search: log scan aborted early", "file", filePath, "error", err)
	}

	return results
}

// fileRecencyWeight returns a weight based on how recent the file is.
// Files from today get weight 1.0, older files decay.
func fileRecencyWeight(filePath string, now time.Time) float64 {
	info, err := os.Stat(filePath)
	if err != nil {
		return 0.5
	}

	age := now.Sub(info.ModTime())
	days := age.Hours() / 24

	if days <= 0 {
		return 1.0
	}
	weight := 1.0 / (1.0 + days/7.0)
	if weight < 0.1 {
		return 0.1
	}
	return weight
}

// cosineSim returns the cosine similarity between two equal-length
// float32 vectors, as a float64 in [-1, 1]. Returns 0 for empty or
// mismatched-length input.
// round4 rounds to 4 decimals for stored scores (one place, one precision).
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }

// Cosine is the exported cosine similarity (delegates to cosineSim) for
// harnesses like recallcheck that replay the fusion math outside the tool.
func Cosine(a, b []float32) float64 { return cosineSim(a, b) }

func cosineSim(a, b []float32) float64 {
	n := len(a)
	if n == 0 || n != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := 0; i < n; i++ {
		af, bf := float64(a[i]), float64(b[i])
		dot += af * bf
		na += af * af
		nb += bf * bf
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// SelectMMR applies Maximal Marginal Relevance to a candidate pool.
// Starting from the query-relevance ranking implied by queryEmb, it
// greedily picks the candidate that maximizes:
//
//	lambda*sim(query, doc) - (1-lambda)*max(sim(doc, already selected))
//
// so topK balances query relevance against redundancy with what is
// already chosen. emb maps each candidate's summary ID to its vector;
// candidates missing a vector are skipped. lambda=1 reduces to pure
// relevance order; lambda=0 to pure diversity. Returns fewer than topK
// when not enough candidates carry vectors.
func SelectMMR(candidates []store.ConversationSummary, emb map[int64][]float32, queryEmb []float32, lambda float64, topK int) []store.ConversationSummary {
	if topK <= 0 || len(candidates) == 0 {
		return nil
	}
	type cand struct {
		s   store.ConversationSummary
		v   []float32
		rel float64 // sim(query, doc)
	}
	pool := make([]cand, 0, len(candidates))
	for _, s := range candidates {
		v, ok := emb[s.ID]
		if !ok || len(v) == 0 {
			continue
		}
		pool = append(pool, cand{s: s, v: v, rel: cosineSim(queryEmb, v)})
	}
	if len(pool) == 0 {
		return nil
	}

	selected := make([]store.ConversationSummary, 0, topK)
	chosenVecs := make([][]float32, 0, topK)
	used := make([]bool, len(pool))

	for len(selected) < topK {
		bestIdx := -1
		bestScore := 0.0
		for i, c := range pool {
			if used[i] {
				continue
			}
			// diversity penalty: max similarity to any already-selected doc
			maxSim := 0.0
			for _, sv := range chosenVecs {
				if sim := cosineSim(c.v, sv); sim > maxSim {
					maxSim = sim
				}
			}
			score := lambda*c.rel - (1-lambda)*maxSim
			if bestIdx == -1 || score > bestScore {
				bestIdx = i
				bestScore = score
			}
		}
		if bestIdx == -1 {
			break
		}
		used[bestIdx] = true
		selected = append(selected, pool[bestIdx].s)
		chosenVecs = append(chosenVecs, pool[bestIdx].v)
	}
	return selected
}

// mmrExploreEpsilon is the ε-greedy exploration rate: fraction of recalls
// that try a neighboring lambda instead of the current best, so stage-2b
// feedback can discover better values. mmrExploreDelta is the step size.
const (
	mmrExploreEpsilon = 0.1
	mmrExploreDelta   = 0.1
)

// clampLambda constrains MMR lambda to [0, 1].
func clampLambda(l float64) float64 {
	if l < 0 {
		return 0
	}
	if l > 1 {
		return 1
	}
	return l
}

// newRecallID mints a unique-ish id for a recall event. Uniqueness only
// needs to hold long enough to link a near-term feedback signal; a
// timestamp + random suffix is plenty.
func newRecallID() string {
	return fmt.Sprintf("rc-%d-%06d", time.Now().UnixNano(), rand.Intn(1000000))
}
