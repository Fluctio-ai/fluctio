package store

import (
	"context"
	"testing"
)

// CompareAndSwapAgentFile closes the read-compare-write window: a save
// must only land when the file still matches what the caller read.
func TestCompareAndSwapAgentFile(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	defer db.Close()

	if err := db.SaveAgentFile(ctx, "agt_cas", "MEMORY.md", []byte("v1")); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Stale expectation → no swap.
	swapped, err := db.CompareAndSwapAgentFile(ctx, "agt_cas", "MEMORY.md", []byte("stale"), []byte("v2"))
	if err != nil {
		t.Fatalf("cas stale: %v", err)
	}
	if swapped {
		t.Fatal("CAS swapped on stale expectation")
	}
	got, _ := db.GetAgentFile(ctx, "agt_cas", "MEMORY.md")
	if string(got) != "v1" {
		t.Fatalf("content changed on failed CAS: %q", got)
	}

	// Matching expectation → swap.
	swapped, err = db.CompareAndSwapAgentFile(ctx, "agt_cas", "MEMORY.md", []byte("v1"), []byte("v2"))
	if err != nil || !swapped {
		t.Fatalf("cas match: swapped=%v err=%v", swapped, err)
	}
	got, _ = db.GetAgentFile(ctx, "agt_cas", "MEMORY.md")
	if string(got) != "v2" {
		t.Fatalf("content after swap: %q", got)
	}

	// Missing file (no prior save) with nil/empty expectation → swap.
	swapped, err = db.CompareAndSwapAgentFile(ctx, "agt_cas", "new.md", nil, []byte("first"))
	if err != nil || !swapped {
		t.Fatalf("cas on missing file: swapped=%v err=%v", swapped, err)
	}
}
