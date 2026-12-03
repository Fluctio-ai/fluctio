package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestAnthropicThinkingDisabledContext pins the WithThinkingDisabled
// contract: the flag reaches the wire as a request-level
// {"type":"disabled"} thinking block, and without the flag no thinking
// field is emitted at all (native Anthropic thinking is opt-off and would
// reject the block — it must only ever ride an explicit retry).
func TestAnthropicThinkingDisabledContext(t *testing.T) {
	p := &AnthropicProvider{apiBase: "https://example.invalid"}
	msgs := []Message{{Role: "user", Content: "hi"}}

	req, err := p.buildRequest(context.Background(), msgs, nil, "m", 1024, 0.2, false)
	if err != nil {
		t.Fatal(err)
	}
	if body := readBody(t, req); strings.Contains(string(body), "thinking") {
		t.Errorf("default ctx must not emit a thinking field: %s", body)
	}

	req, err = p.buildRequest(WithThinkingDisabled(context.Background()), msgs, nil, "m", 8192, 0.2, false)
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, req)
	var parsed struct {
		Thinking *struct {
			Type string `json:"type"`
		} `json:"thinking"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("parse body: %v (%s)", err, body)
	}
	if parsed.Thinking == nil || parsed.Thinking.Type != "disabled" {
		t.Errorf("thinking block = %+v, want {type: disabled}", parsed.Thinking)
	}
}

// readBody drains the built request's JSON body for assertion.
func readBody(t *testing.T, req *http.Request) []byte {
	t.Helper()
	b, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestAnthropicNoThinkingContext pins the per-turn user toggle path:
// WithNoThinking (the chat-level thinking-off switch) reaches the wire
// as the same {"type":"disabled"} block on anthropic-COMPATIBLE
// backends (z.ai GLM et al — verified to honor it), but is DROPPED for
// native Anthropic, where thinking is opt-off already and the block
// would 400.
func TestAnthropicNoThinkingContext(t *testing.T) {
	msgs := []Message{{Role: "user", Content: "hi"}}

	compat := &AnthropicProvider{apiBase: "https://api.z.ai/api/anthropic"}
	req, err := compat.buildRequest(WithNoThinking(context.Background()), msgs, nil, "m", 8192, 0.2, false)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Thinking *struct {
			Type string `json:"type"`
		} `json:"thinking"`
	}
	body := readBody(t, req)
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("parse body: %v (%s)", err, body)
	}
	if parsed.Thinking == nil || parsed.Thinking.Type != "disabled" {
		t.Errorf("compat backend: thinking block = %+v, want {type: disabled}", parsed.Thinking)
	}

	native := &AnthropicProvider{apiBase: "https://api.anthropic.com"}
	req, err = native.buildRequest(WithNoThinking(context.Background()), msgs, nil, "m", 8192, 0.2, false)
	if err != nil {
		t.Fatal(err)
	}
	if body := readBody(t, req); strings.Contains(string(body), "thinking") {
		t.Errorf("native Anthropic must not receive a thinking field: %s", body)
	}
}
