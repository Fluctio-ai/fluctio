package channels

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"github.com/fluctio-ai/fluctio/internal/bus"
)

// Manager manages all channel instances and routes outbound messages.
type Manager struct {
	mu       sync.Mutex
	channels map[string]Channel // key: "channel:accountID"
	// singleton tracks which registered channels are gated by the
	// Leaser (one process at a time per (channel, accountID)). Set by
	// RegisterSingleton; non-singleton channels (webhook adapters,
	// Web fanout, plugin channels) are not present in the map and run
	// their Start unconditionally on every replica.
	singleton map[string]struct{}
	// tgTokens tracks Telegram bot tokens already claimed by this
	// process so we never start two pollers on the same token (they'd
	// fight over the long-poll lock and spam 409 Conflict forever).
	// Sticky for the process lifetime — Unregister doesn't release,
	// because the underlying GetUpdatesChan goroutine can't be cancelled
	// mid-poll (see Unregister).
	tgTokens map[string]struct{}
	bus      *bus.MessageBus
	// leaser + holderID drive the cross-process singleton gate. nil
	// leaser (or NopLeaser) reduces RegisterSingleton to plain Register.
	// holderID is the per-process identifier persisted into
	// channel_leases.holder_id and must stay stable across renewals.
	leaser   Leaser
	holderID string
	// cancels holds the per-adapter context cancel funcs keyed by
	// channel:accountID. Hot re-registration (dashboard saves a channel
	// config) and Unregister cancel the OLD adapter's context and run its
	// optional Shutdown hook — without this the replaced polling
	// goroutine kept running forever (double-polling the same bot) and
	// its lease row kept blocking a sibling replica from taking over.
	// Guarded by mu.
	cancels map[string]context.CancelFunc
	// Captured by Start so RegisterAndStart can hot-launch goroutines for
	// channels added after the initial bootstrap. nil until Start runs.
	rootCtx context.Context
	// outboundObserver, when set, sees every resolved outbound message
	// once per dispatch (see SetOutboundObserver). The dashboard uses it
	// to mirror IM replies into the mobile notification queue — the
	// observer lives here because routeOutbound is the single consumer of
	// bus.Outbound, so a second reader would split the stream at random.
	// Guarded by mu.
	outboundObserver func(bus.OutboundMessage)
	// sendPolicies holds per-channel overrides of PolicyFor. Guarded by mu.
	sendPolicies map[string]SendPolicy
	// sendCtrl pauses/splits/retries IM outbound traffic per account.
	// Created by Start; nil before Start. Guarded by mu.
	sendCtrl *sendController
}

// SetOutboundObserver installs a per-message callback invoked after
// routeOutbound resolves a destination channel, before the adapter sends.
// Fires for every channel including "web" — callers filter. Nil clears.
func (m *Manager) SetOutboundObserver(fn func(bus.OutboundMessage)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.outboundObserver = fn
}

// NewManager creates a new channel manager with no cross-process
// singleton support — all singleton-marked channels reduce to plain
// channels (Start on every replica). Use NewManagerWithLeaser when
// running multi-instance to gate polling adapters.
func NewManager(mb *bus.MessageBus) *Manager {
	return NewManagerWithLeaser(mb, NopLeaser{}, "")
}

// NewManagerWithLeaser wires a cross-process Leaser. `holderID` must be
// unique per process (typically a UUID minted at boot) and stable for
// the process lifetime so RenewChannelLease keeps matching the row.
func NewManagerWithLeaser(mb *bus.MessageBus, leaser Leaser, holderID string) *Manager {
	if leaser == nil {
		leaser = NopLeaser{}
	}
	return &Manager{
		channels:     make(map[string]Channel),
		singleton:    make(map[string]struct{}),
		tgTokens:     make(map[string]struct{}),
		cancels:      make(map[string]context.CancelFunc),
		sendPolicies: make(map[string]SendPolicy),
		bus:          mb,
		leaser:       leaser,
		holderID:     holderID,
	}
}

