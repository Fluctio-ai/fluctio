package agent

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fluctio-ai/fluctio/internal/config"
)

// twoLineEntry returns a numbered entry — a bullet plus an indented
// continuation line — so a cut that splits an entry is detectable.
func twoLineEntry(i int) string {
	return fmt.Sprintf("- 条目编号 %03d 主体内容\n  - 条目编号 %03d 主体内容 的续行\n", i, i)
}

// largeCuratedMemory builds a MEMORY.md far over the injection budget: one
// long curated section of numbered two-line entries followed by a short
// final section. There is no machine section to drop, so the head/tail
// elision is what gets exercised.
func largeCuratedMemory() string {
	var b strings.Builder
	b.WriteString("## Preferences\n- 用户喜欢简洁的回复。\n\n")
	for i := 0; i < 400; i++ {
		b.WriteString(twoLineEntry(i))
	}
	b.WriteString("## Last\n- 最后一条记忆。\n")
	return b.String()
}

// largeMemoryWithMachineSections builds a MEMORY.md over budget whose first
// "## Auto-persisted:" section is big enough that dropping it alone fits
// the rest under budget, so the later machine section must survive.
func largeMemoryWithMachineSections() string {
	var b strings.Builder
	b.WriteString("## Preferences\n- 用户喜欢简洁的回复。\n\n")
	b.WriteString("## Auto-persisted: 2026-01-01 15:04\n")
	for i := 0; i < 500; i++ {
		b.WriteString("- 机器条目甲甲甲甲甲甲甲甲\n")
	}
	b.WriteString("\n## Projects\n- 正在做产品。\n\n")
	b.WriteString("## Auto-persisted: 2026-01-02 15:04\n- 机器条目乙。\n")
	return b.String()
}

// assertEntriesWhole fails if any kept bullet lost its continuation line.
func assertEntriesWhole(t *testing.T, got string) {
	t.Helper()
	lines := strings.Split(got, "\n")
	for i, l := range lines {
		if !strings.HasPrefix(l, "- 条目编号 ") {
			continue
		}
		if i+1 >= len(lines) || lines[i+1] != "  "+l+" 的续行" {
			t.Fatalf("entry split at cut point: %q", l)
		}
	}
}

// TestCapMemoryInjectionUnderBudget: a file within the budget is returned
// byte-for-byte unchanged.
func TestCapMemoryInjectionUnderBudget(t *testing.T) {
	mem := "## Preferences\n- 用户喜欢简洁的回复。\n"
	if got := capMemoryInjection(mem); got != mem {
		t.Fatalf("under-budget memory must be returned byte-for-byte:\ngot:  %q\nwant: %q", got, mem)
	}
}

// TestCapMemoryInjectionDropsMachineSections: oversized memory drops the
// earliest machine section first (and only as many as needed), leaves
// curated sections byte-for-byte intact, keeps the later machine section,
// appends the marker, and stays under budget.
func TestCapMemoryInjectionDropsMachineSections(t *testing.T) {
	mem := largeMemoryWithMachineSections()
	if len(mem) <= memoryInjectMaxBytes {
		t.Fatalf("fixture too small: %d", len(mem))
	}

	got := capMemoryInjection(mem)

	if len(got) > memoryInjectMaxBytes {
		t.Fatalf("capped output over budget: %d > %d", len(got), memoryInjectMaxBytes)
	}
	if !strings.HasSuffix(got, memoryInjectMarker) {
		t.Fatalf("capped output missing marker")
	}
	if strings.Contains(got, "## Auto-persisted: 2026-01-01 15:04") {
		t.Fatalf("earliest machine section must be dropped")
	}
	if !strings.Contains(got, "## Preferences\n- 用户喜欢简洁的回复。") {
		t.Fatalf("first curated section must be byte-for-byte intact")
	}
	if !strings.Contains(got, "## Projects\n- 正在做产品。") {
		t.Fatalf("later curated section must be byte-for-byte intact")
	}
	if !strings.Contains(got, "## Auto-persisted: 2026-01-02 15:04\n- 机器条目乙。") {
		t.Fatalf("later machine section must be retained")
	}
}

