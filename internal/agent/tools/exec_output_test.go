package tools

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// TestCapExecResultPassthrough: output within the cap is returned verbatim.
func TestCapExecResultPassthrough(t *testing.T) {
	r := &Registry{userRoot: t.TempDir()}
	out := "hello world"
	if got := capExecResult(r, out); got != out {
		t.Errorf("small output mutated: %q", got)
	}
}

// TestCapExecResultSpillsArtifact: oversized output is cut to head+tail with
// the note FIRST (compaction's tail retention keeps only the head bytes of
// an oversized tool result — a note buried mid-result would lose the
// artifact pointer exactly when it's needed), and the full output lands in
// .tool-outputs/ inside the session workspace so read_file can retrieve it
// without re-running the command.
func TestCapExecResultSpillsArtifact(t *testing.T) {
	ws := t.TempDir()
	r := &Registry{userRoot: ws}
	out := strings.Repeat("line of output\n", 6000) // ~90KB
	got := capExecResult(r, out)
	if len(got) > execOutputCapBytes+1024 {
		t.Errorf("capped result too large: %d bytes", len(got))
	}
	if !strings.HasPrefix(got, "[exec output truncated") {
		t.Errorf("note must come first (compaction keeps the head): %q", got[:80])
	}
	// Head and tail both preserved.
	if !strings.Contains(got[:512], "line of output") {
		t.Error("head lost after note")
	}
	if !strings.HasSuffix(got, "line of output\n") {
		t.Error("tail lost")
	}
	// The note names the artifact; the artifact holds the full output.
	start := strings.Index(got, "`.tool-outputs/")
	if start < 0 {
		t.Fatalf("artifact path missing from note: %q", got[:400])
	}
	rel := got[start+1:] // skip the leading backtick; keep ".tool-outputs/..."
	if end := strings.Index(rel, "`"); end >= 0 {
		rel = rel[:end]
	}
	full, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("artifact unreadable at %s: %v", rel, err)
	}
	if string(full) != out {
		t.Errorf("artifact content mismatch: got %d bytes, want %d", len(full), len(out))
	}
	// The first 16KB of the capped result — what compaction's tail
	// retention keeps — must still carry the artifact path.
	if head16k := got[:16*1024]; !strings.Contains(head16k, ".tool-outputs/") {
		t.Error("artifact path not within the compaction-retained head")
	}
}

// TestCapExecResultNoWorkspace: without a host workspace dir the result is
// truncated with an honest note instead of a dangling path.
func TestCapExecResultNoWorkspace(t *testing.T) {
	r := &Registry{} // no userRoot, no store
	got := capExecResult(r, strings.Repeat("x", 100_000))
	if !strings.Contains(got, "not retained") {
		t.Error("no-workspace note missing")
	}
}

// TestCapExecResultRuneBoundary: the head and tail cuts never split a
// UTF-8 rune.
func TestCapExecResultRuneBoundary(t *testing.T) {
	r := &Registry{userRoot: t.TempDir()}
	out := strings.Repeat("好", 20000) // 60KB of CJK
	got := capExecResult(r, out)
	marker := "\n[... middle bytes skipped ...]\n"
	idx := strings.Index(got, marker)
	if idx < 0 {
		t.Fatalf("middle marker missing: %q", got[:120])
	}
	start := strings.Index(got, "]\n") + 2
	head := got[start:idx]
	tail := got[idx+len(marker):]
	if !utf8.ValidString(head) || !utf8.ValidString(tail) {
		t.Errorf("rune split: head tailValid=%v/%v", utf8.ValidString(head), utf8.ValidString(tail))
	}
}

