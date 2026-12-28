package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeleteScope(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	fs := NewLocalFS(root)
	const agt = "agt_1"
	put := func(pid, sid, path string) {
		t.Helper()
		if err := fs.Put(ctx, agt, pid, sid, path, strings.NewReader("x"), 1, ""); err != nil {
			t.Fatalf("Put %s: %v", path, err)
		}
	}
	put("", "s1", "out.txt")
	put("", "s1", "venv/lib/x.py")
	put("", "s2", "keep.txt")
	put("p1", "s1", "chat.txt")
	put("p1", "", "shared.md")

	exists := func(rel string) bool {
		_, err := os.Stat(filepath.Join(root, agt, filepath.FromSlash(rel)))
		return err == nil
	}

	// Loose chat: only its own subtree goes, virtualenv included.
	if err := fs.DeleteScope(ctx, agt, "", "s1"); err != nil {
		t.Fatalf("DeleteScope loose chat: %v", err)
	}
	if exists("sessions/s1") {
		t.Error("sessions/s1 should be gone")
	}
	if !exists("sessions/s2/keep.txt") {
		t.Error("sibling chat must survive")
	}
	if !exists("projects/p1/s1/chat.txt") || !exists("projects/p1/shared.md") {
		t.Error("project files must survive a loose-chat purge")
	}

	// Project chat: only projects/<pid>/<sid>/ goes, shared root stays.
	if err := fs.DeleteScope(ctx, agt, "p1", "s1"); err != nil {
		t.Fatalf("DeleteScope project chat: %v", err)
	}
	if exists("projects/p1/s1") {
		t.Error("projects/p1/s1 should be gone")
	}
	if !exists("projects/p1/shared.md") {
		t.Error("project-root shared file must survive")
	}

	// The shared agent root is not a deletable scope.
	if err := fs.DeleteScope(ctx, agt, "", ""); err == nil {
		t.Fatal("both ids empty must be rejected")
	}
	if !exists("sessions/s2/keep.txt") {
		t.Error("rejected purge must not delete anything")
	}

	// Legacy chat-id keys contain '@'/'.', which safeScopeSegment rejects.
	// The purge must fail closed (leave the files) rather than work around
	// the containment check.
	if err := fs.DeleteScope(ctx, agt, "", "o9cq8@im.wechat"); err == nil {
		t.Fatal("legacy chat-id key must not be purged through the store")
	}
}
