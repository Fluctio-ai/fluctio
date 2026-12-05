package privacy

import (
	"testing"

	"github.com/fluctio-ai/fluctio/internal/provider"
)

// TestRestoreStreamReaderForwardsActivity: the restore wrapper only moves
// when a chunk passes through it, but the first-token watchdog needs to
// see the SOURCE stream's silent generation (thinking deltas) — otherwise a
// thinking model behind the wrapper looks stalled.
func TestRestoreStreamReaderForwardsActivity(t *testing.T) {
	// Buffered so both chunks fit: the wrapper republishes on an
	// unbuffered channel, so a third send before the drain would deadlock
	// against it.
	ch := make(chan provider.StreamChunk, 2)
	src := provider.NewStreamReader(ch)
	wrapped := RestoreStreamReader(src)
	if !wrapped.LastEvent().IsZero() {
		t.Fatalf("no event yet, but LastEvent = %v", wrapped.LastEvent())
	}

	src.Touch() // a reasoning delta: no chunk, source is generating
	if wrapped.LastEvent().IsZero() {
		t.Fatal("the wrapper hid the source stream's activity")
	}

	// Chunks still flow and get restored as before.
	ch <- provider.StreamChunk{Content: "hello "}
	ch <- provider.StreamChunk{Content: "world", Done: true}
	close(ch)
	var got string
	for {
		c, ok := wrapped.Next()
		if !ok {
			break
		}
		got += c.Content
	}
	if got != "hello world" {
		t.Errorf("content = %q; chunk passthrough changed", got)
	}
}
