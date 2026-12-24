// Package bus carries inbound/outbound chat messages between the channel
// adapters and the gateway worker. With Redis configured, both streams
// run through Redis Streams (consumer groups); without it, plain local
// channels.
//
// # Known delivery windows (documented, not accidental)
//
// Publish side:
//   - Source channels (Inbound/Outbound) have a 100-slot buffer. When the
//     bridge can't publish (Redis outage), publishes retry in-process
//     (3 retries, exponential backoff), then spool to the disk outbox
//     (outbox.go) and replay once Redis recovers — so a Redis outage does
//     NOT lose messages, but the producers (channel adapters) block while
//     the buffer is full (backpressure).
//   - Streams are capped with MaxLen 10000 (approximate). Under sustained
//     overload Redis trims the OLDEST entries, possibly before any
//     consumer reads them. The cap is deliberately not raised: it bounds
//     Redis memory on a single-user deployment.
//
// Consume side:
//   - The consumer channels handed to the gateway worker also buffer 100.
//     A slow agent loop parks delivered entries in the consumer group's
//     PEL (pending list) instead of dropping them; entries idle ≥ 10
//     minutes are reclaimed via XAutoClaim (startup drain + a periodic
//     sweep every claimEvery iterations). Net effect: at-least-once
//     delivery — a message stranded > 10 min can be processed twice (the
//     original handler may still be mid-delivery), never dropped.
package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Source identifies what produced an InboundMessage. The default
// (empty string) means an end-user typed it through a chat surface
// (IM, web, OpenAI-compat API, webhook, plugin) — that's the most
// common case and the existing call sites don't have to be touched.
//
// Non-user sources are the cases the agent runtime needs to
// distinguish: cron self-fires, heartbeat ticks, sub-agent spawns,
// and runtime-injected goal continuations. The /goal feature in
// particular uses this to decide whether a turn just finished
// because of a real user message (and should trigger a continuation
// probe) or because of one of these synthetic ones (which should not,
// or we'd loop).
const (
	SourceUser        = "" // default — keep "" so existing producers stay correct without edits
	SourceCron        = "cron"
	SourceHeartbeat   = "heartbeat"
	SourceSubAgent    = "subagent"
	SourceGoalContext = "goal_context"
	// SourceFailureRetry marks the gateway failure sweep's automatic replay
	// of a turn whose LLM call previously died (quota outage, provider
	// down). The replayed text carries a visible retry tag; this source
	// lets the runtime tell "system gave the user's message another shot"
	// from fresh user input.
	SourceFailureRetry = "failure_retry"
)

