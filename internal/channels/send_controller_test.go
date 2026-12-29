package channels

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/slack-go/slack"
)

type recordedSend struct {
	msg bus.OutboundMessage
	at  time.Time
	err error
}

type fakeChannel struct {
	name      string
	accountID string
	mu        sync.Mutex
	sends     []recordedSend
	respond   func(call int, msg bus.OutboundMessage) error
}

func newFakeChannel(name, accountID string) *fakeChannel {
	return &fakeChannel{name: name, accountID: accountID}
}

func (f *fakeChannel) Name() string        { return f.name }
func (f *fakeChannel) AccountID() string   { return f.accountID }
func (f *fakeChannel) BotUsername() string { return "" }
func (f *fakeChannel) Start(ctx context.Context) error {
	<-ctx.Done()
	return nil
}
func (f *fakeChannel) Send(chatID, text string) error {
	return f.SendMessage(bus.OutboundMessage{ChatID: chatID, Text: text})
}
func (f *fakeChannel) SendMessage(msg bus.OutboundMessage) error {
	f.mu.Lock()
	call := len(f.sends) + 1
	respond := f.respond
	f.mu.Unlock()
	var err error
	if respond != nil {
		err = respond(call, msg)
	}
	f.mu.Lock()
	f.sends = append(f.sends, recordedSend{msg: msg, at: time.Now(), err: err})
	f.mu.Unlock()
	return err
}
func (f *fakeChannel) SendTyping(string) error { return nil }

func (f *fakeChannel) snapshot() []recordedSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedSend, len(f.sends))
	copy(out, f.sends)
	return out
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", msg)
}

func fastPolicy(channel string) SendPolicy {
	p := PolicyFor(channel)
	p.BotQPS = 1000
	p.BotBurst = 10
	p.ChatInterval = time.Millisecond
	p.ActiveChatInterval = time.Millisecond
	p.MaxAttempts = 1
	p.BaseBackoff = time.Millisecond
	p.MaxBackoff = 5 * time.Millisecond
	return p
}

func TestSendControllerSplitsAndPaces(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fc := newFakeChannel("telegram", "a1")
	p := fastPolicy("telegram")
	p.TextLimit = TextLimit{Max: 30, Unit: TextUnitRunes}
	p.ChatInterval = 20 * time.Millisecond
	p.BotBurst = 10

	policy := func(string) SendPolicy { return p }
	ctrl := newSendController(ctx, func(string) Channel { return fc }, policy, nil)

	text := strings.Repeat("第一句话，包含内容。", 12)
	wantChunks := splitText(text, p.TextLimit)
	if len(wantChunks) < 2 {
		t.Fatalf("test text should split into multiple chunks")
	}
	start := time.Now()
	ctrl.Submit(ctx, "telegram:a1", bus.OutboundMessage{
		Channel: "telegram", AccountID: "a1", ChatID: "chat-1",
		Text: text, ReplyToMsgID: "m1",
	})
	waitUntil(t, 2*time.Second, func() bool { return len(fc.snapshot()) >= len(wantChunks) }, "all chunks")
	sends := fc.snapshot()

	if sends[0].at.Sub(start) > 300*time.Millisecond {
		t.Errorf("first chunk was not prompt: %v", sends[0].at.Sub(start))
	}
	var got strings.Builder
	for i, s := range sends {
		if s.err != nil {
			t.Fatalf("send %d failed: %v", i, s.err)
		}
		if n := utf8.RuneCountInString(s.msg.Text); n > p.TextLimit.Max {
			t.Errorf("chunk %d has %d runes > %d", i, n, p.TextLimit.Max)
		}
		if s.msg.PartIndex != i+1 {
			t.Errorf("chunk %d PartIndex = %d, want %d", i, s.msg.PartIndex, i+1)
		}
		if i > 0 && s.at.Sub(sends[i-1].at) < 10*time.Millisecond {
			t.Errorf("chunks %d→%d sent too close: %v", i-1, i, s.at.Sub(sends[i-1].at))
		}
		got.WriteString(s.msg.Text)
	}
	if got.String() != text {
		t.Errorf("delivered content differs from original")
	}
}

