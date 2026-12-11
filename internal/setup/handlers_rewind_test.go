package setup

import (
	"net/http"
	"strings"
	"testing"
)

// TestRewindRoute pins the routing contract the mobile client's
// capability probe depends on: GET on the rewind path answers 405
// (the /api/ catch-all would otherwise answer 404, which clients read
// as "unsupported"), and POST validates/auths before reaching the agent.
// The rewind semantics themselves are covered by the agent/session/store
// tests — this harness has no real agent to resolve.
func TestRewindRoute(t *testing.T) {
	_, baseURL, token := bootRouteTestServer(t)
	path := "/api/chat/sessions/some-key/rewind"

	// Capability probe: unauthenticated GET must still answer 405 with
	// Allow: POST, no side effects.
	resp, err := setupRouteTestHTTPClient.Get(baseURL + path)
	if err != nil {
		t.Fatalf("GET probe: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET probe status = %d, want 405", resp.StatusCode)
	}
	if allow := resp.Header.Get("Allow"); allow != "POST" {
		t.Errorf("Allow = %q, want POST", allow)
	}

	// Missing agentId.
	code, out := routeDo(t, baseURL, token, "POST", path, strings.NewReader(`{"beforeSeq":0}`))
	if code != http.StatusBadRequest {
		t.Fatalf("missing agentId status = %d, want 400 (%v)", code, out)
	}

	// Unknown agent → owner gate answers 404.
	code, out = routeDo(t, baseURL, token, "POST", path, strings.NewReader(`{"agentId":"agt_missing","beforeSeq":0}`))
	if code != http.StatusNotFound {
		t.Fatalf("unknown agent status = %d, want 404 (%v)", code, out)
	}

	// No credentials → 401.
	req, err := http.NewRequest("POST", baseURL+path, strings.NewReader(`{"agentId":"agt_missing","beforeSeq":0}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	unauth, err := setupRouteTestHTTPClient.Do(req)
	if err != nil {
		t.Fatalf("unauthenticated POST: %v", err)
	}
	unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST status = %d, want 401", unauth.StatusCode)
	}
}

// TestBtwRoute pins the routing + validation contract of POST /api/chat/btw
// (same harness style as TestRewindRoute: wiring, not agent semantics —
// RunBTW's own behavior is covered by the agent-package tests).
func TestBtwRoute(t *testing.T) {
	_, baseURL, token := bootRouteTestServer(t)
	path := "/api/chat/btw"

	// GET probe: btw has no capability-probe registration (web-only
	// feature), so the /api/ catch-all answers 404 — that's the documented
	// shape here, unlike rewind which registers an explicit 405 for the
	// mobile client.
	resp, err := setupRouteTestHTTPClient.Get(baseURL + path)
	if err != nil {
		t.Fatalf("GET probe: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET probe status = %d, want 404", resp.StatusCode)
	}

	// Missing question → 400 before any agent resolution.
	code, out := routeDo(t, baseURL, token, "POST", path, strings.NewReader(`{"agentId":"a1","sessionId":"s1"}`))
	if code != http.StatusBadRequest {
		t.Fatalf("missing question status = %d, want 400 (%v)", code, out)
	}

	// Missing sessionId → 400 before any agent resolution. An empty key
	// would otherwise collapse onto the agent-wide btw mutex key "agent|".
	code, out = routeDo(t, baseURL, token, "POST", path, strings.NewReader(`{"agentId":"a1","question":"hi"}`))
	if code != http.StatusBadRequest {
		t.Fatalf("missing sessionId status = %d, want 400 (%v)", code, out)
	}

	// Unknown agent → owner gate answers 404.
	code, out = routeDo(t, baseURL, token, "POST", path, strings.NewReader(`{"agentId":"agt_missing","sessionId":"s1","question":"hi"}`))
	if code != http.StatusNotFound {
		t.Fatalf("unknown agent status = %d, want 404 (%v)", code, out)
	}

	// No credentials → 401.
	req, err := http.NewRequest("POST", baseURL+path, strings.NewReader(`{"agentId":"agt_missing","sessionId":"s1","question":"hi"}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	unauth, err := setupRouteTestHTTPClient.Do(req)
	if err != nil {
		t.Fatalf("unauthenticated POST: %v", err)
	}
	unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST status = %d, want 401", unauth.StatusCode)
	}
}
