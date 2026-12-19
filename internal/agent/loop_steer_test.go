package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/provider"
	"github.com/fluctio-ai/fluctio/internal/session"
	"github.com/fluctio-ai/fluctio/internal/store"
)

// TestAppendSteerAddsNudgeAfterBatch verifies the steering wrap: the LLM
// message slice ends with a system nudge marking the batch as mid-task
// additions, while the persisted session history keeps only the raw user
// text (clean replay / next-turn context).
func TestAppendSteerAddsNudgeAfterBatch(t *testing.T) {
	mgr := session.NewManager(t.TempDir())
	a := &Agent{name: "agent-appendsteer-test", sessions: mgr}
	sess := mgr.Get(sessionTriple(bus.InboundMessage{Channel: "web", ChatID: "chat-steer-1"}, ""))

	messages := []provider.Message{{Role: "assistant", Content: "working"}}
	messages = a.appendSteer(context.Background(), sess, messages, []provider.Message{
		{Role: "user", Content: "also add the unit tests"},
		{Role: "user", Content: "and keep the naming"},
	})

	// Slice: raw steers then exactly one trailing nudge.
	if n := len(messages); n != 4 {
		t.Fatalf("expected 4 messages (1 assistant + 2 steers + 1 nudge), got %d", n)
	}
	if messages[1].Content != "also add the unit tests" || messages[2].Content != "and keep the naming" {
		t.Fatalf("steer text mutated in LLM slice: %q %q", messages[1].Content, messages[2].Content)
	}
	tail := messages[3]
	if tail.Role != "system" {
		t.Fatalf("expected trailing system nudge, got role=%q", tail.Role)
	}
	if !strings.Contains(tail.Content, "while you were working") {
		t.Fatalf("nudge missing mid-task marker: %q", tail.Content)
	}

	// History: raw steers persisted, no nudge leak.
	hist := sess.GetMessages()
	if n := len(hist); n != 2 {
		t.Fatalf("expected 2 persisted messages, got %d: %+v", n, hist)
	}
	for _, m := range hist {
		if m.Role != "user" || strings.Contains(m.Content, "while you were working") {
			t.Fatalf("history must keep raw user text only, got %+v", m)
		}
	}
}

// TestHandleMessageStreamSteersAndPersistsBeforeReturn pins the OpenAI
// /v1 streaming loop: mid-turn steers fold in between tool rounds, and
// the final assistant message is persisted BEFORE HandleMessageStream
// returns its StreamReader (turnMu / EndTurn must not release early).
func TestHandleMessageStreamSteersAndPersistsBeforeReturn(t *testing.T) {
	t.Setenv("FLUCTIO_HOME", t.TempDir())
	home := t.TempDir()
	prov := &scriptedProvider{script: []provider.Response{
		{ToolCalls: []provider.ToolCall{{
			ID: "tc-stream-1", Type: "function",
			Function: provider.FunctionCall{Name: "stream_slow", Arguments: "{}"},
		}}},
		{Content: "stream answer"},
	}}
	a := NewAgent(config.ResolvedAgent{
		ID: "stream-steer", Home: home, Workspace: home, Model: "test/model",
		MaxTokens: 1024, MaxToolIterations: 4,
	}, prov, nil, home)

	started := make(chan struct{})
	release := make(chan struct{})
	a.Registry().Register("stream_slow", "slow", map[string]any{"type": "object"},
		func(context.Context, json.RawMessage) (string, error) {
			close(started)
			<-release
			return "ok", nil
		})

	type result struct{ sr *provider.StreamReader }
	resCh := make(chan result, 1)
	go func() {
		resCh <- result{a.HandleMessageStream(context.Background(), bus.InboundMessage{
			Channel: "web", ChatID: "chat-s1", Text: "start",
		})}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("stream_slow did not start")
	}
	if !a.SteerWeb("chat-s1", "", "stream steer", nil) {
		t.Fatal("SteerWeb returned false during HandleMessageStream tool round")
	}
	close(release)

	var sr *provider.StreamReader
	select {
	case r := <-resCh:
		sr = r.sr
	case <-time.After(5 * time.Second):
		t.Fatal("HandleMessageStream did not return")
	}

	sess := a.sessions.Get("web", "", "chat-s1", "")
	if sess.TurnInFlight() {
		t.Fatal("turn still marked in-flight after HandleMessageStream returned")
	}
	hist := sess.GetMessages()
	if len(hist) == 0 || hist[len(hist)-1].Role != "assistant" || hist[len(hist)-1].Content != "stream answer" {
		t.Fatalf("assistant reply must be persisted before returning StreamReader, got %+v", hist)
	}
	if prov.calls() != 2 {
		t.Fatalf("expected 2 LLM calls, got %d", prov.calls())
	}
	sawSteer := false
	for _, m := range prov.request(1) {
		if m.Role == "user" && m.Content == "stream steer" {
			sawSteer = true
		}
	}
	if !sawSteer {
		t.Fatal("HandleMessageStream did not fold steer into the next LLM round")
	}
	var out strings.Builder
	for {
		chunk, ok := sr.Next()
		if !ok {
			break
		}
		out.WriteString(chunk.Content)
	}
	if out.String() != "stream answer" {
		t.Fatalf("streamed content = %q", out.String())
	}
}

