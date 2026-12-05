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
