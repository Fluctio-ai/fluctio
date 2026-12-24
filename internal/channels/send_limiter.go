package channels

import "time"

// tokenBucket is a small, lock-free (single-goroutine owned) token
// bucket for one bot account. Tokens start at burst so the first send
// goes out immediately; only sustained traffic is paced.
type tokenBucket struct {
	rate   float64 // tokens per second; <= 0 means unlimited
	burst  float64
	tokens float64
	last   time.Time
}

func newTokenBucket(rate float64, burst int, now time.Time) *tokenBucket {
	if rate <= 0 || burst <= 0 {
		return &tokenBucket{rate: 0}
	}
	return &tokenBucket{
		rate:   rate,
		burst:  float64(burst),
		tokens: float64(burst),
		last:   now,
	}
}

func (b *tokenBucket) refill(now time.Time) {
	if b.rate <= 0 {
		return
	}
	if now.After(b.last) {
		elapsed := now.Sub(b.last).Seconds()
		b.tokens += elapsed * b.rate
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
		b.last = now
	}
}

// takeOrWait consumes one token and returns (0, true) when a token is
// available; otherwise it returns the time until the next token and
// false without consuming anything.
func (b *tokenBucket) takeOrWait(now time.Time) (time.Duration, bool) {
	if b.rate <= 0 {
		return 0, true
	}
	b.refill(now)
	if b.tokens >= 1 {
		b.tokens -= 1
		return 0, true
	}
	need := 1 - b.tokens
	wait := time.Duration(need / b.rate * float64(time.Second))
	wait = ((wait + time.Millisecond - 1) / time.Millisecond) * time.Millisecond
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	return wait, false
}
