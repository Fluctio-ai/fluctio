package gateway

import (
	"context"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/store"
)

func TestNormalizeSharedIdentityRepairsInconsistentRows(t *testing.T) {
	ctx := context.Background()
	dbs := newSharedTargetStore(t)

	rows := []store.ChannelRecord{
		{UserID: "u1", AgentID: "agt_1", Type: "wechat", AccountID: "wx_bot", Enabled: true, SharedIdentity: true},
		{UserID: "u1", AgentID: "agt_1", Type: "qq", AccountID: "app_1", Enabled: true},
		{UserID: "u1", AgentID: "agt_1", Type: "telegram", AccountID: "tg_1", Enabled: true},
		// Disabled rows belong to the agent's set too — the Context toggle
		// batch-updates them regardless of Enabled.
		{UserID: "u1", AgentID: "agt_1", Type: "line", AccountID: "ln_1", Enabled: false},
		{UserID: "u1", AgentID: "agt_2", Type: "discord", AccountID: "c_2", Enabled: true},
		{UserID: "u2", AgentID: "agt_1", Type: "slack", AccountID: "s_1", Enabled: true},
		// Empty-AgentID rows (user scope) have no agent-level toggle: a flag
		// on one of them must not spread to the others.
		{UserID: "u1", AgentID: "", Type: "wechat", AccountID: "wx_u", Enabled: true, SharedIdentity: true},
		{UserID: "u1", AgentID: "", Type: "discord", AccountID: "c_u", Enabled: true},
	}
	for i := range rows {
		if err := dbs.SaveChannel(ctx, &rows[i]); err != nil {
			t.Fatalf("save row %s/%s: %v", rows[i].Type, rows[i].AccountID, err)
		}
	}

	loaded, err := dbs.ListAllChannels(ctx)
	if err != nil {
		t.Fatalf("list channels: %v", err)
	}
	normalizeSharedIdentity(ctx, dbs, loaded)

	after, err := dbs.ListAllChannels(ctx)
	if err != nil {
		t.Fatalf("re-list channels: %v", err)
	}
	type key struct{ user, agent, chType, account string }
	got := make(map[key]bool, len(after))
	for _, r := range after {
		got[key{r.UserID, r.AgentID, r.Type, r.AccountID}] = r.SharedIdentity
	}
	want := map[key]bool{
		{"u1", "agt_1", "wechat", "wx_bot"}: true,
		{"u1", "agt_1", "qq", "app_1"}:      true,
		{"u1", "agt_1", "telegram", "tg_1"}: true,
		{"u1", "agt_1", "line", "ln_1"}:     true,
		{"u1", "agt_2", "discord", "c_2"}:   false,
		{"u2", "agt_1", "slack", "s_1"}:     false,
		{"u1", "", "wechat", "wx_u"}:        true,
		{"u1", "", "discord", "c_u"}:        false,
	}
	for k, w := range want {
		v, ok := got[k]
		if !ok {
			t.Fatalf("row %+v missing after normalize", k)
		}
		if v != w {
			t.Fatalf("row %+v SharedIdentity = %v, want %v", k, v, w)
		}
	}

	// Idempotence: a second pass over the repaired rows changes nothing.
	normalizeSharedIdentity(ctx, dbs, after)
	again, err := dbs.ListAllChannels(ctx)
	if err != nil {
		t.Fatalf("re-list after second pass: %v", err)
	}
	for _, r := range again {
		k := key{r.UserID, r.AgentID, r.Type, r.AccountID}
		if v, ok := got[k]; !ok || v != r.SharedIdentity {
			t.Fatalf("second pass changed row %+v: %v -> %v", k, v, r.SharedIdentity)
		}
	}
}
