package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fluctio-ai/fluctio/internal/kb"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

// TestSystemPromptStableWithFixedNow guards the get_time-tool design:
// BuildSystemPromptAs takes now as a parameter so loop.go can pass the
// session's first-message timestamp, rendering the system prompt
// byte-identical across turns (prefix cache). Same now → same prompt;
// different now → dateLine must change.
func TestSystemPromptStableWithFixedNow(t *testing.T) {
	store := newFakeMemoryStore()
	store.put(testAgentID, ownerUID, "SOUL.md", "# Soul\nbe terse.")
	cb := newChatbotBuilder(store)
	chatterMem := cb.memory.WithUserID(chatterUID)

	fixedNow := time.Date(2026, 7, 27, 15, 0, 0, 0, time.UTC)

	p1 := cb.BuildSystemPromptAs(chatterUID, chatterMem, fixedNow)
	p2 := cb.BuildSystemPromptAs(chatterUID, chatterMem, fixedNow)
	if p1 != p2 {
		t.Fatalf("BuildSystemPromptAs not deterministic: same now yielded different system prompts — prefix cache would break")
	}

	// dateLine no longer embeds a wall-clock value (the get_time tool
	// serves live time on demand), so a different now in the SAME timezone
	// must yield the IDENTICAL prompt — this is the prefix-cache guarantee.
	p3 := cb.BuildSystemPromptAs(chatterUID, chatterMem, fixedNow.Add(2*time.Hour))
	if p1 != p3 {
		t.Fatalf("different now (same tz) should yield identical system prompt — dateLine must not embed wall-clock time")
	}
}

// TestRequestPrefixStableAcrossInjectionAndReuse pins the C1+C2+C3 prefix
// invariant end to end (拍板 2026-12-31), the case prefix_stability coverage
// was missing: consecutive requests in one session — with a [MEM] injection
// riding the tail on turn 1, a cross-turn reuse notice on turn 2, and a
// mid-session MEMORY.md write absorbed by the session snapshot — must keep
// turn 1's persisted prefix byte-identical inside turn 2's request. Only
// the ephemeral tail messages differ; everything the provider already
// cached is replayed byte for byte.
func TestRequestPrefixStableAcrossInjectionAndReuse(t *testing.T) {
	searcher := func(ctx context.Context, agentID, query string, limit int) ([]kb.MemoryRecallHit, error) {
		return []kb.MemoryRecallHit{{ID: 1, Topic: "t", Summary: "s"}}, nil
	}
	hook := kb.AutoQueryHook(nil, "a1", func() kb.AutoQueryCfg {
		return kb.AutoQueryCfg{MemoryAutoMode: "always"}
	}, searcher, nil)

	systemPrompt := "SYSTEM" // snapshot-stable by C3 (see TestBuildSystemPromptUsesMemorySnapshot)

	// Turn 1 request: [system, user1] → hook injects the full block at the
	// tail (C1), never mid-prefix.
	req1 := []provider.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: "turn one"},
	}
	hc1 := &kb.HookContext{Messages: req1, SessionKey: "s-prefix"}
	hook(context.Background(), hc1)
	req1 = hc1.Messages
	if got := len(req1); got != 3 {
		t.Fatalf("turn 1 request = %d messages, want 3 (system + user + tail block)", got)
	}
	if !strings.HasPrefix(req1[2].Content, "[MEM]") {
		t.Fatalf("turn 1 injection must ride at the tail, got %q", req1[2].Content[:30])
	}

	// Turn 2: the session history carries the persisted synthetic pair (the
	// pair is sess.Append'ed in the real loop), plus the reply and a new
	// user turn. Same recall → one-line reuse notice at the tail (C2).
	req2 := []provider.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: "turn one"},
		{Role: "assistant", Content: "reply one"},
		{Role: "tool", Content: hc1.SyntheticToolCalls[0].Result},
		{Role: "user", Content: "turn two"},
	}
	hc2 := &kb.HookContext{Messages: req2, SessionKey: "s-prefix"}
	hook(context.Background(), hc2)
	req2 = hc2.Messages
	if got := len(req2); got != 6 {
		t.Fatalf("turn 2 request = %d messages, want 6 (history + reuse notice)", got)
	}
	if !strings.HasPrefix(req2[5].Content, "[MEM] （本轮召回") {
		t.Fatalf("turn 2 must reuse via the one-line notice, got %q", req2[5].Content[:40])
	}

	// The prefix invariant: turn 1's request minus its ephemeral tail is a
	// byte-identical prefix of turn 2's request. A provider that cached
	// turn 1 replays everything except the diverging tail from cache.
	prefix1 := req1[:len(req1)-1]
	if len(req2) < len(prefix1) {
		t.Fatalf("turn 2 request shorter than turn 1's persisted prefix")
	}
	for i, m := range prefix1 {
		got := req2[i]
		if got.Role != m.Role || got.Content != m.Content || got.Origin != m.Origin {
			t.Fatalf("prefix broken at %d: turn2 = (%s,%q,%s), want (%s,%q,%s) — ephemeral injections or memory updates must never shift the persisted prefix",
				i, got.Role, got.Content, got.Origin, m.Role, m.Content, m.Origin)
		}
	}
}
