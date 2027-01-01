package recallcheck

// Rule-regression baseline (13 第 1 项, 2026-12-31): the 旧规则回归率 metric
// the comparison work flagged as missing. A rule-change scenario is seeded
// into a SCRATCH database (old rule → new rule → fresh-chat query) and
// replayed through the production [MEM] recall lane; the rates answer
// MemoWagon's "9/9 vs 0/9" question:
//
//   NewHitRate        — does a fresh-chat query surface the NEW summary?
//   OldResurfacedRate — does the SUPERSEDED old row still surface? (a
//                       non-zero rate means the active-only filter broke)
//   StaleValueRate    — does any surfaced summary still carry an OLD value
//                       in its text? (the user-visible "还引用旧值" symptom:
//                       catches merge bugs that copy the old value into the
//                       new summary, and resurfaced old rows)
//   FactHitRate       — does the 06A deterministic fact lane return the
//                       CURRENT scalar for the query?
//
// Scenarios are deterministic fixtures — the harness measures the READ
// path (recall), not the write path (extraction/supersede have their own
// integration tests). A SupersedeMiss variant deliberately leaves the old
// row active so the metrics can prove they catch a broken write path.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fluctio-ai/fluctio/internal/agent/tools"
	"github.com/fluctio-ai/fluctio/internal/embedding"
	"github.com/fluctio-ai/fluctio/internal/store"
)

// RuleScenario is one rule-change fixture.
type RuleScenario struct {
	ID       string `json:"id"`
	Topic    string `json:"topic"`
	OldValue string `json:"old_value"` // the stale token the regression looks for
	NewValue string `json:"new_value"`
	Query    string `json:"query"` // fresh-chat question in the new session
	// SupersedeMiss deliberately skips the supersede flip (the old row
	// stays active) — a negative control proving OldResurfaced/StaleValue
	// actually detect a broken write path.
	SupersedeMiss bool `json:"supersede_miss,omitempty"`
	// Distractors adds unrelated active summaries around the case
	// (noise realism; 0 keeps the pool clean).
	Distractors int `json:"distractors,omitempty"`
	// RewriteRounds > 0 seeds a rule rewritten through that many versions
	// (v1→v2→…→vK, each superseding the previous; OldValue is v1,
	// NewValue is vK, intermediates are derived) — the 脏规则/多轮改写
	// stress shape (MemoWagon 200 轮类的可复现子集). 0 = single flip.
	RewriteRounds int `json:"rewrite_rounds,omitempty"`
}

// BaseRuleScenarios are the canonical rule-change shapes (aligned with 06's
// verification cases): a numeric fee, a schedule switch, a config value,
// an owner name, and the SupersedeMiss negative control.
func BaseRuleScenarios() []RuleScenario {
	return []RuleScenario{
		{ID: "rule-fee", Topic: "退款费率", OldValue: "17", NewValue: "23",
			Query: "退款费是多少", Distractors: 8},
		{ID: "rule-schedule", Topic: "发货时间", OldValue: "周六", NewValue: "周日",
			Query: "现在周末哪天发货", Distractors: 8},
		{ID: "rule-port", Topic: "服务端口", OldValue: "8080", NewValue: "9090",
			Query: "服务端口是多少", Distractors: 8},
		{ID: "rule-owner", Topic: "对接负责人", OldValue: "老王", NewValue: "小李",
			Query: "对接负责人是谁", Distractors: 4},
		// Negative control: the supersede never happened — OldResurfaced
		// and StaleValue MUST fire, otherwise the metrics are decoration.
		{ID: "rule-miss", Topic: "退款费率", OldValue: "17", NewValue: "23",
			Query: "退款费是多少", SupersedeMiss: true, Distractors: 8},
	}
}

// StressRuleScenarios are the dirty-rule stress shapes: one rule rewritten
// through many versions (each supersede recorded) amid a noise field. The
// fresh-chat query must resolve to the FINAL version only — no intermediate
// value, no old row.
func StressRuleScenarios() []RuleScenario {
	return []RuleScenario{
		{ID: "stress-rewrite-chain", Topic: "部署端口", OldValue: "8080", NewValue: "9090",
			Query: "部署端口是多少", RewriteRounds: 10, Distractors: 30},
	}
}

// RuleResult is one replayed scenario.
type RuleResult struct {
	Scenario      RuleScenario `json:"scenario"`
	NewHit        bool         `json:"new_hit"`
	NewRank       int          `json:"new_rank,omitempty"`
	OldResurfaced bool         `json:"old_resurfaced,omitempty"`
	StaleValue    bool         `json:"stale_value,omitempty"`
	// FactHit: the 06A fact lane returned the CURRENT value for this query
	// (deterministic [FACT] path — the scalar-question fast route).
	FactHit     bool     `json:"fact_hit,omitempty"`
	SurfacedIDs []string `json:"surfaced_ids,omitempty"`
	Err         string   `json:"err,omitempty"`
}

