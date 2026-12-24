package channels

import (
	"math"
	"time"
)

// SendTier names the pacing class of a physical message. Most channels
// have a single "standard" tier; QQ splits into "passive" (replies that
// carry msg_id and count against the per-message passive quota) and
// "active" (everything else, paced by the much tighter active limits).
type SendTier string

const (
	SendTierStandard SendTier = "standard"
	SendTierPassive  SendTier = "passive"
	SendTierActive   SendTier = "active"
)

// SendRateProfile is the steady-state rate of one pacing tier of a
// channel, derived from its text limit and frequency policy.
//
// MessagesPerSecond combines the account token bucket (BotQPS) and the
// per-chat gap; the slower constraint wins. CharsPerSecond is
// MessagesPerSecond scaled by the channel's maximum text chunk size.
// Unlimited is true when neither constraint is configured (rate fields
// are then 0 rather than infinite).
type SendRateProfile struct {
	Channel           string
	Tier              SendTier
	MaxText           int
	Unit              TextUnit
	Gap               time.Duration
	Burst             int
	MessagesPerSecond float64
	CharsPerSecond    float64
	Unlimited         bool
}

// SendRateOptions describes the turn kind for quota-aware channels.
// It is ignored on channels without passive/active tiers.
type SendRateOptions struct {
	// PassiveReply marks a reply to an inbound message. On QQ this opens
	// the passive quota (4 parts for DM, 5 for group); parts beyond it
	// fall back to the active pacing tier.
	PassiveReply bool
	// PeerKind is "dm" (default) or "group" for QQ's passive quota.
	PeerKind string
}

// SendPartRate describes one concrete physical part in a turn: when it
// is dispatched relative to the first part, which tier paces it, and
// that tier's steady-state rate.
type SendPartRate struct {
	Index             int // 1-based ordinal, matching bus.OutboundMessage.PartIndex
	Tier              SendTier
	Offset            time.Duration // dispatch time relative to the first part
	GapAfter          time.Duration // minimum gap before the next part
	MessagesPerSecond float64
	CharsPerSecond    float64
	Unlimited         bool
}

// SendRateEstimate is the estimated rate/schedule for one message of
// textLength units (runes or UTF-8 bytes, matching the channel's
// TextLimit.Unit). It combines the text limit (how many parts), the
// token bucket burst (how many can go immediately), per-chat gaps, and
// QQ's passive/active tiers.
type SendRateEstimate struct {
	Channel           string
	TextLength        int
	PartCount         int
	PassiveParts      int
	ActiveParts       int
	Profiles          []SendRateProfile
	Schedule          []SendPartRate
	EstimatedDuration time.Duration // offset of the last part; 0 for a single/unlimited burst
	// AverageMessagesPerSecond is the observed inter-part dispatch rate
	// (PartCount-1)/EstimatedDuration for multi-part sends, or the
	// last tier's steady rate for a single part. Sometimes called
	// "effective rate" for a concrete payload.
	AverageMessagesPerSecond float64
	AverageCharsPerSecond    float64
	Unlimited                bool
}

// SendRatesFor returns the steady-state rate profiles for a channel's
// built-in policy. Channel "qq" returns two profiles (passive, active);
// every other channel returns one (standard).
func SendRatesFor(channel string) []SendRateProfile {
	return PolicyFor(channel).SendRates()
}

// SendRates returns the steady-state rate profiles derived from p.
// The first profile is the channel's standard/passive tier, the second
// (QQ only) is the active tier.
func (p SendPolicy) SendRates() []SendRateProfile {
	if p.Channel == "qq" {
		passiveGap := p.ChatInterval
		activeGap := p.ActiveChatInterval
		if activeGap < passiveGap {
			activeGap = passiveGap
		}
		return []SendRateProfile{
			p.rateProfile(SendTierPassive, passiveGap),
			p.rateProfile(SendTierActive, activeGap),
		}
	}
	return []SendRateProfile{p.rateProfile(SendTierStandard, p.ChatInterval)}
}

func (p SendPolicy) rateProfile(tier SendTier, gap time.Duration) SendRateProfile {
	r := SendRateProfile{
		Channel: p.Channel,
		Tier:    tier,
		MaxText: p.TextLimit.Max,
		Unit:    p.TextLimit.Unit,
		Gap:     gap,
		Burst:   p.BotBurst,
	}
	mps, unlimited := effectiveMessagesPerSecond(p.BotQPS, gap)
	if unlimited {
		r.Unlimited = true
		return r
	}
	r.MessagesPerSecond = mps
	if p.TextLimit.Max > 0 {
		r.CharsPerSecond = mps * float64(p.TextLimit.Max)
	}
	return r
}

