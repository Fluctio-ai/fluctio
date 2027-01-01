package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/provider"
)

// fakeSummarizer captures the summarize-call prompts so tests can
// assert what compaction actually ships off to the LLM. responses,
// when set, is a FIFO of replies (one per Chat call); when empty the
// fake returns a protocol-valid checkpoint, so existing tests exercise
// the happy path with a single call.
type fakeSummarizer struct {
	gotSummaryRequest string
	requestMsgs       [][]provider.Message
	responses         []string
	calls             int
}

// validCheckpoint is a minimal on-protocol summary for fake replies.
func validCheckpoint() string {
	var b strings.Builder
	for _, h := range checkpointSectionHeadings() {
		b.WriteString("## " + h + "\n(none)\n")
	}
	return b.String()
}

func (f *fakeSummarizer) Chat(_ context.Context, msgs []provider.Message, _ []provider.Tool, _ string, _ int, _ float64) (*provider.Response, error) {
	f.calls++
	// compressOlderMessages builds the user-role prompt as the
	// second message; the older-history text lives in its Content
	// after the "Create the checkpoint..." prefix.
	if len(msgs) >= 2 {
		f.gotSummaryRequest = msgs[1].Content
	}
	f.requestMsgs = append(f.requestMsgs, msgs)
	if len(f.responses) > 0 {
		r := f.responses[0]
		f.responses = f.responses[1:]
		return &provider.Response{Content: r}, nil
	}
	return &provider.Response{Content: validCheckpoint()}, nil
}

func (f *fakeSummarizer) ChatStream(_ context.Context, _ []provider.Message, _ []provider.Tool, _ string, _ int, _ float64) (*provider.StreamReader, error) {
	return nil, nil
}

// TestCompactionDropsGoalContextFromSummary pins design §5.3 (b):
// when compaction folds older messages, runtime-injected
// goal_context messages must be excluded from the summary — their
// content is synthetic audit scaffolding and the latest one is
// already preserved verbatim in the recent tail.
func TestCompactionDropsGoalContextFromSummary(t *testing.T) {
	// Build a history that's longer than PruneTurnAge so
	// compression actually runs. Interleave goal_context messages
	// among real user/assistant turns. The filler forces the C5 light
	// rebuild over its budget so the LLM checkpoint path (whose input
	// filter this test pins) is the one that runs.
	filler := strings.Repeat("x", 6000)
	var msgs []provider.Message
	for i := 0; i < PruneTurnAge+5; i++ {
		msgs = append(msgs,
			provider.Message{Role: "user", Content: "real user message " + filler, Origin: provider.OriginUser},
			provider.Message{Role: "user", Content: "RUNTIME_AUDIT_PROMPT", Origin: provider.OriginGoalContext},
			provider.Message{Role: "assistant", Content: "real assistant reply " + filler, Origin: provider.OriginUser},
			provider.Message{Role: "tool", ToolCallID: "t1", Content: "real tool result " + filler, Origin: provider.OriginUser},
		)
	}

	f := &fakeSummarizer{}
	out, err := compressOlderMessages(msgs, f, "fake-model")
	if err != nil {
		t.Fatalf("compress: %v", err)
	}
	if f.calls == 0 {
		t.Fatalf("over-budget transcript must fall back to the LLM checkpoint, but the summarizer never ran")
	}
	if !strings.Contains(f.gotSummaryRequest, "real user message") {
		t.Errorf("summary input lost real user content: %s", f.gotSummaryRequest)
	}
	// OriginUser ("" — the zero value every production append path leaves
	// untouched for real assistant/tool messages) must ride through the
	// filter: only runtime-injected origins are excluded from the summary.
	// If this ever flips, the LLM checkpoint degrades to a user-only
	// transcript and silently loses every reply and tool result.
	if !strings.Contains(f.gotSummaryRequest, "real assistant reply") {
		t.Errorf("summary input lost real assistant content — OriginUser filter must keep assistant messages:\n%s", f.gotSummaryRequest)
	}
	if !strings.Contains(f.gotSummaryRequest, "real tool result") {
		t.Errorf("summary input lost real tool result content:\n%s", f.gotSummaryRequest)
	}
	if strings.Contains(f.gotSummaryRequest, "RUNTIME_AUDIT_PROMPT") {
		t.Errorf("summary input included runtime-injected goal_context — should have been filtered:\n%s",
			f.gotSummaryRequest)
	}
	// The recent tail must still carry whatever was there; in
	// particular if the tail contained a goal_context the model
	// still needs it for the next audit.
	tailHasContext := false
	for _, m := range out[1:] /* skip the summary prepended at [0] */ {
		if m.Origin == provider.OriginGoalContext {
			tailHasContext = true
			break
		}
	}
	if !tailHasContext {
		t.Error("recent tail should still carry the live goal_context message")
	}
}

