package setup

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/store"
	"github.com/fluctio-ai/fluctio/internal/workspace"
)

// filesSpyStore fails on a full agent-root List: the files endpoints must
// scope their walk to the requested session/project subtrees via
// Store.ListPrefixes.
type filesSpyStore struct {
	*workspace.LocalFS
}

func (s *filesSpyStore) List(ctx context.Context, agentID, projectID, sessionID string) ([]workspace.ObjectInfo, error) {
	return nil, fmt.Errorf("full agent-root List is forbidden here; use Store.ListPrefixes")
}

func extractFilePaths(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["files"].([]any)
	if !ok {
		t.Fatalf("files missing in response: %v", body)
	}
	out := make([]string, 0, len(raw))
	for _, e := range raw {
		m, ok := e.(map[string]any)
		if !ok {
			continue
		}
		if p, ok := m["path"].(string); ok {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func TestAgentFileListScopedWalk(t *testing.T) {
	ctx := context.Background()
	var fs *workspace.LocalFS
	s, baseURL, token := bootRouteTestServer(t, func(sv *Server) {
		fs = workspace.NewLocalFS(t.TempDir())
		sv.SetWorkspaceStore(&filesSpyStore{LocalFS: fs})
	})
	if err := s.dataStore.SaveAgent(ctx, &store.AgentRecord{ID: "agt_files", Name: "files"}); err != nil {
		t.Fatalf("SaveAgent: %v", err)
	}
	put := func(p string) {
		t.Helper()
		if err := fs.Put(ctx, "agt_files", "", "", p, strings.NewReader("x"), 1, ""); err != nil {
			t.Fatalf("Put %s: %v", p, err)
		}
	}
	put("projects/p1/a.txt")
	put("sessions/s9/leak.txt")
	put("projects/p1/venv/pyvenv.cfg")
	put("projects/p1/venv/lib/site-packages/x.py")

	t.Run("project scope walks only the project subtree", func(t *testing.T) {
		code, body := routeDo(t, baseURL, token, http.MethodGet, "/api/agents/agt_files/files?projectId=p1", nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d, body = %v", code, body)
		}
		// A full agent-root List would trip the spy store and 500 here;
		// sibling-session files must be absent either way.
		if got := extractFilePaths(t, body); !slices.Equal(got, []string{"projects/p1/a.txt"}) {
			t.Fatalf("files = %v", got)
		}
	})

	t.Run("agent-wide walk prunes virtualenvs", func(t *testing.T) {
		code, body := routeDo(t, baseURL, token, http.MethodGet, "/api/agents/agt_files/files", nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d, body = %v", code, body)
		}
		got := extractFilePaths(t, body)
		want := []string{"projects/p1/a.txt", "sessions/s9/leak.txt"}
		if !slices.Equal(got, want) {
			t.Fatalf("files = %v, want %v", got, want)
		}
	})

	t.Run("reject scope answers empty", func(t *testing.T) {
		// Unresolvable sessionId → reject scope → empty file list. The spy
		// store would 500 any full agent-root List, so a regression back
		// to the pre-scope walk cannot slip through here either.
		code, body := routeDo(t, baseURL, token, http.MethodGet, "/api/agents/agt_files/files?sessionId=does-not-exist", nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d, body = %v", code, body)
		}
		if got := extractFilePaths(t, body); len(got) != 0 {
			t.Fatalf("files = %v, want empty", got)
		}
	})
}
