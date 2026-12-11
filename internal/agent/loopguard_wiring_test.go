package agent

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/provider"
)

// loopScriptProvider streams a scripted chunk sequence on the first
// ChatStream call and a plain success on every later one — for driving the
// reply-loop guard through the real consumer in streamChatToResponse and the
// one-retry rule in llmRetry.
type loopScriptProvider struct {
	script func(ctx context.Context, ch chan<- provider.StreamChunk)
	chats  int
}

func (p *loopScriptProvider) Chat(context.Context, []provider.Message, []provider.Tool, string, int, float64) (*provider.Response, error) {
	p.chats++
	// A protocol-valid checkpoint, so compaction paths that fall back to
	// this background provider produce a summary the quality gate accepts.
	return &provider.Response{Content: validCheckpoint()}, nil
}

func (p *loopScriptProvider) ChatStream(ctx context.Context, _ []provider.Message, _ []provider.Tool, _ string, _ int, _ float64) (*provider.StreamReader, error) {
	ch := make(chan provider.StreamChunk, 8)
	sr := provider.NewStreamReader(ch)
	go func() {
		defer close(ch)
		p.script(ctx, ch)
	}()
	return sr, nil
}

// TestStreamChatReasoningLoopRetryable: a reply whose reasoning looped to the
// output limit without ever saying anything (OpenAI-compatible providers
// deliver thinking only in the Done chunk) surfaces the distinct retryable
// loop error with nothing delivered — llmRetry's one-retry rule picks it up.
func TestStreamChatReasoningLoopRetryable(t *testing.T) {
	prov := &loopScriptProvider{script: func(ctx context.Context, ch chan<- provider.StreamChunk) {
		select {
		case ch <- provider.StreamChunk{Done: true, Thinking: strings.Repeat("Writing. ", 400)}:
		case <-ctx.Done():
			return
		}
	}}
	a := newStallTestAgent(t, prov)
	_, err := a.streamChatToResponse(context.Background(), nil, nil)
	var loopErr *llmReplyLoopError
	if !errors.As(err, &loopErr) {
		t.Fatalf("want llmReplyLoopError, got %v", err)
	}
	if loopErr.trip == nil || !loopErr.trip.Reasoning {
		t.Errorf("trip must flag the reasoning channel: %+v", loopErr.trip)
	}
}

// TestStreamChatLoopCutAfterSpoke: when text was already streamed, the cut
// keeps what was delivered, appends the visible note, and returns a normal
// response — the turn completes instead of erroring over delivered text.
func TestStreamChatLoopCutAfterSpoke(t *testing.T) {
	prov := &loopScriptProvider{script: func(ctx context.Context, ch chan<- provider.StreamChunk) {
		for i := 0; i < 30; i++ {
			line := "Working on step " + strconv.Itoa(i) + " of the plan.\n"
			select {
			case ch <- provider.StreamChunk{Content: line}:
			case <-ctx.Done():
				return
			}
		}
		for i := 0; i < 400; i++ {
			select {
			case ch <- provider.StreamChunk{Content: "now. "}:
			case <-ctx.Done():
				return
			}
		}
		ch <- provider.StreamChunk{Done: true}
	}}
	a := newStallTestAgent(t, prov)
	resp, err := a.streamChatToResponse(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("post-spoke cut must not error: %v", err)
	}
	if !strings.Contains(resp.Content, "Working on step 29") {
		t.Errorf("delivered text lost: %q", resp.Content)
	}
	if !strings.HasSuffix(resp.Content, "["+replyLoopCutNote+"]") {
		t.Errorf("cut note missing: %q", resp.Content[len(resp.Content)-120:])
	}
}

// TestStreamChatSingleHugeDeltaRetryable: a provider that delivers an entire
// run-on loop in one chunk trips the guard with nothing on the wire — the
// reply must be retryable, not a note-only response.
func TestStreamChatSingleHugeDeltaRetryable(t *testing.T) {
	prov := &loopScriptProvider{script: func(ctx context.Context, ch chan<- provider.StreamChunk) {
		select {
		case ch <- provider.StreamChunk{Content: strings.Repeat("mcp", 6000), Done: true}:
		case <-ctx.Done():
			return
		}
	}}
	a := newStallTestAgent(t, prov)
	_, err := a.streamChatToResponse(context.Background(), nil, nil)
	var loopErr *llmReplyLoopError
	if !errors.As(err, &loopErr) {
		t.Fatalf("want llmReplyLoopError for single-huge-delta loop, got %v", err)
	}
}

// TestLLMRetryLoopErrorOneRetry: llmRetry re-sends a loop error exactly once
// and immediately; a loop on the retry gives up instead of burning the ladder.
func TestLLMRetryLoopErrorOneRetry(t *testing.T) {
	calls := 0
	fn := func(context.Context) (*provider.Response, error) {
		calls++
		if calls == 1 {
			return nil, &llmReplyLoopError{trip: &LLMReplyLoopTrip{Units: []string{"now."}, Window: loopWindow}}
		}
		return &provider.Response{Content: "ok"}, nil
	}
	resp, err := llmRetry(context.Background(), "t", fn)
	if err != nil || resp.Content != "ok" {
		t.Fatalf("one loop error then success: got resp=%v err=%v", resp, err)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2 (one loop retry)", calls)
	}

	calls = 0
	fnAlways := func(context.Context) (*provider.Response, error) {
		calls++
		return nil, &llmReplyLoopError{trip: &LLMReplyLoopTrip{Units: []string{"now."}, Window: loopWindow}}
	}
	if _, err := llmRetry(context.Background(), "t", fnAlways); err == nil {
		t.Fatal("persistent loop must surface an error")
	}
	if calls != 2 {
		t.Errorf("persistent loop calls = %d, want 2 (retry once, then stop)", calls)
	}
}

// TestLLMRetryWrappedLoopErrorOneRetry: the one-retry rule must recognize a
// loop error wrapped by a caller (errors.As), not just the bare type — a
// wrapped loop error otherwise fell through to the generic retry ladder and
// re-sent the looping payload repeatedly.
func TestLLMRetryWrappedLoopErrorOneRetry(t *testing.T) {
	calls := 0
	fn := func(context.Context) (*provider.Response, error) {
		calls++
		return nil, fmt.Errorf("call %d: %w", calls, &llmReplyLoopError{trip: &LLMReplyLoopTrip{Units: []string{"now."}, Window: loopWindow}})
	}
	if _, err := llmRetry(context.Background(), "t", fn); err == nil {
		t.Fatal("persistent wrapped loop must surface an error")
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2 (retry once, then stop)", calls)
	}
}