// TestCompactionPreservesContentWhenShortCircuits: when the input
// is already under PruneTurnAge, compressOlderMessages returns it
// unchanged. Goal_context filtering shouldn't change that fast path.
func TestCompactionPreservesContentWhenShortCircuits(t *testing.T) {
	in := []provider.Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: "hello"},
	}
	out, err := compressOlderMessages(in, nil, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out) != 2 {
		t.Errorf("short input should pass through; got %d messages", len(out))
	}
}

// TestCompactionLightRebuildTranscript pins the C5 轻量重建档 (拍板
// 2026-12-31): when the pre-cutoff history restructures into a clean
// user/reply transcript within budget, compression emits that verbatim
// transcript WITHOUT calling the summarizer — zero information loss, no
// LLM call. Tool trajectories, injected origins and empty assistant round
// trips are dropped; the recent tail rides through unchanged.
func TestCompactionLightRebuildTranscript(t *testing.T) {
	var msgs []provider.Message
	for i := 0; i < PruneTurnAge+5; i++ {
		msgs = append(msgs,
			provider.Message{Role: "user", Content: fmt.Sprintf("user turn %d", i), Origin: provider.OriginUser},
			provider.Message{Role: "assistant", Content: "", ToolCalls: []provider.ToolCall{{ID: "c", Type: "function", Function: provider.FunctionCall{Name: "exec", Arguments: "{}"}}}, Origin: provider.OriginUser},
			provider.Message{Role: "tool", ToolCallID: "c", Content: "tool noise", Origin: provider.OriginUser},
			provider.Message{Role: "assistant", Content: fmt.Sprintf("assistant reply %d", i), Origin: provider.OriginUser},
			provider.Message{Role: "user", Content: "[MEM] injected block", Origin: provider.OriginInjected},
		)
	}

	f := &fakeSummarizer{}
	out, err := compressOlderMessages(msgs, f, "fake-model")
	if err != nil {
		t.Fatalf("compress: %v", err)
	}
	if f.calls != 0 {
		t.Fatalf("light rebuild must skip the summarizer, got %d calls", f.calls)
	}
	if len(out) != 1+len(msgs)-len(olderSegment(msgs)) {
		t.Fatalf("output must be transcript + untouched tail: got %d messages", len(out))
	}
	head := out[0].Content
	if !strings.HasPrefix(head, "[Earlier Conversation]") {
		t.Fatalf("light rebuild output must start with the transcript header: %q", head[:80])
	}
	if !strings.Contains(head, "user turn 0") || !strings.Contains(head, "assistant reply 0") {
		t.Fatalf("transcript must keep user turns and assistant replies verbatim")
	}
	if strings.Contains(head, "tool noise") || strings.Contains(head, "[MEM] injected block") {
		t.Fatalf("transcript must drop tool trajectories and injected blocks")
	}
	tail := msgs[len(olderSegment(msgs)):]
	if len(out)-1 != len(tail) {
		t.Fatalf("output must be transcript + untouched tail")
	}
	for i := range tail {
		if out[i+1].Role != tail[i].Role || out[i+1].Content != tail[i].Content || out[i+1].Origin != tail[i].Origin {
			t.Fatalf("tail must ride through unchanged at index %d", i)
		}
	}
}

// olderSegment mirrors compressOlderMessages' cutoff selection closely
// enough for the test above: the tail is the last PruneTurnAge messages
// extended to hold minUserMessagesInTail user messages (userAwareCutoff),
// then advanced past leading tool messages (safeCompactionCutoff). The
// light rebuild test only needs its LENGTH.
func olderSegment(msgs []provider.Message) []provider.Message {
	cutoff := safeCompactionCutoff(msgs, userAwareCutoff(msgs, len(msgs)-PruneTurnAge))
	return msgs[:cutoff]
}

// overBudgetTurns builds n user/assistant turn pairs whose content blows
// the C5 light-rebuild budget, forcing the LLM checkpoint path the tests
// above pin (the summarizer must run; the OriginUser filter is asserted
// there).
func overBudgetTurns(n int) []provider.Message {
	msgs := make([]provider.Message, 0, 2*n)
	for i := 0; i < n; i++ {
		msgs = append(msgs,
			provider.Message{Role: "user", Content: "real user message " + strings.Repeat("x", 6000), Origin: provider.OriginUser},
			provider.Message{Role: "assistant", Content: "real assistant reply " + strings.Repeat("x", 6000), Origin: provider.OriginUser},
		)
	}
	return msgs
}

