package workspace

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// TestLocalFSListPrefixes covers the scoped-walk + enumeration-only
// dependency-tree pruning contract of Store.ListPrefixes.
func TestLocalFSListPrefixes(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	fs := NewLocalFS(root)
	const agt = "agt_1"
	put := func(p, body string) {
		t.Helper()
		if err := fs.Put(ctx, agt, "", "", p, strings.NewReader(body), int64(len(body)), ""); err != nil {
			t.Fatalf("Put %s: %v", p, err)
		}
	}
	put("skills/a/SKILL.md", "a")
	put("sessions/s1/notes.md", "n")
	put("sessions/s1/data/keep.txt", "k")
	put("sessions/s1/venv/pyvenv.cfg", "[venv]")
	put("sessions/s1/venv/bin/python", "elf")
	put("sessions/s1/venv/lib/site-packages/pkg/mod.py", "m")
	put("sessions/s1/__pycache__/mod.cpython-311.pyc", "c")
	// A pyvenv.cfg without the bin/Scripts/lib subtree a real venv has
	// must NOT hide its directory.
	put("sessions/s1/marker-only/pyvenv.cfg", "x")
	put("sessions/s1/marker-only/readme.md", "r")
	put("sessions/s2/other.md", "o")
	put("projects/p1/s1/chart.png", "img")
	put("projects/p1/shared/course.md", "md")

	paths := func(objs []ObjectInfo, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatalf("ListPrefixes: %v", err)
		}
		out := make([]string, 0, len(objs))
		for _, o := range objs {
			out = append(out, o.Path)
		}
		slices.Sort(out)
		return out
	}

	t.Run("session prefix lists only that subtree, agent-relative", func(t *testing.T) {
		got := paths(fs.ListPrefixes(ctx, agt, "sessions/s1/"))
		want := []string{
			"sessions/s1/data/keep.txt",
			"sessions/s1/marker-only/pyvenv.cfg",
			"sessions/s1/marker-only/readme.md",
			"sessions/s1/notes.md",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("trailing slash optional", func(t *testing.T) {
		got := paths(fs.ListPrefixes(ctx, agt, "skills"))
		if !slices.Equal(got, []string{"skills/a/SKILL.md"}) {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("project prefix returns the subtree", func(t *testing.T) {
		// The primitive returns the whole subtree; for project chats the
		// walk reaches sibling chat dirs too — the files handler drops
		// those via acceptPath.
		got := paths(fs.ListPrefixes(ctx, agt, "projects/p1/"))
		want := []string{
			"projects/p1/s1/chart.png",
			"projects/p1/shared/course.md",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("empty prefix = whole root minus dependency trees", func(t *testing.T) {
		got := paths(fs.ListPrefixes(ctx, agt, ""))
		for _, p := range got {
			if strings.Contains(p, "venv/bin") || strings.Contains(p, "venv/lib") || strings.Contains(p, "__pycache__") {
				t.Fatalf("dependency tree leaked into enumeration: %s", p)
			}
		}
		for _, want := range []string{
			"skills/a/SKILL.md",
			"sessions/s1/notes.md",
			"sessions/s1/marker-only/pyvenv.cfg",
			"sessions/s2/other.md",
			"projects/p1/shared/course.md",
		} {
			if !slices.Contains(got, want) {
				t.Fatalf("regular file %s missing from %v", want, got)
			}
		}
	})

	t.Run("scoped List still returns venv files for snapshot/restore", func(t *testing.T) {
		// Enumeration prunes venvs; the storage primitives must not —
		// sandbox snapshot/hydrate persist and restore them.
		objs, err := fs.List(ctx, agt, "", "s1")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		var found bool
		for _, o := range objs {
			if o.Path == "venv/bin/python" {
				found = true
			}
		}
		if !found {
			t.Fatalf("scoped List lost venv files: %+v", objs)
		}
	})
}
