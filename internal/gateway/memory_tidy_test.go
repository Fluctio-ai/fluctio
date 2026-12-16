package gateway

import (
	"context"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/provider"
	"github.com/fluctio-ai/fluctio/internal/store"
)

// tidyStubProvider fakes provider.Provider: Chat returns a canned body and
// records its call count and last prompt.
type tidyStubProvider struct {
	resp       string
	calls      int
	lastPrompt string
}

func (p *tidyStubProvider) Chat(ctx context.Context, messages []provider.Message, tools []provider.Tool, model string, maxTokens int, temperature float64) (*provider.Response, error) {
	p.calls++
	if len(messages) > 0 {
		p.lastPrompt = messages[len(messages)-1].Content
	}
	return &provider.Response{Content: p.resp}, nil
}

func (p *tidyStubProvider) ChatStream(ctx context.Context, messages []provider.Message, tools []provider.Tool, model string, maxTokens int, temperature float64) (*provider.StreamReader, error) {
	return nil, nil
}

func openTidyStore(t *testing.T) *store.DBStore {
	t.Helper()
	dbs, err := store.NewDBStore("sqlite", "file::memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := dbs.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { dbs.Close() })
	return dbs
}

func tidyFile(t *testing.T, dbs *store.DBStore, memory, resp string) string {
	t.Helper()
	ctx := context.Background()
	if err := dbs.SaveAgentFile(ctx, "agt_tidy", "MEMORY.md", []byte(memory)); err != nil {
		t.Fatalf("seed MEMORY.md: %v", err)
	}
	tidyMemoryWithProvider(ctx, dbs, "agt_tidy", &tidyStubProvider{resp: resp}, "stub", []byte(memory))
	got, err := dbs.GetAgentFile(ctx, "agt_tidy", "MEMORY.md")
	if err != nil {
		t.Fatalf("read MEMORY.md: %v", err)
	}
	return string(got)
}

// TestTidyAppliesReplaceAndRemove walks the happy path: a dated duplicate
// is merged via replace, a stale one-off entry is removed whole (no "- "
// husk), and both old texts land verbatim in MEMORY.archive.md.
func TestTidyAppliesReplaceAndRemove(t *testing.T) {
	dbs := openTidyStore(t)
	memory := `# Memory

## Preferences
- [2026-10-01] User uses Neovim with a Lua config

## Auto-persisted: 2026-01-01 15:04
- [2026-09-20] User uses Vim as their editor
- [2026-08-15] Installed tree-sitter plugin for the old Vim setup

## Facts
- User lives in Shanghai
`
	resp := `{"ops":[
	{"op":"replace","target":"[2026-09-20] User uses Vim as their editor","new":"[2026-10-01] User uses Neovim with a Lua config"},
	{"op":"remove","target":"Installed tree-sitter plugin for the old Vim setup"}
]}`
	got := tidyFile(t, dbs, memory, resp)

	if n := strings.Count(got, "Neovim with a Lua config"); n != 2 {
		t.Fatalf("Neovim count=%d want 2 (kept + merged-in):\n%s", n, got)
	}
	if strings.Contains(got, "2026-09-20") || strings.Contains(got, "tree-sitter") {
		t.Fatalf("stale entries must be gone:\n%s", got)
	}
	if strings.Contains(got, "- \n") || strings.Contains(got, "-\n") {
		t.Fatalf("remove left a bullet husk:\n%s", got)
	}
	if !strings.Contains(got, "## Facts\n- User lives in Shanghai") {
		t.Fatalf("untouched entries must survive verbatim:\n%s", got)
	}

	arch, err := dbs.GetAgentFile(context.Background(), "agt_tidy", memoryArchiveFile)
	if err != nil {
		t.Fatalf("archive missing: %v", err)
	}
	for _, want := range []string{
		"## Archived ",
		"- [2026-09-20] User uses Vim as their editor",
		"- Installed tree-sitter plugin for the old Vim setup",
	} {
		if !strings.Contains(string(arch), want) {
			t.Fatalf("archive missing %q:\n%s", want, arch)
		}
	}
}

// TestTidySkipsAmbiguousAndShortTargets: an ambiguous target (matches two
// entries), a too-short target, and an unknown op kind all get skipped —
// no ops apply, so the file and archive stay untouched.
func TestTidySkipsAmbiguousAndShortTargets(t *testing.T) {
	dbs := openTidyStore(t)
	memory := "## Auto-persisted: 2026-01-01 15:04\n- same fact repeated here\n- same fact repeated here\n- User lives in Shanghai\n"
	resp := `{"ops":[
	{"op":"remove","target":"same fact repeated here"},
	{"op":"remove","target":"Shanghai"},
	{"op":"append","target":"User lives in Shanghai and works on Go"}
]}`
	got := tidyFile(t, dbs, memory, resp)

	if got != memory {
		t.Fatalf("file must be unchanged:\ngot:  %q\nwant: %q", got, memory)
	}
	if _, err := dbs.GetAgentFile(context.Background(), "agt_tidy", memoryArchiveFile); err == nil {
		t.Fatalf("archive must not exist when no op applied")
	}
}

// TestTidyNoOpsIsNoop: an empty ops list is a normal success — the LLM is
// called (the file has an editable section) and nothing is written.
func TestTidyNoOpsIsNoop(t *testing.T) {
	dbs := openTidyStore(t)
	memory := "## Auto-persisted: 2026-01-01 15:04\n- User lives in Shanghai\n- User works on Go projects\n"
	ctx := context.Background()
	if err := dbs.SaveAgentFile(ctx, "agt_tidy", "MEMORY.md", []byte(memory)); err != nil {
		t.Fatalf("seed MEMORY.md: %v", err)
	}
	stub := &tidyStubProvider{resp: `{"ops":[]}`}
	tidyMemoryWithProvider(ctx, dbs, "agt_tidy", stub, "stub", []byte(memory))

	if stub.calls != 1 {
		t.Fatalf("an editable file must reach the LLM, got %d call(s)", stub.calls)
	}
	got, err := dbs.GetAgentFile(ctx, "agt_tidy", "MEMORY.md")
	if err != nil {
		t.Fatalf("read MEMORY.md: %v", err)
	}
	if string(got) != memory {
		t.Fatalf("file must be unchanged:\ngot:  %q\nwant: %q", got, memory)
	}
}

// TestTidyCapsOps: more ops than maxTidyOpsPerRun only apply the first
// maxTidyOpsPerRun.
func TestTidyCapsOps(t *testing.T) {
	dbs := openTidyStore(t)
	words := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot",
		"golf", "hotel", "india", "juliet", "kilo", "lima", "mike", "november", "oscar"}
	var sb strings.Builder
	var ops strings.Builder
	sb.WriteString("## Auto-persisted: 2026-01-01 15:04\n")
	for _, w := range words {
		sb.WriteString("- stale entry about " + w + " project\n")
		ops.WriteString(`{"op":"remove","target":"stale entry about ` + w + ` project"},`)
	}
	memory := sb.String()
	resp := `{"ops":[` + strings.TrimSuffix(ops.String(), ",") + `]}`
	got := tidyFile(t, dbs, memory, resp)

	if n := strings.Count(got, "stale entry about"); n != 5 {
		t.Fatalf("remaining stale entries=%d want 5 (15 - cap 10):\n%s", n, got)
	}
	arch, err := dbs.GetAgentFile(context.Background(), "agt_tidy", memoryArchiveFile)
	if err != nil {
		t.Fatalf("archive missing: %v", err)
	}
	if n := strings.Count(string(arch), "- stale entry about"); n != 10 {
		t.Fatalf("archived entries=%d want 10", n)
	}
}

