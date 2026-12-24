package channels

import (
	"errors"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/slack-go/slack"
)

func TestClassifySendErrorQQ(t *testing.T) {
	cases := []struct {
		name string
		err  error
		kind failureKind
	}{
		{"http429", &qqSendError{Status: 429, msg: "429"}, failureRateLimited},
		{"freq22009", &qqSendError{Status: 400, Code: 22009, msg: "x"}, failureRateLimited},
		{"freq40034100", &qqSendError{Status: 400, Code: 40034100, msg: "x"}, failureRateLimited},
		{"tooLong", &qqSendError{Status: 400, Code: 40054007, msg: "x"}, failureTooLong},
		{"duplicate", &qqSendError{Status: 400, Code: 40054005, msg: "x"}, failureDuplicate},
		{"passiveExhausted", &qqSendError{Status: 400, Code: 40034128, msg: "x"}, failurePermanent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifySendError("qq", tc.err)
			if got.kind != tc.kind {
				t.Errorf("kind = %v, want %v", got.kind, tc.kind)
			}
		})
	}
}

func TestClassifySendErrorSDKTypes(t *testing.T) {
	tg := &tgbotapi.Error{Code: 429, ResponseParameters: tgbotapi.ResponseParameters{RetryAfter: 3}}
	if f := classifySendError("telegram", tg); f.kind != failureRateLimited || f.retryAfter != 3*time.Second {
		t.Errorf("telegram: got %+v", f)
	}
	dc := &discordgo.RateLimitError{RateLimit: &discordgo.RateLimit{TooManyRequests: &discordgo.TooManyRequests{RetryAfter: 2 * time.Second}}}
	if f := classifySendError("discord", dc); f.kind != failureRateLimited || f.retryAfter != 2*time.Second {
		t.Errorf("discord: got %+v", f)
	}
	sl := &slack.RateLimitedError{RetryAfter: 5 * time.Second}
	if f := classifySendError("slack", sl); f.kind != failureRateLimited || f.retryAfter != 5*time.Second {
		t.Errorf("slack: got %+v", f)
	}
	fs := &feishuAPIError{Status: 400, Code: 230020, msg: "x"}
	if f := classifySendError("feishu", fs); f.kind != failureRateLimited {
		t.Errorf("feishu: got %+v", f)
	}
}

func TestClassifySendErrorWeChatAndGeneric(t *testing.T) {
	wx := errors.New(`wechat send: ret=-2 errmsg=prepare failed`)
	if f := classifySendError("wechat", wx); f.kind != failureQuota {
		t.Errorf("wechat ret=-2 should be non-retryable quota, got %+v", f)
	}
	generic := errors.New("line https://api.line.me/v2/bot/message/push HTTP 429: {}\nretry after 7")
	if f := classifySendError("line", generic); f.kind != failureRateLimited || f.retryAfter != 7*time.Second {
		t.Errorf("generic 429: got %+v", f)
	}
	if f := classifySendError("line", errors.New("HTTP 400: bad")); f.kind != failurePermanent {
		t.Errorf("400 should be permanent, got %+v", f)
	}
}

func TestPolicyForWithinSafetyMargins(t *testing.T) {
	cases := map[string]struct {
		limit  int
		unit   TextUnit
		qpsMax float64
	}{
		"qq":       {1500, TextUnitRunes, 10},
		"wechat":   {14000, TextUnitBytes, 10},
		"telegram": {3600, TextUnitBytes, 30},
		"discord":  {1900, TextUnitRunes, 50},
		"slack":    {4000, TextUnitRunes, 5},
		"feishu":   {20000, TextUnitBytes, 50},
		"line":     {4800, TextUnitRunes, 5},
	}
	for ch, want := range cases {
		p := PolicyFor(ch)
		if p.TextLimit.Max > want.limit || p.TextLimit.Max <= 0 {
			t.Errorf("%s text limit %d (unit %v) out of expected range", ch, p.TextLimit.Max, p.TextLimit.Unit)
		}
		if p.TextLimit.Unit != want.unit {
			t.Errorf("%s text unit = %v, want %v", ch, p.TextLimit.Unit, want.unit)
		}
		if p.BotQPS <= 0 || p.BotQPS > want.qpsMax {
			t.Errorf("%s BotQPS = %v, want (0, %v]", ch, p.BotQPS, want.qpsMax)
		}
		if p.BotBurst <= 0 || p.ChatInterval <= 0 {
			t.Errorf("%s burst/interval not positive", ch)
		}
	}
}

func TestRetryBackoffCaps(t *testing.T) {
	p := SendPolicy{BaseBackoff: 10 * time.Millisecond, MaxBackoff: 30 * time.Millisecond}
	if got := retryBackoff(p, 1); got != 10*time.Millisecond {
		t.Errorf("attempt 1 = %v", got)
	}
	if got := retryBackoff(p, 2); got != 20*time.Millisecond {
		t.Errorf("attempt 2 = %v", got)
	}
	if got := retryBackoff(p, 5); got != 30*time.Millisecond {
		t.Errorf("attempt 5 = %v, want cap 30ms", got)
	}
}

func TestQQMsgSeqForPartStableAcrossRetries(t *testing.T) {
	a := qqMsgSeqForPart("msg-1", "hello", 1)
	b := qqMsgSeqForPart("msg-1", "hello", 1)
	if a != b {
		t.Fatalf("same part should derive same seq: %d vs %d", a, b)
	}
	if c := qqMsgSeqForPart("msg-1", "hello", 2); c == a {
		t.Fatalf("different part index collided on seq %d", a)
	}
	if a < 0 || a >= qqMsgSeqMod {
		t.Fatalf("seq %d out of range", a)
	}
}
