package channels

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fluctio-ai/fluctio/internal/bus"
)

const sendQueueCapacity = 64

// sendController owns one accountWorker per "channel:accountID" so a
// throttled or backing-off channel never blocks outbound traffic for
// other channels. Each worker schedules per-chat FIFO queues, pacing
// sends with a bot token bucket plus per-chat intervals.
type sendController struct {
	ctx     context.Context
	resolve func(key string) Channel
	policy  func(channel string) SendPolicy
	now     func() time.Time

	mu      sync.Mutex
	workers map[string]*accountWorker
}

func newSendController(
	ctx context.Context,
	resolve func(key string) Channel,
	policy func(channel string) SendPolicy,
	now func() time.Time,
) *sendController {
	if now == nil {
		now = time.Now
	}
	return &sendController{
		ctx:     ctx,
		resolve: resolve,
		policy:  policy,
		now:     now,
		workers: make(map[string]*accountWorker),
	}
}

// Submit accepts a logical outbound message for asynchronous controlled
// delivery. It blocks when the worker's admission queue is full so bus
// backpressure propagates instead of dropping messages silently.
func (c *sendController) Submit(ctx context.Context, key string, msg bus.OutboundMessage) {
	w := c.worker(key)
	select {
	case w.in <- msg:
	case <-ctx.Done():
	case <-c.ctx.Done():
	}
}

func (c *sendController) worker(key string) *accountWorker {
	c.mu.Lock()
	defer c.mu.Unlock()
	if w, ok := c.workers[key]; ok {
		return w
	}
	channelName := channelFromKey(key)
	p := c.policy(channelName)
	w := &accountWorker{
		ctrl:    c,
		key:     key,
		in:      make(chan bus.OutboundMessage, sendQueueCapacity),
		chats:   make(map[string]*chatState),
		limiter: newTokenBucket(p.BotQPS, p.BotBurst, c.now()),
	}
	c.workers[key] = w
	go w.run()
	return w
}

func channelFromKey(key string) string {
	if i := strings.IndexByte(key, ':'); i >= 0 {
		return key[:i]
	}
	return key
}

type sendPart struct {
	msg     bus.OutboundMessage
	jobID   uint64
	attempt int // attempts made so far
	retryAt time.Time
	minGap  time.Duration
	halved  bool // already re-split after a "message too long" rejection
}

type chatState struct {
	chatID    string
	parts     []*sendPart
	notBefore time.Time

	// Per-turn quota bookkeeping (currently WeChat's 10-send context_token limit).
	lastTurnID string
	usedSends  int
	deferred   []*sendPart

	// QQ passive reply budget is shared across every outbound message
	// of one inbound turn (early paragraphs + final reply all carry the
	// same ReplyToMsgID).
	qqTurnID      string
	qqPassiveUsed int
}

type accountWorker struct {
	ctrl      *sendController
	key       string
	in        chan bus.OutboundMessage
	chats     map[string]*chatState
	order     []string
	limiter   *tokenBucket
	gateUntil time.Time
	seq       uint64
}

func stopTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func (w *accountWorker) run() {
	timer := time.NewTimer(time.Hour)
	stopTimer(timer)
	defer timer.Stop()

	for {
		// Drain everything already admitted so bursts are planned as a batch.
		draining := true
		for draining {
			select {
			case msg := <-w.in:
				w.enqueue(msg)
			default:
				draining = false
			}
		}

		wait, sent := w.step()
		if sent {
			continue
		}
		if wait <= 0 {
			wait = time.Hour
		}
		stopTimer(timer)
		timer.Reset(wait)

		select {
		case msg := <-w.in:
			w.enqueue(msg)
		case <-timer.C:
		case <-w.ctrl.ctx.Done():
			return
		}
	}
}

func (w *accountWorker) ensureChat(chatID string) *chatState {
	chat, ok := w.chats[chatID]
	if !ok {
		chat = &chatState{chatID: chatID}
		w.chats[chatID] = chat
		w.order = append(w.order, chatID)
	}
	return chat
}

func (w *accountWorker) enqueue(msg bus.OutboundMessage) {
	channelName := msg.Channel
	if channelName == "" {
		channelName = channelFromKey(w.key)
		msg.Channel = channelName
	}
	ch := w.ctrl.resolve(w.key)
	policy := w.ctrl.policy(channelName)
	chat := w.chats[msg.ChatID]

	passiveQuota := 0
	if channelName == "qq" {
		passiveQuota = qqPassiveQuota(ch, msg)
		if msg.ReplyToMsgID != "" && chat != nil && chat.qqTurnID == msg.ReplyToMsgID {
			passiveQuota = max(0, passiveQuota-chat.qqPassiveUsed)
		}
	}

	parts := planOutboundParts(channelName, msg, policy, passiveQuota)
	if len(parts) == 0 {
		return
	}
	if chat == nil {
		chat = w.ensureChat(msg.ChatID)
	}
	w.seq++
	jobID := w.seq
	for _, p := range parts {
		p.jobID = jobID
	}
	if channelName == "qq" && msg.ReplyToMsgID != "" {
		if chat.qqTurnID != msg.ReplyToMsgID {
			chat.qqTurnID = msg.ReplyToMsgID
			chat.qqPassiveUsed = 0
		}
		chat.qqPassiveUsed += min(passiveQuota, len(parts))
	}
	if policy.MaxPerTurn > 0 && channelName == "wechat" {
		parts = w.applyWeChatQuota(chat, parts, policy, msg.ReplyToMsgID)
	}
	if len(parts) > 0 {
		chat.parts = append(chat.parts, parts...)
	}
}

