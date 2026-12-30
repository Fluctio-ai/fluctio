package scope

import (
	"context"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/store"
)

// Pins the ProvidersResolved walk: agent rows shadow same-name system
// rows wholesale, provenance follows the winning row, output is sorted
// by name, and Providers collapses to exactly the same shadowed values.
// This is the contract the merged=1 HTTP view (handleListProviders)
// and the runtime (userspace.EnsureAgent) must never diverge on.
func TestProvidersResolvedShadowing(t *testing.T) {
	db, err := store.NewDBStore("sqlite", "file::memory:?cache=shared")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ctx := context.Background()

	agentID := "agent-x"
	seeds := []struct {
		scope, scopeID, name string
		pc                   config.ProviderConfig
	}{
		{System, "", "openai", config.ProviderConfig{APIBase: "https://sys.example", Models: []config.ModelEntry{{ID: "sys-large"}}}},
		{System, "", "deepseek", config.ProviderConfig{APIBase: "https://ds.example", Models: []config.ModelEntry{{ID: "ds-model"}}}},
		{Agent, agentID, "openai", config.ProviderConfig{APIBase: "https://agent.example", Models: []config.ModelEntry{{ID: "agent-mini"}}}},
		{Agent, agentID, "ollama", config.ProviderConfig{APIBase: "http://localhost:11434/v1"}},
	}
	for _, s := range seeds {
		if err := SaveProviderByScope(ctx, db, s.scope, s.scopeID, s.name, s.pc); err != nil {
			t.Fatalf("SaveProviderByScope(%s/%s): %v", s.scope, s.name, err)
		}
	}

	recs, err := ProvidersResolved(ctx, db, agentID)
	if err != nil {
		t.Fatalf("ProvidersResolved: %v", err)
	}
	// Sorted by name, deduped across layers.
	if len(recs) != 3 {
		t.Fatalf("len(recs) = %d, want 3 (%s)", len(recs), recNames(recs))
	}
	wantOrder := []string{"deepseek", "ollama", "openai"}
	for i, want := range wantOrder {
		if recs[i].Name != want {
			t.Fatalf("recs[%d].Name = %q, want %q", i, recs[i].Name, want)
		}
	}
	byName := map[string]store.ConfigRecord{}
	for _, r := range recs {
		byName[r.Name] = r
	}
	// openai: agent row won wholesale, provenance says agent.
	openai := byName["openai"]
	if openai.AgentID != agentID {
		t.Errorf("openai provenance: AgentID = %q, want %q (agent row must win)", openai.AgentID, agentID)
	}
	if pc := providerToConfig(openai); len(pc.Models) != 1 || pc.Models[0].ID != "agent-mini" {
		t.Errorf("openai models = %+v, want agent-mini (whole-row replacement, no field merge)", pc.Models)
	}
	// deepseek: system-only row keeps system provenance.
	if byName["deepseek"].AgentID != "" {
		t.Errorf("deepseek provenance: AgentID = %q, want empty (system row)", byName["deepseek"].AgentID)
	}

	// Providers collapses to the same values.
	provs, err := Providers(ctx, db, agentID)
	if err != nil {
		t.Fatalf("Providers: %v", err)
	}
	if len(provs) != len(recs) {
		t.Fatalf("Providers map size = %d, want %d", len(provs), len(recs))
	}
	if pc := provs["openai"]; pc.APIBase != "https://agent.example" {
		t.Errorf("Providers[openai].apiBase = %q, want the agent-layer base", pc.APIBase)
	}

	// agentID="" is the system-only view: no agent rows leak in.
	sysRecs, err := ProvidersResolved(ctx, db, "")
	if err != nil {
		t.Fatalf("ProvidersResolved(system-only): %v", err)
	}
	if len(sysRecs) != 2 {
		t.Fatalf("system-only len = %d (%s), want 2", len(sysRecs), recNames(sysRecs))
	}
	for _, r := range sysRecs {
		if r.AgentID != "" {
			t.Errorf("system-only view contains agent row %q", r.Name)
		}
	}
}

func recNames(recs []store.ConfigRecord) string {
	out := ""
	for i, r := range recs {
		if i > 0 {
			out += ","
		}
		out += r.Name
	}
	return out
}
