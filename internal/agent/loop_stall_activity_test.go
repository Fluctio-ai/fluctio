package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

// streamScriptProvider hands out stream readers whose producer runs a test
// script against the stream-scoped ctx — for driving the first-token
// watchdog through the real read paths. The script owns the chunk channel
// so it can model a stream that generates silently (Touch, no chunk).
type streamScriptProvider struct {
	script func(ctx context.Context, sr *provider.StreamReader, ch chan<- provider.StreamChunk)
}

func (p *streamScriptProvider) Chat(context.Context, []provider.Message, []provider.Tool, string, int, float64) (*provider.Response, error) {
	return &provider.Response{Content: "unused"}, nil
}

func (p *streamScriptProvider) ChatStream(ctx context.Context, _ []provider.Message, _ []provider.Tool, _ string, _ int, _ float64) (*provider.StreamReader, error) {
	ch := make(chan provider.StreamChunk, 4)
	sr := provider.NewStreamReader(ch)
	go func() {
		defer close(ch)
		p.script(ctx, sr, ch)
	}()
	return sr, nil
}

func pinStallDeadline(t *testing.T, d time.Duration) {
	t.Helper()
	orig := firstTokenStallDeadline
	firstTokenStallDeadline = d
	t.Cleanup(func() { firstTokenStallDeadline = orig })
}

func newStallTestAgent(t *testing.T, prov provider.Provider) *Agent {
	t.Helper()
	home := t.TempDir()
	return NewAgent(config.ResolvedAgent{
		ID: "stall", Home: home, Workspace: home, Model: "test/model",
		MaxTokens: 1024, MaxToolIterations: 4,
	}, prov, nil, home)
}

// thinkSilently records generation activity (no chunk) every interval
// until stop is closed — what a thinking model or a streaming tool-call
// argument looks like to the reader.
func thinkSilently(sr *provider.StreamReader, every time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			sr.Touch()
		}
	}
}

// TestStreamChatSurvivesLongThinkingPhase pins the false stall: the
// provider generates for several deadlines' worth of time without one
// content chunk (thinking, or a large tool call's argument deltas), then
// answers. With chunk arrival as the only liveness signal the watchdog
// killed that as a first-token stall and the retry ran into the same wall.
func TestStreamChatSurvivesLongThinkingPhase(t *testing.T) {
	const deadline = 60 * time.Millisecond
	pinStallDeadline(t, deadline)
	prov := &streamScriptProvider{script: func(ctx context.Context, sr *provider.StreamReader, ch chan<- provider.StreamChunk) {
		stop := make(chan struct{})
		go thinkSilently(sr, 10*time.Millisecond, stop)
		select {
		case <-time.After(5 * deadline): // long past the stall deadline
		case <-ctx.Done():
		}
		close(stop)
		if ctx.Err() != nil {
			return // cancelled: the watchdog fired and the test fails on the error
		}
		raw, _ := json.Marshal(map[string]any{"role": "assistant", "content": "answer"})
		ch <- provider.StreamChunk{Content: "answer", Done: true, RawAssistant: raw}
	}}
	a := newStallTestAgent(t, prov)
	resp, err := a.streamChatToResponseWithOptions(context.Background(),
		[]provider.Message{{Role: "user", Content: "hi"}}, nil, false)
	if err != nil {
		t.Fatalf("a stream that is still generating must not be killed: %v", err)
	}
	if resp == nil || resp.Content != "answer" {
		t.Fatalf("response = %+v, want content %q", resp, "answer")
	}
}

