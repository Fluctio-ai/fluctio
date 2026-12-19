package session

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/provider"
)

func um(s string) provider.Message {
	return provider.Message{Role: "user", Content: s}
}

// These lifecycle tests key every push on the empty origin: BeginTurn
// without SetTurnOrigin leaves turnOrigin "" — matching "" here keeps the
// focus on the depth/closed-window mechanics rather than origin routing
// (covered separately below).
func TestPushSteerRequiresActiveTurn(t *testing.T) {
	s := &Session{}

	if s.PushSteerIfActive(um("a"), "") {
		t.Fatal("push before BeginTurn should return false")
	}
	if got := s.DrainSteer(); got != nil {
		t.Fatalf("expected empty drain, got %v", got)
	}

	s.BeginTurn()
	if !s.PushSteerIfActive(um("b"), "") {
		t.Fatal("push during active turn should return true")
	}
	drained := s.DrainSteer()
	if len(drained) != 1 || drained[0].Content != "b" {
		t.Fatalf("unexpected drain: %v", drained)
	}
	if got := s.DrainSteer(); got != nil {
		t.Fatalf("second drain should be empty, got %v", got)
	}
}

func TestEndTurnReturnsLeftoverAndClosesWindow(t *testing.T) {
	s := &Session{}
	s.BeginTurn()
	s.PushSteerIfActive(um("x"), "") // never drained — end-of-turn race

	leftover := s.EndTurn()
	if len(leftover) != 1 || leftover[0].Content != "x" {
		t.Fatalf("EndTurn should return the undrained message, got %v", leftover)
	}
	if s.PushSteerIfActive(um("y"), "") {
		t.Fatal("push after the last EndTurn should return false")
	}
	if got := s.EndTurn(); got != nil {
		t.Fatalf("EndTurn with no active turn should return nil, got %v", got)
	}
}

// CloseSteer closes the push window while the turn is still in its
// post-turn phase (turnDepth > 0); the next BeginTurn reopens it.
func TestCloseSteerClosesWindowUntilNextTurn(t *testing.T) {
	s := &Session{}
	s.BeginTurn()
	s.CloseSteer()
	if s.PushSteerIfActive(um("late"), "") {
		t.Fatal("push after CloseSteer should return false even before EndTurn")
	}
	s.EndTurn()
	s.BeginTurn()
	if !s.PushSteerIfActive(um("next"), "") {
		t.Fatal("BeginTurn should reopen the steer window")
	}
	s.EndTurn()
}

func TestNestedTurnsDoNotStrandActiveFlag(t *testing.T) {
	s := &Session{}
	s.BeginTurn()
	s.BeginTurn() // re-entrant (redispatch / sub-flow)

	if l := s.EndTurn(); l != nil {
		t.Fatalf("inner EndTurn must not flush while outer turn active, got %v", l)
	}
	if !s.PushSteerIfActive(um("z"), "") {
		t.Fatal("turn still active after inner EndTurn — push should succeed")
	}
	if l := s.EndTurn(); len(l) != 1 || l[0].Content != "z" {
		t.Fatalf("outer EndTurn should flush leftover, got %v", l)
	}
}

// A turn started from one channel must not fold in a steer arriving from
// another — the running turn delivers through its own channel, so a
// cross-channel steer's answer would never reach its sender (shared
// sessions make both channels land on the same Session).
func TestPushSteerRejectsCrossChannelOrigin(t *testing.T) {
	s := &Session{}
	s.BeginTurn()
	s.SetTurnOrigin("wechat\x00wx_bot")

	if s.PushSteerIfActive(um("from web"), "shared\x00") {
		t.Fatal("steer from a different origin must be rejected")
	}
	if got := s.DrainSteer(); got != nil {
		t.Fatalf("rejected steer must not buffer anything, got %v", got)
	}
	if !s.PushSteerIfActive(um("from wechat"), "wechat\x00wx_bot") {
		t.Fatal("steer from the same origin should be accepted")
	}
	s.EndTurn()
}

// A turn that never claims an origin (regex hooks, failure replays)
// accepts no steers, and a stale origin must not survive into the next
// turn — the safe default is "queue it as a fresh turn".
func TestBeginTurnClearsStaleOrigin(t *testing.T) {
	s := &Session{}
	s.BeginTurn()
	s.SetTurnOrigin("wechat\x00wx_bot")
	s.EndTurn()

	s.BeginTurn() // no SetTurnOrigin this time
	if s.PushSteerIfActive(um("stale"), "wechat\x00wx_bot") {
		t.Fatal("origin from a previous turn must not linger")
	}
	s.SetTurnOrigin("web\x00")
	if !s.PushSteerIfActive(um("fresh"), "web\x00") {
		t.Fatal("newly set origin should accept its own steers")
	}
	s.EndTurn()
}

// Concurrent producers vs. a drain loop: every accepted message is
// delivered exactly once (no loss, no duplication) under -race.
func TestConcurrentPushDrainNoLossNoDup(t *testing.T) {
	s := &Session{}
	s.BeginTurn()

	const producers = 8
	const perProducer = 200

	var got int64
	var wg sync.WaitGroup
	for p := 0; p < producers; p++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perProducer; i++ {
				s.PushSteerIfActive(provider.Message{Role: "user", Content: "m"}, "")
			}
		}()
	}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			atomic.AddInt64(&got, int64(len(s.DrainSteer())))
			select {
			case <-stop:
				// Final sweep after producers are guaranteed done.
				atomic.AddInt64(&got, int64(len(s.DrainSteer())))
				return
			default:
			}
		}
	}()

	wg.Wait()
	close(stop)
	<-done
	got += int64(len(s.EndTurn())) // sweep the post-last-drain window

	if got != producers*perProducer {
		t.Fatalf("message count mismatch: got %d want %d", got, producers*perProducer)
	}
}
