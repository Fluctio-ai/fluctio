package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func doneFinishReason(t *testing.T, sr *StreamReader) string {
	t.Helper()
	var got string
	for {
		chunk, ok := sr.Next()
		if !ok {
			break
		}
		if chunk.Done {
			got = chunk.FinishReason
		}
	}
	if err := sr.Err(); err != nil {
		t.Fatalf("stream err: %v", err)
	}
	return got
}

// TestOpenAIChatStreamFinishReason verifies ChatStream propagates the
// provider's finish_reason onto the final Done chunk.
func TestOpenAIChatStreamFinishReason(t *testing.T) {
	sse := "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"partial\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}]}\n\n" +
		"data: [DONE]\n\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sse)
	}))
	defer srv.Close()

	p := NewOpenAI("test-key", srv.URL)
	sr, err := p.ChatStream(context.Background(),
		[]Message{{Role: "user", Content: "hi"}},
		nil, "test-model", 1024, 0.1)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	if got := doneFinishReason(t, sr); got != "length" {
		t.Errorf("FinishReason = %q, want %q", got, "length")
	}

	resp, err := p.parseSSE(strings.NewReader(sse))
	if err != nil {
		t.Fatalf("parseSSE: %v", err)
	}
	if resp.FinishReason != "length" {
		t.Errorf("parseSSE FinishReason = %q, want %q", resp.FinishReason, "length")
	}
}

// TestAnthropicChatStreamFinishReason verifies the Anthropic streaming
// message_delta.delta.stop_reason is propagated onto the Done chunk (and
// parseSSE's Response).
func TestAnthropicChatStreamFinishReason(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":1}}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":5}}`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sse)
	}))
	defer srv.Close()

	p := NewAnthropic("test-key", srv.URL)
	sr, err := p.ChatStream(context.Background(),
		[]Message{{Role: "user", Content: "hi"}},
		nil, "test-model", 1024, 0.1)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}

	if got := doneFinishReason(t, sr); got != "max_tokens" {
		t.Errorf("stream FinishReason = %q, want %q", got, "max_tokens")
	}

	// The Chat/parseSSE path must surface the same stop_reason.
	resp, err := p.parseSSE(strings.NewReader(sse))
	if err != nil {
		t.Fatalf("parseSSE: %v", err)
	}
	if resp.FinishReason != "max_tokens" {
		t.Errorf("parseSSE FinishReason = %q, want %q", resp.FinishReason, "max_tokens")
	}
}
