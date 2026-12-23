package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/fluctio-ai/fluctio/internal/agent"
	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/channels"
	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/store"
	"github.com/fluctio-ai/fluctio/internal/taskqueue"
)

func TestSharedIdentityGroupStaysOutOfSharedSession(t *testing.T) {
	t.Setenv("FLUCTIO_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	const owner, agentID, account = "u_owner", "agt_si_group", "qq_bot"
	st := newSharedTargetStore(t)
	if err := st.SaveAgent(ctx, &store.AgentRecord{ID: agentID, UserID: owner, Name: agentID}); err != nil {
		t.Fatalf("save agent: %v", err)
	}
	if err := st.SaveChannel(ctx, &store.ChannelRecord{
		Type: "qq", AccountID: account, UserID: owner, AgentID: agentID,
		Enabled: true, SharedIdentity: true,
	}); err != nil {
		t.Fatalf("save channel: %v", err)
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
	q, err := channels.NewQQChannel("app-x", "secret", account, mb)
	if err != nil {
		t.Fatalf("new qq channel: %v", err)
	}
	chanMgr := channels.NewManager(mb)
	chanMgr.Register(q)

	tasks := make(chan bus.InboundMessage, 2)
	g := &Gateway{
		bus:     mb,
		store:   st,
		chanMgr: chanMgr,
		users:   newUserSpaceRegistry(mb, st, nil, nil, nil, nil, nil),
		taskQueue: taskqueue.NewQueue(1, time.Minute, func(ctx context.Context, task *taskqueue.Task) (string, error) {
			tasks <- task.Message
			return "", nil
		}),
	}
	t.Cleanup(g.taskQueue.Stop)
	g.users.spaces[owner] = &userSpaceEntry{
		space: &UserSpace{
			UserID: owner,
			Config: &config.Config{Bindings: []config.Binding{{
				AgentID: agentID,
				Match:   config.Match{Channel: "qq", AccountID: account},
			}}},
			Agents: mgr,
		},
		lastUsed: time.Now(),
	}
	go g.processInbound(ctx)

	waitTask := func(what string) bus.InboundMessage {
		t.Helper()
		select {
		case msg := <-tasks:
			return msg
		case <-time.After(10 * time.Second):
			t.Fatalf("%s task did not run", what)
			return bus.InboundMessage{}
		}
	}

	mb.Inbound <- bus.InboundMessage{
		Channel: "qq", AccountID: account, ChatID: "OPENID", UserID: "OPENID",
		PeerKind: "dm", MessageID: "m-dm", Text: "hi",
	}
	dm := waitTask("dm")
	if ch, acc, cid := dm.SessionTriple(); ch != "shared" || acc != "" || cid != owner {
		t.Fatalf("DM triple = (%q, %q, %q), want (\"shared\", \"\", %q)", ch, acc, cid, owner)
	}

	mb.Inbound <- bus.InboundMessage{
		Channel: "qq", AccountID: account, ChatID: "GROUP1", UserID: "GROUP1",
		PeerKind: "group", Mentions: []string{"qqbot"}, MessageID: "m-grp", Text: "hi",
	}
	grp := waitTask("group")
	if ch, acc, cid := grp.SessionTriple(); ch != "qq" || acc != account || cid != "GROUP1" {
		t.Fatalf("group triple = (%q, %q, %q), want (\"qq\", %q, \"GROUP1\")", ch, acc, cid, account)
	}
}
