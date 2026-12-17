package setup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fluctio-ai/fluctio/internal/agent"
	"github.com/fluctio-ai/fluctio/internal/api"
	"github.com/fluctio-ai/fluctio/internal/auth"
	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

type steerScriptProvider struct {
	mu        sync.Mutex
	calls     int
	sawSteer  bool
	finalDone chan struct{}
	doneOnce  sync.Once
}

func (p *steerScriptProvider) Chat(ctx context.Context, messages []provider.Message, tools []provider.Tool, model string, maxTokens int, temperature float64) (*provider.Response, error) {
	return nil, nil
}

func (p *steerScriptProvider) ChatStream(ctx context.Context, messages []provider.Message, tools []provider.Tool, model string, maxTokens int, temperature float64) (*provider.StreamReader, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	for _, m := range messages {
		if m.Role == "user" && strings.Contains(m.Content, "also check the logs") {
			p.sawSteer = true
		}
	}
	p.mu.Unlock()

	ch := make(chan provider.StreamChunk, 1)
	if call == 1 {
		ch <- provider.StreamChunk{
			Done: true,
			ToolCalls: []provider.ToolCall{{
				ID:   "tc-slow-1",
				Type: "function",
				Function: provider.FunctionCall{
					Name:      "slow_probe",
					Arguments: "{}",
				},
			}},
		}
	} else {
		ch <- provider.StreamChunk{Content: "finished both", Done: true}
		p.doneOnce.Do(func() { close(p.finalDone) })
	}
	close(ch)
	return provider.NewStreamReader(ch), nil
}

type steerTestResolver struct {
	mgr *agent.Manager
}

func (r *steerTestResolver) UserSpaceFor(string) (*api.UserSpaceView, error) {
	return &api.UserSpaceView{UserID: "u1", Agents: r.mgr}, nil
}
func (r *steerTestResolver) LocalAgentManager() *agent.Manager { return r.mgr }
func (r *steerTestResolver) IsCloudMode() bool                 { return false }

// TestChatStreamMidTurnSendDoesNotCancelRunningTurn pins the steering
// contract: a second /api/chat/stream arriving while the session's turn is
// still executing a tool must NOT cancel that turn — the message is folded
// into the running loop (or queued behind it), never killing the work.
func TestChatStreamMidTurnSendDoesNotCancelRunningTurn(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("FLUCTIO_HOME", tmp)

	prov := &steerScriptProvider{finalDone: make(chan struct{})}
	mgr, err := agent.NewManager([]config.ResolvedAgent{{
		ID:                "agt_steer",
		UserID:            "u1",
		Home:              filepath.Join(tmp, "agents", "agt_steer", "agent"),
		Workspace:         filepath.Join(tmp, "workspaces", "agt_steer"),
		Model:             "mock/mock-1",
		MaxTokens:         1024,
		MaxToolIterations: 8,
	}}, prov, bus.New(), agent.WithUserID("u1"))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ag := mgr.AgentByID("agt_steer")
	if ag == nil {
		t.Fatal("agent not loaded")
	}

	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})
	toolCancelled := make(chan struct{}, 1)
	ag.Registry().Register("slow_probe", "test slow tool", map[string]any{"type": "object"},
		func(ctx context.Context, _ json.RawMessage) (string, error) {
			close(toolStarted)
			select {
			case <-releaseTool:
				return "probe ok", nil
			case <-ctx.Done():
				toolCancelled <- struct{}{}
				return "", ctx.Err()
			}
		})

	srv := &Server{userResolver: &steerTestResolver{mgr: mgr}}
	newReq := func(msg string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/chat/stream",
			strings.NewReader(`{"agentId":"agt_steer","sessionId":"s-steer-1","message":`+jsonString(msg)+`}`))
		return r.WithContext(auth.WithIdentity(r.Context(), auth.Identity{UserID: "u1", Role: "super_admin", AuthMethod: "session"}))
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		srv.handleChatStream(httptest.NewRecorder(), newReq("run the probe"))
	}()

	select {
	case <-toolStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("slow_probe did not start")
	}

	// Second send while the tool is still running.
	wg.Add(1)
	go func() {
		defer wg.Done()
		srv.handleChatStream(httptest.NewRecorder(), newReq("also check the logs"))
	}()

	// Give the second handler a moment to reach its supersede/steer branch.
	time.Sleep(100 * time.Millisecond)
	close(releaseTool)

	select {
	case <-toolCancelled:
		t.Fatal("second /api/chat/stream cancelled the in-flight turn's tool")
	case <-prov.finalDone:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not finish")
	}
	wg.Wait()

	prov.mu.Lock()
	saw := prov.sawSteer
	prov.mu.Unlock()
	if !saw {
		t.Fatal("mid-turn message was not folded into the running turn's LLM context")
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
