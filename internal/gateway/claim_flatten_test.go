package gateway

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fluctio-ai/fluctio/internal/agent"
	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/store"
	"github.com/fluctio-ai/fluctio/internal/taskqueue"
)

// TestClaimFromIMBindsSenderPlatformID drives the real inbound seam with a
// QQ-shaped C2C /claim (no OwnerUserID, UserID = the sender's openid) and
// asserts Admins["qq"] ends up with that openid, not the flattened owner:
// the QQ adapter's claim gate compares the raw openid against this list, so
// an owner id there drops every later message from the sender at the
// adapter (Debug level) before it reaches the agent.
func TestClaimFromIMBindsSenderPlatformID(t *testing.T) {
	t.Setenv("FLUCTIO_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	const owner, agentID, account, openid = "u_owner", "agt_claim", "qq_bot", "QQ_OPENID"
	st := newSharedTargetStore(t)
	if err := st.SaveAgent(ctx, &store.AgentRecord{ID: agentID, UserID: owner, Name: agentID}); err != nil {
		t.Fatalf("save agent: %v", err)
	}
	if err := st.SaveChannel(ctx, &store.ChannelRecord{
		Type: "qq", AccountID: account, UserID: owner, AgentID: agentID, Enabled: true,
	}); err != nil {
		t.Fatalf("save channel: %v", err)
	}
	code, err := st.CreateIMClaim(ctx, agentID, "qq", "")
	if err != nil {
		t.Fatalf("mint claim code: %v", err)
	}

	home := t.TempDir()
	mb := bus.New()
	mgr, err := agent.NewManager(
		[]config.ResolvedAgent{{ID: agentID, UserID: owner, Home: home, Workspace: home, Model: "test/model", MaxTokens: 1024}},
		nil, mb, agent.WithUserID(owner), agent.WithDataStore(st),
	)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	replies := make(chan string, 1)
	g := &Gateway{
		bus:   mb,
		store: st,
		users: newUserSpaceRegistry(mb, st, nil, nil, nil, nil, nil),
		taskQueue: taskqueue.NewQueue(1, time.Minute, func(ctx context.Context, task *taskqueue.Task) (string, error) {
			reply := mgr.AgentByID(task.AgentID).HandleMessage(ctx, task.Message)
			replies <- reply
			return reply, nil
		}),
	}
	t.Cleanup(g.taskQueue.Stop)
	g.users.spaces[owner] = &userSpaceEntry{
		space:    &UserSpace{UserID: owner, Config: &config.Config{}, Agents: mgr},
		lastUsed: time.Now(),
	}
	go g.processInbound(ctx)

	mb.Inbound <- bus.InboundMessage{
		Channel: "qq", AccountID: account, ChatID: openid, UserID: openid,
		PeerKind: "dm", MessageID: "m-claim", Text: "/claim " + code,
	}
	select {
	case reply := <-replies:
		if !strings.Contains(reply, "已将你绑定") {
			t.Fatalf("/claim reply = %q, want the binding confirmation", reply)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("/claim turn did not run")
	}

	cfg, ok := makeStoreFirstAgentFileLoader(st)(agentID, "")
	if !ok {
		t.Fatal("agent config not readable after /claim")
	}
	if got := cfg.Admins["qq"]; !slices.Contains(got, openid) {
		t.Fatalf("Admins[\"qq\"] = %v after /claim, want it to contain the sender openid %q — the QQ claim gate keys on the raw openid", got, openid)
	}
}