// InboundMessage represents a message received from a channel.
type InboundMessage struct {
	Channel   string // channel type, e.g. "telegram"
	AccountID string // account within the channel (e.g. which bot)
	ChatID    string // unique chat identifier within the channel
	// ProjectID, when set, names the per-(user, agent) project the chat
	// belongs to. Empty = loose chat (legacy behavior). Stamped on
	// inbound messages by the chat handlers after they've resolved the
	// session row, so the agent runtime can route workspace IO to
	// projects/<id>/ instead of sessions/<chat>/.
	ProjectID   string
	UserID      string // user identifier
	OwnerUserID string // fluctio user that owns the agent (for multi-user routing)
	// PlatformUserID is the sender's platform-side id exactly as the
	// channel adapter reported it (QQ openid, Telegram id, …). The gateway's
	// single-user flatten rewrites UserID to the owner; this keeps the
	// original so IM identity binding (/claim) and the admin allowlist —
	// both keyed by platform id — still see who is talking. Empty on
	// messages that never went through that flatten.
	PlatformUserID string
	// SessionKey, when set, pins the turn to that exact session_key
	// instead of resolving the active session for the channel triple.
	// Set by the failure sweep's replay: after /new the triple resolves
	// to a fresher session, and a replay must continue the conversation
	// that actually failed. Empty for every other producer.
	SessionKey string
	// AgentID is an *explicit* agent target. Non-empty when the source
	// of the message already knows which agent should handle it (cron
	// jobs, web chat, sub-agent spawns) — bypasses binding lookup +
	// default-agent fallback in routeDM. Empty for IM-channel messages
	// where the gateway has to figure out the agent from bindings.
	AgentID    string
	MessageID  string // unique message identifier within the chat
	Text       string // message text
	PeerKind   string // "group" or "dm"
	SenderName string // display name of the sender
	// SenderAvatarURL is the platform-side avatar URL for the message
	// sender, when the channel can provide one (Discord serves
	// `cdn.discordapp.com/avatars/<user_id>/<hash>.png`; Telegram/Slack
	// need a separate API hit so the bridges leave this empty for now).
	// Stored on the session_message row as UI-only metadata — the LLM
	// never sees it — so the web chat panel can render an avatar +
	// nickname header on each IM-routed user bubble.
	SenderAvatarURL string
	Mentions        []string    // @usernames mentioned in the message
	IsBotMessage    bool        // true if the message was sent by a bot
	PhotoURL        string      // URL of attached photo (if any) — single-image legacy field
	PhotoURLs       []string    // URLs of attached photos. Independent of PhotoURL so old single-image callers (Telegram bridge etc.) keep working untouched; new web-chat path uses this for multi-image attachments.
	ImagePaths      []string    // Local workspace paths of attached images, materialized from PhotoURLs by the agent loop at ingest so the vision tool / non-multimodal routing can read them without the LLM truncating base64.
	MediaItems      []MediaItem // downloaded inbound files/images to materialize into the session workspace
	ReplyToMsgID    string      // message ID being replied to
	// Params is a freeform structured-parameter blob supplied by the
	// calling client (typically a third-party app via the chat
	// completions API's `params` field). The agent loop renders it as
	// a per-turn system message so the LLM can honor it when calling
	// tools. Scope is per-request — not stored in session history,
	// next turn ships its own params (or none). nil / empty when the
	// inbound source doesn't supply params (IM channels, web chat).
	Params map[string]any
	// Source distinguishes user-originated messages from runtime-
	// originated ones (cron, heartbeat, sub-agent, goal continuations).
	// Empty means "user". See the Source* constants. Read this on the
	// agent-loop side to decide whether the turn should fire downstream
	// reactions that are only valid for genuine user input.
	Source string
	// SharedIdentity is set by the gateway when the channel has
	// shared_identity enabled. The agent loop uses this to resolve
	// sessions by owner identity instead of by channel triple, so
	// conversations are shared across all channels.
	SharedIdentity bool
	// Lang is the chatter's UI language preference, forwarded by the web
	// client from its i18n locale (localStorage "fluctio-locale") so
	// slash-command replies and other runtime-rendered text can localize.
	// Empty for IM channels and legacy callers; consumers fall back to a
	// default. See agent.popLang (extraction) and agent.slashT (lookup).
	Lang string
	// ReplyRoute overrides where the gateway worker delivers this
	// inbound's reply. Set by the cron scheduler for background jobs with
	// deliver=true: the turn runs on the internal heartbeat channel in
	// the job's own cron_<id> session, but the reply is routed to the
	// job's bound conversation instead of being discarded as an unknown
	// outbound channel. Nil = reply follows the inbound's own triple.
	ReplyRoute *ReplyRoute
}

// ReplyRoute is the delivery override an inbound can carry (see
// InboundMessage.ReplyRoute).
type ReplyRoute struct {
	Channel   string
	AccountID string
	ChatID    string
}

// SessionTriple returns the (channel, accountID, chatID) used for session
// resolution. When SharedIdentity is enabled, all channels converge on a
// single virtual triple so they share one session. The real Channel /
// AccountID / ChatID remain intact on the message for outbound routing.
func (m *InboundMessage) SessionTriple() (channel, accountID, chatID string) {
	if m.SharedIdentity {
		return "shared", "", m.UserID
	}
	return m.Channel, m.AccountID, m.ChatID
}

// SteerOrigin is the outbound identity of a message's origin — the same
// (channel, accountID) a reply to it would be routed through. SessionTriple
// collapses all channels onto one shared session when SharedIdentity is on,
// so mid-turn steering (folding an arriving message into the running turn)
// keys on SteerOrigin instead: a turn only accepts steers from the channel
// that started it. Cross-channel steers would strand the reply — the
// running turn delivers through ITS origin's channel (web SSE, WeChat,
// Telegram…), so a WeChat message folded into a web turn gets its answer
// on the app and never reaches WeChat.
func (m *InboundMessage) SteerOrigin() string {
	return m.Channel + "\x00" + m.AccountID
}