// TestReadFileOffsetLimit: read_file windows a large file by lines and tells
// the model the offset to continue from.
func TestReadFileOffsetLimit(t *testing.T) {
	r := NewRegistry(t.TempDir(), t.TempDir())
	defer r.Close()
	ws := t.TempDir()
	r.SetUserRoot(ws)
	var lines []string
	for i := 1; i <= 5000; i++ {
		lines = append(lines, "line "+strconv.Itoa(i))
	}
	path := filepath.Join(ws, "big.txt")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// First read: capped at maxReadFileBytes, carries a continuation hint.
	res, err := r.Execute(context.Background(), "read_file", string(mustJSON(t, map[string]any{"path": "big.txt"})))
	if err != nil {
		t.Fatal(err)
	}
	// A whole-file read of a 45KB file trips the byte cap (not the line
	// window): the note must point at a narrower window rather than dumping.
	if !strings.Contains(res, "narrower offset/limit window") {
		t.Errorf("first read of big file missing byte-cap hint:\n...%s", res[len(res)-200:])
	}

	// Continue from the suggested offset with a limit.
	res2, err := r.Execute(context.Background(), "read_file", string(mustJSON(t, map[string]any{"path": "big.txt", "offset": 2000, "limit": 100})))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res2, "line 2000\n") || !strings.Contains(res2, "line 2099") {
		t.Errorf("window did not return lines 2000-2099:\n%s", res2[:200])
	}
	if strings.Contains(res2, "line 2100\n") {
		t.Error("limit not honored")
	}
	if !strings.Contains(res2, "lines 2000-2099 of 5000") {
		t.Errorf("window note missing: %s", res2[len(res2)-160:])
	}

	// Offset past EOF is a clean note, not garbage.
	res3, err := r.Execute(context.Background(), "read_file", string(mustJSON(t, map[string]any{"path": "big.txt", "offset": 99999})))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res3, "past the last line") {
		t.Errorf("past-EOF read: %s", res3)
	}
}

// TestTruncateReadFileRuneBoundary: byte-cap cut on CJK content stays on a
// rune boundary.
func TestTruncateReadFileRuneBoundary(t *testing.T) {
	data := []byte(strings.Repeat("好", 40000)) // 120KB
	out := truncateReadFileResult("cjk.txt", data, 0, 0)
	body := out[:strings.Index(out, "\n\n[... file truncated")]
	if !utf8.ValidString(body) {
		t.Error("rune split in byte-capped read")
	}
	if !strings.Contains(out, "narrower offset/limit window") {
		t.Error("byte-cap note missing")
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// stubReadExecutor returns a fixed payload from ReadFile so the sandboxed
// read_file fallback can be exercised without a real container.
type stubReadExecutor struct{ content string }

func (stubReadExecutor) Exec(context.Context, string, time.Duration) (string, error) {
	return "", nil
}
func (e stubReadExecutor) ReadFile(context.Context, string) (string, error) { return e.content, nil }
func (stubReadExecutor) WriteFile(context.Context, string, string) (string, error) {
	return "", nil
}
func (stubReadExecutor) ListDir(context.Context, string) (string, error) { return "", nil }
func (stubReadExecutor) Backend() string                                 { return "stub" }
func (stubReadExecutor) Close() error                                    { return nil }

// TestReadFileLimitMaxIntNoOverflow guards the H2' overflow fix: an
// offset/limit window with limit=math.MaxInt must not overflow the
// start-1+limit arithmetic or panic, and must still return the tail window.
func TestReadFileLimitMaxIntNoOverflow(t *testing.T) {
	r := NewRegistry(t.TempDir(), t.TempDir())
	defer r.Close()
	ws := t.TempDir()
	r.SetUserRoot(ws)
	path := filepath.Join(ws, "lines.txt")
	if err := os.WriteFile(path, []byte("one\ntwo\nthree\nfour\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := r.Execute(context.Background(), "read_file", string(mustJSON(t, map[string]any{
		"path": "lines.txt", "offset": 2, "limit": math.MaxInt,
	})))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res, "two") || !strings.Contains(res, "four") {
		t.Fatalf("expected lines 2..4, got %q", res)
	}
	if strings.Contains(res, "past the last line") {
		t.Fatalf("offset wrongly reported past EOF: %q", res)
	}
}

// TestTruncateReadFileEmptyAndNoTrailingNewline pins the byte-scan line
// accounting against the old strings.Split semantics.
func TestTruncateReadFileEmptyAndNoTrailingNewline(t *testing.T) {
	if got := truncateReadFileResult("empty.txt", nil, 0, 0); got != "" {
		t.Errorf("empty file = %q, want empty", got)
	}
	// Middle window of a file with no trailing newline.
	got := truncateReadFileResult("x.txt", []byte("alpha\nbeta\ngamma"), 2, 1)
	if !strings.HasPrefix(got, "beta") {
		t.Errorf("window body = %q, want to start with beta", got)
	}
	if !strings.Contains(got, "lines 2-2 of 3 total") {
		t.Errorf("window note missing: %q", got)
	}
	// Whole-file fast path returns the raw content unchanged.
	if got := truncateReadFileResult("x.txt", []byte("alpha\nbeta\ngamma"), 0, 0); got != "alpha\nbeta\ngamma" {
		t.Errorf("fast path = %q", got)
	}
}

