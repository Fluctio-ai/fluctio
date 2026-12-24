package channels

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/slack-go/slack"
)

type failureKind int

const (
	failurePermanent failureKind = iota
	failureRateLimited
	failureTooLong
	failureDuplicate
	failureQuota
)

type failureScope int

const (
	scopeChat failureScope = iota
	scopeAccount
)

type sendFailure struct {
	kind       failureKind
	scope      failureScope
	retryAfter time.Duration
}

// classifySendError maps adapter errors onto the controller's retry
// policy. Only explicit "request rejected" rate-limit signals are
// automatically retried; ambiguous transport timeouts are not (they may
// have already delivered the message).
func classifySendError(channel string, err error) sendFailure {
	if err == nil {
		return sendFailure{kind: failurePermanent}
	}

	// QQ: typed status + business code from qqBuildSendError.
	var qe *qqSendError
	if errors.As(err, &qe) {
		if qe.Status == http.StatusTooManyRequests ||
			qe.Code == 22009 || qe.Code == 40034100 || qe.Code == 40034133 || qe.Code == 40073001 {
			return sendFailure{kind: failureRateLimited, scope: scopeAccount}
		}
		if qe.Code == 40054007 || qe.Code == 40054018 || qe.Code == 40034116 {
			return sendFailure{kind: failureTooLong, scope: scopeChat}
		}
		if qe.Code == 40054005 {
			return sendFailure{kind: failureDuplicate, scope: scopeChat}
		}
		return sendFailure{kind: failurePermanent, scope: scopeChat}
	}

	// Feishu: 230020 is the per-user/group frequency limit; HTTP 429
	// is the gateway-level frequency limit.
	var fe *feishuAPIError
	if errors.As(err, &fe) {
		if fe.Status == http.StatusTooManyRequests || fe.Code == 230020 || fe.Code == 99991400 {
			scope := scopeChat
			if fe.Status == http.StatusTooManyRequests {
				scope = scopeAccount
			}
			return sendFailure{kind: failureRateLimited, scope: scope, retryAfter: fe.RetryAfter}
		}
		return sendFailure{kind: failurePermanent, scope: scopeChat}
	}

	// Telegram: *tgbotapi.Error carries Code + RetryAfter seconds.
	if te, ok := err.(tgbotapi.Error); ok {
		return classifyTelegramError(&te)
	}
	var tep *tgbotapi.Error
	if errors.As(err, &tep) && tep != nil {
		return classifyTelegramError(tep)
	}

	// Discord: RateLimitError embeds TooManyRequests.RetryAfter.
	var de *discordgo.RateLimitError
	if errors.As(err, &de) && de != nil {
		return sendFailure{kind: failureRateLimited, scope: scopeChat, retryAfter: de.RetryAfter}
	}
	if dev, ok := err.(discordgo.RateLimitError); ok {
		return sendFailure{kind: failureRateLimited, scope: scopeChat, retryAfter: dev.RetryAfter}
	}

	// Slack: RateLimitedError carries RetryAfter.
	var se *slack.RateLimitedError
	if errors.As(err, &se) && se != nil {
		return sendFailure{kind: failureRateLimited, scope: scopeAccount, retryAfter: se.RetryAfter}
	}

	lower := strings.ToLower(err.Error())

	// WeChat iLink: ret=-2 is shared by per-turn quota, stale token, and
	// oversized text. Retrying escalates the penalty, so never treat it
	// as retryable.
	if channel == "wechat" && (strings.Contains(lower, "ret=-2") || strings.Contains(lower, "ret -2")) {
		return sendFailure{kind: failureQuota, scope: scopeChat}
	}

	if genericRateLimit(lower) {
		return sendFailure{
			kind:       failureRateLimited,
			scope:      scopeAccount,
			retryAfter: parseRetryAfterText(lower),
		}
	}
	return sendFailure{kind: failurePermanent, scope: scopeChat}
}

func classifyTelegramError(te *tgbotapi.Error) sendFailure {
	if te.Code == http.StatusTooManyRequests || te.RetryAfter > 0 {
		return sendFailure{
			kind:       failureRateLimited,
			scope:      scopeAccount,
			retryAfter: time.Duration(te.RetryAfter) * time.Second,
		}
	}
	return sendFailure{kind: failurePermanent, scope: scopeChat}
}

var (
	http429Re  = regexp.MustCompile(`(?:http|status)[ =:]*(429)\b`)
	retryAnyRe = regexp.MustCompile(`retry[_ -]?after[ =:]*(\d+)`)
)

func genericRateLimit(lower string) bool {
	return http429Re.MatchString(lower) ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "frequency limit") ||
		strings.Contains(lower, "频控") ||
		strings.Contains(lower, "限频")
}

func parseRetryAfterText(lower string) time.Duration {
	if m := retryAnyRe.FindStringSubmatch(lower); len(m) == 2 {
		if secs, err := strconv.Atoi(m[1]); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return 0
}

// parseRetryAfterHeader parses an HTTP Retry-After header (seconds or
// HTTP-date). Returns 0 when absent/unparseable.
func parseRetryAfterHeader(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// retryBackoff computes the exponential backoff for retry attempt n
// (n >= 1), capped at policy.MaxBackoff.
func retryBackoff(policy SendPolicy, attempt int) time.Duration {
	base := policy.BaseBackoff
	if base <= 0 {
		base = time.Second
	}
	max := policy.MaxBackoff
	if max <= 0 {
		max = 30 * time.Second
	}
	if attempt < 1 {
		attempt = 1
	}
	d := base
	for i := 1; i < attempt && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}