func TestSendControllerRetriesRateLimited(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fc := newFakeChannel("slack", "a1")
	fc.respond = func(call int, _ bus.OutboundMessage) error {
		if call == 1 {
			return errors.New("HTTP 429: too many requests")
		}
		return nil
	}
	p := fastPolicy("slack")
	p.MaxAttempts = 2
	p.BaseBackoff = 20 * time.Millisecond
	p.MaxBackoff = 50 * time.Millisecond
	ctrl := newSendController(ctx, func(string) Channel { return fc },
		func(string) SendPolicy { return p }, nil)

	ctrl.Submit(ctx, "slack:a1", bus.OutboundMessage{
		Channel: "slack", AccountID: "a1", ChatID: "c", Text: "hello",
	})
	waitUntil(t, 2*time.Second, func() bool { return len(fc.snapshot()) >= 2 }, "retry attempt")
	sends := fc.snapshot()
	if sends[0].err == nil || sends[1].err != nil {
		t.Fatalf("expected first fail then success, got errs %v %v", sends[0].err, sends[1].err)
	}
	if gap := sends[1].at.Sub(sends[0].at); gap < 15*time.Millisecond {
		t.Errorf("retry happened too fast: %v", gap)
	}
}

func TestSendControllerStopsJobOnPermanentError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fc := newFakeChannel("telegram", "a1")
	fc.respond = func(int, bus.OutboundMessage) error { return errors.New("HTTP 400: bad") }
	p := fastPolicy("telegram")
	p.TextLimit = TextLimit{Max: 10, Unit: TextUnitRunes}
	p.MaxAttempts = 3
	p.ChatInterval = time.Millisecond
	ctrl := newSendController(ctx, func(string) Channel { return fc },
		func(string) SendPolicy { return p }, nil)

	ctrl.Submit(ctx, "telegram:a1", bus.OutboundMessage{
		Channel: "telegram", AccountID: "a1", ChatID: "c",
		Text: strings.Repeat("x", 50),
	})
	waitUntil(t, time.Second, func() bool { return len(fc.snapshot()) >= 1 }, "first attempt")
	time.Sleep(60 * time.Millisecond)
	if n := len(fc.snapshot()); n != 1 {
		t.Fatalf("permanent failure should not retry or send remaining parts, got %d attempts", n)
	}
}

func TestSendControllerResplitsTooLongOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fc := newFakeChannel("qq", "a1")
	fc.respond = func(call int, _ bus.OutboundMessage) error {
		if call == 1 {
			return &qqSendError{Status: 400, Code: 40054007, msg: "too long"}
		}
		return nil
	}
	p := fastPolicy("qq")
	p.TextLimit = TextLimit{Max: 20, Unit: TextUnitRunes}
	p.MaxAttempts = 1
	ctrl := newSendController(ctx, func(string) Channel { return fc },
		func(string) SendPolicy { return p }, nil)

	text := strings.Repeat("abcdefghij", 4) // 40 runes → two 20-rune parts
	ctrl.Submit(ctx, "qq:a1", bus.OutboundMessage{
		Channel: "qq", AccountID: "a1", ChatID: "c", Text: text,
	})
	waitUntil(t, 2*time.Second, func() bool {
		n := 0
		for _, s := range fc.snapshot() {
			if s.err == nil {
				n++
			}
		}
		return n >= 3
	}, "re-split subparts")
	sends := fc.snapshot()
	if sends[0].err == nil {
		t.Fatalf("first attempt should be the too-long rejection")
	}
	var got strings.Builder
	for _, s := range sends[1:] {
		got.WriteString(s.msg.Text)
	}
	if got.String() != text {
		t.Errorf("re-split content mismatch: got %q len %d, want len %d", got.String(), len(got.String()), len(text))
	}
}

func TestSendControllerWeChatPerTurnQuotaDefersOverflow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fc := newFakeChannel("wechat", "a1")
	p := fastPolicy("wechat")
	p.TextLimit = TextLimit{Max: 10, Unit: TextUnitRunes}
	p.MaxPerTurn = 3
	p.ChatInterval = time.Millisecond
	ctrl := newSendController(ctx, func(string) Channel { return fc },
		func(string) SendPolicy { return p }, nil)

	text1 := strings.Repeat("a", 45) // 5 chunks of 10/10/10/10/5
	ctrl.Submit(ctx, "wechat:a1", bus.OutboundMessage{
		Channel: "wechat", AccountID: "a1", ChatID: "c", Text: text1, ReplyToMsgID: "m1",
	})
	waitUntil(t, time.Second, func() bool { return len(fc.snapshot()) >= 3 }, "first 3 sends")
	time.Sleep(30 * time.Millisecond)
	if n := len(fc.snapshot()); n != 3 {
		t.Fatalf("turn quota should cap first turn at 3 sends, got %d", n)
	}

	ctrl.Submit(ctx, "wechat:a1", bus.OutboundMessage{
		Channel: "wechat", AccountID: "a1", ChatID: "c", Text: "new", ReplyToMsgID: "m2",
	})
	waitUntil(t, time.Second, func() bool { return len(fc.snapshot()) >= 6 }, "deferred parts released")
	sends := fc.snapshot()
	var first strings.Builder
	for _, s := range sends[:5] {
		first.WriteString(s.msg.Text)
	}
	if first.String() != text1 {
		t.Errorf("first turn + deferred parts should reconstruct text1; got %q", first.String())
	}
	if sends[5].msg.Text != "new" {
		t.Errorf("last send = %q, want new turn text", sends[5].msg.Text)
	}
}

