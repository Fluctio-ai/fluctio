package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fluctio-ai/fluctio/internal/provider"
)

// pinRateLimitRetry shrinks the rate-limit tier's sleeps for the duration
// of a test: the ladder returns backoff, and Retry-After jitter is fixed.
func pinRateLimitRetry(t *testing.T, backoff time.Duration, jitter float64) {
	t.Helper()
	origBackoff, origJitter := rateLimitBackoff, retryAfterJitter
	rateLimitBackoff = func(int) time.Duration { return backoff }
	retryAfterJitter = func() float64 { return jitter }
	t.Cleanup(func() { rateLimitBackoff, retryAfterJitter = origBackoff, origJitter })
}

// TestRateLimitBackoffLadder pins the ladder shape: 2s doubling per retry,
// capped at 30s, with up to +50% jitter on top.
func TestRateLimitBackoffLadder(t *testing.T) {
	ladder := rateLimitBackoff
	origJitter := retryAfterJitter
	t.Cleanup(func() { retryAfterJitter = origJitter })

	retryAfterJitter = func() float64 { return 0 }
	for attempt, want := range map[int]time.Duration{
		1: 2 * time.Second, 2: 4 * time.Second, 3: 8 * time.Second, 4: 16 * time.Second, 9: 30 * time.Second,
	} {
		if got := ladder(attempt); got != want {
			t.Errorf("backoff(attempt %d) = %s, want %s", attempt, got, want)
		}
	}
	// The jitter factor spans [0, 1) and is scaled by 0.5, so 1.0 is the
	// +50% ceiling (same convention as retryAfterDelay).
	retryAfterJitter = func() float64 { return 1 }
	if got, want := ladder(2), 6*time.Second; got != want {
		t.Errorf("backoff(attempt 2) with +50%% jitter = %s, want %s", got, want)
	}
}

// TestLLMRetryRateLimitOutlivesGenericTier: a 429 that clears on the 5th
// call must succeed — the generic bounded tier gives up after 3.
func TestLLMRetryRateLimitOutlivesGenericTier(t *testing.T) {
	pinRateLimitRetry(t, time.Millisecond, 0)
	throttled := &provider.HTTPError{StatusCode: http.StatusTooManyRequests, Body: `{"error":{"code":"1310","message":"rate limit"}}`}
	calls := 0
	resp, err := llmRetry(context.Background(), "test", func(ctx context.Context) (*provider.Response, error) {
		calls++
		if calls <= 4 {
			return nil, throttled
		}
		return &provider.Response{Content: "ok"}, nil
	})
	if err != nil || resp == nil || resp.Content != "ok" {
		t.Fatalf("expected recovery on the 5th attempt, got resp=%+v err=%v", resp, err)
	}
	if calls != 5 {
		t.Fatalf("calls = %d, want 5", calls)
	}
}

// TestLLMRetryRateLimitGivesUpAtItsOwnCap: the tier is bounded — a 429 that
// never clears stops after rateLimitRetryAttempts, not llmRetryAttempts.
func TestLLMRetryRateLimitGivesUpAtItsOwnCap(t *testing.T) {
	pinRateLimitRetry(t, time.Millisecond, 0)
	throttled := &provider.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "rate limited"}
	calls := 0
	_, err := llmRetry(context.Background(), "test", func(ctx context.Context) (*provider.Response, error) {
		calls++
		return nil, throttled
	})
	if !errors.Is(err, throttled) {
		t.Fatalf("expected the throttle error back, got %v", err)
	}
	if calls != rateLimitRetryAttempts {
		t.Fatalf("calls = %d, want %d", calls, rateLimitRetryAttempts)
	}
}

// TestLLMRetryRateLimitEmitsTaggedWaitEvents: from the 2nd retry on the
// user is told the turn is waiting on a throttle — tagged with the cause so
// the UI does not claim a network hiccup.
func TestLLMRetryRateLimitEmitsTaggedWaitEvents(t *testing.T) {
	pinRateLimitRetry(t, time.Millisecond, 0)
	throttled := &provider.HTTPError{StatusCode: http.StatusTooManyRequests, Body: "rate limited"}
	ch := make(chan ChatEvent, 16)
	ctx := ContextWithChatEvents(context.Background(), ch)
	_, _ = llmRetry(ctx, "test", func(ctx context.Context) (*provider.Response, error) {
		return nil, throttled
	})
	var attempts []int
	for {
		select {
		case evt := <-ch:
			if evt.Type != "reconnecting" {
				t.Fatalf("unexpected event %q during rate-limit wait", evt.Type)
			}
			if evt.Data["reason"] != "rate_limit" {
				t.Fatalf("wait event is missing the rate_limit reason: %+v", evt.Data)
			}
			attempt, _ := evt.Data["attempt"].(int)
			attempts = append(attempts, attempt)
		default:
			if want := []int{2, 3, 4}; fmt.Sprint(attempts) != fmt.Sprint(want) {
				t.Fatalf("wait events for attempts %v, want %v", attempts, want)
			}
			return
		}
	}
}

// TestLLMRetryRateLimitHonorsRetryAfter: a server-paced 429 waits what the
// server asked for, not what our ladder would — so the ladder must not run.
func TestLLMRetryRateLimitHonorsRetryAfter(t *testing.T) {
	ladderRan := false
	origBackoff, origJitter := rateLimitBackoff, retryAfterJitter
	rateLimitBackoff = func(int) time.Duration { ladderRan = true; return time.Millisecond }
	retryAfterJitter = func() float64 { return 0 }
	t.Cleanup(func() { rateLimitBackoff, retryAfterJitter = origBackoff, origJitter })

	throttled := &provider.HTTPError{
		StatusCode: http.StatusTooManyRequests,
		Body:       "rate limited",
		Headers:    http.Header{"Retry-After": []string{"1"}},
	}
	started := time.Now()
	calls := 0
	_, err := llmRetry(context.Background(), "test", func(ctx context.Context) (*provider.Response, error) {
		calls++
		if calls == 1 {
			return nil, throttled
		}
		return &provider.Response{Content: "ok"}, nil
	})
	if err != nil || calls != 2 {
		t.Fatalf("expected success on the 2nd attempt, got calls=%d err=%v", calls, err)
	}
	if waited := time.Since(started); waited < 900*time.Millisecond {
		t.Fatalf("waited %s, want the server's 1s Retry-After", waited)
	}
	if ladderRan {
		t.Fatal("rate-limit ladder ran although the server sent Retry-After")
	}
}

// TestTurnFailureNoticeRateLimited: a throttle that outlived its ladder
// gets its own wording and its own attempt count.
func TestTurnFailureNoticeRateLimited(t *testing.T) {
	err := &provider.HTTPError{StatusCode: http.StatusTooManyRequests, Body: `{"error":{"code":"1310","message":"rate limit"}}`}
	notice, cat := turnFailureNotice("", "z.ai/glm-5.3", err)
	if cat != "retryable" {
		t.Fatalf("category = %q, want retryable (so the failure sweep still replays it)", cat)
	}
	if !strings.Contains(notice, "被限流") || !strings.Contains(notice, fmt.Sprint(rateLimitRetryAttempts)) {
		t.Fatalf("notice = %q, want the rate-limited wording with %d attempts", notice, rateLimitRetryAttempts)
	}
	en, _ := turnFailureNotice("en", "z.ai/glm-5.3", err)
	if !strings.Contains(en, "rate-limited") {
		t.Fatalf("english notice = %q, want the rate-limited wording", en)
	}
}
