package channels

import (
	"math"
	"testing"
	"time"
)

func TestSendRatesForChannelProfiles(t *testing.T) {
	q := SendRatesFor("qq")
	if len(q) != 2 {
		t.Fatalf("qq profiles = %d, want 2 (passive, active)", len(q))
	}
	passive, active := q[0], q[1]
	if passive.Tier != SendTierPassive || passive.Gap != 400*time.Millisecond {
		t.Errorf("qq passive profile = %+v", passive)
	}
	if math.Abs(passive.MessagesPerSecond-2.5) > 1e-6 || math.Abs(passive.CharsPerSecond-3750) > 1e-6 {
		t.Errorf("qq passive rates = %v msg/s %v chars/s", passive.MessagesPerSecond, passive.CharsPerSecond)
	}
	if active.Tier != SendTierActive || active.Gap != 3*time.Second {
		t.Errorf("qq active profile = %+v", active)
	}
	if math.Abs(active.MessagesPerSecond-1.0/3.0) > 1e-6 || math.Abs(active.CharsPerSecond-500) > 1e-6 {
		t.Errorf("qq active rates = %v msg/s %v chars/s", active.MessagesPerSecond, active.CharsPerSecond)
	}

	tg := SendRatesFor("telegram")
	if len(tg) != 1 {
		t.Fatalf("telegram profiles = %d, want 1", len(tg))
	}
	if tg[0].MessagesPerSecond != 1 || tg[0].CharsPerSecond != 3600 || tg[0].Gap != time.Second {
		t.Errorf("telegram profile = %+v", tg[0])
	}

	wx := SendRatesFor("wechat")
	if wx[0].MessagesPerSecond != 2 || wx[0].CharsPerSecond != 28000 || wx[0].Gap != 500*time.Millisecond {
		t.Errorf("wechat profile = %+v", wx[0])
	}

	unknown := SendRatesFor("api")
	if len(unknown) != 1 || !unknown[0].Unlimited || unknown[0].MessagesPerSecond != 0 {
		t.Errorf("unknown channel profile = %+v", unknown)
	}
}

func TestEstimateSendRateTelegramChunks(t *testing.T) {
	// 7200 bytes over a 3600-byte limit → 2 parts, 1s apart.
	est := EstimateSendRate("telegram", 7200, SendRateOptions{})
	if est.PartCount != 2 || len(est.Schedule) != 2 {
		t.Fatalf("parts = %d schedule = %d", est.PartCount, len(est.Schedule))
	}
	if est.Schedule[0].Offset != 0 || est.Schedule[1].Offset != time.Second {
		t.Errorf("offsets = %v, %v", est.Schedule[0].Offset, est.Schedule[1].Offset)
	}
	if est.EstimatedDuration != time.Second {
		t.Errorf("duration = %v, want 1s", est.EstimatedDuration)
	}
	if math.Abs(est.AverageMessagesPerSecond-1) > 1e-6 {
		t.Errorf("avg msg/s = %v, want 1", est.AverageMessagesPerSecond)
	}
	if math.Abs(est.AverageCharsPerSecond-3600) > 1e-6 {
		t.Errorf("avg chars/s = %v, want 3600", est.AverageCharsPerSecond)
	}

	single := EstimateSendRate("telegram", 100, SendRateOptions{})
	if single.PartCount != 1 || single.EstimatedDuration != 0 {
		t.Fatalf("single part estimate = %+v", single)
	}
	if single.AverageMessagesPerSecond != 1 || single.AverageCharsPerSecond != 100 {
		t.Errorf("single avg rates = %v msg/s %v chars/s", single.AverageMessagesPerSecond, single.AverageCharsPerSecond)
	}
}

