// Command recallcheck is the retrieval regression harness CLI (golden-set
// replay against the production recall chain). Dev tool — not part of the
// daemon binary.
//
// Seed a golden set from the agent's own KB:
//
//	recallcheck -agent agt_xxx -seed 10 -cases golden.jsonl
//
// Replay it (after any recall-affecting change — thresholds, embedding
// model, RRF weights, chunking):
//
//	recallcheck -agent agt_xxx -run -cases golden.jsonl -out report.json
//
// The embedder flags must point at the same endpoint the agent uses, or the
// semantic lanes degrade to lexical-only (the report flags Degraded — such
// runs are not comparable with semantic runs).
//
// Exit code is 0 even with violations: this is an observability tool, not a
// gate. A gate gets wired once the numbers are trusted.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/embedding"
	"github.com/fluctio-ai/fluctio/internal/kb"
	"github.com/fluctio-ai/fluctio/internal/recallcheck"
	"github.com/fluctio-ai/fluctio/internal/store"
)

func main() {
	agent := flag.String("agent", "", "agent id to replay against (required)")
	dbFlag := flag.String("db", "", "sqlite file path or postgres DSN (default: $FLUCTIO_HOME or ~/.fluctio fluctio.db, read-only)")
	seedN := flag.Int("seed", 0, "generate a golden set: N cases per lane from the agent's KB")
	unanswerable := flag.Int("unanswerable", 5, "unanswerable trap cases to generate")
	casesPath := flag.String("cases", "", "golden JSONL file (-seed writes it, -run reads it, -draft appends)")
	runMode := flag.Bool("run", false, "replay the golden set and print metrics")
	regressMode := flag.Bool("regress", false, "run the rule-change regression baseline (旧规则回归率: NewHitRate / OldResurfacedRate / StaleValueRate) on a scratch DB — no live DB opened, -agent/-cases not required")
	ablMode := flag.Bool("abl", false, "offline fusion ablation over the mem_inject golden cases (one retrieval pass, grid replay; needs embedder flags)")
	hardcases := flag.Bool("hardcases", false, "list pending hardcases (mined zero-hit queries) for review")
	draftN := flag.Int("draft", 0, "append the top N pending hardcases to the golden file as draft cases (empty expect_ids — owner labels what SHOULD hit)")
	outPath := flag.String("out", "", "write the JSON report here (default: stdout only)")
	embedBase := flag.String("embed-base", "", "embedding API base (OpenAI-compatible /v1 endpoint root)")
	embedKey := flag.String("embed-key", "", "embedding API key")
	embedModel := flag.String("embed-model", "", "embedding model (empty = degraded lexical-only run)")
	embedDim := flag.Int("embed-dim", 0, "embedding dim (0 = let the endpoint declare it)")
	flag.Parse()

	// -regress needs no golden file, no agent and no live DB: it seeds its own
	// scratch store and replays the rule-change scenarios through the
	// production recall lane (13 旧规则回归率). Handle it before the flag
	// requirements and the DB open the other modes need.
	if *regressMode {
		ctx := context.Background()
		rep, err := recallcheck.RunRuleRegression(ctx, buildEmbedder(*embedBase, *embedKey, *embedModel, *embedDim))
		if err != nil {
			fmt.Fprintln(os.Stderr, "regress:", err)
			os.Exit(1)
		}
		printRuleRegression(rep)
		writeJSONReport(*outPath, rep)
		return
	}

	if *agent == "" {
		fmt.Fprintln(os.Stderr, "-agent is required")
		os.Exit(2)
	}
	// -hardcases lists only; no golden file needed.
	if *casesPath == "" && !*hardcases {
		fmt.Fprintln(os.Stderr, "-cases is required")
		os.Exit(2)
	}
	if *seedN == 0 && !*runMode && !*ablMode && !*hardcases && *draftN == 0 && !*regressMode {
		fmt.Fprintln(os.Stderr, "nothing to do: pass -seed N, -run, -abl, -hardcases, -draft N, or -regress")
		os.Exit(2)
	}

	ctx := context.Background()
	dsn, dialect := resolveDSN(*dbFlag)
	db, err := store.NewDBStore(dialect, dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open store:", err)
		os.Exit(1)
	}
	defer db.Close()
	// No Migrate: this tool is read-only against a booted fluctio DB.
	// Migrating a real DB from a dev tool would be an uncontrolled write;
	// a fresh/empty DB fails with clear SQL errors instead.

	if *seedN > 0 {
		cases, err := recallcheck.Seed(ctx, db, *agent, *seedN, *unanswerable)
		if err != nil {
			fmt.Fprintln(os.Stderr, "seed:", err)
			os.Exit(1)
		}
		if err := recallcheck.SaveGolden(*casesPath, cases); err != nil {
			fmt.Fprintln(os.Stderr, "save golden:", err)
			os.Exit(1)
		}
		fmt.Printf("seeded %d cases -> %s\n", len(cases), *casesPath)
	}

	if *hardcases || *draftN > 0 {
		hs, err := db.ListHardcases(ctx, *agent, "pending", max(*draftN, 50))
		if err != nil {
			fmt.Fprintln(os.Stderr, "list hardcases:", err)
			os.Exit(1)
		}
		if *hardcases {
			fmt.Printf("pending hardcases for %s: %d\n", *agent, len(hs))
			for _, h := range hs {
				fmt.Printf("  %4dx [%s] %s\n", h.Count, h.Lanes, h.Query)
			}
		}
		if *draftN > 0 {
			if *draftN > len(hs) {
				*draftN = len(hs)
			}
			var drafts []recallcheck.GoldenCase
			for i := 0; i < *draftN; i++ {
				drafts = append(drafts, recallcheck.GoldenCase{
					ID:        "hardcase-" + store.HardcaseQueryHash(hs[i].Query),
					Query:     hs[i].Query,
					Lane:      firstLane(hs[i].Lanes),
					Source:    "hardcase",
					ExpectIDs: nil, // owner labels what SHOULD hit
				})
			}
			existing, _ := recallcheck.LoadGolden(*casesPath)
			merged := append(existing, drafts...)
			if err := recallcheck.SaveGolden(*casesPath, merged); err != nil {
				fmt.Fprintln(os.Stderr, "save drafts:", err)
				os.Exit(1)
			}
			fmt.Printf("drafted %d hardcases into %s (fill expect_ids, then -run)\n", len(drafts), *casesPath)
		}
	}

	if !*runMode && !*ablMode {
		return
	}

	cases, err := recallcheck.LoadGolden(*casesPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "load golden:", err)
		os.Exit(1)
	}
	if len(cases) == 0 {
		fmt.Fprintln(os.Stderr, "golden file has no cases")
		os.Exit(1)
	}

	ks := kb.NewKBStore(db.DB(), db.Dialect())
	emb := buildEmbedder(*embedBase, *embedKey, *embedModel, *embedDim)
	if emb != nil {
		ks.SetRetriever(emb, nil)
	}

	if *ablMode {
		if emb == nil {
			fmt.Fprintln(os.Stderr, "-abl needs -embed-model (the ablation replays vector+lexical fusion)")
			os.Exit(2)
		}
		results := recallcheck.Ablate(ctx, recallcheck.Deps{DB: db, KB: ks, AgentID: *agent, Embedder: emb}, cases, recallcheck.DefaultAblGrid())
		fmt.Printf("fusion ablation over %d mem cases (sorted by MRR; * = production constants):\n", countMemCases(cases))
		for _, r := range results {
			mark := "  "
			if r.Production {
				mark = "* "
			}
			fmt.Printf("%srrf_k=%-4d top_k=%-3d floor=%.2f  hit@1=%-3d hit@3=%-3d hit@5=%-3d mrr=%.3f\n",
				mark, r.RRFK, r.TopK, r.Alpha, r.Hit1, r.Hit3, r.Hit5, r.MRR)
		}
		writeJSONReport(*outPath, results)
		return
	}

	// Track the agent's LIVE thresholds (configs table), not just the
	// built-in defaults — a production threshold change must move these
	// metrics on the next run, not pass silently against a pinned old value.
	var deps recallcheck.Deps
	deps.DB, deps.KB, deps.AgentID, deps.Embedder = db, ks, *agent, emb
	if rec, err := db.GetAgent(ctx, *agent); err == nil && rec != nil && rec.Config != nil {
		if raw, ok := rec.Config["kb"]; ok && raw != nil {
			if b, err := json.Marshal(raw); err == nil {
				var cfg config.AgentKBCfg
				if json.Unmarshal(b, &cfg) == nil {
					if cfg.Threshold != nil {
						deps.WikiThresh = *cfg.Threshold
					}
					if cfg.FlashTodoThreshold != nil {
						deps.FtThresh = *cfg.FlashTodoThreshold
					}
					if cfg.MemoryThreshold != nil {
						deps.MemFloor = *cfg.MemoryThreshold
					}
				}
			}
		}
	}

	rep := recallcheck.Run(ctx, deps, cases)

	printSummary(rep)
	writeJSONReport(*outPath, rep)
}

