package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/fluctio-ai/fluctio/internal/provider"
)

const emptyExtraction = `{"memory_facts": [], "user_notes": [], "memory_updates": [], "user_updates": []}`

// TestTailEntries pins the helper that re-surfaces the bullet entries the
// extract's 4000-byte head window hides: it keeps only bullet lines whose
// line-end offset is past afterOffset, walks from the bottom, and respects
// the byte budget.
func TestTailEntries(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		if got := tailEntries("", 0, 1000); got != "" {
			t.Fatalf("empty input returned %q", got)
		}
	})

	t.Run("takes bullets and skips headers", func(t *testing.T) {
		text := "## Notes\nnot a bullet\n- first entry\n## More\n- last entry\n"
		got := tailEntries(text, 0, 1000)
		if want := "- first entry\n- last entry"; got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	})

	t.Run("afterOffset filters and keeps straddling entries", func(t *testing.T) {
		head := "- entry before the cut\n"
		straddling := "- entry that straddles the cut point\n"
		// Cut the head window mid-way through the straddling entry: its
		// line-end offset is past afterOffset, so it must still appear.
		after := len(head) + 6
		got := tailEntries(head+straddling, after, 1000)
		if strings.Contains(got, "before the cut") {
			t.Fatalf("entry fully before the offset must not appear: %q", got)
		}
		if !strings.Contains(got, "straddles") {
			t.Fatalf("straddling entry must appear: %q", got)
		}
	})

	t.Run("byte budget", func(t *testing.T) {
		text := "- first entry\n- second entry\n- third entry\n"
		got := tailEntries(text, 0, 30)
		if len(got) > 30 {
			t.Fatalf("budget exceeded: %d bytes %q", len(got), got)
		}
		if !strings.Contains(got, "third entry") {
			t.Fatalf("trailing entry must appear: %q", got)
		}
	})

	t.Run("overlong entry truncated to valid UTF-8", func(t *testing.T) {
		long := "- " + strings.Repeat("你好", 500)
		got := tailEntries(long, 0, 100)
		if len(got) > 100 {
			t.Fatalf("overlong entry not truncated: %d bytes", len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("truncated entry is not valid UTF-8: %q", got)
		}
		if !strings.HasPrefix(got, "- 你") {
			t.Fatalf("truncated entry must keep its bullet prefix: %q", got)
		}
	})
}

// TestAutoPersistPromptMemoryTail pins the extract-prompt tail block: it
// appears only when MEMORY.md exceeds the 4000-byte window, and it carries
// the file's last entry (what auto-persist itself just appended).
func TestAutoPersistPromptMemoryTail(t *testing.T) {
	mem := NewMemory(t.TempDir())
	if err := mem.SaveMemory("## Notes\n- a short memory\n"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	prov := &persistStubProvider{resp: emptyExtraction}
	AutoPersistMemory(context.Background(), mem, prov, "stub", []provider.Message{
		{Role: "user", Content: "hi"},
	})
	if prov.calls != 1 {
		t.Fatalf("calls=%d want 1", prov.calls)
	}
	if strings.Contains(prov.bodies[0], "Latest entries already stored") {
		t.Fatalf("prompt must omit the tail block when MEMORY.md fits the window")
	}

	big := "## Notes\n- " + strings.Repeat("x", 5000) + "\n- final entry 最后一条\n"
	mem2 := NewMemory(t.TempDir())
	if err := mem2.SaveMemory(big); err != nil {
		t.Fatalf("seed big: %v", err)
	}
	prov2 := &persistStubProvider{resp: emptyExtraction}
	AutoPersistMemory(context.Background(), mem2, prov2, "stub", []provider.Message{
		{Role: "user", Content: "hi"},
	})
	if prov2.calls != 1 {
		t.Fatalf("calls=%d want 1", prov2.calls)
	}
	prompt := prov2.bodies[0]
	if !strings.Contains(prompt, "Latest entries already stored") {
		t.Fatalf("prompt must include the tail block when MEMORY.md exceeds the window")
	}
	if !strings.Contains(prompt, "final entry 最后一条") {
		t.Fatalf("prompt must include the last entry: %q", prompt)
	}
}

// TestLoadMemoryArchiveViaStore: with a store configured the archive comes
// from the MEMORY.archive.md row, and a missing row reads as empty.
func TestLoadMemoryArchiveViaStore(t *testing.T) {
	store := newFakeMemoryStore()
	mem := NewMemoryWithStoreForUser(t.TempDir(), store, ownerUID, testAgentID)
	if got := mem.LoadMemoryArchive(); got != "" {
		t.Fatalf("missing archive must read as empty, got %q", got)
	}
	want := "## Archived 2026-11-07 15:48:09\n- pruned entry\n"
	store.put(testAgentID, ownerUID, "MEMORY.archive.md", want)
	if got := mem.LoadMemoryArchive(); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

// TestAutoPersistPromptNoTailBlockWithoutEntries: a file longer than the
// window whose remainder holds no bullet gets no empty tail list.
func TestAutoPersistPromptNoTailBlockWithoutEntries(t *testing.T) {
	mem := NewMemory(t.TempDir())
	big := "- " + strings.Repeat("x", 3900) + "\n" + strings.Repeat("plain paragraph line\n", 20)
	if err := mem.SaveMemory(big); err != nil {
		t.Fatalf("seed big: %v", err)
	}
	prov := &persistStubProvider{resp: emptyExtraction}
	AutoPersistMemory(context.Background(), mem, prov, "stub", []provider.Message{
		{Role: "user", Content: "hi"},
	})

	if strings.Contains(prov.bodies[0], "Latest entries already stored") {
		t.Fatalf("prompt must omit the tail block when no entry lies beyond the window")
	}
}

// TestAutoPersistPromptArchiveTail pins the archive negative list: it
// appears only when MEMORY.archive.md has bullet entries, and it carries
// the archive's last entry.
func TestAutoPersistPromptArchiveTail(t *testing.T) {
	mem := NewMemory(t.TempDir())
	if err := mem.SaveMemory("## Notes\n- a short memory\n"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	prov := &persistStubProvider{resp: emptyExtraction}
	AutoPersistMemory(context.Background(), mem, prov, "stub", []provider.Message{
		{Role: "user", Content: "hi"},
	})
	if prov.calls != 1 {
		t.Fatalf("calls=%d want 1", prov.calls)
	}
	if strings.Contains(prov.bodies[0], "Recently pruned by consolidation") {
		t.Fatalf("prompt must omit the archive block when there is no archive")
	}

	dir := t.TempDir()
	mem2 := NewMemory(dir)
	if err := mem2.SaveMemory("## Notes\n- a short memory\n"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "MEMORY.archive.md"),
		[]byte("## Old\n- pruned entry 已剪\n- another pruned 也剪\n"), 0o644); err != nil {
		t.Fatalf("seed archive: %v", err)
	}
	prov2 := &persistStubProvider{resp: emptyExtraction}
	AutoPersistMemory(context.Background(), mem2, prov2, "stub", []provider.Message{
		{Role: "user", Content: "hi"},
	})
	if prov2.calls != 1 {
		t.Fatalf("calls=%d want 1", prov2.calls)
	}
	prompt := prov2.bodies[0]
	if !strings.Contains(prompt, "Recently pruned by consolidation") {
		t.Fatalf("prompt must include the archive block when the archive is non-empty")
	}
	if !strings.Contains(prompt, "another pruned 也剪") {
		t.Fatalf("prompt must include the archive's last entry: %q", prompt)
	}
}