// TestCompactionLightRebuildOverBudgetFallsBack: a transcript over the
// budget must not ship — the LLM checkpoint path takes over (also the
// path where the OriginUser filter assertions live).
func TestCompactionLightRebuildOverBudgetFallsBack(t *testing.T) {
	msgs := overBudgetTurns(PruneTurnAge + 5)
	f := &fakeSummarizer{}
	if _, err := compressOlderMessages(msgs, f, "fake-model"); err != nil {
		t.Fatalf("compress: %v", err)
	}
	if f.calls == 0 {
		t.Fatalf("over-budget transcript must fall back to the summarizer")
	}
}

// TestCompactMessagesMeasuredUsageTrigger pins the C4 双轨 trigger (拍板
// 2026-12-31): with a provider-reported context footprint above the
// threshold, compaction fires even though the chars/4 estimate would
// have stayed under it (CJK undercount). measured=0 falls back to the
// estimate.
func TestCompactMessagesMeasuredUsageTrigger(t *testing.T) {
	// 50 messages × 1000 chars → estimate 12500 tokens.
	msgs := make([]provider.Message, 50)
	for i := range msgs {
		msgs[i] = provider.Message{Role: "user", Content: strings.Repeat("x", 1000), Origin: provider.OriginUser}
	}

	// Estimate (12500) is under the threshold → no compaction, even with
	// a small measured value.
	out, err := CompactMessages(msgs, t.TempDir(), &fakeSummarizer{}, "", 15000, 13000)
	if err != nil {
		t.Fatalf("CompactMessages: %v", err)
	}
	if out.Pruned {
		t.Fatalf("measured under threshold must not compact")
	}
	if out.TokensBefore != 13000 {
		t.Fatalf("TokensBefore should report the measured usage, got %d", out.TokensBefore)
	}

	// Measured above the estimate: measured 18000 > 15000 → trigger even
	// though the estimate (12500) stays under. Prune phase then brings the
	// estimate below threshold → pruned, not compressed.
	out, err = CompactMessages(msgs, t.TempDir(), &fakeSummarizer{}, "", 15000, 18000)
	if err != nil {
		t.Fatalf("CompactMessages measured: %v", err)
	}
	if !out.Pruned {
		t.Fatalf("measured over threshold must compact")
	}
}

// --- safeCompactionCutoff coverage ---
//
// The cutoff guard is the load-bearing fix for the OpenAI 400
// "Messages with role 'tool' must be a response to a preceding
// message with 'tool_calls'" — exhaustively pin its behavior, with
// a final end-to-end assertion that the compressed output never
// starts with a tool message.

func TestSafeCompactionCutoffAdvancesPastLeadingTool(t *testing.T) {
	// History tail looks like [..., assistant(tool_calls), tool, tool, assistant_text, user]
	// with cutoff landing on the first `tool` — must advance to the
	// `assistant_text` position so the resulting tail is valid.
	msgs := []provider.Message{
		{Role: "user", Content: "ask"},
		{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "t1"}}},
		{Role: "tool", ToolCallID: "t1", Content: "r1"},
		{Role: "tool", ToolCallID: "t2", Content: "r2"},
		{Role: "assistant", Content: "ok"},
		{Role: "user", Content: "next"},
	}
	got := safeCompactionCutoff(msgs, 2) // points at first "tool"
	if msgs[got].Role != "assistant" || msgs[got].Content != "ok" {
		t.Errorf("expected cutoff to land on assistant_text; landed on %+v", msgs[got])
	}
}

func TestSafeCompactionCutoffNoAdvanceOnUser(t *testing.T) {
	msgs := []provider.Message{
		{Role: "assistant", Content: "x"},
		{Role: "user", Content: "y"},
	}
	if got := safeCompactionCutoff(msgs, 1); got != 1 {
		t.Errorf("cutoff = %d, want 1 (user is a valid tail start)", got)
	}
}

func TestSafeCompactionCutoffNoAdvanceOnAssistant(t *testing.T) {
	// An assistant message with tool_calls is a valid tail start —
	// its tool replies follow it inside the preserved tail.
	msgs := []provider.Message{
		{Role: "user", Content: "x"},
		{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "t1"}}},
		{Role: "tool", ToolCallID: "t1"},
	}
	if got := safeCompactionCutoff(msgs, 1); got != 1 {
		t.Errorf("cutoff = %d, want 1 (assistant w/ tool_calls is a valid tail start)", got)
	}
}