// firstLane picks the first lane of a comma-separated set for draft cases;
// the owner edits it if the real target lane differs.
func firstLane(lanes string) string {
	if i := strings.IndexByte(lanes, ','); i >= 0 {
		return lanes[:i]
	}
	if lanes == "" {
		return "wiki"
	}
	return lanes
}

// resolveDSN maps the -db flag to a store DSN. A bare file path becomes a
// read-only sqlite connection (the harness must never write; WAL lets it
// read alongside a running daemon). Anything containing "://" or starting
// with "postgres" is treated as a postgres DSN and passed through as-is.
func resolveDSN(flag string) (dsn, dialect string) {
	if flag == "" {
		home, err := config.HomeDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, "resolve home:", err)
			os.Exit(1)
		}
		flag = filepath.Join(home, "fluctio.db")
	}
	if strings.Contains(flag, "://") || strings.HasPrefix(flag, "postgres") {
		return flag, "postgres"
	}
	abs, err := filepath.Abs(flag)
	if err != nil {
		abs = flag
	}
	return "file:" + abs + "?mode=ro", "sqlite"
}

// countMemCases returns the ablation's input size for the header line.
func countMemCases(cases []recallcheck.GoldenCase) int {
	n := 0
	for _, c := range cases {
		if !c.Unanswerable && c.Lane == "mem_inject" {
			n++
		}
	}
	return n
}