// RuleReport aggregates the rates over the NON-control scenarios; the
// SupersedeMiss control is verified separately (its OldResurfaced must be
// true — a report where the control passes clean means the metrics are
// broken, not the recall).
type RuleReport struct {
	Scenarios         []RuleResult `json:"scenarios"`
	NewHitRate        float64      `json:"new_hit_rate"`
	OldResurfacedRate float64      `json:"old_resurfaced_rate"`
	StaleValueRate    float64      `json:"stale_value_rate"`
	FactHitRate       float64      `json:"fact_hit_rate"`
	Degraded          bool         `json:"degraded,omitempty"`
	// Limits discloses what this baseline does and does not measure —
	// MemoWagon benchmark reports state their test limits; so does ours.
	Limits []string `json:"limits"`
}

// BaselineLimits is the report's standing disclosure.
var BaselineLimits = []string{
	"measures the READ path (seeded fixtures replayed through the production [MEM] recall lane); extraction/write-path quality is covered by the agent-package integration tests, not here",
	"no LLM judge: scores whether the expected summary/fact surfaces, not whether a generated answer is correct",
	"lexical mode (no embedder) runs the FTS/fact lanes only; semantic numbers need the -embed-* flags and are not comparable with lexical runs",
	"OldResurfacedRate is structurally 0 while the active-only filter holds; the SupersedeMiss negative control proves the metric detects a broken write path",
	"scenarios are deterministic fixtures; real-world freeness of wording is not simulated (only a fixed distractor field)",
}

// seededScenario carries the row ids evaluation needs.
type seededScenario struct {
	oldIDs      []int64 // every superseded version (chain: all but the final)
	newID       int64
	staleTokens []string // every old/intermediate value the metric scans for
}

// RunRuleRegression seeds every scenario (base + stress) into a fresh
// scratch sqlite DB and replays the production [MEM] recall lane
// (SemanticMemRecall, record=false — replays never pollute the audit
// stream). Never touches a live DB: the whole harness runs on its own temp
// store, so the CLI's read-only rule against a booted fluctio DB stays
// intact. emb may be nil — the recall lane then runs lexical-only and the
// report flags Degraded.
func RunRuleRegression(ctx context.Context, emb embedding.Embedder) (*RuleReport, error) {
	dbPath := filepath.Join(os.TempDir(), fmt.Sprintf("fluctio-regress-%d.db", os.Getpid()))
	db, err := store.NewDBStore("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	defer func() {
		db.Close()
		os.Remove(dbPath)
	}()
	if err := db.Migrate(ctx); err != nil {
		return nil, err
	}
	const agentID = "recallcheck-regress"

	// Distractor topics: deliberately outside every scenario's query terms.
	distractorTopics := []string{"天气播报", "出行计划", "菜谱收藏", "健身安排", "读书笔记", "电影片单"}

	rep := &RuleReport{Degraded: emb == nil || !emb.Available(), Limits: BaselineLimits}
	scenarios := append(BaseRuleScenarios(), StressRuleScenarios()...)
	for _, sc := range scenarios {
		seeded, err := seedRuleScenario(ctx, db, agentID, sc, distractorTopics)
		res := RuleResult{Scenario: sc}
		if err == nil {
			var hits []store.ConversationSummary
			hits, err = tools.SemanticMemRecall(ctx, db, emb, nil, agentID, "", sc.Query, 10, nil, false)
			if err == nil {
				oldSet := make(map[int64]bool, len(seeded.oldIDs))
				for _, id := range seeded.oldIDs {
					oldSet[id] = true
				}
				for _, h := range hits {
					res.SurfacedIDs = append(res.SurfacedIDs, fmt.Sprintf("%d", h.ID))
					if h.ID == seeded.newID {
						res.NewHit = true
						res.NewRank = len(res.SurfacedIDs)
					}
					if oldSet[h.ID] {
						// Normal scenarios: superseded old rows must never
						// surface (structurally filtered). The SupersedeMiss
						// control CAN surface them — exactly what
						// OldResurfaced exists to flag.
						res.OldResurfaced = true
					}
					for _, tok := range seeded.staleTokens {
						if strings.Contains(h.Summary, tok) {
							res.StaleValue = true
						}
					}
				}
				// 06A fact lane: the deterministic [FACT] path must return
				// the current scalar for the fresh-chat query.
				facts, fqerr := db.ListFactsForQuery(ctx, agentID, sc.Query, 4)
				if fqerr != nil {
					err = fqerr
				} else {
					for _, f := range facts {
						if f.Value == sc.NewValue {
							res.FactHit = true
						}
					}
				}
			}
		}
		if err != nil {
			res.Err = err.Error()
		}
		rep.Scenarios = append(rep.Scenarios, res)
	}

	nh, or, sv, fh, nt := 0, 0, 0, 0, 0
	for _, r := range rep.Scenarios {
		if r.Err != "" || r.Scenario.SupersedeMiss {
			continue
		}
		nt++
		if r.NewHit {
			nh++
		}
		if r.OldResurfaced {
			or++
		}
		if r.StaleValue {
			sv++
		}
		if r.FactHit {
			fh++
		}
	}
	if nt > 0 {
		rep.NewHitRate = float64(nh) / float64(nt)
		rep.OldResurfacedRate = float64(or) / float64(nt)
		rep.StaleValueRate = float64(sv) / float64(nt)
		rep.FactHitRate = float64(fh) / float64(nt)
	}
	return rep, nil
}