// OutboundButton represents a button in an inline keyboard.
type OutboundButton struct {
	Text         string
	CallbackData string
	URL          string
}

// AppendNumberedChoices renders the chatter-facing fallback for quick-
// reply choices on channels that can't show native buttons: a header
// line plus "1. label" rows, appended to text. Shared by the gateway's
// generic-channel branch and QQ's keyboard-reject retry so both paths
// stay word-for-word identical. Returns text unchanged when choices is
// empty.
func AppendNumberedChoices(text string, choices []string) string {
	if len(choices) == 0 {
		return text
	}
	numbered := text + "\n\n💬 回复序号或直接输入："
	for i, c := range choices {
		numbered += fmt.Sprintf("\n%d. %s", i+1, c)
	}
	return numbered
}

// MediaItem is an attachment whose bytes are already resolved (read
// from workspace.Store / sandbox snapshot / wherever) by the time the
// message lands on the bus. Channels that can't access the host
// filesystem (e2b path) still need to upload to Telegram/Discord/etc.,
// so we ship the bytes inline rather than asking each channel adapter
// to hold a workspace.Store reference.
type MediaItem struct {
	Filename    string // for content-type sniffing + display in IM
	ContentType string // optional override; channels can sniff if empty
	Bytes       []byte
}

// OutboundMessage represents a message to be sent to a channel.
type OutboundMessage struct {
	Channel      string             // target channel type
	AccountID    string             // target account within the channel
	AgentID      string             // originating agent — used by the WebChannel to route SSE events to the right (agent, session) pair; harmless for IM channels (which key on AccountID).
	ChatID       string             // target chat identifier
	Text         string             // message text
	ReplyToMsgID string             // reply to specific message
	ParseMode    string             // "MarkdownV2", "HTML", ""
	Buttons      [][]OutboundButton // inline keyboard rows
	EditMsgID    string             // edit existing message instead of sending new
	MediaPaths   []string           // file paths to attach (from MEDIA: protocol; host-mounted backends only)
	MediaItems   []MediaItem        // pre-resolved attachments — channel uploads bytes directly
	// AllowSplit, when true on a WeChat-bound message, lets the adapter
	// honor SplitMessageMarker and emit multiple bubbles. False (default)
	// collapses the marker to a newline so a stray marker doesn't leak
	// as literal text. Stamped by the originating Agent based on its
	// effective splitReplies setting (per-agent override OR system
	// default) — see internal/agent/loop.go. Harmless on non-WeChat
	// channels: they ignore the field.
	AllowSplit bool
	// PartIndex is the 1-based ordinal of this message among the parts
	// produced by the outbound send controller for one logical reply.
	// Channels that need idempotent retries (e.g. QQ msg_id+msg_seq
	// deduplication) derive a stable sequence from it.
	PartIndex int
}

// MessageBus is an async message queue. By default it is backed by Go
// channels. When constructed with Redis, producers still write to Inbound /
// Outbound, but non-local traffic is bridged through Redis Streams so multiple
// Fluctio replicas share one delivery center.
type MessageBus struct {
	Inbound  chan InboundMessage
	Outbound chan OutboundMessage

	inboundConsume  chan InboundMessage
	outboundConsume chan OutboundMessage
	redis           *redisBridge
}

// New creates a new MessageBus with buffered channels.
func New() *MessageBus {
	inbound := make(chan InboundMessage, 100)
	outbound := make(chan OutboundMessage, 100)
	return &MessageBus{
		Inbound:         inbound,
		Outbound:        outbound,
		inboundConsume:  inbound,
		outboundConsume: outbound,
	}
}

type RedisConfig struct {
	Client   *redis.Client
	Prefix   string
	Group    string
	Consumer string
}