func TestPlanOutboundPartsQQPassiveQuota(t *testing.T) {
	q, _ := newTestQQ(t)
	q.recordPeerKind("dm-chat", "dm")
	q.recordPeerKind("group-chat", "group")
	policy := PolicyFor("qq")
	policy.TextLimit = TextLimit{Max: 20, Unit: TextUnitRunes}

	text := strings.Repeat("字", 140) // 7 parts of 20 runes
	msg := bus.OutboundMessage{
		Channel: "qq", ChatID: "dm-chat", Text: text, ReplyToMsgID: "msg-1",
		MediaItems: []bus.MediaItem{{Filename: "a.png"}},
		Buttons:    [][]bus.OutboundButton{{{Text: "ok"}}},
	}
	parts := planOutboundParts("qq", msg, policy, qqPassiveQuota(q, msg))
	if len(parts) != 7 {
		t.Fatalf("want 7 parts, got %d", len(parts))
	}
	for i, p := range parts {
		if i < 4 {
			if p.msg.ReplyToMsgID != "msg-1" {
				t.Errorf("dm part %d should keep passive msg_id, got %q", i, p.msg.ReplyToMsgID)
			}
			if p.minGap != 0 {
				t.Errorf("passive part %d should not have active gap", i)
			}
		} else {
			if p.msg.ReplyToMsgID != "" {
				t.Errorf("dm part %d beyond quota should drop msg_id", i)
			}
			if p.minGap != policy.ActiveChatInterval {
				t.Errorf("active part %d minGap = %v, want %v", i, p.minGap, policy.ActiveChatInterval)
			}
		}
		if p.msg.PartIndex != i+1 {
			t.Errorf("part %d PartIndex = %d", i, p.msg.PartIndex)
		}
		if i < len(parts)-1 && (len(p.msg.MediaItems) != 0 || len(p.msg.Buttons) != 0) {
			t.Errorf("part %d should not carry media/buttons", i)
		}
	}
	if len(parts[len(parts)-1].msg.MediaItems) != 1 || len(parts[len(parts)-1].msg.Buttons) != 1 {
		t.Errorf("last part should carry media/buttons")
	}

	groupMsg := bus.OutboundMessage{
		Channel: "qq", ChatID: "group-chat", Text: text, ReplyToMsgID: "msg-2",
	}
	groupParts := planOutboundParts("qq", groupMsg, policy, qqPassiveQuota(q, groupMsg))
	passive := 0
	for _, p := range groupParts {
		if p.msg.ReplyToMsgID != "" {
			passive++
		}
	}
	if passive != 5 {
		t.Errorf("group passive quota = %d parts, want 5", passive)
	}

	activeMsg := bus.OutboundMessage{Channel: "qq", ChatID: "dm-chat", Text: text}
	activeParts := planOutboundParts("qq", activeMsg, policy, 0)
	for i, p := range activeParts {
		if p.msg.ReplyToMsgID != "" {
			t.Errorf("proactive part %d should not carry msg_id", i)
		}
		if p.minGap != policy.ActiveChatInterval {
			t.Errorf("proactive part %d should use active gap", i)
		}
	}
}

func TestSendControllerQQPassiveQuotaSharedAcrossSegments(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fc := newFakeChannel("qq", "a1")
	p := fastPolicy("qq")
	p.ChatInterval = time.Millisecond
	p.ActiveChatInterval = time.Millisecond
	p.MaxAttempts = 1
	ctrl := newSendController(ctx, func(string) Channel { return fc },
		func(string) SendPolicy { return p }, nil)

	// Five separate OutboundMessages share one ReplyToMsgID (early
	// paragraphs + final reply). Only the first four may carry msg_id.
	for i := 0; i < 5; i++ {
		ctrl.Submit(ctx, "qq:a1", bus.OutboundMessage{
			Channel: "qq", AccountID: "a1", ChatID: "dm", Text: "segment", ReplyToMsgID: "m1",
		})
	}
	waitUntil(t, 2*time.Second, func() bool { return len(fc.snapshot()) >= 5 }, "five qq segments")
	sends := fc.snapshot()
	for i, s := range sends {
		if i < 4 && s.msg.ReplyToMsgID != "m1" {
			t.Errorf("segment %d should carry passive msg_id, got %q", i, s.msg.ReplyToMsgID)
		}
		if i >= 4 && s.msg.ReplyToMsgID != "" {
			t.Errorf("segment %d beyond passive quota should drop msg_id, got %q", i, s.msg.ReplyToMsgID)
		}
	}

	// A new inbound ReplyToMsgID resets the passive budget.
	ctrl.Submit(ctx, "qq:a1", bus.OutboundMessage{
		Channel: "qq", AccountID: "a1", ChatID: "dm", Text: "next turn", ReplyToMsgID: "m2",
	})
	waitUntil(t, 2*time.Second, func() bool { return len(fc.snapshot()) >= 6 }, "next turn segment")
	if got := fc.snapshot()[5].msg.ReplyToMsgID; got != "m2" {
		t.Errorf("new turn should regain passive msg_id, got %q", got)
	}
}