// TestTidyRefusesToEmptyFile: ops that would wipe the whole file (its only
// entry plus the now-empty machine header) are rejected — the write is
// skipped and nothing is archived.
func TestTidyRefusesToEmptyFile(t *testing.T) {
	dbs := openTidyStore(t)
	memory := "## Auto-persisted: 2026-01-01 15:04\n- the only entry this agent ever recorded\n"
	resp := `{"ops":[
	{"op":"remove","target":"the only entry this agent ever recorded"},
	{"op":"remove","target":"## Auto-persisted: 2026-01-01 15:04"}
]}`
	got := tidyFile(t, dbs, memory, resp)

	if got != memory {
		t.Fatalf("file must survive a wipe attempt:\ngot:  %q\nwant: %q", got, memory)
	}
	if _, err := dbs.GetAgentFile(context.Background(), "agt_tidy", memoryArchiveFile); err == nil {
		t.Fatalf("archive must not exist when the write was skipped")
	}
}

// TestTidyPromptStatesSectionRule pins the advisory half of the guard:
// the prompt itself tells the model only auto-persisted sections are its
// to edit (raw string literal, so no inline-code backticks).
func TestTidyPromptStatesSectionRule(t *testing.T) {
	dbs := openTidyStore(t)
	ctx := context.Background()
	memory := "## Auto-persisted: 2026-01-01 15:04\n- a transient one-off task state entry\n"
	if err := dbs.SaveAgentFile(ctx, "agt_tidy", "MEMORY.md", []byte(memory)); err != nil {
		t.Fatalf("seed MEMORY.md: %v", err)
	}
	stub := &tidyStubProvider{resp: `{"ops":[]}`}
	tidyMemoryWithProvider(ctx, dbs, "agt_tidy", stub, "stub", []byte(memory))

	for _, want := range []string{
		"Only entries located under a ## Auto-persisted: section header are yours to edit.",
		"never remove or replace them",
		"never remove any other header",
	} {
		if !strings.Contains(stub.lastPrompt, want) {
			t.Fatalf("tidy prompt missing %q:\n%s", want, stub.lastPrompt)
		}
	}
}