func TestSafeCompactionCutoffAdvancesToEnd(t *testing.T) {
	// Degenerate: every message from cutoff to end is a tool. The
	// guard advances past all of them — the tail ends up empty and
	// the caller emits just [summary], which is valid.
	msgs := []provider.Message{
		{Role: "user"},
		{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "t1"}, {ID: "t2"}}},
		{Role: "tool", ToolCallID: "t1"},
		{Role: "tool", ToolCallID: "t2"},
	}
	if got := safeCompactionCutoff(msgs, 2); got != len(msgs) {
		t.Errorf("cutoff = %d, want %d (entire tail was tool messages)", got, len(msgs))
	}
}

func TestSafeCompactionCutoffNegativeIsClamped(t *testing.T) {
	msgs := []provider.Message{{Role: "user"}}
	if got := safeCompactionCutoff(msgs, -5); got != 0 {
		t.Errorf("cutoff = %d, want 0 (negative input clamped)", got)
	}
}

// TestCompressOlderMessagesNeverStartsTailWithTool is the end-to-end
// assertion that closes the loop. Build a history where the naive
// cutoff lands squarely on a tool reply and verify the compressed
// output's first non-summary message is never a "tool" role. This
// mirrors the shape that was producing the OpenAI 400 in production
// /goal sessions.
func TestCompressOlderMessagesNeverStartsTailWithTool(t *testing.T) {
	// Rounds of [assistant(2 tool_calls), tool, tool] — 3 messages
	// each. 7 rounds = 21 messages. With 5 user fillers in front,
	// total len = 26 and naive cutoff = 26-PruneTurnAge = 6, which
	// indexes a tool reply (assistant at 5, tool at 6, tool at 7).
	var msgs []provider.Message
	for i := 0; i < 5; i++ {
		msgs = append(msgs, provider.Message{Role: "user", Content: "filler"})
	}
	for i := 0; i < 7; i++ {
		msgs = append(msgs,
			provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "ta"}, {ID: "tb"}}},
			provider.Message{Role: "tool", ToolCallID: "ta", Content: "ra"},
			provider.Message{Role: "tool", ToolCallID: "tb", Content: "rb"},
		)
	}
	// Pin the fixture: without the fix, the tail would start with a
	// "tool" message and OpenAI would 400.
	naive := len(msgs) - PruneTurnAge
	if msgs[naive].Role != "tool" {
		t.Fatalf("fixture broken: naive cutoff lands on %q (idx %d, len %d), want tool",
			msgs[naive].Role, naive, len(msgs))
	}

	f := &fakeSummarizer{}
	out, err := compressOlderMessages(msgs, f, "fake-model")
	if err != nil {
		t.Fatalf("compress: %v", err)
	}
	if len(out) < 2 {
		t.Fatalf("expected summary + tail, got %d messages", len(out))
	}
	if out[1].Role == "tool" {
		t.Errorf("compressed tail still starts with a tool message — the fix didn't take:\n%+v", out[1])
	}
	// Stronger invariant: every "tool" in the output must be preceded
	// somewhere upstream by an assistant.tool_calls. Spot-check by
	// looking for any tool that doesn't follow an assistant directly
	// (or after another tool from the same round).
	for i := 1; i < len(out); i++ {
		if out[i].Role != "tool" {
			continue
		}
		// Walk backwards skipping prior tools in the same round.
		j := i - 1
		for j >= 0 && out[j].Role == "tool" {
			j--
		}
		if j < 0 || out[j].Role != "assistant" || len(out[j].ToolCalls) == 0 {
			t.Errorf("tool at idx %d has no parent assistant.tool_calls in output", i)
		}
	}
}

// TestPruneOldToolResultsTruncatesOversizedInTail pins the fix for the
// "model returned an empty response" every-turn loop: a single multi-MB
// tool result landing in the preserved recent tail used to survive
// compaction untouched, keeping the context above the model limit.
// pruneOldToolResults now caps oversized tool results even in the tail.
func TestPruneOldToolResultsTruncatesOversizedInTail(t *testing.T) {
	huge := strings.Repeat("x", maxRetainedToolResultBytes*4) // well over the cap
	msgs := make([]provider.Message, PruneTurnAge+5)
	for i := range msgs {
		msgs[i] = provider.Message{Role: "user", Content: "u"}
	}
	// Oversized tool result inside the retained tail window.
	msgs[len(msgs)-1] = provider.Message{
		Role: "tool", ToolCallID: "big", Content: huge,
	}
	out := pruneOldToolResults(msgs)
	last := out[len(out)-1]
	if last.Role != "tool" || last.ToolCallID != "big" {
		t.Fatalf("tail tool result identity lost: %+v", last)
	}
	if len(last.Content) >= len(huge) {
		t.Errorf("oversized tail tool result was not truncated: got %d bytes", len(last.Content))
	}
	if !strings.Contains(last.Content, "truncated") {
		t.Errorf("truncated tail should carry a marker; got %q", last.Content)
	}
}