// TestStreamChatDeadStreamStillStalls guards the other side: a stream that
// never starts generating is still cut at the deadline. Keep-alive frames
// do not count as activity (providers only Touch on generation events).
func TestStreamChatDeadStreamStillStalls(t *testing.T) {
	pinStallDeadline(t, 60*time.Millisecond)
	prov := &streamScriptProvider{script: func(ctx context.Context, _ *provider.StreamReader, _ chan<- provider.StreamChunk) {
		<-ctx.Done() // headers sent, SSE open, then silence
	}}
	a := newStallTestAgent(t, prov)
	start := time.Now()
	_, err := a.streamChatToResponseWithOptions(context.Background(),
		[]provider.Message{{Role: "user", Content: "hi"}}, nil, false)
	var stall *firstTokenStallError
	if !errors.As(err, &stall) {
		t.Fatalf("want firstTokenStallError, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("dead stream was cut after %v; want ~the deadline", elapsed)
	}
}

// TestStreamChatStallAfterActivityStops: thinking, then silence. The
// deadline is counted from the last generation event, so the stream must
// survive the active phase and be cut one deadline after it goes quiet —
// not from the request start, and not never.
func TestStreamChatStallAfterActivityStops(t *testing.T) {
	const deadline = 60 * time.Millisecond
	pinStallDeadline(t, deadline)
	var lastTouch time.Time
	prov := &streamScriptProvider{script: func(ctx context.Context, sr *provider.StreamReader, _ chan<- provider.StreamChunk) {
		stop := make(chan struct{})
		go thinkSilently(sr, 10*time.Millisecond, stop)
		time.Sleep(4 * deadline) // ~3 deadlines of generation
		close(stop)
		lastTouch = time.Now()
		<-ctx.Done()
	}}
	a := newStallTestAgent(t, prov)
	start := time.Now()
	_, err := a.streamChatToResponseWithOptions(context.Background(),
		[]provider.Message{{Role: "user", Content: "hi"}}, nil, false)
	var stall *firstTokenStallError
	if !errors.As(err, &stall) {
		t.Fatalf("want firstTokenStallError, got %v", err)
	}
	if since := time.Since(lastTouch); since < deadline/2 {
		t.Errorf("stream was cut %v after the last generation event; want a full deadline (%v)", since, deadline)
	}
	if total := time.Since(start); total > 3*time.Second {
		t.Errorf("stall took %v to surface", total)
	}
}

// TestSubagentStreamStallFailsFast: the subagent drains its stream
// directly (chatStreamToResponse), outside the main read path. A dead
// stream there used to park until the subagent's whole wall-time budget
// expired. It must now surface the stall error, and only the stream may
// be cancelled — never the caller's ctx.
func TestSubagentStreamStallFailsFast(t *testing.T) {
	pinStallDeadline(t, 60*time.Millisecond)
	prov := &streamScriptProvider{script: func(ctx context.Context, _ *provider.StreamReader, _ chan<- provider.StreamChunk) {
		<-ctx.Done()
	}}
	a := newStallTestAgent(t, prov)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := a.chatStreamToResponse(ctx,
		[]provider.Message{{Role: "user", Content: "hi"}}, nil, func(string) {})
	var stall *firstTokenStallError
	if !errors.As(err, &stall) {
		t.Fatalf("want firstTokenStallError, got %v", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("the watchdog cancelled the caller's ctx (%v); only the stream may be cancelled", ctx.Err())
	}
}

// TestFirstTokenWatchdogCheck drives check() by hand so the re-arm rule is
// pinned without depending on timer slop: an event younger than the
// deadline re-arms, a full deadline of silence fires, and a stopped
// watchdog ignores a late callback.
func TestFirstTokenWatchdogCheck(t *testing.T) {
	newW := func(cancel context.CancelFunc, last *time.Time) *firstTokenWatchdog {
		w := newFirstTokenWatchdog(time.Hour, cancel, func() time.Time { return *last })
		w.timer.Stop() // drive check() by hand
		return w
	}

	t.Run("recent event re-arms", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		last := time.Now().Add(-30 * time.Minute) // half a deadline old
		w := newW(cancel, &last)
		defer w.stop()
		w.check()
		if ctx.Err() != nil || w.fired.Load() {
			t.Fatal("a stream that generated within the deadline must be re-armed, not cancelled")
		}
		if err := w.stallErr(); err != nil {
			t.Fatalf("stallErr() = %v before firing, want nil", err)
		}
	})

	t.Run("event older than the deadline fires", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		last := time.Now().Add(-2 * time.Hour)
		w := newW(cancel, &last)
		defer w.stop()
		w.check()
		if ctx.Err() == nil || !w.fired.Load() {
			t.Fatal("a stream silent for a full deadline must be cancelled")
		}
		var stall *firstTokenStallError
		if err := w.stallErr(); !errors.As(err, &stall) {
			t.Fatalf("stallErr() = %v, want firstTokenStallError", err)
		}
	})

	t.Run("no event source fires", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w := newFirstTokenWatchdog(time.Hour, cancel, nil)
		w.timer.Stop()
		defer w.stop()
		w.check()
		if ctx.Err() == nil {
			t.Fatal("without an activity signal the deadline must hold")
		}
	})

	t.Run("stopped watchdog ignores a late callback", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		last := time.Now().Add(-2 * time.Hour)
		w := newW(cancel, &last)
		w.stop()
		w.check() // a timer callback that raced with stop()
		if ctx.Err() != nil {
			t.Fatal("a callback after stop() must not cancel")
		}
	})

	t.Run("mark disarms", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		last := time.Now().Add(-2 * time.Hour)
		w := newW(cancel, &last)
		w.mark()
		w.check()
		if ctx.Err() != nil || !w.got.Load() {
			t.Fatal("a marked watchdog must stay disarmed")
		}
	})
}