// TestSteerInboundCrossChannelRejectedOnSharedSession pins the shared-
// identity routing rule: a WeChat message arriving while a web-originated
// turn runs on the SAME (shared) session must NOT fold into it — the
// running turn delivers through its own channel, so the WeChat answer
// would land on the app and never reach WeChat. SteerInbound returns
// false so the gateway falls back to taskQueue.Submit (queued turn,
// reply routed back to WeChat). A steer from the turn's own origin still
// folds.
func TestSteerInboundCrossChannelRejectedOnSharedSession(t *testing.T) {
	t.Setenv("FLUCTIO_HOME", t.TempDir())
	home := t.TempDir()
	prov := &scriptedProvider{script: []provider.Response{
		{ToolCalls: []provider.ToolCall{{
			ID: "tc-shared-1", Type: "function",
			Function: provider.FunctionCall{Name: "shared_slow", Arguments: "{}"},
		}}},
		{Content: "shared answer"},
	}}
	a := NewAgent(config.ResolvedAgent{
		ID: "shared-steer", Home: home, Workspace: home, Model: "test/model",
		MaxTokens: 1024, MaxToolIterations: 4,
	}, prov, nil, home)
	// Store-backed sessions: file-backed mode re-mints a key on every Get
	// for non-web triples, so the running turn and a later SteerInbound
	// would land on different Session objects and the test would pin
	// file-backed behavior instead of the shared-session routing rule
	// (production resolves the active key through the store).
	db, err := store.NewDBStore("sqlite", filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	a.sessions = session.NewManagerWithStoreForUser(t.TempDir(), session.NewStoreAdapter(db, ""), "", "shared-steer")

	started := make(chan struct{})
	release := make(chan struct{})
	a.Registry().Register("shared_slow", "slow", map[string]any{"type": "object"},
		func(context.Context, json.RawMessage) (string, error) {
			close(started)
			<-release
			return "ok", nil
		})

	// Web turn on the shared session (HandleWebChatStream resolves the
	// session through recoverWebTriple → ("shared", "", owner) — the same
	// triple a SharedIdentity WeChat inbound converges on).
	resCh := make(chan *provider.StreamReader, 1)
	go func() {
		resCh <- a.HandleMessageStream(context.Background(), bus.InboundMessage{
			Channel: "shared", ChatID: "owner-1", Text: "start",
		})
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("shared_slow did not start")
	}

	// WeChat inbound with SharedIdentity converges on the shared triple…
	wechatMsg := bus.InboundMessage{
		Channel: "wechat", AccountID: "wx_bot", ChatID: "o9xxx@im.wechat",
		UserID: "owner-1", SharedIdentity: true, Text: "from wechat",
	}
	if s, _, _ := wechatMsg.SessionTriple(); s != "shared" {
		t.Fatalf("expected SessionTriple to converge on shared, got %q", s)
	}
	// …but must NOT fold into the running web turn.
	if a.SteerInbound(wechatMsg, wechatMsg.Text) {
		t.Fatal("SteerInbound from wechat must be rejected during a web-originated turn")
	}
	// A steer matching the turn's own origin still folds.
	if !a.SteerInbound(bus.InboundMessage{Channel: "shared", ChatID: "owner-1", Text: "from web"}, "from web") {
		t.Fatal("SteerInbound from the turn's own origin should fold")
	}
	close(release)
	select {
	case <-resCh:
	case <-time.After(5 * time.Second):
		t.Fatal("HandleMessageStream did not return")
	}
}
