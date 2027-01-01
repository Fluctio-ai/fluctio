package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/fluctio-ai/fluctio/internal/session"
)

// Tests for the cache-rescue C3 decision (拍板 2026-12-31): the system
// prompt renders MEMORY.md / USER.md from the session-start snapshot, and
// entries written after the snapshot ride the tail [MEM-UPDATE] injection.

func TestMemorySnapshotNewLines(t *testing.T) {
	snapshot := "- 喜欢简洁回复\n- 时区 Asia/Shanghai\n"
	current := "- 喜欢简洁回复\n- 时区 Asia/Shanghai\n- 项目用 Go\n\n- 项目用 Go\n"
	got := memorySnapshotNewLines(snapshot, current)
	if len(got) != 1 || got[0] != "- 项目用 Go" {
		t.Fatalf("new lines = %q, want [\"- 项目用 Go\"] (deduped, order kept)", got)
	}

	// Rewritten entries surface as "new" — the tail injection's current-
	// version-wins bias.
	rewritten := "- 喜欢极简回复\n- 时区 Asia/Shanghai\n"
	if got := memorySnapshotNewLines(snapshot, rewritten); len(got) != 1 || got[0] != "- 喜欢极简回复" {
		t.Fatalf("rewritten entry must surface: got %q", got)
	}

	// Nothing new → empty.
	if got := memorySnapshotNewLines(snapshot, snapshot); len(got) != 0 {
		t.Fatalf("identical content must diff to nothing, got %q", got)
	}
}

func TestRenderMemoryUpdateNotice(t *testing.T) {
	store := newFakeMemoryStore()
	store.put(testAgentID, chatterUID, "MEMORY.md", "# Memory\n- fact")
	cb := newChatbotBuilder(store)
	chatterMem := cb.memory.WithUserID(chatterUID)
	read := func(name string) string {
		if name == "USER.md" {
			return cb.loadFileForUser(name, chatterUID)
		}
		return chatterMem.LoadMemory()
	}

	snapshot := map[string]string{
		"MEMORY.md": "# Memory\n- fact",
		"USER.md":   "# Chatter\n- Name: test",
	}
	// Nothing new → empty notice.
	if notice := renderMemoryUpdateNotice(snapshot, read); notice != "" {
		t.Fatalf("no additions must render no notice, got %q", notice)
	}

	// AutoPersist adds entries mid-session.
	store.put(testAgentID, chatterUID, "MEMORY.md", "# Memory\n- fact\n- 新增事实A")
	store.put(testAgentID, chatterUID, "USER.md", "# Chatter\n- Name: test\n- Role: dev")
	notice := renderMemoryUpdateNotice(snapshot, read)
	if !strings.HasPrefix(notice, "[MEM-UPDATE]") {
		t.Fatalf("notice must carry the [MEM-UPDATE] marker (distinct from the [MEM] recall lane): %q", notice)
	}
	if !strings.Contains(notice, "- 新增事实A") || !strings.Contains(notice, "- Role: dev") {
		t.Fatalf("notice must announce new MEMORY.md and USER.md lines: %q", notice)
	}
	if strings.Contains(notice, "- fact") || strings.Contains(notice, "- Name: test") {
		t.Fatalf("snapshot entries must not be re-announced: %q", notice)
	}
	if strings.Contains(notice, "[MEMORY.md]") == false || strings.Contains(notice, "[USER.md]") == false {
		t.Fatalf("notice must label the file sections: %q", notice)
	}

	// No snapshot (nil) → never renders (a nil snapshot would diff
	// everything as new and bloat every request).
	store.put(testAgentID, chatterUID, "MEMORY.md", "# Memory\n- fact\n- 新增事实A")
	if notice := renderMemoryUpdateNotice(nil, read); notice != "" {
		t.Fatalf("nil snapshot must render no notice, got %q", notice)
	}
}

func TestBuildSystemPromptUsesMemorySnapshot(t *testing.T) {
	store := newFakeMemoryStore()
	store.put(testAgentID, chatterUID, "MEMORY.md", "# Memory\n- 会话开始时的记忆")
	store.put(testAgentID, chatterUID, "USER.md", "# Chatter\n- Name: test")
	cb := newChatbotBuilder(store)
	chatterMem := cb.memory.WithUserID(chatterUID)
	fixedNow := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

	// Session start: snapshot reflects what the system prompt shows.
	snapshot := map[string]string{
		"MEMORY.md": chatterMem.LoadMemory(),
		"USER.md":   chatterMem.LoadUserFile(),
	}

	// AutoPersist rewrites MEMORY.md mid-session.
	store.put(testAgentID, chatterUID, "MEMORY.md", "# Memory\n- 会话开始时的记忆\n- AutoPersist 新增")

	// Snapshot-aware build: the system prompt stays byte-identical to the
	// session-start version (cacheable prefix); the plain build would
	// re-render with the new entry and break the breakpoint.
	snapshotted := cb.BuildSystemPromptAsSnapshotted(chatterUID, chatterMem, fixedNow, snapshot)
	if strings.Contains(snapshotted, "AutoPersist 新增") {
		t.Fatalf("snapshot build must ignore mid-session memory writes:\n%s", snapshotted)
	}
	if !strings.Contains(snapshotted, "会话开始时的记忆") {
		t.Fatalf("snapshot build must render the snapshot content:\n%s", snapshotted)
	}

	live := cb.BuildSystemPromptAs(chatterUID, chatterMem, fixedNow)
	if !strings.Contains(live, "AutoPersist 新增") {
		t.Fatalf("plain build must keep reading the live store:\n%s", live)
	}
	if snapshotted != cb.BuildSystemPromptAsSnapshotted(chatterUID, chatterMem, fixedNow, snapshot) {
		t.Fatalf("snapshot build must be deterministic across turns (byte-identical)")
	}
}

// TestSessionMemSnapshotMatchesLiveRender pins the C3 invariant end to end:
// the session-start snapshot must render byte-identically to the live path
// for the same files. The snapshot used to read USER.md through
// Memory.LoadUserFile (no TrimSpace, no on-disk fallback) while the
// prompt's live reader is ContextBuilder.loadFileForUser — so leading or
// trailing whitespace in USER.md silently changed the system prompt bytes
// at session start.
func TestSessionMemSnapshotMatchesLiveRender(t *testing.T) {
	store := newFakeMemoryStore()
	store.put(testAgentID, chatterUID, "MEMORY.md", "# Memory\n- fact")
	store.put(testAgentID, chatterUID, "USER.md", "\n# Chatter\n- Name: test\n\n")
	cb := newChatbotBuilder(store)
	a := &Agent{ctxBuilder: cb}
	sess := session.NewManager(t.TempDir()).Get("web", "", "chat-snapmatch", "")
	chatterMem := cb.memory.WithUserID(chatterUID)

	snap := a.sessionMemSnapshot(sess, chatterUID, chatterMem)
	if snap["USER.md"] != cb.loadFileForUser("USER.md", chatterUID) {
		t.Fatalf("snapshot USER.md must come from the prompt's own reader (loadFileForUser)")
	}
	fixedNow := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	if got := cb.BuildSystemPromptAsSnapshotted(chatterUID, chatterMem, fixedNow, snap); got != cb.BuildSystemPromptAs(chatterUID, chatterMem, fixedNow) {
		t.Fatalf("snapshot render must be byte-identical to the live render for the same files")
	}
}