// NewRedis creates a MessageBus that uses Redis Streams for shared inbound and
// outbound delivery. Web/API traffic stays local because browser SSE and
// HTTP callers are tied to the current process.
func NewRedis(cfg RedisConfig) *MessageBus {
	inbound := make(chan InboundMessage, 100)
	outbound := make(chan OutboundMessage, 100)
	inboundConsume := make(chan InboundMessage, 100)
	outboundConsume := make(chan OutboundMessage, 100)
	prefix := strings.Trim(cfg.Prefix, ":")
	if prefix == "" {
		prefix = "fluctio"
	}
	group := cfg.Group
	if group == "" {
		group = "fluctio"
	}
	consumer := cfg.Consumer
	if consumer == "" {
		// Stable per-host name: UnixNano renamed the consumer on every
		// restart, so messages delivered-but-unacked by the previous
		// process sat in the PEL forever (">" only reads NEW entries and
		// never matches the old consumer name again). Same host + same
		// group keeps the identity; reclaimPending drains the leftover.
		host, herr := os.Hostname()
		if herr != nil || host == "" {
			host = "localhost"
		}
		consumer = "consumer-" + sanitizeConsumerHost(host)
	}
	return &MessageBus{
		Inbound:         inbound,
		Outbound:        outbound,
		inboundConsume:  inboundConsume,
		outboundConsume: outboundConsume,
		redis: &redisBridge{
			client:         cfg.Client,
			prefix:         prefix,
			group:          group,
			consumer:       consumer,
			inboundKey:     prefix + ":bus:inbound",
			outboundKey:    prefix + ":bus:outbound",
			inboundLocal:   inboundConsume,
			outboundLocal:  outboundConsume,
			inboundSource:  inbound,
			outboundSource: outbound,
			outbox:         newOutbox(""),
			claimEvery:     defaultClaimEvery,
		},
	}
}

func (b *MessageBus) InboundConsumer() <-chan InboundMessage {
	if b == nil || b.inboundConsume == nil {
		return nil
	}
	return b.inboundConsume
}

func (b *MessageBus) OutboundConsumer() <-chan OutboundMessage {
	if b == nil || b.outboundConsume == nil {
		return nil
	}
	return b.outboundConsume
}

func (b *MessageBus) Start(ctx context.Context) error {
	if b == nil || b.redis == nil {
		return nil
	}
	return b.redis.start(ctx)
}

type redisBridge struct {
	client         streamClient
	prefix         string
	group          string
	consumer       string
	inboundKey     string
	outboundKey    string
	inboundLocal   chan InboundMessage
	outboundLocal  chan OutboundMessage
	inboundSource  chan InboundMessage
	outboundSource chan OutboundMessage
	outbox         *outbox
	// claimEvery is how often the consume loop interleaves an XAutoClaim
	// sweep (draining PEL entries stranded by slow handlers or a dead
	// predecessor). 12 iterations ≈ once a minute while idle (5s
	// XReadGroup blocks), faster under load.
	claimEvery int
}

// streamClient is the slice of the go-redis API the bridge uses, as an
// interface so tests can drive failure/repair sequences (publish retry,
// outbox replay, PEL reclaim) without a live Redis. *redis.Client
// satisfies it directly.
type streamClient interface {
	XAdd(ctx context.Context, a *redis.XAddArgs) *redis.StringCmd
	XReadGroup(ctx context.Context, a *redis.XReadGroupArgs) *redis.XStreamSliceCmd
	XAutoClaim(ctx context.Context, a *redis.XAutoClaimArgs) *redis.XAutoClaimCmd
	XAck(ctx context.Context, stream, group string, ids ...string) *redis.IntCmd
	XGroupCreateMkStream(ctx context.Context, stream, group, start string) *redis.StatusCmd
}

func (r *redisBridge) start(ctx context.Context) error {
	if r.client == nil {
		return errors.New("redis bus requires client")
	}
	for _, key := range []string{r.inboundKey, r.outboundKey} {
		if err := r.client.XGroupCreateMkStream(ctx, key, r.group, "0").Err(); err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
			return fmt.Errorf("create redis stream group %s: %w", key, err)
		}
	}
	go r.publishInbound(ctx)
	go r.publishOutbound(ctx)
	go r.consumeInbound(ctx)
	go r.consumeOutbound(ctx)
	go r.replayOutbox(ctx)
	slog.Info("redis message bus enabled", "prefix", r.prefix, "group", r.group, "consumer", r.consumer)
	return nil
}

// Publish retry policy: the first XAdd attempt is immediate, then up to
// xaddRetries retries with exponential backoff (xaddBackoff * 2^i).
// Failures beyond that spool to the disk outbox — see outbox.go.
const (
	xaddRetries       = 3
	xaddBackoff       = 200 * time.Millisecond
	defaultClaimEvery = 12
	// outboxReplayEvery paces the background replay loop; the first run
	// happens immediately at bridge start (Redis was just reachable
	// enough to create the groups).
	outboxReplayEvery = 30 * time.Second
)

