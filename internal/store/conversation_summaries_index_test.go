package store

import (
	"context"
	"strings"
	"testing"
)

// TestSupersededSearchUsesPartialIndex pins the 05 head-lift's query cost:
// the superseded-candidate LIKE search runs on EVERY recall, and without an
// index it walked the agent's whole summary set (LIKE '%x%' can't use one).
// The partial index must exist after Migrate and the query plan must use it
// — (agent_id, created_dir) restricted to superseded rows also serves the
// ORDER BY, so the planner prefers it over the session-key index.
func TestSupersededSearchUsesPartialIndex(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	var name string
	err := db.db.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_conv_summ_superseded'`).Scan(&name)
	if err != nil {
		t.Fatalf("partial superseded index missing after Migrate: %v", err)
	}

	rows, err := db.db.QueryContext(ctx,
		`EXPLAIN QUERY PLAN SELECT `+summaryCols+`
		 FROM conversation_summaries
		 WHERE agent_id = 'a1' AND superseded_by != 0 AND (summary LIKE '%x%' OR keywords LIKE '%x%')
		 ORDER BY created_at DESC LIMIT 30`)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan.WriteString(detail + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	if !strings.Contains(plan.String(), "idx_conv_summ_superseded") {
		t.Fatalf("superseded search must use the partial index, plan:\n%s", plan.String())
	}
}