// applyWeChatQuota enforces the iLink per-turn send budget (10 sends per
// context_token). A new inbound ReplyToMsgID refreshes the token and
// releases previously deferred parts. Overflow stays deferred in memory
// until the next inbound turn.
func (w *accountWorker) applyWeChatQuota(chat *chatState, parts []*sendPart, policy SendPolicy, turnID string) []*sendPart {
	if turnID == "" {
		// Proactive/non-reply message gets its own budget and does not
		// touch the turn bookkeeping or release deferred parts.
		accepted, _ := w.acceptWeChatParts(chat, parts, policy.MaxPerTurn, 0)
		return accepted
	}
	if turnID != chat.lastTurnID {
		if len(chat.deferred) > 0 {
			parts = append(chat.deferred, parts...)
			chat.deferred = nil
		}
		chat.lastTurnID = turnID
		chat.usedSends = 0
	}
	accepted, used := w.acceptWeChatParts(chat, parts, policy.MaxPerTurn, chat.usedSends)
	chat.usedSends = used
	return accepted
}

func (w *accountWorker) acceptWeChatParts(chat *chatState, parts []*sendPart, maxPerTurn, used int) ([]*sendPart, int) {
	var accepted []*sendPart
	for _, p := range parts {
		cost := wechatSendCost(p.msg)
		if used+cost <= maxPerTurn {
			used += cost
			accepted = append(accepted, p)
		} else {
			chat.deferred = append(chat.deferred, p)
		}
	}
	return accepted, used
}

func planOutboundParts(channelName string, msg bus.OutboundMessage, policy SendPolicy, passiveQuota int) []*sendPart {
	texts := splitOutboundTexts(msg.Text, msg.AllowSplit, policy.TextLimit)
	if len(texts) == 0 {
		return nil
	}
	if policy.MaxPerTurn > 0 {
		maxText := policy.MaxPerTurn
		if channelName == "wechat" {
			maxText -= len(msg.MediaItems)
			if maxText < 1 {
				maxText = 1
			}
		}
		texts = mergeStringsToMax(texts, policy.TextLimit, maxText)
	}
	parts := make([]*sendPart, 0, len(texts))
	for i, text := range texts {
		out := msg
		out.Text = text
		out.PartIndex = i + 1
		if i < len(texts)-1 {
			out.MediaItems = nil
			out.MediaPaths = nil
			out.Buttons = nil
			out.ReplyToMsgID = ""
			out.EditMsgID = ""
		}
		parts = append(parts, &sendPart{msg: out})
	}
	if channelName == "qq" {
		for i, p := range parts {
			if i < passiveQuota {
				p.msg.ReplyToMsgID = msg.ReplyToMsgID
			} else {
				p.msg.ReplyToMsgID = ""
				p.minGap = policy.ActiveChatInterval
			}
		}
	}
	return parts
}

func qqPassiveQuotaFor(peerKind string) int {
	if strings.EqualFold(peerKind, "group") {
		return 5
	}
	return 4
}

func qqPassiveQuota(ch Channel, msg bus.OutboundMessage) int {
	if msg.ReplyToMsgID == "" {
		return 0
	}
	if q, ok := ch.(*QQChannel); ok && q != nil {
		return qqPassiveQuotaFor(q.lookupPeerKind(msg.ChatID))
	}
	return qqPassiveQuotaFor("")
}

// wechatSendCost estimates how many iLink sendmessage calls one
// OutboundMessage makes: one for non-blank text plus one per attachment.
func wechatSendCost(msg bus.OutboundMessage) int {
	c := len(msg.MediaItems)
	if strings.TrimSpace(msg.Text) != "" {
		c++
	}
	return c
}

// step either dispatches one part (returns sent=true) or returns how
// long until the next part may be eligible (sent=false). It never
// sleeps while holding account state.
func (w *accountWorker) step() (time.Duration, bool) {
	now := w.ctrl.now()
	if w.gateUntil.After(now) {
		return w.gateUntil.Sub(now), false
	}

	var ready *chatState
	nextWait := time.Duration(-1)
	consider := func(d time.Duration) {
		if d < 0 {
			return
		}
		if nextWait < 0 || d < nextWait {
			nextWait = d
		}
	}
	for _, id := range w.order {
		chat := w.chats[id]
		if chat == nil || len(chat.parts) == 0 {
			continue
		}
		if chat.notBefore.After(now) {
			consider(chat.notBefore.Sub(now))
			continue
		}
		head := chat.parts[0]
		if head.retryAt.After(now) {
			consider(head.retryAt.Sub(now))
			continue
		}
		ready = chat
		break
	}
	if ready == nil {
		if nextWait < 0 {
			return time.Hour, false
		}
		return nextWait, false
	}

	wait, ok := w.limiter.takeOrWait(now)
	if !ok {
		return wait, false
	}

	part := ready.parts[0]
	policy := w.ctrl.policy(part.msg.Channel)
	gap := policy.ChatInterval
	if part.minGap > gap {
		gap = part.minGap
	}
	ready.notBefore = now.Add(gap)
	w.rotate(ready.chatID)
	w.sendPart(ready, part, policy, now)
	return 0, true
}

