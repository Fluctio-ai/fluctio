package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/sandbox"
	"github.com/fluctio-ai/fluctio/internal/workspace"
)

// recordingPool captures sandbox teardowns so the delete path can assert
// the chat's container is released along with its files.
type recordingPool struct {
	sandbox.ExecutorPool
	released []string
}

func (p *recordingPool) Release(agentID, projectID, sessionID string) error {
	p.released = append(p.released, agentID+"/"+projectID+"/"+sessionID)
	return nil
}

// TestDeleteWebChatSessionPurgesWorkspace is the orphan-file regression:
// deleting a chat must take its workspace subtree with it — the DB rows
// going away used to leave every produced file behind forever.
func TestDeleteWebChatSessionPurgesWorkspace(t *testing.T) {
	ctx := context.Background()
	ag, _, _, key := newRewindAgent(t)
	ws := workspace.NewLocalFS(t.TempDir())
	ag.workspaceStore = ws
	pool := &recordingPool{}
	ag.sandboxPool = pool

	const agent = rewindTestAgentID
	put := func(pid, sid, path string) {
		t.Helper()
		if err := ws.Put(ctx, agent, pid, sid, path, strings.NewReader("x"), 1, ""); err != nil {
			t.Fatalf("Put %s: %v", path, err)
		}
	}
	put("", key, "out.txt")
	put("", "s-other", "keep.txt")
	put("proj_1", "s-other", "project.txt")

	if err := ag.DeleteWebChatSession(ctx, key); err != nil {
		t.Fatalf("DeleteWebChatSession: %v", err)
	}

	root := ws.Root()
	if _, err := os.Stat(filepath.Join(root, agent, "sessions", key)); !os.IsNotExist(err) {
		t.Errorf("deleted chat's workspace dir still present (err=%v)", err)
	}
	for _, rel := range []string{"sessions/s-other/keep.txt", "projects/proj_1/s-other/project.txt"} {
		if _, err := os.Stat(filepath.Join(root, agent, filepath.FromSlash(rel))); err != nil {
			t.Errorf("unrelated file %s should survive: %v", rel, err)
		}
	}
	if len(pool.released) != 1 || pool.released[0] != agent+"//"+key {
		t.Errorf("sandbox release = %v, want exactly one release for the deleted chat", pool.released)
	}
}
