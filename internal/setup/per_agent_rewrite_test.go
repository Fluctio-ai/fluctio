package setup

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The /{agentID}/v1/... alias (clients that auto-append "/v1" to a bare
// base_url) must rewrite onto the canonical /v1/{agentID}/... routes,
// while /api/*, /v1/* and unknown paths pass through untouched.
func TestPerAgentV1Rewrite(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/agt1/chat/completions", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("chat")) })
	mux.HandleFunc("GET /v1/agt1/models", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("models")) })
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("api")) })
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("spa")) })
	h := perAgentV1Rewrite(mux)

	get := func(method, target string) string {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, target, strings.NewReader(`{}`)))
		return w.Body.String()
	}

	if got := get("POST", "/agt1/v1/chat/completions"); got != "chat" {
		t.Fatalf("alias chat: %q, want chat", got)
	}
	if got := get("GET", "/agt1/v1/models"); got != "models" {
		t.Fatalf("alias models: %q, want models", got)
	}
	if got := get("POST", "/v1/agt1/chat/completions"); got != "chat" {
		t.Fatalf("canonical chat: %q, want chat", got)
	}
	// /api/ must never be rewritten even when the rest looks like the
	// alias shape — the dashboard API wins on its literal prefix.
	if got := get("GET", "/api/v1/models"); got != "api" {
		t.Fatalf("/api passthrough: %q, want api", got)
	}
	// Unknown alias-shaped paths fall through (SPA), no rewrite.
	if got := get("GET", "/agt1/v1/unknown"); got != "spa" {
		t.Fatalf("alias unknown: %q, want spa", got)
	}
	if got := get("GET", "/f/tok/v1/models"); got != "spa" {
		t.Fatalf("/f passthrough: %q, want spa", got)
	}
}