// TestPruneOldToolResultsTruncatesOversizedInShortHistory covers the
// len <= PruneTurnAge path: compressOlderMessages short-circuits there,
// so without truncating the oversized tool result the LLM call ships
// with a context that exceeds the model limit.
func TestPruneOldToolResultsTruncatesOversizedInShortHistory(t *testing.T) {
	huge := strings.Repeat("x", maxRetainedToolResultBytes*4)
	msgs := []provider.Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: "yo", ToolCalls: []provider.ToolCall{{ID: "t1"}}},
		{Role: "tool", ToolCallID: "t1", Content: huge},
	}
	out := pruneOldToolResults(msgs)
	if out[2].Role != "tool" || out[2].ToolCallID != "t1" {
		t.Fatalf("tool result identity lost: %+v", out[2])
	}
	if len(out[2].Content) >= len(huge) {
		t.Errorf("oversized tool result in short history was not truncated: %d bytes", len(out[2].Content))
	}
	if !strings.Contains(out[2].Content, "truncated") {
		t.Errorf("truncated result should carry a marker; got %q", out[2].Content)
	}
}

// TestPruneOldToolResultsKeepsNormalTailToolResults ensures the cap
// only bites on oversized results — normal tool replies in the tail
// pass through verbatim so the model keeps live tool context.
func TestPruneOldToolResultsKeepsNormalTailToolResults(t *testing.T) {
	normal := strings.Repeat("y", 500) // well under the cap
	msgs := make([]provider.Message, PruneTurnAge+2)
	for i := range msgs {
		msgs[i] = provider.Message{Role: "user", Content: "u"}
	}
	msgs[len(msgs)-1] = provider.Message{
		Role: "tool", ToolCallID: "ok", Content: normal,
	}
	out := pruneOldToolResults(msgs)
	if out[len(out)-1].Content != normal {
		t.Errorf("normal-sized tail tool result should be unchanged")
	}
}

// TestCompactMessagesHandlesOversizedToolResult reproduces the production
// failure end-to-end: a long session whose retained tail carries one
// multi-MB tool result. Before the fix compaction left the oversized
// result untouched, the context stayed above the threshold, and the LLM
// returned an empty response every turn. Now compaction caps it and the
// result lands under the threshold via the prune-only path (no LLM call).
func TestCompactMessagesHandlesOversizedToolResult(t *testing.T) {
	huge := strings.Repeat("z", 2_200_000) // ~2.2 MB, matches the prod row
	msgs := make([]provider.Message, PruneTurnAge+5)
	for i := range msgs {
		msgs[i] = provider.Message{Role: "user", Content: "x"}
	}
	msgs[len(msgs)-1] = provider.Message{
		Role: "tool", ToolCallID: "huge", Content: huge,
	}
	out, err := CompactMessages(msgs, t.TempDir(), &fakeSummarizer{}, "", DefaultTokenThreshold, 0)
	if err != nil {
		t.Fatalf("CompactMessages: %v", err)
	}
	if !out.Pruned {
		t.Fatal("expected compaction to prune the oversized tool result")
	}
	if est := EstimateTokens(out.Messages); est >= DefaultTokenThreshold {
		t.Errorf("compaction left context over threshold: %d tokens", est)
	}
}

// TestCompactMessagesThresholdControlsTrigger verifies that the threshold
// parameter controls whether compaction fires. A very high threshold should
// skip compaction entirely; a very low threshold should force it.
func TestCompactMessagesThresholdControlsTrigger(t *testing.T) {
	msgs := make([]provider.Message, PruneTurnAge+5)
	for i := range msgs {
		msgs[i] = provider.Message{Role: "user", Content: strings.Repeat("x", 1000)}
	}

	// High threshold → compaction should NOT trigger.
	out, err := CompactMessages(msgs, t.TempDir(), &fakeSummarizer{}, "", 10_000_000, 0)
	if err != nil {
		t.Fatalf("CompactMessages high threshold: %v", err)
	}
	if out.Pruned {
		t.Error("high threshold should not trigger compaction")
	}
	if out.TokensBefore == 0 {
		t.Error("TokensBefore should be populated even when no compaction runs")
	}

	// Low threshold → compaction SHOULD trigger.
	out2, err := CompactMessages(msgs, t.TempDir(), &fakeSummarizer{}, "", 1000, 0)
	if err != nil {
		t.Fatalf("CompactMessages low threshold: %v", err)
	}
	if !out2.Pruned {
		t.Error("low threshold should trigger compaction")
	}
}

