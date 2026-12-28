package skills

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/workspace"
)

// noFullListStore fails the call the moment something full-lists the
// agent root. Regression guard for the skills paths: hydrate / delete /
// remote-name listing must use prefix listing, never
// Store.List(owner, "", "") — the latter walks every session's and
// project's workspace files, which on a large store cost tens of
// seconds per call (once per turn via the agent loop's skill refresh).
type noFullListStore struct {
	*workspace.LocalFS
}

func (s *noFullListStore) List(ctx context.Context, agentID, projectID, sessionID string) ([]workspace.ObjectInfo, error) {
	return nil, fmt.Errorf("full agent-root List is forbidden here; use Store.ListPrefixes")
}

func newSkillStore(t *testing.T) *noFullListStore {
	t.Helper()
	ctx := context.Background()
	store := &noFullListStore{LocalFS: workspace.NewLocalFS(t.TempDir())}
	const owner = "agt_1"
	put := func(p string) {
		t.Helper()
		if err := store.Put(ctx, owner, "", "", p, strings.NewReader("x"), 1, ""); err != nil {
			t.Fatalf("Put %s: %v", p, err)
		}
	}
	put("skills/a/SKILL.md")
	put("skills/a/scripts/run.py")
	put("skills/b/SKILL.md")
	put("sessions/big/venv/lib/site-packages/x.py") // must never be walked
	return store
}

func TestHydrateSkillsDownUsesPrefixListing(t *testing.T) {
	ctx := context.Background()
	store := newSkillStore(t)

	dst := t.TempDir()
	if err := HydrateSkillsDown(ctx, store, "agt_1", dst); err != nil {
		t.Fatalf("HydrateSkillsDown: %v", err)
	}
	for _, want := range []string{"a/SKILL.md", "a/scripts/run.py", "b/SKILL.md"} {
		if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(want))); err != nil {
			t.Fatalf("hydrated file %s missing: %v", want, err)
		}
	}
}

func TestDeleteAndListRemoteSkillsUsePrefixListing(t *testing.T) {
	ctx := context.Background()
	store := newSkillStore(t)

	if err := DeleteSkillUp(ctx, store, "agt_1", "a"); err != nil {
		t.Fatalf("DeleteSkillUp: %v", err)
	}
	names, err := ListRemoteSkillNames(ctx, store, "agt_1")
	if err != nil {
		t.Fatalf("ListRemoteSkillNames: %v", err)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"b"}) {
		t.Fatalf("remote skills after delete = %v, want [b]", names)
	}
}
