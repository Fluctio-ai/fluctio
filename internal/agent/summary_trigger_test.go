package agent

import (
	"testing"
	"time"

	"github.com/fluctio-ai/fluctio/internal/provider"
	"github.com/fluctio-ai/fluctio/internal/session"
)

// Tests for the 10 摘要更新触发时机 decision (拍板 2026-12-31).

func TestRevisionPattern(t *testing.T) {
	// Explicit revision semantics → event trigger fires.
	matching := []string{
		"退款费改成 23",
		"退款费改为 23",
		"以后换成新的方案",
		"不再用旧的规则",
		"取消那个定时任务",
		"现在用 25 端口",
		"更新为 v2",
		"作废之前的决定",
		"switch to the new API",
		"no longer supported",
		"from now on use 25",
		"cancel the job",
	}
	for _, s := range matching {
		if !revisionPattern.MatchString(s) {
			t.Errorf("revisionPattern missed %q — the trigger would not fire", s)
		}
	}

	// The heuristic's documented bias: a spurious match (e.g. quoted history
	// like "之前改成 23 的原因是什么") costs one debounced extraction, so
	// over-matching there is accepted — pin the load-bearing negatives
	// instead: plain questions must never fire.
	cleanNegatives := []string{"退款费率是多少？", "怎么样了", "你好"}
	for _, s := range cleanNegatives {
		if revisionPattern.MatchString(s) {
			t.Errorf("revisionPattern must not fire on plain %q", s)
		}
	}
}

func TestSummaryLazyRefreshDue(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	if summaryRefreshDue(0, now.Add(-time.Hour), now) {
		t.Fatalf("never-summarized sessions must not refresh")
	}
	if summaryRefreshDue(7, now.Add(-14*time.Minute), now) {
		t.Fatalf("sessions inside the idle window must not refresh")
	}
	if summaryRefreshDue(7, now.Add(-15*time.Minute), now) {
		t.Fatalf("the exact boundary remains fresh")
	}
	if !summaryRefreshDue(7, now.Add(-16*time.Minute), now) {
		t.Fatalf("idle sessions with summarized history must refresh")
	}
}

// Tests for the C4 anti-thrash gate (拍板 2026-12-31, 用户确认 (b) 解读).

func TestUsageGateConfirmed(t *testing.T) {
	threshold := 80000
	// Low cache hit ratio → crossing the threshold is enough.
	if !usageGateConfirmed(0.1, []int{100, 100, 100}, threshold) {
		t.Fatalf("low cache ratio must not require growth confirmation")
	}
	// High ratio + flat window → usage jitter, gate refuses.
	if usageGateConfirmed(0.7, []int{90000, 90100, 89900}, threshold) {
		t.Fatalf("flat window must be refused at high cache ratio")
	}
	// High ratio + net growth above the noise floor (max(1% of 80000,
	// 1000) = 1000) → confirmed.
	if !usageGateConfirmed(0.7, []int{90000, 89900, 91200}, threshold) {
		t.Fatalf("net growth must confirm the gate")
	}
	// Growth within the noise floor → refused.
	if usageGateConfirmed(0.7, []int{90000, 90100, 90200}, threshold) {
		t.Fatalf("net growth below the one-percent noise floor must be refused")
	}
	// History too short → no verdict yet.
	if usageGateConfirmed(0.7, []int{90000, 95000}, threshold) {
		t.Fatalf("fewer than 3 samples must not confirm")
	}
}

func TestMeasuredTriggerTokens(t *testing.T) {
	s := session.NewManager(t.TempDir()).Get("web", "", "chat-c4gate", "")

	// High cache ratio, growing window → measured passes through.
	s.SetLastUsage(provider.Usage{InputTokens: 30000, CacheReadTokens: 60000}) // ratio 2/3
	threshold := 80000
	for _, u := range []int{85000, 84000, 86000} {
		s.RecordTurnUsage(u)
	}
	if got := measuredTriggerTokens(s, threshold); got != 90000 {
		t.Fatalf("growing window at high ratio must pass the measured crossing (90000), got %d", got)
	}

	// High cache ratio, flat window crossing the threshold → gated to 0
	// (the estimate channel keeps the conservative fallback).
	s2 := session.NewManager(t.TempDir()).Get("web", "", "chat-c4gate-2", "")
	s2.SetLastUsage(provider.Usage{InputTokens: 30000, CacheReadTokens: 60000})
	for _, u := range []int{90000, 90100, 90200} {
		s2.RecordTurnUsage(u)
	}
	if got := measuredTriggerTokens(s2, threshold); got != 0 {
		t.Fatalf("flat window at high ratio must gate to 0, got %d", got)
	}

	// No usage recorded → 0 (estimate channel).
	s3 := session.NewManager(t.TempDir()).Get("web", "", "chat-c4gate-3", "")
	if got := measuredTriggerTokens(s3, threshold); got != 0 {
		t.Fatalf("no usage must yield 0, got %d", got)
	}
}