func TestSendControllerChannelsDoNotBlockEachOther(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slow := newFakeChannel("slack", "a1")
	slow.respond = func(int, bus.OutboundMessage) error {
		return &slack.RateLimitedError{RetryAfter: 2 * time.Second}
	}
	fast := newFakeChannel("wechat", "b1")

	slackPolicy := fastPolicy("slack")
	slackPolicy.MaxAttempts = 2
	wechatPolicy := fastPolicy("wechat")
	policies := map[string]SendPolicy{"slack": slackPolicy, "wechat": wechatPolicy}

	ctrl := newSendController(ctx, func(key string) Channel {
		switch key {
		case "slack:a1":
			return slow
		case "wechat:b1":
			return fast
		}
		return nil
	}, func(ch string) SendPolicy { return policies[ch] }, nil)

	start := time.Now()
	ctrl.Submit(ctx, "slack:a1", bus.OutboundMessage{Channel: "slack", AccountID: "a1", ChatID: "c", Text: "slow"})
	ctrl.Submit(ctx, "wechat:b1", bus.OutboundMessage{Channel: "wechat", AccountID: "b1", ChatID: "c", Text: "fast"})
	waitUntil(t, 500*time.Millisecond, func() bool { return len(fast.snapshot()) == 1 }, "fast channel delivery")
	if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
		t.Errorf("other channel was blocked: fast delivery took %v", elapsed)
	}
	// The slow account had its first attempt immediately, then paused.
	if n := len(slow.snapshot()); n != 1 {
		t.Errorf("slow account attempts = %d, want 1 before retry window", n)
	}
}

func TestSendControllerCancelStopsRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	fc := newFakeChannel("slack", "a1")
	fc.respond = func(int, bus.OutboundMessage) error {
		return &slack.RateLimitedError{RetryAfter: 2 * time.Second}
	}
	p := fastPolicy("slack")
	p.MaxAttempts = 3
	ctrl := newSendController(ctx, func(string) Channel { return fc },
		func(string) SendPolicy { return p }, nil)

	ctrl.Submit(ctx, "slack:a1", bus.OutboundMessage{Channel: "slack", AccountID: "a1", ChatID: "c", Text: "x"})
	waitUntil(t, time.Second, func() bool { return len(fc.snapshot()) == 1 }, "first attempt")
	cancel()
	time.Sleep(40 * time.Millisecond)
	if n := len(fc.snapshot()); n != 1 {
		t.Errorf("cancelled controller sent again: %d attempts", n)
	}
}

func TestManagerRoutesOutboundThroughController(t *testing.T) {
	mb := bus.New()
	mgr := NewManager(mb)
	fc := newFakeChannel("wechat", "a1")
	mgr.Register(fc)
	p := fastPolicy("wechat")
	p.TextLimit = TextLimit{Max: 5, Unit: TextUnitRunes}
	p.MaxPerTurn = 10
	mgr.SetSendPolicy("wechat", p)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		mgr.Start(ctx)
		close(done)
	}()

	text := strings.Repeat("a", 12) // 5+5+2
	mb.Outbound <- bus.OutboundMessage{
		Channel: "wechat", AccountID: "a1", ChatID: "c", Text: text, ReplyToMsgID: "m1",
	}
	waitUntil(t, 2*time.Second, func() bool { return len(fc.snapshot()) >= 3 }, "controller delivery via manager")
	sends := fc.snapshot()
	var got strings.Builder
	for _, s := range sends {
		got.WriteString(s.msg.Text)
	}
	if got.String() != text {
		t.Errorf("routed text = %q, want %q", got.String(), text)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Manager.Start did not stop after cancel")
	}
}
