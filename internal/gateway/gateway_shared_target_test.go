package gateway

import (
	"context"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/scope"
	"github.com/fluctio-ai/fluctio/internal/store"
)

func newSharedTargetStore(t *testing.T) *store.DBStore {
	t.Helper()
	db, err := store.NewDBStore("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// agentSharedDefaultChannel falls back to wechat with no configuration,
// and surfaces the sharedDefaultChannel override when the agent has one.
func TestAgentSharedDefaultChannel(t *testing.T) {
	ctx := context.Background()
	db := newSharedTargetStore(t)

	if got := agentSharedDefaultChannel(ctx, db, "agt_x"); got != "wechat" {
		t.Fatalf("default = %q, want wechat", got)
	}
	if err := scope.SaveSettingByScope(ctx, db, scope.Agent, "agt_x", "agents.defaults",
		map[string]interface{}{"sharedDefaultChannel": "qq"}); err != nil {
		t.Fatalf("save setting: %v", err)
	}
	if got := agentSharedDefaultChannel(ctx, db, "agt_x"); got != "qq" {
		t.Fatalf("configured default = %q, want qq", got)
	}
}

// With shared identity the sweep's archive leg targets the shared
// session (what web/app actually read) while the IM delivery keeps
// addressing the channel-local chat. Without shared identity the
// channel-local session key is returned as before.
func TestDeliverableTargetSharedIdentityArchivesIntoSharedSession(t *testing.T) {
	ctx := context.Background()
	db := newSharedTargetStore(t)
	const agentID = "agt_shared_target"

	// One enabled wechat binding with shared_identity on.
	if err := db.SaveChannel(ctx, &store.ChannelRecord{
		Type: "wechat", AccountID: "wx_bot", AgentID: agentID, Enabled: true, SharedIdentity: true,
	}); err != nil {
		t.Fatalf("save channel: %v", err)
	}
	// The pre-shared wechat conversation and the shared session.
	if err := db.SaveSession(ctx, agentID, "s-wechat-old", &store.SessionRecord{
		Channel: "wechat", AccountID: "wx_bot", ChatID: "o9openid@im.wechat",
	}); err != nil {
		t.Fatalf("save wechat session: %v", err)
	}
	if err := db.SaveSession(ctx, agentID, "s-shared-1", &store.SessionRecord{
		Channel: "shared", ChatID: "u_owner",
	}); err != nil {
		t.Fatalf("save shared session: %v", err)
	}

	acct, chat, key, ok := deliverableTargetForAgent(ctx, db, agentID, "wechat")
	if !ok {
		t.Fatal("expected a deliverable target")
	}
	if acct != "wx_bot" || chat != "o9openid@im.wechat" {
		t.Fatalf("delivery address = (%s, %s), want channel-local chat", acct, chat)
	}
	if key != "s-shared-1" {
		t.Fatalf("archive key = %q, want the shared session s-shared-1", key)
	}

	// Shared off: legacy behavior — archive into the channel session.
	if err := db.SaveChannel(ctx, &store.ChannelRecord{
		Type: "wechat", AccountID: "wx_bot", AgentID: agentID, Enabled: true, SharedIdentity: false,
	}); err != nil {
		t.Fatalf("resave channel: %v", err)
	}
	_, _, key, ok = deliverableTargetForAgent(ctx, db, agentID, "wechat")
	if !ok {
		t.Fatal("expected a deliverable target")
	}
	if key != "s-wechat-old" {
		t.Fatalf("archive key = %q, want the channel-local s-wechat-old", key)
	}
}