func TestEstimateSendRateQQPassiveAndActive(t *testing.T) {
	// 9000 runes / 1500 = 6 parts; DM passive quota 4, last 2 active.
	est := EstimateSendRate("qq", 9000, SendRateOptions{PassiveReply: true, PeerKind: "dm"})
	if est.PartCount != 6 || est.PassiveParts != 4 || est.ActiveParts != 2 {
		t.Fatalf("parts=%d passive=%d active=%d", est.PartCount, est.PassiveParts, est.ActiveParts)
	}
	wantOffsets := []time.Duration{0, 400 * time.Millisecond, 800 * time.Millisecond, 1200 * time.Millisecond, 1600 * time.Millisecond, 4600 * time.Millisecond}
	for i, want := range wantOffsets {
		if got := est.Schedule[i].Offset; got != want {
			t.Errorf("part %d offset = %v, want %v", i, got, want)
		}
	}
	for i := 0; i < 4; i++ {
		if est.Schedule[i].Tier != SendTierPassive {
			t.Errorf("part %d tier = %s, want passive", i, est.Schedule[i].Tier)
		}
	}
	for i := 4; i < 6; i++ {
		if est.Schedule[i].Tier != SendTierActive {
			t.Errorf("part %d tier = %s, want active", i, est.Schedule[i].Tier)
		}
	}
	if est.EstimatedDuration != 4600*time.Millisecond {
		t.Errorf("duration = %v, want 4.6s", est.EstimatedDuration)
	}
	wantAvg := 5.0 / 4.6
	if math.Abs(est.AverageMessagesPerSecond-wantAvg) > 1e-6 {
		t.Errorf("avg msg/s = %v, want %v", est.AverageMessagesPerSecond, wantAvg)
	}

	group := EstimateSendRate("qq", 9000, SendRateOptions{PassiveReply: true, PeerKind: "group"})
	if group.PassiveParts != 5 || group.ActiveParts != 1 {
		t.Errorf("group parts passive=%d active=%d, want 5/1", group.PassiveParts, group.ActiveParts)
	}

	activeOnly := EstimateSendRate("qq", 1500, SendRateOptions{PassiveReply: false})
	if activeOnly.PartCount != 1 || activeOnly.ActiveParts != 1 || activeOnly.PassiveParts != 0 {
		t.Fatalf("active-only estimate = %+v", activeOnly)
	}
	if math.Abs(activeOnly.AverageMessagesPerSecond-1.0/3.0) > 1e-6 {
		t.Errorf("active-only rate = %v", activeOnly.AverageMessagesPerSecond)
	}
}

func TestEstimateSendRateRespectsTokenBucketBurst(t *testing.T) {
	p := SendPolicy{
		Channel:     "test",
		TextLimit:   TextLimit{Max: 10, Unit: TextUnitRunes},
		BotQPS:      2,
		BotBurst:    3,
		MaxAttempts: 1,
	}
	// 50 runes / 10 = 5 parts: 3 via initial burst, then 0.5s per token.
	est := p.EstimateSendRate(50, SendRateOptions{})
	want := []time.Duration{0, 0, 0, 500 * time.Millisecond, time.Second}
	if est.PartCount != 5 || len(est.Schedule) != 5 {
		t.Fatalf("parts=%d schedule=%d", est.PartCount, len(est.Schedule))
	}
	for i, w := range want {
		if got := est.Schedule[i].Offset; got != w {
			t.Errorf("part %d offset = %v, want %v", i, got, w)
		}
	}
	if est.EstimatedDuration != time.Second {
		t.Errorf("duration = %v, want 1s", est.EstimatedDuration)
	}
	if math.Abs(est.AverageMessagesPerSecond-4) > 1e-6 {
		t.Errorf("avg msg/s = %v, want 4 over the 1s delivery window", est.AverageMessagesPerSecond)
	}
}

func TestEstimateSendRateWechatLongMessage(t *testing.T) {
	// 50000 bytes / 14000 = 4 parts (14000,14000,14000,8000), gap 500ms.
	est := EstimateSendRate("wechat", 50000, SendRateOptions{})
	if est.PartCount != 4 {
		t.Fatalf("parts = %d, want 4", est.PartCount)
	}
	if est.EstimatedDuration != 1500*time.Millisecond {
		t.Errorf("duration = %v, want 1.5s", est.EstimatedDuration)
	}
	if math.Abs(est.AverageMessagesPerSecond-2) > 1e-6 {
		t.Errorf("avg msg/s = %v, want 2", est.AverageMessagesPerSecond)
	}
	if math.Abs(est.AverageCharsPerSecond-25000) > 1e-6 {
		t.Errorf("avg chars/s = %v, want 25000", est.AverageCharsPerSecond)
	}
}

func TestEstimateSendRateZeroAndUnlimited(t *testing.T) {
	est := EstimateSendRate("api", 1000, SendRateOptions{})
	if est.PartCount != 1 || len(est.Schedule) != 1 || !est.Unlimited || est.EstimatedDuration != 0 {
		t.Errorf("unlimited estimate = %+v", est)
	}
	zero := EstimateSendRate("telegram", 0, SendRateOptions{})
	if zero.PartCount != 0 || len(zero.Schedule) != 0 {
		t.Errorf("zero-length estimate should have no parts: %+v", zero)
	}
}
