package setup

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func newTestAsyncRegistry() *asyncTaskRegistry {
	return &asyncTaskRegistry{tasks: make(map[string]*asyncTask)}
}

func TestAsyncRegistryStartFinishAndReuse(t *testing.T) {
	r := newTestAsyncRegistry()
	if s := r.snapshot("k"); s.Status != "idle" {
		t.Fatalf("unknown key status = %q, want idle", s.Status)
	}
	if !r.start("k") {
		t.Fatal("first start should succeed")
	}
	if r.start("k") {
		t.Fatal("second start while running should be rejected")
	}
	if s := r.snapshot("k"); s.Status != "running" {
		t.Fatalf("status = %q, want running", s.Status)
	}
	r.finish("k", map[string]any{"processed": 3}, nil)
	s := r.snapshot("k")
	if s.Status != "done" {
		t.Fatalf("status = %q, want done", s.Status)
	}
	if s.Result["processed"] != 3 {
		t.Fatalf("result = %v, want processed=3", s.Result)
	}
	// A finished task may be started again (regenerate / retry).
	if !r.start("k") {
		t.Fatal("restart after done should succeed")
	}
	r.finish("k", nil, errors.New("boom"))
	if s := r.snapshot("k"); s.Status != "failed" || s.Error != "boom" {
		t.Fatalf("failed snapshot = %+v", s)
	}
}

func TestAsyncRegistryLaunchRecoversPanic(t *testing.T) {
	r := newTestAsyncRegistry()
	if !r.launch(context.Background(), "p", time.Second, func(context.Context) (map[string]any, error) {
		panic("kaboom")
	}) {
		t.Fatal("launch failed")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		s := r.snapshot("p")
		if s.Status == "failed" {
			if !strings.Contains(s.Error, "kaboom") {
				t.Fatalf("panic error = %q, want mention of kaboom", s.Error)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("task stuck in %q after panic", s.Status)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