// seedRuleScenario writes the fixture: old rule row(s) (single flip or
// RewriteRounds-deep chain), the final active rule row, the supersede
// events (unless SupersedeMiss), the 06A facts (old→new), and the
// unrelated distractors.
func seedRuleScenario(ctx context.Context, db *store.DBStore, agentID string, sc RuleScenario, distractorTopics []string) (seededScenario, error) {
	var seeded seededScenario
	// Version sequence: single flip → [OldValue, NewValue]; RewriteRounds
	// → [OldValue, intermediates..., NewValue]. Each version supersedes
	// the previous (unless SupersedeMiss skips every flip).
	var versions []string
	if sc.RewriteRounds <= 1 {
		versions = []string{sc.OldValue, sc.NewValue}
	} else {
		versions = append(versions, sc.OldValue)
		for i := 2; i < sc.RewriteRounds; i++ {
			versions = append(versions, fmt.Sprintf("%s-v%d", sc.OldValue, i))
		}
		versions = append(versions, sc.NewValue)
	}
	var prevID int64
	for i, val := range versions {
		lastRow := i == len(versions)-1
		id, err := db.InsertConversationSummary(ctx, store.ConversationSummary{
			AgentID: agentID, SessionKey: fmt.Sprintf("%s-v%d", sc.ID, i+1), Topic: sc.Topic,
			Summary:  "用户确认" + sc.Topic + "按 " + val + " 算",
			Keywords: []string{sc.Topic, "值"}, SeqStart: 1, SeqEnd: 2,
			Kind: "durable", Basis: "user_stated",
		})
		if err != nil {
			return seeded, err
		}
		if !lastRow {
			seeded.oldIDs = append(seeded.oldIDs, id)
			seeded.staleTokens = append(seeded.staleTokens, val)
		} else {
			seeded.newID = id
		}
		if prevID != 0 && !sc.SupersedeMiss {
			flipped, err := db.MarkSummarySupersededWithEvent(ctx, store.SupersedeEvent{
				AgentID: agentID, OldID: prevID, NewID: id,
				Reason: versions[i-1] + "→" + val,
			})
			if err != nil || !flipped {
				return seeded, fmt.Errorf("supersede flip: flipped=%v err=%v", flipped, err)
			}
		}
		prevID = id
	}
	// 06A fact lane fixture: old fact superseded by the final value. Parent
	// summary = the final row's id so the query's parent-keyword match
	// resolves (中文 query → key via summary keywords).
	if _, err := db.UpsertFact(ctx, store.Fact{
		AgentID: agentID, Key: factKeyForScenario(sc.ID), Value: sc.OldValue,
		Basis: "user_stated", SummaryID: seeded.newID,
	}); err != nil {
		return seeded, err
	}
	if _, err := db.UpsertFact(ctx, store.Fact{
		AgentID: agentID, Key: factKeyForScenario(sc.ID), Value: sc.NewValue,
		Basis: "user_stated", SummaryID: seeded.newID,
	}); err != nil {
		return seeded, err
	}
	for i := 0; i < sc.Distractors; i++ {
		topic := distractorTopics[i%len(distractorTopics)] + fmt.Sprintf(" %d", i)
		if _, err := db.InsertConversationSummary(ctx, store.ConversationSummary{
			AgentID: agentID, SessionKey: fmt.Sprintf("%s-distract-%d", sc.ID, i),
			Topic: topic, Summary: topic + " 的普通记录",
			Keywords: []string{topic}, SeqStart: 1, SeqEnd: 2, Kind: "episodic",
		}); err != nil {
			return seeded, err
		}
	}
	return seeded, nil
}

// factKeyForScenario derives a deterministic dot-separated key per scenario
// (unique so scenarios' facts never cross-supersede under the tmp DB's
// single agent).
func factKeyForScenario(id string) string {
	return "scenario." + strings.ReplaceAll(id, "-", "_")
}