// TestTidySkipsFileWithoutMachineSections: when nothing is editable there
// is no LLM pass at all — the file and the archive stay untouched.
func TestTidySkipsFileWithoutMachineSections(t *testing.T) {
	dbs := openTidyStore(t)
	memory := "## Preferences\n- [2026-09-20] User uses Vim as their editor\n"
	stub := &tidyStubProvider{resp: `{"ops":[{"op":"remove","target":"User uses Vim as their editor"}]}`}
	ctx := context.Background()
	if err := dbs.SaveAgentFile(ctx, "agt_tidy", "MEMORY.md", []byte(memory)); err != nil {
		t.Fatalf("seed MEMORY.md: %v", err)
	}

	tidyMemoryWithProvider(ctx, dbs, "agt_tidy", stub, "stub", []byte(memory))

	if stub.calls != 0 {
		t.Fatalf("LLM must not be called when no section is editable, got %d call(s)", stub.calls)
	}
	got, err := dbs.GetAgentFile(ctx, "agt_tidy", "MEMORY.md")
	if err != nil {
		t.Fatalf("read MEMORY.md: %v", err)
	}
	if string(got) != memory {
		t.Fatalf("file must be unchanged:\ngot:  %q\nwant: %q", got, memory)
	}
	if _, err := dbs.GetAgentFile(ctx, "agt_tidy", memoryArchiveFile); err == nil {
		t.Fatalf("archive must not exist when no pass ran")
	}
}

// TestTidyFiltersCuratedOps: in a mixed pass, curated remove/replace ops are
// dropped (their text survives byte-for-byte), only the machine-section op
// applies, and the archive holds only that machine target.
func TestTidyFiltersCuratedOps(t *testing.T) {
	dbs := openTidyStore(t)
	memory := "# Title\n\n## Preferences\n- curated entry A\n- curated entry B\n\n## Auto-persisted: 2026-01-01 15:04\n- machine entry one\n- machine entry two\n"
	resp := `{"ops":[
	{"op":"remove","target":"curated entry A"},
	{"op":"replace","target":"curated entry B","new":"curated entry B edited"},
	{"op":"remove","target":"machine entry one"}
]}`
	got := tidyFile(t, dbs, memory, resp)

	if !strings.Contains(got, "## Preferences\n- curated entry A\n- curated entry B") {
		t.Fatalf("curated text must survive byte-for-byte:\n%s", got)
	}
	if strings.Contains(got, "machine entry one") {
		t.Fatalf("machine entry must be removed:\n%s", got)
	}
	if !strings.Contains(got, "machine entry two") {
		t.Fatalf("untouched machine entry must survive:\n%s", got)
	}

	arch, err := dbs.GetAgentFile(context.Background(), "agt_tidy", memoryArchiveFile)
	if err != nil {
		t.Fatalf("archive missing: %v", err)
	}
	if !strings.Contains(string(arch), "- machine entry one") {
		t.Fatalf("archive missing machine target:\n%s", arch)
	}
	if strings.Contains(string(arch), "curated") {
		t.Fatalf("archive must not hold curated targets:\n%s", arch)
	}
}

// TestTidyFiltersCuratedHeader: a curated header op is dropped, while the
// machine header is removable once its section's entries are gone.
func TestTidyFiltersCuratedHeader(t *testing.T) {
	dbs := openTidyStore(t)
	memory := "## Preferences\n- curated entry\n\n## Auto-persisted: 2026-01-01 15:04\n- machine entry\n"
	resp := `{"ops":[
	{"op":"remove","target":"## Preferences"},
	{"op":"remove","target":"machine entry"},
	{"op":"remove","target":"## Auto-persisted: 2026-01-01 15:04"}
]}`
	got := tidyFile(t, dbs, memory, resp)

	if !strings.Contains(got, "## Preferences\n- curated entry") {
		t.Fatalf("curated header must survive:\n%s", got)
	}
	if strings.Contains(got, "Auto-persisted") || strings.Contains(got, "machine entry") {
		t.Fatalf("emptied machine section must be removed:\n%s", got)
	}

	arch, err := dbs.GetAgentFile(context.Background(), "agt_tidy", memoryArchiveFile)
	if err != nil {
		t.Fatalf("archive missing: %v", err)
	}
	for _, want := range []string{"- machine entry", "- ## Auto-persisted: 2026-01-01 15:04"} {
		if !strings.Contains(string(arch), want) {
			t.Fatalf("archive missing %q:\n%s", want, arch)
		}
	}
	if strings.Contains(string(arch), "## Preferences") {
		t.Fatalf("archive must not hold the curated header:\n%s", arch)
	}
}
