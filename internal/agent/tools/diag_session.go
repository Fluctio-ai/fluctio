package tools

import "context"

// DiagSessionKeyCtx tags a turn's session_key onto the turn ctx so
// diagnostics (llm_call_diag rows) and recall-event attribution read the
// session even without a webchat stream context (IM / cron / sweep
// replays). Defined here — not in the agent package — so SemanticMemRecall
// (03b 审计 #3: [MEM] recalls must register for consumption attribution)
// can stamp the session on its recall events from the same tag the agent
// loop writes at turn start.
type DiagSessionKeyCtx struct{}

// WithDiagSessionKey tags ctx with the session_key diagnostics should carry.
func WithDiagSessionKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, DiagSessionKeyCtx{}, key)
}

// DiagSessionKeyFromCtx returns the tagged session key, "" when absent.
func DiagSessionKeyFromCtx(ctx context.Context) string {
	key, _ := ctx.Value(DiagSessionKeyCtx{}).(string)
	return key
}
