package setup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fluctio-ai/fluctio/internal/workspace"
)

// todoStoreServer builds a Server whose workspace IO goes through a real
// on-disk store — the same readWorkspaceFileBytes / writeWorkspaceFileBytes
// pair the todo endpoints use.
func todoStoreServer(t *testing.T) *Server {
	t.Helper()
	return &Server{workspaceStore: workspace.NewLocalFS(t.TempDir())}
}

// TestWorkspaceFileBytesRoundTrip pins the (agent, "", "", relPath) tuple
// both todo endpoints address the store with: a write through it must read
// back through it, nested paths included.
func TestWorkspaceFileBytesRoundTrip(t *testing.T) {
	s := todoStoreServer(t)
	ctx := context.Background()
	rel := "sessions/chat-1/nested/todo.md"
	if err := s.writeWorkspaceFileBytes(ctx, "agt_x", rel, "- [ ] step\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := s.readWorkspaceFileBytes(ctx, "agt_x", rel)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "- [ ] step\n" {
		t.Fatalf("read back %q", got)
	}
}

// TestArchiveAndClearTodo: the panel's dismiss action keeps the record and
// empties the live file — exactly what the UI reads as "nothing to track".
func TestArchiveAndClearTodo(t *testing.T) {
	s := todoStoreServer(t)
	ctx := context.Background()
	const live = "sessions/chat-1/todo.md"
	body := "# Plan\n\n- [ ] never ticked\n"
	if err := s.writeWorkspaceFileBytes(ctx, "agt_x", live, body); err != nil {
		t.Fatalf("seed: %v", err)
	}

	snapshot, err := archiveAndClearTodo(live, body, time.Date(2026, 12, 5, 10, 30, 45, 0, time.UTC), func(path, content string) error {
		return s.writeWorkspaceFileBytes(ctx, "agt_x", path, content)
	})
	if err != nil {
		t.Fatalf("archiveAndClearTodo: %v", err)
	}
	if want := "sessions/chat-1/todo.2026-12-05T10-30-45.cancelled.md"; snapshot != want {
		t.Fatalf("snapshot = %q, want %q", snapshot, want)
	}
	kept, err := s.readWorkspaceFileBytes(ctx, "agt_x", snapshot)
	if err != nil || string(kept) != body {
		t.Fatalf("snapshot content = %q (err %v), want the checklist verbatim", kept, err)
	}
	if now, err := s.readWorkspaceFileBytes(ctx, "agt_x", live); err != nil || len(now) != 0 {
		t.Fatalf("live todo.md = %q (err %v), want it emptied", now, err)
	}
}

// TestArchiveAndClearTodoKeepsLiveOnSnapshotFailure: if the snapshot
// cannot be stored, the live list must survive — a lost record is worse
// than a panel that stays up.
func TestArchiveAndClearTodoKeepsLiveOnSnapshotFailure(t *testing.T) {
	s := todoStoreServer(t)
	ctx := context.Background()
	const live = "sessions/chat-2/todo.md"
	body := "- [ ] pending\n"
	if err := s.writeWorkspaceFileBytes(ctx, "agt_x", live, body); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_, err := archiveAndClearTodo(live, body, time.Now(), func(path, content string) error {
		if path != live {
			return errors.New("store down")
		}
		return s.writeWorkspaceFileBytes(ctx, "agt_x", path, content)
	})
	if err == nil {
		t.Fatal("expected the snapshot failure to surface")
	}
	got, readErr := s.readWorkspaceFileBytes(ctx, "agt_x", live)
	if readErr != nil || string(got) != body {
		t.Fatalf("live todo.md = %q (err %v), want it untouched", got, readErr)
	}
}