// effectiveMessagesPerSecond combines bot-level QPS and per-chat gap.
// Returns unlimited=true only when both constraints are absent.
func effectiveMessagesPerSecond(botQPS float64, gap time.Duration) (float64, bool) {
	limited := false
	mps := 0.0
	if botQPS > 0 {
		mps = botQPS
		limited = true
	}
	if gap > 0 {
		gapRate := 1.0 / gap.Seconds()
		if !limited || gapRate < mps {
			mps = gapRate
		}
		limited = true
	}
	if !limited {
		return 0, true
	}
	return mps, false
}

// EstimateSendRate estimates the per-part schedule and effective rate
// for a channel's built-in policy. textLength is measured in runes or
// UTF-8 bytes according to the channel's policy TextLimit.Unit.
func EstimateSendRate(channel string, textLength int, opts SendRateOptions) SendRateEstimate {
	return PolicyFor(channel).EstimateSendRate(textLength, opts)
}

// EstimateSendRate estimates the per-part schedule and effective rate
// for one concrete message under p.
func (p SendPolicy) EstimateSendRate(textLength int, opts SendRateOptions) SendRateEstimate {
	profiles := p.SendRates()
	est := SendRateEstimate{
		Channel:    p.Channel,
		TextLength: textLength,
		Profiles:   profiles,
	}
	if textLength <= 0 {
		est.Unlimited = profilesUnlimited(profiles)
		return est
	}

	partCount := 1
	if p.TextLimit.Max > 0 {
		partCount = (textLength + p.TextLimit.Max - 1) / p.TextLimit.Max
		if partCount < 1 {
			partCount = 1
		}
	}
	est.PartCount = partCount

	// Assign pacing tiers: QQ replies use the passive tier for the
	// first quota parts and active afterwards; all other channels use
	// their single standard profile.
	standard := profiles[0]
	passive, active := standard, standard
	quota := 0
	if p.Channel == "qq" && len(profiles) >= 2 {
		passive, active = profiles[0], profiles[1]
		if opts.PassiveReply {
			quota = qqPassiveQuotaFor(opts.PeerKind)
			if quota > partCount {
				quota = partCount
			}
		} else {
			quota = 0
		}
		est.PassiveParts = quota
		est.ActiveParts = partCount - quota
	}
	tierAt := func(i int) SendRateProfile {
		if p.Channel == "qq" && len(profiles) >= 2 {
			if i < quota {
				return passive
			}
			return active
		}
		return standard
	}

	// Simulate the token bucket + per-chat gap the controller applies.
	// All times are seconds from the first send.
	unlimitedTokens := p.BotQPS <= 0 || p.BotBurst <= 0
	burst := float64(p.BotBurst)
	tokens := burst
	lastUpdate := 0.0
	prevSend := 0.0
	prevGap := time.Duration(0)
	est.Schedule = make([]SendPartRate, 0, partCount)

	for i := 0; i < partCount; i++ {
		ready := 0.0
		if i > 0 {
			ready = prevSend + prevGap.Seconds()
		}
		sendAt := ready
		if !unlimitedTokens {
			if ready > lastUpdate {
				tokens += (ready - lastUpdate) * p.BotQPS
				if tokens > burst {
					tokens = burst
				}
				lastUpdate = ready
			}
			if tokens < 1 {
				need := 1 - tokens
				sendAt = ready + need/p.BotQPS
				tokens = 0
				lastUpdate = sendAt
			} else {
				tokens -= 1
			}
		}
		prof := tierAt(i)
		est.Schedule = append(est.Schedule, SendPartRate{
			Index:             i + 1,
			Tier:              prof.Tier,
			Offset:            secondsToDuration(sendAt),
			GapAfter:          prof.Gap,
			MessagesPerSecond: prof.MessagesPerSecond,
			CharsPerSecond:    prof.CharsPerSecond,
			Unlimited:         prof.Unlimited,
		})
		prevSend = sendAt
		prevGap = prof.Gap
	}

	last := est.Schedule[len(est.Schedule)-1]
	est.EstimatedDuration = last.Offset
	est.Unlimited = profilesUnlimited(profiles)

	avgPartText := float64(textLength) / float64(partCount)
	if partCount > 1 && est.EstimatedDuration > 0 {
		avgMPS := float64(partCount-1) / est.EstimatedDuration.Seconds()
		est.AverageMessagesPerSecond = avgMPS
		est.AverageCharsPerSecond = avgMPS * avgPartText
	} else if !last.Unlimited {
		// Single part (or zero-duration burst): report the tier's
		// steady-state rate rather than dividing by zero.
		est.AverageMessagesPerSecond = last.MessagesPerSecond
		est.AverageCharsPerSecond = last.MessagesPerSecond * avgPartText
	}
	return est
}

func profilesUnlimited(profiles []SendRateProfile) bool {
	if len(profiles) == 0 {
		return true
	}
	for _, p := range profiles {
		if !p.Unlimited {
			return false
		}
	}
	return true
}

func secondsToDuration(sec float64) time.Duration {
	if sec <= 0 || math.IsNaN(sec) {
		return 0
	}
	return time.Duration(sec * float64(time.Second))
}
