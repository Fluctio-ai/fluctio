package config

import "testing"

// TestMergedAgentConfigMaxTokensAutoFromModelTable pins that ApplyDefaults
// no longer short-circuits the builtin model table with a hardcoded 8192:
// when neither system nor agent sets maxTokens, a known model automatically
// uses its max output from model_meta.json.
func TestMergedAgentConfigMaxTokensAutoFromModelTable(t *testing.T) {
	restore := stubNoAgentFile()
	defer restore()

	const model = "z.ai/glm-5.3-flash"
	meta, ok := LookupModelMeta(model)
	if !ok || meta.MaxTokens <= 8192 {
		t.Skipf("builtin table entry for %q unsuitable: %+v", model, meta)
	}

	cfg := &Config{}
	cfg.Agents.Defaults.Model = model
	ApplyDefaults(cfg)

	resolved := cfg.MergedAgentConfig(AgentEntry{ID: "auto-mt"})
	if resolved.MaxTokens != meta.MaxTokens {
		t.Fatalf("MaxTokens = %d, want model table max output %d (got hardcoded default instead?)", resolved.MaxTokens, meta.MaxTokens)
	}
}

func TestMergedAgentConfigMaxTokensPriority(t *testing.T) {
	const model = "z.ai/glm-5.3-flash"

	t.Run("system default beats table", func(t *testing.T) {
		restore := stubNoAgentFile()
		defer restore()
		cfg := &Config{}
		cfg.Agents.Defaults.Model = model
		cfg.Agents.Defaults.MaxTokens = 4096
		ApplyDefaults(cfg)
		if got := cfg.MergedAgentConfig(AgentEntry{ID: "sys-mt"}).MaxTokens; got != 4096 {
			t.Fatalf("system default: got %d, want 4096", got)
		}
	})

	t.Run("agent override beats system default", func(t *testing.T) {
		old := AgentFileConfigLoader
		AgentFileConfigLoader = func(_, _ string) (AgentFileConfig, bool) {
			return AgentFileConfig{MaxTokens: 16384}, true
		}
		defer func() { AgentFileConfigLoader = old }()
		cfg := &Config{}
		cfg.Agents.Defaults.Model = model
		cfg.Agents.Defaults.MaxTokens = 4096
		if got := cfg.MergedAgentConfig(AgentEntry{ID: "agt-mt"}).MaxTokens; got != 16384 {
			t.Fatalf("agent override: got %d, want 16384", got)
		}
	})

	t.Run("provider ModelEntry.MaxTokens beats table", func(t *testing.T) {
		restore := stubNoAgentFile()
		defer restore()
		cfg := &Config{}
		cfg.Agents.Defaults.Model = model
		cfg.Providers = map[string]ProviderConfig{
			"z.ai": {Models: []ModelEntry{{ID: "glm-5.3-flash", MaxTokens: 32768}}},
		}
		ApplyDefaults(cfg)
		if got := cfg.MergedAgentConfig(AgentEntry{ID: "prov-mt"}).MaxTokens; got != 32768 {
			t.Fatalf("provider ModelEntry: got %d, want 32768", got)
		}
	})
}

func TestMergedAgentConfigMaxTokensFallbackAndClamp(t *testing.T) {
	restore := stubNoAgentFile()
	defer restore()

	t.Run("unknown model falls back to 8192", func(t *testing.T) {
		cfg := &Config{}
		cfg.Agents.Defaults.Model = "zzz-no-such-model-xyz"
		ApplyDefaults(cfg)
		if got := cfg.MergedAgentConfig(AgentEntry{ID: "unk-mt"}).MaxTokens; got != 8192 {
			t.Fatalf("unknown model: got %d, want 8192", got)
		}
	})

	t.Run("dirty upstream output cap is clamped", func(t *testing.T) {
		// glm-5.3-flash-flex in models.dev carries output=1048560 (a copy of
		// its context window); auto mode must clamp to 128K, not send 1M.
		cfg := &Config{}
		cfg.Agents.Defaults.Model = "glm-5.3-flash-flex"
		ApplyDefaults(cfg)
		got := cfg.MergedAgentConfig(AgentEntry{ID: "clamp-mt"}).MaxTokens
		if got != maxAutoOutputTokens {
			t.Fatalf("clamped auto maxTokens: got %d, want %d", got, maxAutoOutputTokens)
		}
	})
}