// SetSendPolicy overrides the outbound send policy for one channel.
// Unknown fields left at zero mean "unlimited / no retry" for that
// field, so callers typically start from PolicyFor(channel) and tweak.
func (m *Manager) SetSendPolicy(channel string, p SendPolicy) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p.Channel = channel
	m.sendPolicies[channel] = p
}

func (m *Manager) sendPolicyFor(channel string) SendPolicy {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sendPolicyForLocked(channel)
}

func (m *Manager) channelByKey(key string) Channel {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.channels[key]
}

// ClaimTelegramToken returns true if the caller is the first to claim
// this token in this process, false if another adapter already holds
// it. Callers should skip registration when this returns false.
// Empty tokens are not tracked (NewTelegram will fail loudly on them).
func (m *Manager) ClaimTelegramToken(token string) bool {
	if token == "" {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.tgTokens[token]; exists {
		return false
	}
	m.tgTokens[token] = struct{}{}
	return true
}

// Register adds a channel to the manager keyed by channel:accountID.
// Use this BEFORE Start; for hot-add after Start, use RegisterAndStart.
func (m *Manager) Register(ch Channel) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := channelKey(ch.Name(), ch.AccountID())
	m.channels[key] = ch
}

// RegisterSingleton is like Register but marks the channel as needing
// cross-process leader election. Only one replica's Start runs at a
// time per (channel, accountID); peers wait on the Leaser until the
// active holder dies. Use for polling / persistent-connection adapters
// (Telegram long-poll, WeChat iLink long-poll, Discord WS, Slack
// Socket Mode, Feishu long-conn) — anything that would deliver inbound
// twice if two processes spoke the same upstream protocol at once.
func (m *Manager) RegisterSingleton(ch Channel) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := channelKey(ch.Name(), ch.AccountID())
	m.channels[key] = ch
	m.singleton[key] = struct{}{}
}

// RegisterAndStart adds a channel AND, if Start has already run, kicks
// off its polling goroutine immediately. Used by the dashboard's
// channel-config handlers so a freshly-saved Telegram bot starts
// receiving updates without a process restart.
//
// Safe to call before Start too — falls back to plain Register in that
// case (Start picks it up like any other entry).
func (m *Manager) RegisterAndStart(ch Channel) {
	m.registerAndStart(ch, false)
}

// RegisterSingletonAndStart is the hot-add path for singleton-gated
// adapters. Same shape as RegisterAndStart, but the launched goroutine
// goes through the Leaser instead of calling ch.Start directly.
func (m *Manager) RegisterSingletonAndStart(ch Channel) {
	m.registerAndStart(ch, true)
}

func (m *Manager) registerAndStart(ch Channel, singleton bool) {
	m.mu.Lock()
	key := channelKey(ch.Name(), ch.AccountID())
	old, replaced := m.channels[key]
	if old == ch {
		replaced = false
	}
	oldCancel := m.cancels[key]
	m.channels[key] = ch
	if singleton {
		m.singleton[key] = struct{}{}
	}
	ctx := m.rootCtx
	leaser := m.leaser
	holderID := m.holderID
	var chCtx context.Context
	var cancel context.CancelFunc
	if ctx != nil {
		// Per-adapter context: cancelling it (hot re-registration or
		// Unregister) stops exactly this adapter's goroutine instead of
		// leaving it pinned to the root ctx for the process lifetime.
		chCtx, cancel = context.WithCancel(ctx)
		m.cancels[key] = cancel
	}
	m.mu.Unlock()

	// Stop the replaced adapter OUTSIDE the lock: its Shutdown hook may
	// call back into the manager, and the old goroutine needs a moment
	// to observe the cancel regardless.
	if replaced {
		m.stopAdapter(old, oldCancel)
	}
	if chCtx == nil {
		return
	}
	go func() {
		slog.Info("hot-starting channel", "key", key, "singleton", singleton)
		if singleton {
			runWithLease(chCtx, ch, leaser, holderID)
			return
		}
		if err := ch.Start(chCtx); err != nil {
			slog.Error("channel stopped with error", "key", key, "error", err)
		}
	}()
}