// TestComputeThreshold exercises the pure threshold calculator at
// every priority branch: manual (plain + clamp), dynamic (three modes),
// fallback (unknown context window), and the 1000-token floor.
func TestComputeThreshold(t *testing.T) {
	// manual 优先
	if got := computeThreshold(50000, 200000, 20000, 8192, "balanced"); got != 50000 {
		t.Errorf("manual should win: %d", got)
	}
	// manual clamp
	if got := computeThreshold(300000, 200000, 20000, 8192, "balanced"); got != 200000-8192 {
		t.Errorf("manual should clamp to cw-maxTokens: %d", got)
	}
	// 动态 balanced: 200000 - 20000 - 8192 - 30000 = 141808
	if got := computeThreshold(0, 200000, 20000, 8192, "balanced"); got != 141808 {
		t.Errorf("balanced dynamic: %d", got)
	}
	// conservative margin 30%: 200000-20000-8192-60000=111808
	if got := computeThreshold(0, 200000, 20000, 8192, "conservative"); got != 111808 {
		t.Errorf("conservative: %d", got)
	}
	// aggressive margin 10%: 200000-20000-8192-20000=151808
	if got := computeThreshold(0, 200000, 20000, 8192, "aggressive"); got != 151808 {
		t.Errorf("aggressive: %d", got)
	}
	// ContextWindow 未知 → 80000
	if got := computeThreshold(0, 0, 20000, 8192, "balanced"); got != DefaultTokenThreshold {
		t.Errorf("unknown cw fallback: %d", got)
	}
	// 下限保护
	if got := computeThreshold(0, 30000, 25000, 8192, "balanced"); got != 1000 {
		t.Errorf("floor 1000: %d", got)
	}
}

// TestModeMarginPct verifies the mode→margin-percent mapping used by
// the dynamic compaction threshold (Phase 2 Task 2).
func TestModeMarginPct(t *testing.T) {
	cases := map[string]int{
		"conservative": 30,
		"balanced":     15,
		"aggressive":   10,
		"":             15, // 默认 balanced
		"unknown":      15,
	}
	for mode, want := range cases {
		if got := modeMarginPct(mode); got != want {
			t.Errorf("modeMarginPct(%q) = %d, want %d", mode, got, want)
		}
	}
}

// TestBuildCompactionNotice verifies the Phase 3 notice builder:
// text must mention compaction + retained turns, meta must carry
// before/after/retained_turns, and large token counts must format
// as 万 (Chinese friendly).
func TestBuildCompactionNotice(t *testing.T) {
	r := &CompactResult{TokensBefore: 123456, TokensAfter: 4111}
	text, meta := buildCompactionNotice(r)
	if !strings.Contains(text, "压缩") || !strings.Contains(text, "20") {
		t.Errorf("notice text missing compaction + retained turns: %q", text)
	}
	if meta["before"] != 123456 || meta["after"] != 4111 {
		t.Errorf("meta stats wrong: %v", meta)
	}
	if !strings.Contains(text, "12.3万") {
		t.Errorf("before should be formatted as 万: %q", text)
	}
	if meta["retained_turns"] != PruneTurnAge {
		t.Errorf("retained_turns want %d got %v", PruneTurnAge, meta["retained_turns"])
	}
}

// TestUserAwareCutoff pins the tail-extension rule: cutoff holds at the
// base when the tail already carries ≥ minUserMessagesInTail genuine user
// messages, otherwise extends back (toward 0) to gather them — but never
// past maxTailMessages of tail length, and goal_context (Role=user,
// Origin=GoalContext) never counts as a user message.
func TestUserAwareCutoff(t *testing.T) {
	mkUser := func(c string) provider.Message {
		return provider.Message{Role: "user", Content: c, Origin: provider.OriginUser}
	}
	mkTool := func() provider.Message {
		return provider.Message{Role: "tool", ToolCallID: "x", Content: "r"}
	}
	mkGoal := func() provider.Message {
		return provider.Message{Role: "user", Origin: provider.OriginGoalContext, Content: "g"}
	}

	cases := []struct {
		name      string
		msgs      []provider.Message
		base      int
		wantExact int
	}{
		{
			name: "enough users in tail → no extension",
			// 10 (user,assistant) pairs. base=8 → tail[8:20] holds 6 users.
			msgs: func() []provider.Message {
				var m []provider.Message
				for i := 0; i < 10; i++ {
					m = append(m, mkUser("u"), provider.Message{Role: "assistant", Origin: provider.OriginUser, Content: "a"})
				}
				return m
			}(),
			base:      8,
			wantExact: 8,
		},
		{
			name: "too few users → extend all the way back",
			// 5 leading users, then 20 tools. base=20, tail has 0 users.
			msgs: func() []provider.Message {
				var m []provider.Message
				for i := 0; i < 5; i++ {
					m = append(m, mkUser("u"))
				}
				for i := 0; i < 20; i++ {
					m = append(m, mkTool())
				}
				return m
			}(),
			base:      20,
			wantExact: 0,
		},
		{
			name: "goal_context does not count as a user message",
			// 1 real user at index 0, then 22 goal_context messages.
			msgs: func() []provider.Message {
				m := []provider.Message{mkUser("real")}
				for i := 0; i < 22; i++ {
					m = append(m, mkGoal())
				}
				return m
			}(),
			base:      3,
			wantExact: 0,
		},
		{
			name: "maxTailMessages caps the extension",
			// 1 user at index 0, then 59 tools = 60 msgs. base=40.
			// floor = 60 - maxTailMessages(40) = 20, so cutoff can't reach the user at 0.
			msgs: func() []provider.Message {
				m := []provider.Message{mkUser("only")}
				for i := 0; i < 59; i++ {
					m = append(m, mkTool())
				}
				return m
			}(),
			base:      40,
			wantExact: 20,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := userAwareCutoff(tc.msgs, tc.base)
			if got != tc.wantExact {
				t.Errorf("cutoff = %d, want %d (len=%d, base=%d)", got, tc.wantExact, len(tc.msgs), tc.base)
			}
		})
	}
}

