package gateway

import (
	"bytes"
	"context"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/provider"
	"github.com/fluctio-ai/fluctio/internal/session"
	"github.com/fluctio-ai/fluctio/internal/store"
	"github.com/fluctio-ai/fluctio/internal/workspace"
)

func TestAppendNewWorkspaceMediaSkipsHistoricalFiles(t *testing.T) {
	ctx := context.Background()
	ws := workspace.NewLocalFS(t.TempDir())
	put := func(name, body string) {
		t.Helper()
		if err := ws.Put(ctx, "agent", "", "chat", name, bytes.NewBufferString(body), int64(len(body)), "application/octet-stream"); err != nil {
			t.Fatal(err)
		}
	}

	put("old.pdf", "old")
	before, ok := snapshotWorkspacePaths(ctx, ws, "agent", "", "chat")
	if !ok {
		t.Fatal("snapshot failed")
	}

	// Rewriting an old artifact simulates sandbox sync refreshing its mtime.
	put("old.pdf", "old")
	put("current.pdf", "current")

	got := appendNewWorkspaceMedia(ctx, ws, "agent", "", "chat", before, ok, nil)
	if len(got) != 1 || got[0].Filename != "current.pdf" || string(got[0].Bytes) != "current" {
		t.Fatalf("got %#v, want only current.pdf", got)
	}
}

func TestAppendNewWorkspaceMediaRequiresSuccessfulSnapshot(t *testing.T) {
	ctx := context.Background()
	ws := workspace.NewLocalFS(t.TempDir())
	if err := ws.Put(ctx, "agent", "", "chat", "old.pdf", bytes.NewBufferString("old"), 3, "application/pdf"); err != nil {
		t.Fatal(err)
	}

	got := appendNewWorkspaceMedia(ctx, ws, "agent", "", "chat", nil, false, nil)
	if len(got) != 0 {
		t.Fatalf("got %d attachments after failed snapshot, want 0", len(got))
	}
}

func TestSplitFilesFromReplyUsesExplicitFinalDocument(t *testing.T) {
	ctx := context.Background()
	ws := workspace.NewLocalFS(t.TempDir())
	for name, body := range map[string]string{"draft.pdf": "draft", "final.pdf": "final"} {
		if err := ws.Put(ctx, "agent", "", "chat", name, bytes.NewBufferString(body), int64(len(body)), "application/pdf"); err != nil {
			t.Fatal(err)
		}
	}

	text, items := splitFilesFromReply(ctx, ws, "agent", "", "chat", "已完成：[最终报告](/workspace/final.pdf)")
	if text != "已完成：" {
		t.Fatalf("text = %q", text)
	}
	if len(items) != 1 || items[0].Filename != "final.pdf" || string(items[0].Bytes) != "final" {
		t.Fatalf("items = %#v, want only final.pdf", items)
	}
}

func newMediaTestSessions(t *testing.T) *session.Manager {
	t.Helper()
	db, err := store.NewDBStore("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return session.NewManagerWithStoreForUser(t.TempDir(), session.NewStoreAdapter(db, ""), "u1", "agent")
}

func TestWorkspaceSessionIDResolvesIMSessionKey(t *testing.T) {
	mgr := newMediaTestSessions(t)
	msg := bus.InboundMessage{Channel: "wechat", AccountID: "bot", ChatID: "o9cq8@im.wechat"}

	// Simulate a turn on a brand-new IM chat: HandleMessage mints and
	// persists the session on its first Append; post-turn resolution must
	// return THAT key, not the platform chatID.
	sess := mgr.Get("wechat", "bot", "o9cq8@im.wechat", "")
	sess.Append(provider.Message{Role: "user", Content: "hi"})
	if got, want := workspaceSessionID(mgr, msg), sess.SessionKey(); got != want {
		t.Fatalf("workspaceSessionID = %q, want persisted session %q", got, want)
	}

	// Failure-sweep replays pin SessionKey explicitly; shared-identity
	// chats resolve by the shared triple rather than the raw chatID.
	if got := workspaceSessionID(mgr, bus.InboundMessage{SessionKey: "s-pinned"}); got != "s-pinned" {
		t.Fatalf("pinned workspaceSessionID = %q, want s-pinned", got)
	}
	shared := bus.InboundMessage{Channel: "wechat", ChatID: "o9cq8@im.wechat", UserID: "u_owner", SharedIdentity: true}
	sharedSess := mgr.Get("shared", "", "u_owner", "")
	sharedSess.Append(provider.Message{Role: "user", Content: "hi"})
	if got, want := workspaceSessionID(mgr, shared), sharedSess.SessionKey(); got != want {
		t.Fatalf("shared workspaceSessionID = %q, want %q", got, want)
	}
}

func TestSplitReplyAttachmentsResolveUnderIMSessionKey(t *testing.T) {
	ctx := context.Background()
	ws := workspace.NewLocalFS(t.TempDir())
	mgr := newMediaTestSessions(t)
	msg := bus.InboundMessage{Channel: "wechat", AccountID: "bot", ChatID: "o9cq8@im.wechat"}
	sess := mgr.Get("wechat", "bot", "o9cq8@im.wechat", "")
	sess.Append(provider.Message{Role: "user", Content: "生成报告"})
	sessionKey := workspaceSessionID(mgr, msg)

	// Agent tools (bindSession) write turn artifacts under sessions/<sessionKey>/,
	// NOT sessions/<chatID>/.
	for name, body := range map[string]string{"final.pdf": "pdf-bytes", "chart.png": "png-bytes"} {
		if err := ws.Put(ctx, "agent", "", sessionKey, name, bytes.NewBufferString(body), int64(len(body)), "application/octet-stream"); err != nil {
			t.Fatal(err)
		}
	}
	reply := "已完成：\n![图表](/workspace/chart.png)\n[最终报告](/workspace/final.pdf)"

	text, imgItems := splitMediaFromReply(ctx, ws, "agent", "", sessionKey, reply)
	text, fileItems := splitFilesFromReply(ctx, ws, "agent", "", sessionKey, text)
	if want := "已完成："; text != want {
		t.Fatalf("text = %q, want %q (no /workspace/ links left behind)", text, want)
	}
	if len(imgItems) != 1 || imgItems[0].Filename != "chart.png" {
		t.Fatalf("imgItems = %#v, want chart.png", imgItems)
	}
	if len(fileItems) != 1 || fileItems[0].Filename != "final.pdf" || string(fileItems[0].Bytes) != "pdf-bytes" {
		t.Fatalf("fileItems = %#v, want final.pdf", fileItems)
	}
}