// Shutdownable is the optional lifecycle hook for adapters that keep
// process-wide side state beyond their Start goroutine — e.g. the QQ
// adapter's background token-refresh loop and cache, which otherwise
// outlives the account and keeps re-fetching tokens for a dead bot.
// Called by the manager when the adapter is replaced or unregistered.
type Shutdownable interface {
	Shutdown()
}

// stopAdapter cancels the adapter's per-adapter context (its Start
// goroutine exits) and runs the optional Shutdown hook. Lease release is
// left to runWithLease's own exit path, which fires right after the ctx
// is observed — an explicit Release here would race it.
func (m *Manager) stopAdapter(old Channel, cancel context.CancelFunc) {
	if cancel != nil {
		cancel()
	}
	if s, ok := old.(Shutdownable); ok {
		s.Shutdown()
	}
}

// Unregister removes a channel from the routing table. The channel's
// own Start goroutine doesn't get cancelled here — it'll exit when the
// root ctx ends. For now this just stops outbound routing; the bot
// adapter's polling loop is left alone (Telegram's GetUpdatesChan
// can't be cancelled mid-poll without tearing the whole manager down).
// Good enough for delete-from-UI: the next process restart starts
// clean and the binding is gone from DB so inbound messages no longer
// route to the agent.
func (m *Manager) Unregister(channelType, accountID string) {
	m.mu.Lock()
	key := channelKey(channelType, accountID)
	old, existed := m.channels[key]
	oldCancel := m.cancels[key]
	delete(m.channels, key)
	delete(m.cancels, key)
	m.mu.Unlock()
	// Stop the adapter's polling goroutine + run its Shutdown hook. The
	// previous behavior left the poll loop running for the process
	// lifetime; with per-adapter contexts it exits promptly and the
	// lease is released by runWithLease's exit path.
	if existed {
		m.stopAdapter(old, oldCancel)
	}
}

// Start launches all channels and the outbound message router.
func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	m.rootCtx = ctx
	chans := make(map[string]Channel, len(m.channels))
	singletons := make(map[string]bool, len(m.channels))
	for k, v := range m.channels {
		chans[k] = v
		_, singletons[k] = m.singleton[k]
	}
	leaser := m.leaser
	holderID := m.holderID
	ctrl := newSendController(ctx, m.channelByKey, m.sendPolicyFor, nil)
	m.sendCtrl = ctrl
	m.mu.Unlock()

	var wg sync.WaitGroup

	// Start outbound router
	wg.Add(1)
	go func() {
		defer wg.Done()
		m.routeOutbound(ctx)
	}()

	// Start each channel
	for key, ch := range chans {
		singleton := singletons[key]
		// Register the per-adapter cancel so a later hot re-registration
		// or Unregister can stop this goroutine.
		chCtx, cancel := context.WithCancel(ctx)
		m.mu.Lock()
		m.cancels[key] = cancel
		m.mu.Unlock()
		wg.Add(1)
		go func(k string, c Channel, s bool, cCtx context.Context) {
			defer wg.Done()
			slog.Info("starting channel", "key", k, "singleton", s)
			if s {
				runWithLease(cCtx, c, leaser, holderID)
				return
			}
			if err := c.Start(cCtx); err != nil {
				slog.Error("channel stopped with error", "key", k, "error", err)
			}
		}(key, ch, singleton, chCtx)
	}

	wg.Wait()
}