// TestCapMemoryInjectionAllCurated: with no machine section to drop, the
// cap keeps the head and as much of the tail as fits, omits the middle
// behind the marker, stays under budget, and never splits an entry.
func TestCapMemoryInjectionAllCurated(t *testing.T) {
	mem := largeCuratedMemory()
	if len(mem) <= memoryInjectMaxBytes {
		t.Fatalf("fixture too small: %d", len(mem))
	}

	got := capMemoryInjection(mem)

	if len(got) > memoryInjectMaxBytes {
		t.Fatalf("capped output over budget: %d > %d", len(got), memoryInjectMaxBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("capped output is not valid UTF-8")
	}
	if !strings.HasPrefix(got, "## Preferences\n- 用户喜欢简洁的回复。\n") {
		t.Fatalf("capped output must keep the original head")
	}
	if !strings.HasSuffix(got, "## Last\n- 最后一条记忆。\n") {
		t.Fatalf("capped output must keep the final entry (the newest), not hide it behind a tail cut")
	}
	// Head 40% + tail ~60%: nearly the whole budget is retained even
	// though the entries live in ONE long section (no section header to
	// start the tail at).
	if len(got) < memoryInjectMaxBytes*9/10 {
		t.Fatalf("capped output retains too little: %d of %d", len(got), memoryInjectMaxBytes)
	}
	for _, want := range []string{twoLineEntry(0), twoLineEntry(399)} {
		if !strings.Contains(got, want) {
			t.Fatalf("head/tail entry must survive:\n%s", want)
		}
	}
	if strings.Contains(got, twoLineEntry(200)) {
		t.Fatalf("middle entry must be omitted")
	}
	assertEntriesWhole(t, got)
}

// TestCapMemoryInjectionUnclosedFenceKeepsMachineSections: a fence left
// open makes the layout untrustworthy, so no section is dropped as
// machine-written; the file is only elided head/tail.
func TestCapMemoryInjectionUnclosedFenceKeepsMachineSections(t *testing.T) {
	got := capMemoryInjection("```\n" + largeMemoryWithMachineSections())

	if len(got) > memoryInjectMaxBytes {
		t.Fatalf("capped output over budget: %d > %d", len(got), memoryInjectMaxBytes)
	}
	if !strings.Contains(got, memoryInjectMarker) {
		t.Fatalf("capped output missing marker")
	}
	if !strings.Contains(got, "## Auto-persisted: 2026-01-01 15:04\n- 机器条目甲") {
		t.Fatalf("machine sections must not be dropped first on an untrustworthy layout:\n…%s", got[:min(400, len(got))])
	}
}

// TestCapMemoryInjectionNoOrphanHeader: when the head cut lands right
// before a section's first entry, that section's header is not left
// stranded at the end of the head looking empty. The entry sizes put the
// 40% head limit exactly between the first and second entry of "## Orphan".
func TestCapMemoryInjectionNoOrphanHeader(t *testing.T) {
	entry := func(sec string, i int) string {
		return fmt.Sprintf("- %s%04d %s\n", sec, i, strings.Repeat("x", 52))
	}
	var b strings.Builder
	b.WriteString("## A\n")
	for i := 0; i < 106; i++ {
		b.WriteString(entry("e", i))
	}
	b.WriteString("\n## Orphan\n")
	for i := 0; i < 300; i++ {
		b.WriteString(entry("o", i))
	}
	mem := b.String()

	got := capMemoryInjection(mem)
	head, tail, _ := strings.Cut(got, memoryInjectMarker)

	if len(got) > memoryInjectMaxBytes {
		t.Fatalf("capped output over budget: %d > %d", len(got), memoryInjectMaxBytes)
	}
	if !strings.HasPrefix(head, "## A\n") || !strings.Contains(head, entry("e", 105)) {
		t.Fatalf("head must keep the whole first section:\n…%s", head[max(0, len(head)-200):])
	}
	if strings.Contains(head, "## Orphan") {
		t.Fatalf("header of a section whose entries were cut must not be stranded:\n…%s", head[max(0, len(head)-200):])
	}
	if !strings.HasSuffix(tail, entry("o", 299)) {
		t.Fatalf("tail must run to the end of the file")
	}
}

// TestAgentPromptCapsMemory: agent mode injects a capped MEMORY.md — the
// omission marker appears, the middle is dropped, the newest entry stays.
func TestAgentPromptCapsMemory(t *testing.T) {
	store := newFakeMemoryStore()
	store.put(testAgentID, chatterUID, "MEMORY.md", largeCuratedMemory())
	mem := NewMemoryWithStoreForUser("", store, ownerUID, testAgentID)
	cb := NewContextBuilder("", mem, "")
	cb.store = store
	cb.agentID = testAgentID
	cb.userID = ownerUID
	// promptMode left empty → defaults to agent mode.

	prompt := cb.BuildSystemPromptAs(chatterUID, mem.WithUserID(chatterUID), time.Now())

	mustContain(t, prompt, memoryInjectMarker)
	mustNotContain(t, prompt, twoLineEntry(200))
	mustContain(t, prompt, "最后一条记忆。")
}

// TestNonAgentPromptDoesNotCapMemory: chatbot and customize modes have no
// read_file escape hatch, so the same oversized MEMORY.md is injected in
// full and the over-budget condition is logged as a warning instead.
func TestNonAgentPromptDoesNotCapMemory(t *testing.T) {
	for _, mode := range []string{config.PromptModeChatbot, config.PromptModeCustomize} {
		t.Run(mode, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			store := newFakeMemoryStore()
			store.put(testAgentID, chatterUID, "MEMORY.md", largeCuratedMemory())
			cb := newChatbotBuilder(store)
			cb.SetPromptMode(mode)
			chatterMem := cb.memory.WithUserID(chatterUID)

			prompt := cb.BuildSystemPromptAs(chatterUID, chatterMem, time.Now())

			mustNotContain(t, prompt, memoryInjectMarker)
			mustContain(t, prompt, twoLineEntry(200))
			if !strings.Contains(logs.String(), "MEMORY.md exceeds injection budget") || !strings.Contains(logs.String(), "mode="+mode) {
				t.Fatalf("missing over-budget warning for %s:\n%s", mode, logs.String())
			}
		})
	}
}

// TestCapMemoryInjectionLogsCapping: capping an oversized file emits the
// structured observability line with before/after sizes and drop count.
func TestCapMemoryInjectionLogsCapping(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	capMemoryInjection(largeMemoryWithMachineSections())

	got := logs.String()
	for _, want := range []string{"msg=\"memory injection capped\"", "before=", "after=", "dropped_sections=1"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in cap log:\n%s", want, got)
		}
	}
}