// TestClearWorkspaceTodo drives the dismiss action's core end to end
// through the store: an unticked checklist is archived (snapshot next to
// it, verbatim) and the live file emptied; a repeat dismiss finds nothing
// and reports archived=false rather than writing a second snapshot.
func TestClearWorkspaceTodo(t *testing.T) {
	s := todoStoreServer(t)
	ctx := context.Background()
	const dir = "sessions/s-1796427032601-abc/"
	const live = dir + "todo.md"
	body := "# Plan\n\n- [x] done step\n- [ ] never ticked\n"
	if err := s.writeWorkspaceFileBytes(ctx, "agt_x", live, body); err != nil {
		t.Fatalf("seed: %v", err)
	}

	before := time.Now()
	archived, err := s.clearWorkspaceTodo(ctx, "agt_x", live)
	after := time.Now()
	if err != nil || !archived {
		t.Fatalf("first clear = (%v, %v), want (true, nil)", archived, err)
	}
	if now, err := s.readWorkspaceFileBytes(ctx, "agt_x", live); err != nil || len(now) != 0 {
		t.Fatalf("live todo.md = %q (err %v), want it emptied", now, err)
	}
	// The snapshot is named with the call's wall-clock second — find it.
	snapshot, kept := "", ""
	for ts := before; !ts.After(after.Add(time.Second)); ts = ts.Add(time.Second) {
		name := dir + "todo." + ts.Format("2006-01-02T15-04-05") + ".cancelled.md"
		if b, err := s.readWorkspaceFileBytes(ctx, "agt_x", name); err == nil {
			snapshot, kept = name, string(b)
			break
		}
	}
	if snapshot == "" || kept != body {
		t.Fatalf("snapshot = %q holding %q, want the checklist verbatim", snapshot, kept)
	}

	// Idempotent: nothing left to clear.
	if archived, err = s.clearWorkspaceTodo(ctx, "agt_x", live); err != nil || archived {
		t.Fatalf("repeat clear = (%v, %v), want (false, nil)", archived, err)
	}
	// A session that never had a checklist is a plain no-op too.
	if archived, err = s.clearWorkspaceTodo(ctx, "agt_x", "sessions/s-other/todo.md"); err != nil || archived {
		t.Fatalf("missing checklist = (%v, %v), want (false, nil)", archived, err)
	}
}

// TestWriteWorkspaceFileBytesLocalFallback: with no store wired the pair
// falls back to the on-disk layout under FLUCTIO_HOME. A relative path is
// rooted before cleaning, so ".." can never climb out of the agent's
// workspace — it collapses back inside instead.
func TestWriteWorkspaceFileBytesLocalFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FLUCTIO_HOME", home)
	s := &Server{}
	ctx := context.Background()
	if err := s.writeWorkspaceFileBytes(ctx, "agt_x", "sessions/c/todo.md", "x"); err != nil {
		t.Fatalf("fallback write: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "workspaces", "agt_x", "sessions", "c", "todo.md")); err != nil {
		t.Fatalf("fallback file missing: %v", err)
	}
	if err := s.writeWorkspaceFileBytes(ctx, "agt_x", "../escape.md", "x"); err != nil {
		t.Fatalf("traversal write: %v", err)
	}
	agentRoot := filepath.Join(home, "workspaces", "agt_x")
	// Go's Glob has no recursive "**": the collapsed path is a direct
	// child of the agent root, so look there explicitly.
	if _, err := os.Stat(filepath.Join(agentRoot, "escape.md")); err != nil {
		t.Fatalf("traversal write did not land inside the agent workspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "workspaces", "escape.md")); err == nil {
		t.Fatal(".. escaped above the agent workspace")
	}
}

// TestParseTodoMarkdown locks the checkbox grammar the chat UI depends on:
// [ ] pending, [x]/[X] done, and the newer [-]/[~] cancelled. A regression
// here either hides the progress panel or leaves cancelled steps pinned as
// pending forever.
func TestParseTodoMarkdown(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []map[string]any
	}{
		{
			name: "pending and done",
			in:   "- [ ] alpha\n- [x] beta\n",
			want: []map[string]any{
				{"text": "alpha", "done": false},
				{"text": "beta", "done": true},
			},
		},
		{
			name: "cancelled markers",
			in:   "- [-] dropped\n- [~] also dropped\n- [ ] live\n",
			want: []map[string]any{
				{"text": "dropped", "done": false, "cancelled": true},
				{"text": "also dropped", "done": false, "cancelled": true},
				{"text": "live", "done": false},
			},
		},
		{
			name: "duplicate text merges, done and cancelled are sticky",
			in:   "- [ ] step\n- [x] step\n- [ ] other\n- [-] other\n",
			want: []map[string]any{
				{"text": "step", "done": true},
				{"text": "other", "done": false, "cancelled": true},
			},
		},
		{
			name: "asterisk bullets, non-checkbox lines ignored",
			in:   "# Plan\nsome prose\n* [x] built\n* not a checkbox\n",
			want: []map[string]any{
				{"text": "built", "done": true},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseTodoMarkdown(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("len = %d, want %d (got %v)", len(got), len(tc.want), got)
			}
			for i, w := range tc.want {
				for k, wv := range w {
					gv, ok := got[i][k]
					if !ok {
						t.Errorf("item %d missing key %q; got %v", i, k, got[i])
						continue
					}
					if gv != wv {
						t.Errorf("item %d key %q = %v, want %v", i, k, gv, wv)
					}
				}
			}
		})
	}
}
