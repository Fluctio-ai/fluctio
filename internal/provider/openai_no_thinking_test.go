package provider

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestOpenAINoThinkingByModelFamily pins the per-family wire shape of the
// thinking-off toggle (WithNoThinking): different model families expose
// different reasoning knobs, so the same user toggle must emit the field
// each family actually understands — and never the others, since a
// strict endpoint can 400 on a foreign parameter.
func TestOpenAINoThinkingByModelFamily(t *testing.T) {
	p := &OpenAIProvider{apiBase: "https://example.invalid"}
	msgs := []Message{{Role: "user", Content: "hi"}}

	build := func(model string) map[string]any {
		t.Helper()
		// Mirror the real call chain: mode comes from initialOpenAIRequestMode.
		req, err := p.buildRequest(WithNoThinking(context.Background()), msgs, nil, model, 1024, 0.5, false, initialOpenAIRequestMode(model))
		if err != nil {
			t.Fatal(err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(readBody(t, req), &parsed); err != nil {
			t.Fatal(err)
		}
		return parsed
	}

	t.Run("glm/z.ai default family gets thinking:disabled", func(t *testing.T) {
		body := build("glm-5.3")
		thinking, ok := body["thinking"].(map[string]any)
		if !ok || thinking["type"] != "disabled" {
			t.Errorf("thinking = %v, want {type: disabled}", body["thinking"])
		}
		if _, ok := body["enable_thinking"]; ok {
			t.Errorf("enable_thinking must not ride the default family: %v", body)
		}
		if _, ok := body["reasoning_effort"]; ok {
			t.Errorf("reasoning_effort must not ride the default family: %v", body)
		}
	})

	for _, model := range []string{"gpt-5.2", "o3", "o4-mini"} {
		t.Run(model+" gets reasoning_effort:minimal", func(t *testing.T) {
			body := build(model)
			if body["reasoning_effort"] != "minimal" {
				t.Errorf("reasoning_effort = %v, want minimal", body["reasoning_effort"])
			}
			if _, ok := body["thinking"]; ok {
				t.Errorf("thinking field must not ride OpenAI reasoning models: %v", body)
			}
		})
	}

	t.Run("qwen gets enable_thinking:false", func(t *testing.T) {
		body := build("qwen3-max")
		if v, ok := body["enable_thinking"].(bool); !ok || v {
			t.Errorf("enable_thinking = %v, want false", body["enable_thinking"])
		}
		if _, ok := body["thinking"]; ok {
			t.Errorf("thinking field must not ride qwen: %v", body)
		}
	})

	t.Run("no toggle emits no reasoning fields", func(t *testing.T) {
		req, err := p.buildRequest(context.Background(), msgs, nil, "glm-5.3", 1024, 0.5, false, initialOpenAIRequestMode("glm-5.3"))
		if err != nil {
			t.Fatal(err)
		}
		body := string(readBody(t, req))
		for _, field := range []string{"thinking", "enable_thinking", "reasoning_effort"} {
			if strings.Contains(body, field) {
				t.Errorf("default ctx must not emit %q: %s", field, body)
			}
		}
	})
}
