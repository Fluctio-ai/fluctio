package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/provider"
)

// The dedup gate sits between verify and applyMemoryUpdates, so these
// tests drive AutoPersistMemory end to end with a stub that echoes the
// extract proposal through the audit (proposal survives, dedup decides).

// TestAutoPersistDropsCrossFileDuplicate: USER.md already holds the fact
// (differing only in trailing punctuation), so the memory_facts proposal
// must not be written to MEMORY.md.
func TestAutoPersistDropsCrossFileDuplicate(t *testing.T) {
	mem := NewMemory(t.TempDir())
	if err := mem.SaveUserFile("- 偏好中文回复。\n", "seed"); err != nil {
		t.Fatalf("seed USER.md: %v", err)
	}
	proposal := `{"memory_facts": ["偏好中文回复"], "user_notes": [], "memory_updates": [], "user_updates": []}`
	prov := &persistStubProvider{resps: []string{proposal, proposal}}

	AutoPersistMemory(context.Background(), mem, prov, "stub", []provider.Message{
		{Role: "user", Content: "请用中文回复我"},
	})

	if got := mem.LoadMemory(); strings.Contains(got, "偏好中文回复") {
		t.Fatalf("cross-file duplicate must not be written to MEMORY.md: %q", got)
	}
}

// TestAutoPersistDropsInFileDuplicate: MEMORY.md already holds the entry,
// the proposal differs only in case/punctuation, so nothing is appended.
func TestAutoPersistDropsInFileDuplicate(t *testing.T) {
	mem := NewMemory(t.TempDir())
	seed := "- User works at Acme.\n"
	if err := mem.SaveMemory(seed); err != nil {
		t.Fatalf("seed MEMORY.md: %v", err)
	}
	proposal := `{"memory_facts": ["user works at acme"], "user_notes": [], "memory_updates": [], "user_updates": []}`
	prov := &persistStubProvider{resps: []string{proposal, proposal}}

	AutoPersistMemory(context.Background(), mem, prov, "stub", []provider.Message{
		{Role: "user", Content: "I work at Acme"},
	})

	if got := mem.LoadMemory(); got != seed {
		t.Fatalf("in-file duplicate must not append: got %q want %q", got, seed)
	}
}

// TestAutoPersistDropsBatchDuplicate: two identical proposals in one batch
// collapse to a single write (the second is caught against the kept item).
func TestAutoPersistDropsBatchDuplicate(t *testing.T) {
	mem := NewMemory(t.TempDir())
	proposal := `{"memory_facts": ["New fact one", "New fact one"], "user_notes": [], "memory_updates": [], "user_updates": []}`
	prov := &persistStubProvider{resps: []string{proposal, proposal}}

	AutoPersistMemory(context.Background(), mem, prov, "stub", []provider.Message{
		{Role: "user", Content: "note a new fact"},
	})

	got := mem.LoadMemory()
	if n := strings.Count(got, "New fact one"); n != 1 {
		t.Fatalf("batch duplicate must collapse to one write, got %d: %q", n, got)
	}
}

// TestAutoPersistKeepsUnderRatioContainment: a short profile phrase
// contained inside a longer progress fact (< 60% of its length) is not a
// duplicate — the fact is kept.
func TestAutoPersistKeepsUnderRatioContainment(t *testing.T) {
	mem := NewMemory(t.TempDir())
	if err := mem.SaveUserFile("- 喜欢简洁的回复\n", "seed"); err != nil {
		t.Fatalf("seed USER.md: %v", err)
	}
	proposal := `{"memory_facts": ["用户喜欢简洁的回复,今天完成了笔记整理"], "user_notes": [], "memory_updates": [], "user_updates": []}`
	prov := &persistStubProvider{resps: []string{proposal, proposal}}

	AutoPersistMemory(context.Background(), mem, prov, "stub", []provider.Message{
		{Role: "user", Content: "今天整理了笔记"},
	})

	if got := mem.LoadMemory(); !strings.Contains(got, "用户喜欢简洁的回复") {
		t.Fatalf("short profile phrase inside a longer fact must be kept: %q", got)
	}
}

// TestAutoPersistKeepsPunctuationOnlyDifference: symbols inside a line are
// part of the fact — "C" is not a duplicate of "C++", so it is written.
func TestAutoPersistKeepsPunctuationOnlyDifference(t *testing.T) {
	mem := NewMemory(t.TempDir())
	if err := mem.SaveUserFile("- User codes in C++\n", "seed"); err != nil {
		t.Fatalf("seed USER.md: %v", err)
	}
	proposal := `{"memory_facts": [], "user_notes": ["User codes in C"], "memory_updates": [], "user_updates": []}`
	prov := &persistStubProvider{resps: []string{proposal, proposal}}

	AutoPersistMemory(context.Background(), mem, prov, "stub", []provider.Message{
		{Role: "user", Content: "I also write C."},
	})

	if got := mem.LoadUserFile(); !strings.Contains(got, "User codes in C\n") {
		t.Fatalf("a fact that differs only by symbols must be kept: %q", got)
	}
}

// TestAutoPersistSameItemInBothArraysLandsInUserFile: one item proposed as
// both a fact and a note is written once, to USER.md.
func TestAutoPersistSameItemInBothArraysLandsInUserFile(t *testing.T) {
	mem := NewMemory(t.TempDir())
	item := "User prefers concise replies"
	proposal := `{"memory_facts": ["` + item + `"], "user_notes": ["` + item + `"], "memory_updates": [], "user_updates": []}`
	prov := &persistStubProvider{resps: []string{proposal, proposal}}

	AutoPersistMemory(context.Background(), mem, prov, "stub", []provider.Message{
		{Role: "user", Content: "keep replies short please"},
	})

	if got := mem.LoadUserFile(); strings.Count(got, item) != 1 {
		t.Fatalf("the shared item must land in USER.md exactly once: %q", got)
	}
	if got := mem.LoadMemory(); strings.Contains(got, item) {
		t.Fatalf("the shared item must not also land in MEMORY.md: %q", got)
	}
}

// TestAutoPersistKeepsRewordedNoOverlap: a paraphrase with no literal
// overlap is outside this gate's reach (the extract prompt handles those)
// and must be kept.
func TestAutoPersistKeepsRewordedNoOverlap(t *testing.T) {
	mem := NewMemory(t.TempDir())
	if err := mem.SaveUserFile("- 喜欢简洁的回复\n", "seed"); err != nil {
		t.Fatalf("seed USER.md: %v", err)
	}
	proposal := `{"memory_facts": ["用户偏好简短的答复"], "user_notes": [], "memory_updates": [], "user_updates": []}`
	prov := &persistStubProvider{resps: []string{proposal, proposal}}

	AutoPersistMemory(context.Background(), mem, prov, "stub", []provider.Message{
		{Role: "user", Content: "答复请简短"},
	})

	if got := mem.LoadMemory(); !strings.Contains(got, "用户偏好简短的答复") {
		t.Fatalf("reworded (non-literal) fact must be kept: %q", got)
	}
}
