package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// waitFor polls cond until it holds or the timeout passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// sseStage is one stage of a scripted SSE response: its frames are written
// and flushed, then the server waits on release (when set) before the next
// stage — so a test can inspect the reader between frames.
type sseStage struct {
	frames  []string
	release chan struct{}
}

func sseServer(t *testing.T, stages []sseStage) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for _, st := range stages {
			for _, frame := range st.frames {
				fmt.Fprintf(w, "data: %s\n\n", frame)
			}
			if fl != nil {
				fl.Flush()
			}
			if st.release != nil {
				<-st.release
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// gate returns a stage boundary the test closes to let the server go on.
func gate() chan struct{} { return make(chan struct{}) }

// drain reads a stream to its end and returns the final (Done) chunk.
func drain(t *testing.T, sr *StreamReader) StreamChunk {
	t.Helper()
	var done StreamChunk
	sawDone := false
	for {
		chunk, ok := sr.Next()
		if !ok {
			break
		}
		if chunk.Done {
			done, sawDone = chunk, true
		}
	}
	if err := sr.Err(); err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if !sawDone {
		t.Fatal("stream ended without a Done chunk")
	}
	return done
}

// TestOpenAIStreamActivityTracksSilentGeneration pins what counts as
// stream activity for the first-token watchdog: reasoning and tool-call
// argument deltas are generation (the model is working, no chunk moves);
// a role-only or usage-only frame is not (a queued request behind a
// gateway can emit those forever).
func TestOpenAIStreamActivityTracksSilentGeneration(t *testing.T) {
	afterRole, afterReasoning := gate(), gate()
	srv := sseServer(t, []sseStage{
		{frames: []string{`{"choices":[{"delta":{"role":"assistant","content":""}}]}`}, release: afterRole},
		{frames: []string{`{"choices":[{"delta":{"reasoning_content":"let me think"}}]}`}, release: afterReasoning},
		{frames: []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"todo.md\"}"}}]}}]}`,
			`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2}}`,
		}},
		{frames: []string{`[DONE]`}},
	})
	p := NewOpenAI("test-key", srv.URL)
	sr, err := p.ChatStream(context.Background(),
		[]Message{{Role: "user", Content: "hi"}}, nil, "test-model", 1024, 0.1)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}

	// Role-only frame: connection alive, nothing generated.
	time.Sleep(50 * time.Millisecond)
	if !sr.LastEvent().IsZero() {
		t.Fatalf("a role-only frame is not generation; LastEvent = %v", sr.LastEvent())
	}
	close(afterRole)
	waitFor(t, "the reasoning delta to be recorded as activity", func() bool { return !sr.LastEvent().IsZero() })
	afterReasoningAt := sr.LastEvent()

	close(afterReasoning)
	done := drain(t, sr)
	if len(done.ToolCalls) != 1 || done.ToolCalls[0].ID != "call_1" {
		t.Fatalf("final chunk tool calls = %+v, want call_1", done.ToolCalls)
	}
	if done.Thinking != "let me think" {
		t.Errorf("final chunk thinking = %q, want %q", done.Thinking, "let me think")
	}
	// The argument deltas after the reasoning one moved LastEvent again.
	if !sr.LastEvent().After(afterReasoningAt) {
		t.Errorf("tool-call argument deltas must count as activity; LastEvent did not advance past %v", afterReasoningAt)
	}
}

// TestAnthropicStreamActivityTracksThinking: extended-thinking deltas and
// tool-use argument deltas are accumulated, never yielded — they must
// still read as activity.
func TestAnthropicStreamActivityTracksThinking(t *testing.T) {
	afterBlockStart, afterThinking := gate(), gate()
	srv := sseServer(t, []sseStage{
		{frames: []string{`{"type":"message_start","message":{"usage":{"input_tokens":1,"output_tokens":1}}}`}, release: nil},
		{frames: []string{`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`}, release: afterBlockStart},
		{frames: []string{`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`}, release: afterThinking},
		{frames: []string{
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
			`{"type":"message_stop"}`,
		}},
	})
	p := NewAnthropic("test-key", srv.URL)
	sr, err := p.ChatStream(context.Background(),
		[]Message{{Role: "user", Content: "hi"}}, nil, "claude-test", 1024, 0.1)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}

	time.Sleep(50 * time.Millisecond)
	if !sr.LastEvent().IsZero() {
		t.Fatalf("opening a thinking block is not generation yet; LastEvent = %v", sr.LastEvent())
	}
	close(afterBlockStart)
	waitFor(t, "the thinking delta to be recorded as activity", func() bool { return !sr.LastEvent().IsZero() })
	close(afterThinking)
	done := drain(t, sr)
	if done.Thinking != "hmm" || done.ThinkingSignature != "sig" {
		t.Errorf("final chunk = thinking %q / signature %q, want %q / %q", done.Thinking, done.ThinkingSignature, "hmm", "sig")
	}
}

// TestResponsesStreamActivityTracksReasoning: reasoning-summary and
// function-call argument events forward no text delta; they are activity.
func TestResponsesStreamActivityTracksReasoning(t *testing.T) {
	afterCreated, afterSummary := gate(), gate()
	srv := sseServer(t, []sseStage{
		{frames: []string{`{"type":"response.created","response":{"id":"resp_1"}}`}, release: afterCreated},
		{frames: []string{`{"type":"response.reasoning_summary_text.delta","delta":"summarizing"}`}, release: afterSummary},
		{frames: []string{
			`{"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read_file"}}`,
			`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{}"}`,
			`{"type":"response.output_text.delta","delta":"hi"}`,
			`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
		}},
	})
	p := NewOpenAIResponses("test-key", srv.URL)
	sr, err := p.ChatStream(context.Background(),
		[]Message{{Role: "user", Content: "hi"}}, nil, "gpt-test", 1024, 0.1)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}

	time.Sleep(50 * time.Millisecond)
	if !sr.LastEvent().IsZero() {
		t.Fatalf("response.created is not generation; LastEvent = %v", sr.LastEvent())
	}
	close(afterCreated)
	waitFor(t, "the reasoning summary delta to be recorded as activity", func() bool { return !sr.LastEvent().IsZero() })
	summaryAt := sr.LastEvent()

	close(afterSummary)
	done := drain(t, sr)
	if done.Thinking != "summarizing" {
		t.Errorf("final chunk thinking = %q, want %q", done.Thinking, "summarizing")
	}
	if len(done.ToolCalls) != 1 || done.ToolCalls[0].ID != "call_1" {
		t.Errorf("final chunk tool calls = %+v, want call_1", done.ToolCalls)
	}
	if !sr.LastEvent().After(summaryAt) {
		t.Errorf("function-call argument deltas must count as activity; LastEvent did not advance past %v", summaryAt)
	}
}