func (r *redisBridge) publishInbound(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-r.inboundSource:
			if localOnly(msg.Channel) {
				deliver(ctx, r.inboundLocal, msg)
				continue
			}
			r.publish(ctx, r.inboundKey, msg, "inbound", msg.Channel, msg.AccountID)
		}
	}
}

func (r *redisBridge) publishOutbound(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-r.outboundSource:
			if localOnly(msg.Channel) {
				deliver(ctx, r.outboundLocal, msg)
				continue
			}
			r.publish(ctx, r.outboundKey, msg, "outbound", msg.Channel, msg.AccountID)
		}
	}
}

// publish marshals the message, retries XAdd through transient failures,
// and spools to the disk outbox when Redis stays unreachable — so an
// outage queues instead of dropping. Nothing here can block longer than
// the retry window (~1.4s worst case), keeping the publish loops
// responsive to ctx cancellation and the source channels draining.
func (r *redisBridge) publish(ctx context.Context, key string, msg any, kind, channel, accountID string) {
	payload, err := json.Marshal(msg)
	if err != nil {
		// Unmarshalable messages can never be stored or replayed —
		// dropping now is the only correct move; retrying or spooling
		// would loop forever on the same marshal error.
		slog.Error("redis message marshal failed; dropped", "kind", kind, "channel", channel, "error", err)
		return
	}
	if err := r.publishPayload(ctx, key, payload); err != nil {
		slog.Error("redis "+kind+" enqueue failed; spooling to outbox", "channel", channel, "account", accountID, "error", err)
		if oerr := r.outbox.enqueue(key, payload); oerr != nil {
			// Both Redis and the disk failed — the message is lost. Log
			// loudly; there is nowhere further to send it.
			slog.Error("redis "+kind+" outbox write failed; message lost", "channel", channel, "account", accountID, "error", oerr)
		}
	}
}

// publishPayload attempts XAdd, retrying up to xaddRetries times with
// exponential backoff. It gives up (returning the last error) when the
// context is cancelled — shutdown must not stall on a dead Redis.
func (r *redisBridge) publishPayload(ctx context.Context, key string, payload []byte) error {
	var lastErr error
	for attempt := 0; attempt <= xaddRetries; attempt++ {
		if attempt > 0 {
			delay := xaddBackoff << (attempt - 1) // 200ms, 400ms, 800ms
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		err := r.xaddPayload(ctx, key, payload)
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return lastErr
}

// replayOutbox re-publishes messages spooled during a Redis outage,
// oldest first, until the spool is empty or Redis fails again. The first
// pass runs immediately (start() only succeeds when Redis answered), then
// a ticker picks up entries spooled while the bridge kept running.
func (r *redisBridge) replayOutbox(ctx context.Context) {
	sweep := func(reason string) {
		n, err := r.outbox.replay(func(stream string, payload []byte) error {
			return r.xaddPayload(ctx, stream, payload)
		})
		if err != nil {
			slog.Warn("bus outbox replay incomplete; will retry", "replayed", n, "reason", reason, "error", err)
		} else if n > 0 {
			slog.Info("bus outbox replayed", "messages", n)
		}
	}
	sweep("startup")
	ticker := time.NewTicker(outboxReplayEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep("tick")
		}
	}
}

func (r *redisBridge) xaddPayload(ctx context.Context, key string, payload []byte) error {
	return r.client.XAdd(ctx, &redis.XAddArgs{
		Stream: key,
		MaxLen: 10000,
		Approx: true,
		Values: map[string]any{"payload": payload},
	}).Err()
}

func (r *redisBridge) consumeInbound(ctx context.Context) {
	r.consume(ctx, r.inboundKey, func(payload []byte) error {
		var msg InboundMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			return err
		}
		deliver(ctx, r.inboundLocal, msg)
		return nil
	})
}

func (r *redisBridge) consumeOutbound(ctx context.Context) {
	r.consume(ctx, r.outboundKey, func(payload []byte) error {
		var msg OutboundMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			return err
		}
		deliver(ctx, r.outboundLocal, msg)
		return nil
	})
}

// redisRetryBackoff throttles reconnect attempts while Redis is unreachable.
const redisRetryBackoff = 2 * time.Second

