package agent

import (
	"strconv"
	"strings"
	"testing"
)

// The guard trips when the last 256 units of a channel collapse to a handful
// of distinct lines/sentences — the "Now. Writing. Go. Let me write." stall.
func TestLoopGuardTripsOnRepeatedSentences(t *testing.T) {
	var g LLMReplyLoopGuard
	var trip *LLMReplyLoopTrip
	for i := 0; i < 300 && trip == nil; i++ {
		trip = g.FeedText("now. ")
	}
	if trip == nil {
		t.Fatal("repeated sentences did not trip the guard")
	}
	if trip.RunOn || trip.Reasoning {
		t.Errorf("unexpected trip shape: %+v", trip)
	}
	if trip.Window != loopWindow {
		t.Errorf("window = %d, want %d", trip.Window, loopWindow)
	}
	if len(trip.Units) == 0 || len(trip.Units) > loopDistinct {
		t.Errorf("units = %d, want 1..%d", len(trip.Units), loopDistinct)
	}
}

// CJK sentences break on 。 without a following space.
func TestLoopGuardTripsOnCJKSentences(t *testing.T) {
	var g LLMReplyLoopGuard
	var trip *LLMReplyLoopTrip
	for i := 0; i < 300 && trip == nil; i++ {
		trip = g.FeedText("我来进行修改。")
	}
	if trip == nil {
		t.Fatal("repeated CJK sentences did not trip the guard")
	}
}

// Case and trailing-stop differences are the same unit: "Now." "NOW" "now!"
// are one distinct unit, so alternating case still trips.
func TestLoopGuardUnitKeyIgnoresCaseAndStop(t *testing.T) {
	var g LLMReplyLoopGuard
	var trip *LLMReplyLoopTrip
	alternating := []string{"Now. ", "NOW ", "now! ", "Now. "}
	for i := 0; i < 400 && trip == nil; i++ {
		trip = g.FeedText(alternating[i%len(alternating)])
	}
	if trip == nil {
		t.Fatal("case-alternating repetition did not trip the guard")
	}
}

// Code, tables, hex dumps and list numbers have no word in a unit, so they
// are not counted at all — repetitive-but-legitimate output must not trip.
func TestLoopGuardIgnoresWordlessUnits(t *testing.T) {
	var g LLMReplyLoopGuard
	for i := 0; i < 2000; i++ {
		if trip := g.FeedText("} { "); trip != nil {
			t.Fatalf("brace chatter tripped the guard: %+v", trip)
		}
	}
	var g2 LLMReplyLoopGuard
	for i := 0; i < 2000; i++ {
		line := strings.Repeat(" ", 0) + strconv.Itoa(i+1) + ". 0x" + strconv.Itoa(i*7919) + "\n"
		if trip := g2.FeedText(line); trip != nil {
			t.Fatalf("numbered log lines tripped the guard: %+v", trip)
		}
	}
}

// Ordinary prose with varied sentences never trips, even when long.
func TestLoopGuardIgnoresVariedProse(t *testing.T) {
	var g LLMReplyLoopGuard
	for i := 0; i < 400; i++ {
		line := "Step " + strconv.Itoa(i) + " writes the handler for route " + strconv.Itoa(i*13) + " and runs the test suite.\n"
		if trip := g.FeedText(line); trip != nil {
			t.Fatalf("varied prose tripped the guard: %+v", trip)
		}
	}
}

// A break-less stall ("mcp mcp mcp …") is read as a run-on loop: units of
// unitMost runes that are the same few words over and over, runOnUnits in a row.
func TestLoopGuardTripsOnRunOnWords(t *testing.T) {
	var g LLMReplyLoopGuard
	trip := g.FeedText(strings.Repeat("mcp", 5000))
	if trip == nil {
		t.Fatal("run-on word loop did not trip the guard")
	}
	if !trip.RunOn {
		t.Errorf("expected RunOn trip: %+v", trip)
	}
	if trip.Reasoning {
		t.Errorf("text channel trip must not flag Reasoning: %+v", trip)
	}
}

// Emoji count as words: an emoji-stuck stream is a loop like any other.
func TestLoopGuardTripsOnEmojiRunOn(t *testing.T) {
	var g LLMReplyLoopGuard
	trip := g.FeedText(strings.Repeat("\U0001F92F", 13000)) // 🤯
	if trip == nil {
		t.Fatal("emoji run-on did not trip the guard")
	}
}

// Marks alone (">>>>>…") are a loop only when one short piece repeats
// exactly — a run of a few marks can be a real answer (Morse, Brainfuck).
func TestLoopGuardMarks(t *testing.T) {
	var g LLMReplyLoopGuard
	if trip := g.FeedText(strings.Repeat(">", 13000)); trip == nil {
		t.Fatal("exact mark repetition did not trip the guard")
	}
	// Varied marks with a period longer than the exact-repeat probe window:
	// pseudo-Morse, a legitimate shape.
	var g2 LLMReplyLoopGuard
	unit := strings.Repeat(".- ", 12) + strings.Repeat("-... ", 11) + "--... "
	for i := 0; i < 40; i++ {
		if trip := g2.FeedText(unit); trip != nil {
			t.Fatalf("varied mark stream tripped the guard: %+v", trip)
		}
	}
}

// The reasoning channel has its own window; its trips flag Reasoning and
// leave the text channel untouched, so a silent retry loses nothing.
func TestLoopGuardReasoningChannel(t *testing.T) {
	var g LLMReplyLoopGuard
	var trip *LLMReplyLoopTrip
	for i := 0; i < 300 && trip == nil; i++ {
		trip = g.FeedReasoning("Writing. ")
	}
	if trip == nil {
		t.Fatal("reasoning loop did not trip")
	}
	if !trip.Reasoning {
		t.Errorf("Reasoning flag not set: %+v", trip)
	}
	// The text channel is independent: varied prose after the reasoning
	// trip must not inherit the verdict.
	for i := 0; i < 50; i++ {
		if trip := g.FeedText("Step " + strconv.Itoa(i) + " writes the handler for route " + strconv.Itoa(i*13) + ".\n"); trip != nil {
			t.Fatalf("text channel tripped on varied prose: %+v", trip)
		}
	}
}

// Window eviction: 400 distinct units push the distinct count far past the
// threshold; 256 identical units afterwards must evict them all and trip.
// A broken ring buffer (counts drift upward) would never trip here.
func TestLoopGuardRingEviction(t *testing.T) {
	var g LLMReplyLoopGuard
	for i := 0; i < 400; i++ {
		if trip := g.FeedText("distinct sentence number " + strconv.Itoa(i) + ". "); trip != nil {
			t.Fatalf("varied history tripped the guard early: %+v", trip)
		}
	}
	var trip *LLMReplyLoopTrip
	for i := 0; i < 300 && trip == nil; i++ {
		trip = g.FeedText("x. ")
	}
	if trip == nil {
		t.Fatal("post-eviction repetition did not trip the guard")
	}
}
