package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/store"
)

// isAdminChatter's IM allowlist is keyed by platform id: entries written by
// /claim since PlatformUserID exists hold the sender's platform id (QQ
// openid, Telegram id, …), while rows claimed before that hold the
// flattened owner id. Both must grant admin; an unlisted sender on a
// channel with a populated allowlist must not.
func TestIsAdminChatterIMAllowlistKeying(t *testing.T) {
	const owner, openid, otherOpenid = "u_owner", "openid-1", "openid-2"

	a := &Agent{ownerUserID: owner, admins: map[string][]string{"qq": {openid}}}
	// The bound sender, flattened to the owner like every IM inbound.
	if !a.isAdminChatter(bus.InboundMessage{Channel: "qq", UserID: owner, PlatformUserID: openid}) {
		t.Fatal("bound platform id must be admin")
	}
	// Another sender on the same channel (same flattened UserID) is not.
	if a.isAdminChatter(bus.InboundMessage{Channel: "qq", UserID: owner, PlatformUserID: otherOpenid}) {
		t.Fatal("unlisted platform id must not be admin once the allowlist is populated")
	}
	// Rows claimed before PlatformUserID existed hold the owner id itself.
	legacy := &Agent{ownerUserID: owner, admins: map[string][]string{"qq": {owner}}}
	if !legacy.isAdminChatter(bus.InboundMessage{Channel: "qq", UserID: owner, PlatformUserID: otherOpenid}) {
		t.Fatal("legacy owner-id entry must keep granting admin")
	}
	// A message that never went through the flatten still carries the
	// sender in UserID (the webhook ingress calls HandleMessage directly).
	if !a.isAdminChatter(bus.InboundMessage{Channel: "qq", UserID: openid}) {
		t.Fatal("unflattened message must match its sender by UserID")
	}
}

// A producer that bypasses processInbound (the webhook ingress) leaves
// PlatformUserID empty; /claim then binds UserID, exactly as it did before
// the field existed.
func TestSlashClaimBindsUserIDWhenNotFlattened(t *testing.T) {
	ctx := context.Background()
	db, err := store.NewDBStore("sqlite", filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	const agentID = "agt-claim-fallback"
	if err := db.SaveAgent(ctx, &store.AgentRecord{ID: agentID, Name: agentID}); err != nil {
		t.Fatalf("save agent: %v", err)
	}
	code, err := db.CreateIMClaim(ctx, agentID, "qq", "")
	if err != nil {
		t.Fatalf("mint claim code: %v", err)
	}
	a := &Agent{agentID: agentID, dataStore: db}

	res := a.slashClaim(bus.InboundMessage{Channel: "qq", UserID: "sender-1", Text: "/claim " + code})

	if !res.handled || !strings.Contains(res.reply, "已将你绑定") {
		t.Fatalf("slashClaim = %+v, want the binding confirmation", res)
	}
	rec, err := db.GetAgent(ctx, agentID)
	if err != nil {
		t.Fatalf("get agent: %v", err)
	}
	var cfg config.AgentFileConfig
	blob, _ := json.Marshal(rec.Config)
	if err := json.Unmarshal(blob, &cfg); err != nil {
		t.Fatalf("decode agent config: %v", err)
	}
	if got := cfg.Admins["qq"]; !slices.Equal(got, []string{"sender-1"}) {
		t.Fatalf("Admins[\"qq\"] = %v, want [sender-1] — the sender id carried by UserID", got)
	}
}
