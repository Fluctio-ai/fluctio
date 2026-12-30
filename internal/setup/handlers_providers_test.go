package setup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/scope"
	"github.com/fluctio-ai/fluctio/internal/store"
)

// Covers the merged=1 resolution view on GET /api/providers: agent rows
// shadow same-name system rows, rows keep the winning record's
// provenance, keys stay masked, and the raw single-scope default path
// is untouched. The phone's agent model switcher consumes this view so
// it does not have to re-implement the runtime merge client-side.
func TestListProvidersMergedView(t *testing.T) {
	ctx := context.Background()
	s, resolver, adminUser, _ := newAuthTestServer(t, ctx)

	const (
		sysKey   = "sk-sys-openai-0123456789"
		agentKey = "sk-agent-openai-9876543210"
	)
	if err := s.dataStore.SaveAgent(ctx, &store.AgentRecord{ID: "agt_prov", Name: "prov"}); err != nil {
		t.Fatalf("SaveAgent: %v", err)
	}
	seeds := []struct {
		sc, scopeID, name string
		pc                config.ProviderConfig
	}{
		{scope.System, "", "openai", config.ProviderConfig{APIBase: "https://sys.example", APIKey: sysKey, Models: []config.ModelEntry{{ID: "sys-large"}}}},
		{scope.System, "", "deepseek", config.ProviderConfig{APIBase: "https://ds.example", Models: []config.ModelEntry{{ID: "ds-model"}}}},
		{scope.Agent, "agt_prov", "openai", config.ProviderConfig{APIBase: "https://agent.example", APIKey: agentKey, Models: []config.ModelEntry{{ID: "agent-mini"}}}},
		{scope.Agent, "agt_prov", "ollama", config.ProviderConfig{APIBase: "http://localhost:11434/v1"}},
	}
	for _, seed := range seeds {
		if err := scope.SaveProviderByScope(ctx, s.dataStore, seed.sc, seed.scopeID, seed.name, seed.pc); err != nil {
			t.Fatalf("SaveProviderByScope(%s/%s): %v", seed.sc, seed.name, err)
		}
	}

	type modelRow struct {
		ID string `json:"id"`
	}
	type providerRow struct {
		ID      string     `json:"id"`
		Scope   string     `json:"scope"`
		ScopeID string     `json:"scopeId"`
		Name    string     `json:"name"`
		APIBase string     `json:"apiBase"`
		APIKey  string     `json:"apiKey"`
		Models  []modelRow `json:"models"`
	}
	get := func(t *testing.T, path string) (int, map[string]json.RawMessage) {
		t.Helper()
		req := authTestRequest(t, ctx, resolver, http.MethodGet, path, adminUser.ID)
		rr := httptest.NewRecorder()
		s.authMiddleware(s.handleListProviders)(rr, req)
		if rr.Code != http.StatusOK {
			return rr.Code, nil
		}
		var env map[string]json.RawMessage
		if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode envelope: %v", err)
		}
		return rr.Code, env
	}

	t.Run("merged view shadows system rows and carries provenance", func(t *testing.T) {
		code, env := get(t, "/api/providers?scope=agent&scopeId=agt_prov&merged=1")
		if code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
		var rows []providerRow
		if err := json.Unmarshal(env["providers"], &rows); err != nil {
			t.Fatalf("decode providers: %v", err)
		}
		if len(rows) != 3 {
			t.Fatalf("len(providers) = %d, want 3", len(rows))
		}
		// Sorted by name; no duplicate openai.
		wantOrder := []string{"deepseek", "ollama", "openai"}
		for i, want := range wantOrder {
			if rows[i].Name != want {
				t.Fatalf("rows[%d].Name = %q, want %q", i, rows[i].Name, want)
			}
		}
		byName := map[string]providerRow{}
		for _, r := range rows {
			byName[r.Name] = r
		}
		// openai: agent row won wholesale — models replaced, provenance agent.
		openai := byName["openai"]
		if openai.Scope != scope.Agent || openai.ScopeID != "agt_prov" {
			t.Errorf("openai provenance = %s/%s, want agent/agt_prov", openai.Scope, openai.ScopeID)
		}
		if openai.APIBase != "https://agent.example" {
			t.Errorf("openai apiBase = %q, want the agent-layer base", openai.APIBase)
		}
		if len(openai.Models) != 1 || openai.Models[0].ID != "agent-mini" {
			t.Errorf("openai models = %+v, want [agent-mini]", openai.Models)
		}
		if openai.APIKey != config.MaskSecret(agentKey) {
			t.Errorf("openai apiKey = %q, want masked %q", openai.APIKey, config.MaskSecret(agentKey))
		}
		// system-only row keeps system provenance.
		if byName["deepseek"].Scope != scope.System {
			t.Errorf("deepseek scope = %q, want system", byName["deepseek"].Scope)
		}
		if code, env := get(t, "/api/providers?scope=agent&scopeId=agt_prov&merged=1"); code == http.StatusOK {
			body := string(env["providers"])
			for _, secret := range []string{sysKey, agentKey} {
				if strings.Contains(body, secret) {
					t.Errorf("merged response leaks plaintext key %q", secret)
				}
			}
		}
		if merged, ok := env["merged"]; !ok || string(merged) != "true" {
			t.Errorf("envelope merged = %v, want true", env["merged"])
		}
	})

	t.Run("merged=1 without scope=agent is rejected", func(t *testing.T) {
		code, _ := get(t, "/api/providers?merged=1")
		if code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", code)
		}
	})

	t.Run("no-param default path stays raw single-scope", func(t *testing.T) {
		code, env := get(t, "/api/providers")
		if code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
		var rows []providerRow
		if err := json.Unmarshal(env["providers"], &rows); err != nil {
			t.Fatalf("decode providers: %v", err)
		}
		// Super admin default = system scope: both system rows, no agent rows.
		if len(rows) != 2 {
			t.Fatalf("len(providers) = %d, want 2 system rows", len(rows))
		}
		for _, r := range rows {
			if r.Scope != scope.System {
				t.Errorf("%s scope = %q, want system", r.Name, r.Scope)
			}
		}
		if _, ok := env["merged"]; ok {
			t.Error("plain list must not carry merged flag")
		}
	})
}