func printSummary(rep *recallcheck.Report) {
	fmt.Printf("agent=%s cases=%d", rep.AgentID, len(rep.Cases))
	if rep.Degraded {
		fmt.Print("  [DEGRADED: no embedder — lexical lanes only, not comparable with semantic runs]")
	}
	fmt.Println()
	for lane, s := range rep.ByLane {
		fmt.Printf("  %-12s cases=%-4d hit@1=%-3d hit@3=%-3d hit@5=%-3d mrr=%.3f violations=%d\n",
			lane, s.Cases, s.Hit1, s.Hit3, s.Hit5, s.MRR, s.Violations)
	}
	var failed []string
	for _, c := range rep.Cases {
		if c.Err != "" || c.Violation || (!c.Case.Unanswerable && c.Rank == 0) {
			failed = append(failed, c.Case.ID)
		}
	}
	if len(failed) > 0 {
		fmt.Printf("failed cases: %s\n", strings.Join(failed, ", "))
	}
}

// printRuleRegression renders the 13 旧规则回归率 report. The control
// scenario (rule-miss) is listed separately: its OldResurfaced/StaleValue
// MUST be true — a clean control row means the metrics are broken.
func printRuleRegression(rep *recallcheck.RuleReport) {
	fmt.Printf("rule regression: scenarios=%d newHitRate=%.2f oldResurfacedRate=%.2f staleValueRate=%.2f",
		len(rep.Scenarios), rep.NewHitRate, rep.OldResurfacedRate, rep.StaleValueRate)
	if rep.Degraded {
		fmt.Print("  [DEGRADED: no embedder — lexical only]")
	}
	fmt.Println()
	for _, r := range rep.Scenarios {
		mark := "  "
		if r.Scenario.SupersedeMiss {
			mark = "! "
		}
		fmt.Printf("%s%-14s newHit=%-5v oldResurfaced=%-5v staleValue=%-5v rank=%d %s\n",
			mark, r.Scenario.ID, r.NewHit, r.OldResurfaced, r.StaleValue, r.NewRank, r.Err)
	}
}

// buildEmbedder constructs the embedding client from the shared flags, or
// nil when -embed-model is empty or the endpoint is unavailable (degraded
// lexical-only runs, flagged in the reports).
func buildEmbedder(embedBase, embedKey, embedModel string, embedDim int) embedding.Embedder {
	if embedModel == "" {
		return nil
	}
	emb := embedding.NewOpenAICompatEmbedder(embedBase, embedKey, embedModel, embedDim, embedDim > 0)
	if !emb.Available() {
		return nil
	}
	return emb
}

// writeJSONReport writes an indented JSON report to path; no-op when path
// is empty. Exits on write failure (CLI).
func writeJSONReport(path string, v any) {
	if path == "" {
		return
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err == nil {
		err = os.WriteFile(path, b, 0o644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "write report:", err)
		os.Exit(1)
	}
}
