package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

// TestPlanModeRecordsUsage pins the SetLastUsage contract
// (session/manager.go): every successful LLM response on a session records
// the provider-reported usage — including the plan-drafting turn, whose
// footprint is what the next regular turn's C4 compaction trigger reads.
// The plan path used to meter tokens without recording usage.
func TestPlanModeRecordsUsage(t *testing.T) {
	prov := &streamScriptProvider{script: func(ctx context.Context, sr *provider.StreamReader, ch chan<- provider.StreamChunk) {
		raw, _ := json.Marshal(map[string]any{"role": "assistant", "content": "计划草案"})
		ch <- provider.StreamChunk{Content: "计划草案", Done: true, RawAssistant: raw,
			Usage: provider.Usage{InputTokens: 120, CacheReadTokens: 80}}
	}}
	a := newStallTestAgent(t, prov)
	msg := bus.InboundMessage{Channel: "web", ChatID: "plan-usage", Text: "做一个部署计划"}
	a.handlePlanMode(context.Background(), msg)

	sess := a.sessionForTurn(msg)
	if used := sess.LastUsage().ContextUsed(); used != 200 {
		t.Fatalf("plan turn usage = %d, want 200 recorded on the session (SetLastUsage must run after every successful LLM response)", used)
	}
}