// TestCheckpointSectionHeadingsParsedFromPrompt pins the prompt-is-contract
// trick: the validator's expected headings are parsed from the protocol
// prompt itself, so they cannot drift from what the model is told to emit.
func TestCheckpointSectionHeadingsParsedFromPrompt(t *testing.T) {
	want := []string{
		"Goal", "Constraints & Preferences", "Completed Work", "Current State",
		"Blockers", "Key Decisions", "Pending User Asks",
		"Critical Context & Relevant Files",
	}
	got := checkpointSectionHeadings()
	if len(got) != len(want) {
		t.Fatalf("headings = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("heading[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestCheckpointSectionsValid(t *testing.T) {
	valid := validCheckpoint()
	if !checkpointSectionsValid(valid) {
		t.Error("on-protocol summary rejected")
	}
	// Preamble prose + wrapping fence tolerated; headings still match.
	fenced := "Sure, here is the checkpoint:\n```markdown\n" + valid + "```"
	if !checkpointSectionsValid(fenced) {
		t.Error("fenced on-protocol summary rejected")
	}
	// Fenced code inside Critical Context: `## ` lines in a content fence
	// are data (shell comments, markdown snippets), not section headings.
	withFencedCommands := validCheckpoint() +
		"Working commands:\n```bash\n## this is a shell comment, not a heading\ncargo test -p parser\n```\n"
	if !checkpointSectionsValid(withFencedCommands) {
		t.Error("fenced shell comment misread as a heading")
	}
	// ~~~ fences count too, and a ~~~ line inside a ``` block is data.
	withTildeFence := validCheckpoint() +
		"Working commands:\n~~~bash\n## this is a shell comment, not a heading\ncargo test -p parser\n~~~\n"
	if !checkpointSectionsValid(withTildeFence) {
		t.Error("tilde-fenced content misread as headings")
	}
	nestedTilde := validCheckpoint() +
		"Working commands:\n```bash\n~~~\n## still a shell comment\n~~~\ncargo test\n```\n"
	if !checkpointSectionsValid(nestedTilde) {
		t.Error("~~~ inside a ``` block misread as a fence toggle")
	}
	// A BOM before the first heading is tolerated.
	if !checkpointSectionsValid("\ufeff" + validCheckpoint()) {
		t.Error("summary with a leading BOM rejected")
	}
	if checkpointSectionsValid("") {
		t.Error("empty summary accepted")
	}
	if checkpointSectionsValid("## Goal\n(none)") {
		t.Error("truncated summary accepted")
	}
	// Reordered sections must fail — order carries protocol meaning.
	reordered := "## Goal\n## Current State\n## Completed Work\n## Blockers\n" +
		"## Constraints & Preferences\n## Key Decisions\n## Pending User Asks\n" +
		"## Critical Context & Relevant Files\n"
	if checkpointSectionsValid(reordered) {
		t.Error("reordered sections accepted")
	}
	// Translated headings violate the literal-label rule.
	if checkpointSectionsValid(strings.ReplaceAll(valid, "## Goal", "## 目标")) {
		t.Error("translated heading accepted")
	}
}

// TestCompressOlderMessagesCheckpointRetriesOnce: an off-protocol first
// draft triggers exactly one corrective retry (which receives the draft as
// assistant context), and the retry's on-protocol reply is what gets used.
func TestCompressOlderMessagesCheckpointRetriesOnce(t *testing.T) {
	msgs := overBudgetTurns(PruneTurnAge + 5)
	f := &fakeSummarizer{responses: []string{
		"Here is a summary of our chat, let me know if you need anything else!",
		validCheckpoint(),
	}}
	out, err := compressOlderMessages(msgs, f, "fake-model")
	if err != nil {
		t.Fatalf("compress: %v", err)
	}
	if f.calls != 2 {
		t.Errorf("calls = %d, want 2 (one corrective retry)", f.calls)
	}
	if len(f.requestMsgs) != 2 {
		t.Fatalf("captured %d requests, want 2", len(f.requestMsgs))
	}
	retryMsgs := f.requestMsgs[1]
	if len(retryMsgs) != 4 {
		t.Fatalf("retry request has %d messages, want [system, user, assistant draft, corrective]", len(retryMsgs))
	}
	if retryMsgs[2].Role != "assistant" || !strings.Contains(retryMsgs[2].Content, "Here is a summary of our chat") {
		t.Errorf("retry request missing the model's own draft as assistant context: %+v", retryMsgs[2])
	}
	if retryMsgs[3].Role != "user" || !strings.Contains(retryMsgs[3].Content, "did not follow the required section protocol") {
		t.Errorf("retry request missing the corrective nudge: %+v", retryMsgs[3])
	}
	if !strings.Contains(out[0].Content, "## Goal") {
		t.Errorf("final summary should be the on-protocol retry: %q", out[0].Content[:200])
	}
}

// TestCompressOlderMessagesCheckpointSoftFallback: when even the retry is
// off-protocol, the better of the two substantive drafts is still used — a
// degraded summary beats failing and re-triggering compaction every turn.
func TestCompressOlderMessagesCheckpointSoftFallback(t *testing.T) {
	msgs := overBudgetTurns(PruneTurnAge + 5)
	// Substantive prose (>= 80 runes) that ignores the English heading
	// protocol — the quality gate must accept it as a soft fallback.
	first := "The conversation covered the parser refactor in some depth: the lexer, the token stream, " +
		"error positions, and the remaining test failures were all discussed, and nothing was finally resolved."
	second := first + " It ended with an open question about escaped-quote handling in the tokenizer."
	f := &fakeSummarizer{responses: []string{first, second}}
	out, err := compressOlderMessages(msgs, f, "fake-model")
	if err != nil {
		t.Fatalf("soft fallback must not fail: %v", err)
	}
	if f.calls != 2 {
		t.Errorf("calls = %d, want 2", f.calls)
	}
	if !strings.Contains(out[0].Content, "escaped-quote handling") {
		t.Errorf("fallback should use the better retry draft: %q", out[0].Content)
	}
}

// TestCompressOlderMessagesRejectsJunkSoftFallback: a short acknowledgement
// or refusal ("好的", "junk") is not a summary. Replacing the whole
// pre-cutoff history with it would erase the conversation, so compaction
// must fail and let the caller keep the pruned messages.
func TestCompressOlderMessagesRejectsJunkSoftFallback(t *testing.T) {
	msgs := overBudgetTurns(PruneTurnAge + 5)
	for _, drafts := range [][]string{
		{"好的", "junk"},
		{"I can't help with that.", "好的"},
	} {
		f := &fakeSummarizer{responses: drafts}
		if out, err := compressOlderMessages(msgs, f, "fake-model"); err == nil {
			t.Fatalf("junk drafts %q accepted: %q", drafts, out[0].Content)
		}
	}
}

// TestCompressOlderMessagesEmptySummaryFails: an empty reply must still fail
// (existing behavior) — replacing the whole history with a stub is worse
// than keeping the pruned list.
func TestCompressOlderMessagesEmptySummaryFails(t *testing.T) {
	msgs := overBudgetTurns(PruneTurnAge + 5)
	f := &fakeSummarizer{responses: []string{"  "}}
	if _, err := compressOlderMessages(msgs, f, "fake-model"); err == nil {
		t.Fatal("empty summary must fail")
	}
	if f.calls != 1 {
		t.Errorf("calls = %d, want 1 (no retry on empty)", f.calls)
	}
}

// TestMergeSeqSegments pins the seq-segment merge used by the 03b audit #1
// fix: incremental rewrites union the fed window into a continuing topic's
// pointer, so overlapping/adjacent ranges must collapse cleanly.
func TestMergeSeqSegments(t *testing.T) {
	got := mergeSeqSegments([]seqSegment{{S: 30, E: 47}, {S: 0, E: 9}, {S: 10, E: 12}})
	if len(got) != 2 || got[0].S != 0 || got[0].E != 12 || got[1].S != 30 || got[1].E != 47 {
		t.Fatalf("mergeSeqSegments = %v, want [{0 12} {30 47}]", got)
	}
}
