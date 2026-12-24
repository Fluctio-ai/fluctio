package channels

import "time"

// TextUnit selects how a channel's single-message text limit is
// measured. Telegram/LINE/Discord count characters; WeChat's iLink
// rejects text above 16 KiB UTF-8 bytes, so byte limits need their
// own unit.
type TextUnit int

const (
	TextUnitRunes TextUnit = iota
	TextUnitBytes
)

// TextLimit is the maximum size of one physical text message for a
// channel. Max <= 0 disables central splitting (the adapter's own
// splitter, if any, remains the safety net).
type TextLimit struct {
	Max  int
	Unit TextUnit
}

// SendPolicy controls outbound pacing, chunking, retry, and per-turn
// quotas for one channel. Defaults live in PolicyFor; Manager
// overrides them through SetSendPolicy.
type SendPolicy struct {
	Channel string
	// TextLimit is the largest single text chunk the controller hands
	// to an adapter. Defaults stay below the adapter's own splitter
	// threshold so chunks are never re-split into smaller fragments.
	TextLimit TextLimit
	// BotQPS / BotBurst configure the per-(channel, account) token
	// bucket. <= 0 means unlimited.
	BotQPS   float64
	BotBurst int
	// ChatInterval is the minimum gap between consecutive sends to the
	// same chat.
	ChatInterval time.Duration
	// ActiveChatInterval adds a larger per-chat gap for parts that are
	// not platform "passive replies" (currently QQ only).
	ActiveChatInterval time.Duration
	// MaxPerTurn caps physical sends per inbound turn (0 = unlimited).
	// WeChat's iLink context_token allows at most 10 sends per turn;
	// overflow is deferred until the next inbound message refreshes
	// the token.
	MaxPerTurn int
	// MaxAttempts is the total number of tries for one part, including
	// the initial attempt. < 2 disables retries.
	MaxAttempts int
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
}

// PolicyFor returns conservative per-channel send defaults, chosen at
// roughly 60-80% of each platform's documented limits so short bursts
// still go out immediately while sustained traffic stays under the
// platform's thresholds.
func PolicyFor(channel string) SendPolicy {
	switch channel {
	case "qq":
		return SendPolicy{
			Channel:            "qq",
			TextLimit:          TextLimit{Max: 1500, Unit: TextUnitRunes},
			BotQPS:             5,
			BotBurst:           4,
			ChatInterval:       400 * time.Millisecond,
			ActiveChatInterval: 3 * time.Second,
			MaxAttempts:        3,
			BaseBackoff:        500 * time.Millisecond,
			MaxBackoff:         10 * time.Second,
		}
	case "wechat":
		return SendPolicy{
			Channel:      "wechat",
			TextLimit:    TextLimit{Max: 14000, Unit: TextUnitBytes},
			BotQPS:       4,
			BotBurst:     2,
			ChatInterval: 500 * time.Millisecond,
			MaxPerTurn:   10,
			MaxAttempts:  2,
			BaseBackoff:  500 * time.Millisecond,
			MaxBackoff:   10 * time.Second,
		}
	case "telegram":
		return SendPolicy{
			Channel:      "telegram",
			TextLimit:    TextLimit{Max: 3600, Unit: TextUnitBytes},
			BotQPS:       25,
			BotBurst:     5,
			ChatInterval: time.Second,
			MaxAttempts:  3,
			BaseBackoff:  time.Second,
			MaxBackoff:   30 * time.Second,
		}
	case "discord":
		return SendPolicy{
			Channel:      "discord",
			TextLimit:    TextLimit{Max: 1900, Unit: TextUnitRunes},
			BotQPS:       40,
			BotBurst:     10,
			ChatInterval: time.Second,
			MaxAttempts:  3,
			BaseBackoff:  time.Second,
			MaxBackoff:   30 * time.Second,
		}
	case "slack":
		return SendPolicy{
			Channel:      "slack",
			TextLimit:    TextLimit{Max: 4000, Unit: TextUnitRunes},
			BotQPS:       2,
			BotBurst:     5,
			ChatInterval: time.Second,
			MaxAttempts:  3,
			BaseBackoff:  time.Second,
			MaxBackoff:   30 * time.Second,
		}
	case "feishu":
		return SendPolicy{
			Channel:      "feishu",
			TextLimit:    TextLimit{Max: 20000, Unit: TextUnitBytes},
			BotQPS:       40,
			BotBurst:     10,
			ChatInterval: 250 * time.Millisecond,
			MaxAttempts:  3,
			BaseBackoff:  500 * time.Millisecond,
			MaxBackoff:   10 * time.Second,
		}
	case "line":
		return SendPolicy{
			Channel:      "line",
			TextLimit:    TextLimit{Max: 4800, Unit: TextUnitRunes},
			BotQPS:       2,
			BotBurst:     2,
			ChatInterval: time.Second,
			MaxAttempts:  3,
			BaseBackoff:  time.Second,
			MaxBackoff:   30 * time.Second,
		}
	default:
		return SendPolicy{Channel: channel, MaxAttempts: 1}
	}
}

// sendPolicyForLocked resolves a channel's active policy. Caller holds m.mu.
func (m *Manager) sendPolicyForLocked(channel string) SendPolicy {
	if p, ok := m.sendPolicies[channel]; ok {
		return p
	}
	return PolicyFor(channel)
}