func (w *accountWorker) rotate(chatID string) {
	if len(w.order) <= 1 {
		return
	}
	for i, id := range w.order {
		if id == chatID {
			copy(w.order[i:], w.order[i+1:])
			w.order[len(w.order)-1] = chatID
			return
		}
	}
}

func (w *accountWorker) sendPart(chat *chatState, part *sendPart, policy SendPolicy, now time.Time) {
	ch := w.ctrl.resolve(w.key)
	if ch == nil {
		slog.Error("send message failed", "key", w.key, "chat", chat.chatID, "error", "channel not registered")
		w.dropJob(chat, part.jobID)
		return
	}
	err := ch.SendMessage(part.msg)
	if err == nil {
		chat.parts = chat.parts[1:]
		return
	}

	failure := classifySendError(part.msg.Channel, err)
	switch failure.kind {
	case failureDuplicate:
		slog.Info("send deduplicated — treating as delivered",
			"key", w.key, "chat", chat.chatID, "attempt", part.attempt, "error", err)
		chat.parts = chat.parts[1:]
		return

	case failureTooLong:
		if !part.halved && part.msg.Text != "" {
			if w.resplitTooLong(chat, part, policy, now) {
				return
			}
		}
		w.failPermanent(chat, part, err)

	case failureRateLimited:
		attemptsMade := part.attempt + 1
		if attemptsMade < maxAttempts(policy) {
			delay := failure.retryAfter
			if delay <= 0 {
				delay = retryBackoff(policy, attemptsMade)
			}
			part.attempt = attemptsMade
			part.retryAt = now.Add(delay)
			if failure.scope == scopeAccount {
				if part.retryAt.After(w.gateUntil) {
					w.gateUntil = part.retryAt
				}
			} else if part.retryAt.After(chat.notBefore) {
				chat.notBefore = part.retryAt
			}
			slog.Warn("send rate limited — retrying",
				"key", w.key, "chat", chat.chatID, "attempt", attemptsMade,
				"wait", delay, "error", err)
			return
		}
		w.failPermanent(chat, part, err)

	default:
		w.failPermanent(chat, part, err)
	}
}

func maxAttempts(policy SendPolicy) int {
	if policy.MaxAttempts < 1 {
		return 1
	}
	return policy.MaxAttempts
}

// resplitTooLong halves the current part's text limit once after a
// platform "message too long" rejection and replaces the head with the
// smaller parts. Returns true when it changed the queue.
func (w *accountWorker) resplitTooLong(chat *chatState, part *sendPart, policy SendPolicy, now time.Time) bool {
	limit := policy.TextLimit
	if limit.Max <= 0 {
		// No configured length; split the current text at a conservative
		// rune watermark derived from the current content length.
		limit = TextLimit{Max: utf8.RuneCountInString(part.msg.Text)/2 + 1, Unit: TextUnitRunes}
	} else {
		limit.Max = limit.Max / 2
	}
	if limit.Max < 1 {
		return false
	}
	chunks := splitText(part.msg.Text, limit)
	if len(chunks) <= 1 {
		return false
	}
	sub := make([]*sendPart, 0, len(chunks))
	for i, text := range chunks {
		out := part.msg
		out.Text = text
		if i > 0 {
			out.ReplyToMsgID = ""
		}
		if i != len(chunks)-1 {
			out.MediaItems = nil
			out.MediaPaths = nil
			out.Buttons = nil
			out.EditMsgID = ""
		}
		sub = append(sub, &sendPart{
			msg:     out,
			jobID:   part.jobID,
			minGap:  part.minGap,
			halved:  true,
			retryAt: now,
		})
	}
	slog.Warn("send rejected as too long — re-splitting smaller",
		"key", w.key, "chat", chat.chatID, "chunks", len(chunks), "limit", limit.Max)
	chat.parts = append(sub, chat.parts[1:]...)
	return true
}

// failPermanent logs a hard failure and drops the remaining parts of
// the same logical message so a broken reply doesn't keep hammering a
// channel with follow-up bubbles.
func (w *accountWorker) failPermanent(chat *chatState, part *sendPart, err error) {
	slog.Error("send message failed",
		"key", w.key, "chat", chat.chatID, "part", part.msg.PartIndex, "error", err)
	w.dropJob(chat, part.jobID)
}

// dropJob removes every remaining queued part belonging to jobID.
func (w *accountWorker) dropJob(chat *chatState, jobID uint64) {
	kept := chat.parts[:0]
	for _, p := range chat.parts {
		if p.jobID != jobID {
			kept = append(kept, p)
		}
	}
	chat.parts = kept
}
