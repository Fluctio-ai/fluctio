package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/store"
)

// Route-shape regression: chat is per-agent (/v1/{agentID}/...) and the
// root /v1/chat/completions route is gone. authMiddleware 401s before
// anything else (authResolver is nil here), so a 401 proves the pattern
// matched, while an unmatched path falls through to mux's plain 404.
func TestPerAgentRouteShapes(t *testing.T) {
	s := NewServer(nil, nil, nil)
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)

	get := func(method, target string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, target, strings.NewReader(`{"messages":[]}`)))
		return w
	}

	if w := get("POST", "/v1/agt_x/chat/completions"); w.Code != 401 {
		t.Fatalf("POST /v1/agt_x/chat/completions: status = %d, want 401 (route matched)", w.Code)
	}
	if w := get("GET", "/v1/agt_x/models"); w.Code != 401 {
		t.Fatalf("GET /v1/agt_x/models: status = %d, want 401 (route matched)", w.Code)
	}
	// Root chat route is gone. In the api-only mux below, the OPTIONS
	// /v1/ subtree answers 405 for POST (the real setup mux layers its
	// /v1/ apiNotFound on top → JSON 404). Either way: no chat handler,
	// so a 401 (auth gate reached) would be the regression.
	if w := get("POST", "/v1/chat/completions"); w.Code == 401 || w.Code == 200 {
		t.Fatalf("POST /v1/chat/completions: status = %d, root route still exists?", w.Code)
	}
	// Unknown per-agent path: same 405-vs-404 mux artifact as above
	// (OPTIONS /v1/ subtree in the bare mux; apiNotFound JSON in prod).
	// Either way there is no GET route — 401/200 would be a regression.
	if w := get("GET", "/v1/agt_x/unknown"); w.Code == 401 || w.Code == 200 {
		t.Fatalf("GET /v1/agt_x/unknown: status = %d, unexpected route match", w.Code)
	}
}

// The model list is the OpenAI projection of the agent's sessions:
// "default" always first, then api-channel conversations keyed by their
// ChatID (the model string callers address) — internal opaque session
// keys and other channels' rows are not listed. Capped at modelsListCap.
func TestBuildModelsList(t *testing.T) {
	mk := func(key, channel, chatID string) store.SessionMeta {
		return store.SessionMeta{Key: key, Channel: channel, ChatID: chatID}
	}

	metas := []store.SessionMeta{
		mk("s-1", "api", "default"), // dedupes with the constant
		mk("s-2", "api", "app:conv1"),
		mk("s-3", "web", "web-key"), // other channel → not listed
		mk("s-4", "api", ""),        // no chatID → not listed
	}
	list := buildModelsList(metas)
	if len(list) != 2 || list[0].ID != defaultSessionKey || list[1].ID != "app:conv1" {
		t.Fatalf("list wrong: %+v", list)
	}
	for _, e := range list {
		if e.Object != "model" {
			t.Fatalf("entry %q: object = %q, want model", e.ID, e.Object)
		}
	}

	empty := buildModelsList(nil)
	if len(empty) != 1 || empty[0].ID != defaultSessionKey {
		t.Fatalf("empty lister: %+v, want just default", empty)
	}

	many := make([]store.SessionMeta, modelsListCap+10)
	for i := range many {
		many[i] = mk(fmt.Sprintf("s-%04d", i), "api", fmt.Sprintf("conv-%04d", i))
	}
	if got := len(buildModelsList(many)); got != modelsListCap {
		t.Fatalf("cap: len = %d, want %d", got, modelsListCap)
	}
}

// Without an identity in the context the handler answers 401 at the
// userSpaceFor gate — the point here is ordering: auth fails before any
// store access. (The nil-lister fallback row shape is covered by
// TestBuildModelsList's empty case.)
func TestHandleListModelsRequiresIdentity(t *testing.T) {
	s := &Server{}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/v1/agt_x/models", nil)
	r.SetPathValue("agentID", "agt_x")
	s.HandleListModels(w, r)
	if w.Code != 401 {
		t.Fatalf("no identity: status = %d, want 401", w.Code)
	}
}