func (m *Manager) routeOutbound(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-m.bus.OutboundConsumer():
			key := channelKey(msg.Channel, msg.AccountID)
			m.mu.Lock()
			ch, ok := m.channels[key]
			if !ok && msg.AccountID == "" {
				// Account-agnostic callers (the message tool — driven off
				// channel + chat_id alone) send with an empty AccountID, so the
				// key is "channel:". Resolve it to the channel's registered
				// adapter. With a single account per channel this is exact; if
				// multiple accounts are registered on the same channel the
				// caller must supply AccountID (first registered wins).
				prefix := msg.Channel + ":"
				// Go map iteration order is random — picking the first
				// prefix hit made multi-account routing nondeterministic.
				// Sort the matches so the fallback is stable.
				var matches []string
				for k := range m.channels {
					if strings.HasPrefix(k, prefix) {
						matches = append(matches, k)
					}
				}
				if len(matches) > 0 {
					sort.Strings(matches)
					ch, ok = m.channels[matches[0]], true
					key = matches[0]
				}
			}
			m.mu.Unlock()
			if !ok {
				slog.Warn("unknown outbound channel", "key", key)
				continue
			}
			m.mu.Lock()
			observer := m.outboundObserver
			ctrl := m.sendCtrl
			m.mu.Unlock()
			if observer != nil {
				observer(msg)
			}
			if msg.Channel == "web" || msg.Channel == "api" || ctrl == nil {
				m.dispatchOutbound(ch, msg, key)
				continue
			}
			ctrl.Submit(ctx, key, msg)
		}
	}
}

// dispatchOutbound handles SplitMessageMarker centrally — every channel
// adapter sees one logical message per SendMessage call, regardless of
// whether the agent decided to split.
//
//	AllowSplit && marker present  → split text by marker, send sequentially
//	                                (media + buttons attach to the LAST
//	                                chunk so they only appear once)
//	AllowSplit && no marker       → send as-is
//	!AllowSplit && marker present → collapse marker to newline first so the
//	                                raw `<|split|>` token doesn't surface
//	                                as literal text on stale system-prompt
//	                                caches
//	!AllowSplit && no marker      → send as-is
//
// Sequential dispatch is guaranteed by routeOutbound's single-goroutine
// design — chunks arrive in order at the adapter.
func (m *Manager) dispatchOutbound(ch Channel, msg bus.OutboundMessage, key string) {
	chunks := splitOutboundTexts(msg.Text, msg.AllowSplit, TextLimit{})
	for i, chunk := range chunks {
		out := msg
		out.Text = chunk
		// Attach media + buttons + ReplyToMsgID + EditMsgID only to the
		// LAST chunk. Otherwise a single attachment would either ride
		// the first bubble (looks weird with text trailing it) or get
		// re-sent on every chunk (definitely wrong).
		if i < len(chunks)-1 {
			out.MediaItems = nil
			out.MediaPaths = nil
			out.Buttons = nil
			out.ReplyToMsgID = ""
			out.EditMsgID = ""
		}
		if err := ch.SendMessage(out); err != nil {
			slog.Error("send message failed", "key", key, "chunk", i, "error", err)
			// Stop on first error — sending the remaining bubbles
			// after a failure could look like a duplicate to the
			// chatter once the platform recovers.
			return
		}
	}
}

// BotUsername returns the bot username for a given channel:accountID pair.
func (m *Manager) BotUsername(channel, accountID string) string {
	key := channelKey(channel, accountID)
	m.mu.Lock()
	defer m.mu.Unlock()
	ch, ok := m.channels[key]
	if !ok {
		return ""
	}
	return ch.BotUsername()
}

// SendTyping sends a typing indicator for the given channel and chat.
func (m *Manager) SendTyping(channel, accountID, chatID string) {
	key := channelKey(channel, accountID)
	m.mu.Lock()
	ch, ok := m.channels[key]
	m.mu.Unlock()
	if !ok {
		return
	}
	if err := ch.SendTyping(chatID); err != nil {
		slog.Debug("send typing failed", "key", key, "error", err)
	}
}

// Has returns true when a channel with the given key is registered.
// Used by handlers to short-circuit redundant hot-starts.
func (m *Manager) Has(channel, accountID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.channels[channelKey(channel, accountID)]
	return ok
}

// Get returns the registered adapter for (channel, accountID), or nil.
// Used by the Feishu webhook handler to find the adapter that should
// dispatch an incoming event — the HTTP route receives the raw POST
// and needs to call the right Feishu instance's HandleWebhook based on
// the {accountId} (Feishu App ID) in the URL path.
func (m *Manager) Get(channel, accountID string) Channel {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.channels[channelKey(channel, accountID)]
}

func channelKey(channel, accountID string) string {
	if accountID == "" {
		return channel + ":"
	}
	return channel + ":" + accountID
}