// TestSandboxedReadFileHonorsOffsetLimitAndCap verifies the executor
// fallback applies offset/limit and the 32KB read cap (H1').
func TestSandboxedReadFileHonorsOffsetLimitAndCap(t *testing.T) {
	var lines []string
	for i := 1; i <= 5000; i++ {
		lines = append(lines, "line "+strconv.Itoa(i))
	}
	content := strings.Join(lines, "\n") + "\n"

	r := NewRegistry(t.TempDir(), t.TempDir())
	defer r.Close()
	r.SetExecutor(stubReadExecutor{content: content})

	res, err := r.Execute(context.Background(), "read_file", string(mustJSON(t, map[string]any{
		"path": "big.txt", "offset": 2000, "limit": 100,
	})))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res, "line 2000\n") || !strings.Contains(res, "line 2099") {
		t.Fatalf("sandboxed window did not return lines 2000-2099: %q", firstN(res, 120))
	}
	if strings.Contains(res, "line 2100\n") {
		t.Error("sandboxed limit not honored")
	}
	if !strings.Contains(res, "lines 2000-2099 of 5000") {
		t.Errorf("sandboxed window note missing: %s", res)
	}

	// A whole-file read over the cap must be truncated with the byte-cap note.
	r2 := NewRegistry(t.TempDir(), t.TempDir())
	defer r2.Close()
	r2.SetExecutor(stubReadExecutor{content: strings.Repeat("x", maxReadFileBytes+1024)})
	res2, err := r2.Execute(context.Background(), "read_file", string(mustJSON(t, map[string]any{
		"path": "huge.txt",
	})))
	if err != nil {
		t.Fatal(err)
	}
	if len(res2) > maxReadFileBytes+512 {
		t.Errorf("sandboxed read not capped: %d bytes", len(res2))
	}
	if !strings.Contains(res2, "narrower offset/limit window") {
		t.Error("sandboxed read missing byte-cap note")
	}
}

// TestWriteToolOutputArtifactRejectsSymlinkEscape verifies H3': a
// .tool-outputs symlink pointing outside the workspace is refused rather
// than followed. Skipped where symlinks can't be created (e.g. Windows
// without developer mode / admin).
func TestWriteToolOutputArtifactRejectsSymlinkEscape(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(ws, ".tool-outputs")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("cannot create symlink on this platform: %v", err)
	}
	if _, err := writeToolOutputArtifact(ws, "secret"); err == nil {
		t.Fatal("expected refusal writing through a symlinked .tool-outputs")
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 0 {
		t.Errorf("write escaped into %s: %d entries", outside, len(entries))
	}
}

// TestRegistryConcurrentBindAndDefinitions exercises the stateMu split (H2):
// a writer hammering the bind setters while readers call DefinitionsForMode
// and the bind getters must not panic or race (run with -race to detect).
func TestRegistryConcurrentBindAndDefinitions(t *testing.T) {
	r := NewRegistry(t.TempDir(), t.TempDir())
	defer r.Close()

	const iters = 2000
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iters; i++ {
			r.SetSessionID("s")
			r.SetProjectID("p")
			r.SetUserRoot("u")
			r.SetVisibleRoot("v")
			r.SetCodingRootScope(i%2 == 0)
			r.SetCodingSubdir("app")
			r.SetCallerIsAdmin(true)
			r.SetCallerHostTrusted(true)
			r.SetMessageContext("web", "acct", "chat")
			r.SetGoalSessionKey("key")
			r.SetSandboxRequired(i%2 == 0)
		}
	}()

	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				_ = r.DefinitionsForMode(nil)
				_ = r.DefinitionsForMode([]string{"read_file"})
				_ = r.SessionID()
				_ = r.ProjectID()
				_ = r.UserRoot()
				_ = r.CodingSubdir()
				_ = r.MessageChannel()
				_ = r.MessageAccountID()
				_ = r.MessageChatID()
				_ = r.GoalSessionKey()
				_, _ = r.ReachabilityVerdict("notes/x.txt")
				_, _ = r.wsScope("notes/x.md")
				_ = r.identityFileBlocked("SOUL.md")
				_ = r.skillManifestBlocked("skills/x/SKILL.md")
			}
		}()
	}

	wg.Wait()
}
