package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestWorkspaceAbsPathRoutesToStore pins the contract that the sandbox's
// logical mount root (/workspace/...) resolves to the SAME durable file as
// the equivalent relative path, instead of falling through to RouteSandbox
// and disagreeing with relative-path writes / visibility checks.
func TestWorkspaceAbsPathRoutesToStore(t *testing.T) {
	t.Run("loose chat", func(t *testing.T) {
		r, root := newScopedRegistry(t)
		sid := "s-1797241525395-3txkzs"
		r.SetSessionID(sid)

		if !r.isWorkspacePath("/workspace/sxd/build.py") {
			t.Fatal("isWorkspacePath(/workspace/sxd/build.py) = false, want true")
		}

		ctx := context.Background()
		if _, err := r.Execute(ctx, "write_file", `{"path":"/workspace/sxd/build.py","content":"print(1)"}`); err != nil {
			t.Fatalf("write_file abs: %v", err)
		}
		want := filepath.Join(root, "agt_test", "sessions", sid, "sxd", "build.py")
		if b, err := os.ReadFile(want); err != nil || string(b) != "print(1)" {
			t.Fatalf("abs write did not land at %s: %v %q", want, err, string(b))
		}

		// Model sometimes echoes the session key as a subdir under /workspace
		// ("/workspace/<sid>/sxd/...") — in a loose chat that must round-trip
		// to the same session file rather than nesting a phantom <sid>/ dir.
		if _, err := r.Execute(ctx, "write_file", `{"path":"/workspace/`+sid+`/sxd/echo.py","content":"print(2)"}`); err != nil {
			t.Fatalf("write_file abs with sid: %v", err)
		}
		if b, err := os.ReadFile(filepath.Join(root, "agt_test", "sessions", sid, "sxd", "echo.py")); err != nil || string(b) != "print(2)" {
			t.Fatalf("sid-prefixed abs write nested a phantom dir: %v %q", err, string(b))
		}
		if out, err := r.Execute(ctx, "list_dir", `{"path":"/workspace/sxd"}`); err != nil || out == "" {
			t.Fatalf("list_dir abs: %v %q", err, out)
		}
	})

	t.Run("project chat maps to mount root", func(t *testing.T) {
		r, root := newScopedRegistry(t)
		sid := "s-1787700473713-ucrayk"
		r.SetProjectID("proj_1")
		r.SetSessionID(sid)

		ctx := context.Background()
		// /workspace is the project mount root in a project chat: a bare
		// /workspace/foo.txt addresses the project-shared layer, while
		// /workspace/<sid>/foo.txt addresses this chat's own dir.
		if _, err := r.Execute(ctx, "write_file", `{"path":"/workspace/shared.txt","content":"shared"}`); err != nil {
			t.Fatalf("write shared abs: %v", err)
		}
		if b, err := os.ReadFile(filepath.Join(root, "agt_test", "projects", "proj_1", "shared.txt")); err != nil || string(b) != "shared" {
			t.Fatalf("project shared abs write: %v %q", err, string(b))
		}

		if _, err := r.Execute(ctx, "write_file", `{"path":"/workspace/`+sid+`/mine.txt","content":"mine"}`); err != nil {
			t.Fatalf("write own abs: %v", err)
		}
		if b, err := os.ReadFile(filepath.Join(root, "agt_test", "projects", "proj_1", sid, "mine.txt")); err != nil || string(b) != "mine" {
			t.Fatalf("project session abs write: %v %q", err, string(b))
		}

		// Sibling session dirs via /workspace stay off-limits, same as ../<sid>.
		if _, err := r.Execute(ctx, "write_file", `{"path":"/workspace/s-1786792934517-vl5w38/x.txt","content":"nope"}`); err == nil {
			t.Fatal("sibling session write via /workspace: want error")
		}

		// ReachabilityVerdict must judge /workspace/... against the project
		// mount root (visibleRoot), not reject it as a foreign host path.
		r.SetVisibleRoot(filepath.Join(root, "agt_test", "projects", "proj_1"))
		if vis, _ := r.ReachabilityVerdict("/workspace/shared.txt"); !vis {
			t.Fatal("ReachabilityVerdict(/workspace/shared.txt) = false, want true")
		}
	})
}
