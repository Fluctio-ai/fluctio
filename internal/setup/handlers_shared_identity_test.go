package setup

import (
	"context"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/store"
)

func newSharedIdentityStore(t *testing.T) (*Server, *store.DBStore) {
	t.Helper()
	dbs, err := store.NewDBStore("sqlite", "file::memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = dbs.Close() })
	if err := dbs.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return &Server{dataStore: dbs}, dbs
}

func TestSaveChannelRecordInheritsSharedIdentityFromSibling(t *testing.T) {
	ctx := context.Background()
	s, dbs := newSharedIdentityStore(t)

	if err := dbs.SaveChannel(ctx, &store.ChannelRecord{
		UserID: "u1", AgentID: "agt_1", Type: "wechat", AccountID: "wx_bot",
		Enabled: true, SharedIdentity: true,
	}); err != nil {
		t.Fatalf("save sibling: %v", err)
	}
	if err := s.saveChannelRecord(ctx, "u1", "agt_1", "qq", "app_1", true, config.ChannelConfig{}); err != nil {
		t.Fatalf("save channel record: %v", err)
	}
	got, err := dbs.LookupChannel(ctx, "qq", "app_1")
	if err != nil {
		t.Fatalf("lookup qq: %v", err)
	}
	if got == nil || !got.SharedIdentity {
		t.Fatalf("new sibling row SharedIdentity = %+v, want true", got)
	}
}

func TestSaveChannelRecordPreservesExistingSharedIdentity(t *testing.T) {
	ctx := context.Background()
	s, dbs := newSharedIdentityStore(t)

	if err := dbs.SaveChannel(ctx, &store.ChannelRecord{
		UserID: "u1", AgentID: "agt_1", Type: "qq", AccountID: "app_1",
		Enabled: true, SharedIdentity: true,
	}); err != nil {
		t.Fatalf("save channel: %v", err)
	}
	if err := s.saveChannelRecord(ctx, "u1", "agt_1", "qq", "app_1", true, config.ChannelConfig{}); err != nil {
		t.Fatalf("resave channel record: %v", err)
	}
	got, err := dbs.LookupChannel(ctx, "qq", "app_1")
	if err != nil {
		t.Fatalf("lookup qq: %v", err)
	}
	if got == nil || !got.SharedIdentity {
		t.Fatalf("rewritten row SharedIdentity = %+v, want true", got)
	}
}

func TestSaveChannelRecordDoesNotLeakSharedIdentityAcrossAgents(t *testing.T) {
	ctx := context.Background()
	s, dbs := newSharedIdentityStore(t)

	if err := dbs.SaveChannel(ctx, &store.ChannelRecord{
		UserID: "u1", AgentID: "agt_2", Type: "discord", AccountID: "c_2",
		Enabled: true, SharedIdentity: true,
	}); err != nil {
		t.Fatalf("save other agent channel: %v", err)
	}
	if err := s.saveChannelRecord(ctx, "u1", "agt_1", "qq", "app_1", true, config.ChannelConfig{}); err != nil {
		t.Fatalf("save channel record: %v", err)
	}
	got, err := dbs.LookupChannel(ctx, "qq", "app_1")
	if err != nil {
		t.Fatalf("lookup qq: %v", err)
	}
	if got == nil || got.SharedIdentity {
		t.Fatalf("new row SharedIdentity = %+v, want false", got)
	}
}

// Moving a bot (same type+account, so SaveChannel re-owns the row) to
// another agent must not carry the previous agent's toggle over.
func TestSaveChannelRecordDoesNotInheritAcrossAgents(t *testing.T) {
	ctx := context.Background()
	s, dbs := newSharedIdentityStore(t)

	if err := dbs.SaveChannel(ctx, &store.ChannelRecord{
		UserID: "u1", AgentID: "agt_1", Type: "qq", AccountID: "app_1",
		Enabled: true, SharedIdentity: true,
	}); err != nil {
		t.Fatalf("save old binding: %v", err)
	}
	if err := s.saveChannelRecord(ctx, "u2", "agt_9", "qq", "app_1", true, config.ChannelConfig{}); err != nil {
		t.Fatalf("rebind channel: %v", err)
	}
	got, err := dbs.LookupChannel(ctx, "qq", "app_1")
	if err != nil {
		t.Fatalf("lookup qq: %v", err)
	}
	if got == nil || got.UserID != "u2" || got.AgentID != "agt_9" {
		t.Fatalf("rebound row owner = (%s, %s), want (u2, agt_9)", got.UserID, got.AgentID)
	}
	if got.SharedIdentity {
		t.Fatalf("moved row SharedIdentity = true, want false")
	}
}

// A row left inconsistent (flag off while a sibling has it on) keeps its own
// value on rewrite — boot-time normalization repairs it instead. Deliberate:
// this pins that rewrite does not silently re-enable a channel the owner
// turned off per-channel.
func TestSaveChannelRecordKeepsStaleRowValue(t *testing.T) {
	ctx := context.Background()
	s, dbs := newSharedIdentityStore(t)

	if err := dbs.SaveChannel(ctx, &store.ChannelRecord{
		UserID: "u1", AgentID: "agt_1", Type: "wechat", AccountID: "wx_bot",
		Enabled: true, SharedIdentity: true,
	}); err != nil {
		t.Fatalf("save sibling: %v", err)
	}
	if err := dbs.SaveChannel(ctx, &store.ChannelRecord{
		UserID: "u1", AgentID: "agt_1", Type: "qq", AccountID: "app_1",
		Enabled: true,
	}); err != nil {
		t.Fatalf("save stale row: %v", err)
	}
	if err := s.saveChannelRecord(ctx, "u1", "agt_1", "qq", "app_1", true, config.ChannelConfig{}); err != nil {
		t.Fatalf("resave stale row: %v", err)
	}
	got, err := dbs.LookupChannel(ctx, "qq", "app_1")
	if err != nil {
		t.Fatalf("lookup qq: %v", err)
	}
	if got == nil || got.SharedIdentity {
		t.Fatalf("stale row SharedIdentity = %+v, want false (normalize, not rewrite, repairs it)", got)
	}
}