// reclaimPending drains messages stranded in the group's PEL: delivered
// to a consumer that died before acking (crash, pre-stable-name restart).
// Claims anything idle for >= 10 minutes and processes it like fresh
// mail — 10 minutes keeps us clear of legitimately slow handlers that
// are still mid-delivery on a live consumer.
func (r *redisBridge) reclaimPending(ctx context.Context, stream string, handle func([]byte) error) {
	start := "0"
	for ctx.Err() == nil {
		msgs, next, err := r.client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
			Stream:   stream,
			Group:    r.group,
			Consumer: r.consumer,
			MinIdle:  10 * time.Minute,
			Start:    start,
			Count:    50,
		}).Result()
		if err != nil {
			slog.Warn("redis stream reclaim failed", "stream", stream, "error", err)
			return
		}
		for _, xm := range msgs {
			raw, ok := xm.Values["payload"]
			if !ok {
				_ = r.client.XAck(ctx, stream, r.group, xm.ID).Err()
				continue
			}
			payload, ok := raw.(string)
			if !ok {
				_ = r.client.XAck(ctx, stream, r.group, xm.ID).Err()
				continue
			}
			if err := handle([]byte(payload)); err != nil {
				slog.Error("redis stream reclaimed payload failed", "stream", stream, "id", xm.ID, "error", err)
				continue
			}
			_ = r.client.XAck(ctx, stream, r.group, xm.ID).Err()
		}
		if next == "0" {
			return
		}
		start = next
	}
}

func sanitizeConsumerHost(host string) string {
	out := make([]rune, 0, len(host))
	for _, r := range host {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			out = append(out, r)
		} else {
			out = append(out, '_')
		}
	}
	return string(out)
}

func (r *redisBridge) consume(ctx context.Context, stream string, handle func([]byte) error) {
	// Recover mail stranded by a crashed predecessor before settling
	// into the steady-state read loop.
	r.reclaimPending(ctx, stream, handle)
	claimEvery := r.claimEvery
	if claimEvery <= 0 {
		claimEvery = defaultClaimEvery
	}
	iterations := 0
	for ctx.Err() == nil {
		// Steady-state PEL sweep, counted per LOOP iteration (not per
		// successful read — an idle stream's redis.Nil ticks are
		// iterations too). The startup drain above only helps messages
		// stranded BEFORE this process started; entries this process
		// delivered-but-not-acked (agent loop slow, chan full) age into
		// reclaim range while we're live. With 5s blocking reads this
		// fires ~once a minute on an idle stream, faster under load.
		iterations++
		if iterations%claimEvery == 0 {
			r.reclaimPending(ctx, stream, handle)
		}
		res, err := r.client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group:    r.group,
			Consumer: r.consumer,
			Streams:  []string{stream, ">"},
			Count:    10,
			Block:    5 * time.Second,
		}).Result()
		if err != nil {
			if errors.Is(err, redis.Nil) || ctx.Err() != nil {
				continue
			}
			slog.Warn("redis stream read failed", "stream", stream, "error", err)
			// Back off before retrying — XReadGroup's 5s Block only
			// applies while connected; when Redis is down the call
			// returns immediately and an unthrottled retry would busy-
			// loop the CPU and flood the logs.
			select {
			case <-ctx.Done():
				return
			case <-time.After(redisRetryBackoff):
			}
			continue
		}
		for _, xs := range res {
			for _, xm := range xs.Messages {
				raw, ok := xm.Values["payload"]
				if !ok {
					_ = r.client.XAck(ctx, stream, r.group, xm.ID).Err()
					continue
				}
				payload, ok := raw.(string)
				if !ok {
					_ = r.client.XAck(ctx, stream, r.group, xm.ID).Err()
					continue
				}
				if err := handle([]byte(payload)); err != nil {
					slog.Error("redis stream payload failed", "stream", stream, "id", xm.ID, "error", err)
					continue
				}
				if err := r.client.XAck(ctx, stream, r.group, xm.ID).Err(); err != nil {
					slog.Warn("redis stream ack failed", "stream", stream, "id", xm.ID, "error", err)
				}
			}
		}
	}
}

func deliver[T any](ctx context.Context, ch chan T, msg T) {
	select {
	case ch <- msg:
	case <-ctx.Done():
	}
}

func localOnly(channel string) bool {
	return channel == "" || channel == "web" || channel == "api"
}
