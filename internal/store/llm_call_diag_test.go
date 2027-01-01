package store

import (
	"context"
	"testing"
	"time"
)

// TestRecordAndPruneLLMCallDiag verifies RecordLLMCallDiag round-trips every
// field and PruneLLMCallDiag deletes only rows past the cutoff.
func TestRecordAndPruneLLMCallDiag(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	// Recent successful call — exercises every field.
	if err := db.RecordLLMCallDiag(ctx, LLMCallDiag{
		AgentID: "a", SessionKey: "s-1",
		Provider: "openai", Model: "gpt-x",
		Status: "ok", HTTPStatus: 200,
		DurationMs: 1234, ToolCallCount: 2, ResponseChars: 500,
		RequestMsgCount: 5, HasImage: true,
		InputTokens: 100, OutputTokens: 50,
	}); err != nil {
		t.Fatalf("RecordLLMCallDiag ok: %v", err)
	}

	// A failed call we'll backdate into the prune window.
	if err := db.RecordLLMCallDiag(ctx, LLMCallDiag{
		AgentID: "a", SessionKey: "s-1",
		Provider: "openai", Model: "gpt-x",
		Status: "error", HTTPStatus: 500, ErrorMsg: "boom",
	}); err != nil {
		t.Fatalf("RecordLLMCallDiag err: %v", err)
	}
	oldStr := time.Now().Add(-48 * time.Hour).UTC().Format("2006-01-02 15:04:05")
	if _, err := db.db.ExecContext(ctx,
		`UPDATE llm_call_diag SET created_at = ? WHERE status = 'error'`, oldStr); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	// Prune older than 1h — kills the backdated error, keeps the ok.
	n, err := db.PruneLLMCallDiag(ctx, time.Now().Add(-time.Hour), 1000)
	if err != nil {
		t.Fatalf("PruneLLMCallDiag: %v", err)
	}
	if n != 1 {
		t.Errorf("deleted = %d, want 1 (the backdated error row)", n)
	}

	// The ok row survived; verify every field round-tripped.
	var (
		status                                          string
		httpStatus, toolCalls, respChars, reqMsgs      int
		hasImg, inTok, outTok                           int
		durMs                                           int64
	)
	err = db.db.QueryRowContext(ctx,
		`SELECT status, http_status, duration_ms, tool_call_count, response_chars,
		        request_msg_count, has_image, input_tokens, output_tokens
		 FROM llm_call_diag WHERE status='ok'`).
		Scan(&status, &httpStatus, &durMs, &toolCalls, &respChars,
			&reqMsgs, &hasImg, &inTok, &outTok)
	if err != nil {
		t.Fatalf("read ok row: %v", err)
	}
	if status != "ok" || httpStatus != 200 || durMs != 1234 || toolCalls != 2 ||
		respChars != 500 || reqMsgs != 5 || hasImg != 1 || inTok != 100 || outTok != 50 {
		t.Errorf("ok row fields mismatch: status=%s http=%d dur=%d tools=%d chars=%d msgs=%d img=%d in=%d out=%d",
			status, httpStatus, durMs, toolCalls, respChars, reqMsgs, hasImg, inTok, outTok)
	}
}

// TestPruneLLMCallDiagIndexExists verifies both retention indexes were created
// — without them the time- and status-based DELETEs scan the whole table.
func TestPruneLLMCallDiagIndexExists(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	rows, err := db.db.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type='index' AND tbl_name='llm_call_diag'`)
	if err != nil {
		t.Fatalf("list indexes: %v", err)
	}
	defer rows.Close()
	want := map[string]bool{
		"idx_llm_call_diag_created": false,
		"idx_llm_call_diag_status":  false,
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if _, ok := want[n]; ok {
			want[n] = true
		}
	}
	for idx, found := range want {
		if !found {
			t.Errorf("%s missing", idx)
		}
	}
}

// TestListLLMCallDiagBySession verifies the read-back path round-trips every
// field and scopes to one session (a different session's rows don't leak in).
func TestListLLMCallDiagBySession(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	if err := db.RecordLLMCallDiag(ctx, LLMCallDiag{
		AgentID: "a", SessionKey: "s-list", Provider: "p", Model: "m",
		Status: "error", HTTPStatus: 503, ErrorMsg: "busy",
		DurationMs: 500, ToolCallCount: 1, ResponseChars: 0,
		RequestMsgCount: 3, InputTokens: 10, OutputTokens: 5,
		CacheReadTokens: 40, CacheCreationTokens: 30,
	}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	// A different session's row must not appear.
	if err := db.RecordLLMCallDiag(ctx, LLMCallDiag{
		AgentID: "a2", SessionKey: "s-other", Status: "ok",
	}); err != nil {
		t.Fatalf("Record other: %v", err)
	}

	rows, err := db.ListLLMCallDiagBySession(ctx, "s-list")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("len=%d want 1 (only s-list)", len(rows))
	}
	r := rows[0]
	if r.Status != "error" || r.HTTPStatus != 503 || r.AgentID != "a" ||
		r.Provider != "p" || r.Model != "m" || r.ErrorMsg != "busy" ||
		r.DurationMs != 500 || r.ToolCallCount != 1 || r.RequestMsgCount != 3 ||
		r.InputTokens != 10 || r.OutputTokens != 5 {
		t.Errorf("fields mismatch: %+v", r)
	}
	// C6 (拍板 2026-12-31): the cache columns back the cache_hit_ratio panel
	// metric — used = 10+40+30 = 80, cached = 40, ratio 0.5.
	if r.CacheReadTokens != 40 || r.CacheCreationTokens != 30 {
		t.Errorf("cache tokens round-trip: read=%d creation=%d, want 40/30", r.CacheReadTokens, r.CacheCreationTokens)
	}
	if used := r.InputTokens + r.CacheReadTokens + r.CacheCreationTokens; used != 80 || r.CacheReadTokens*2 != used {
		t.Errorf("cache_hit_ratio inputs wrong: used=%d cached=%d, want used=80 cached=used/2", used, r.CacheReadTokens)
	}
	if r.CreatedAt.IsZero() {
		t.Errorf("CreatedAt not populated")
	}
}

// TestListRecoverableCallFailures covers the sweep's query contract: the
// scan window, oldest-first ordering (so a watermark can't starve the
// oldest rows), the two exclusions — a user-cancelled call ('canceled')
// never produces a turn-error chain, and a row with no session key can't be
// replayed — and the id keyset cursor the sweep pages a mass outage with.
func TestListRecoverableCallFailures(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	defer db.Close()
	old := time.Now().Add(-48 * time.Hour).UTC()
	fresh := time.Now().Add(-1 * time.Hour).UTC()
	rows := []LLMCallDiag{
		{AgentID: "a1", SessionKey: "s1", Status: "error"},
		{AgentID: "a1", SessionKey: "s2", Status: "canceled"},
		{AgentID: "a1", SessionKey: "", Status: "error"},
		{AgentID: "a1", SessionKey: "s3", Status: "first_token_stall"},
		{AgentID: "a1", SessionKey: "s4", Status: "error"},
	}
	for i := range rows {
		if err := db.RecordLLMCallDiag(ctx, rows[i]); err != nil {
			t.Fatalf("record: %v", err)
		}
	}
	// created_at defaults to CURRENT_TIMESTAMP; backdate s4 past the window.
	if _, err := db.db.ExecContext(ctx,
		`UPDATE llm_call_diag SET created_at = ? WHERE session_key = 's4'`,
		old.Format("2006-01-02 15:04:05")); err != nil {
		t.Fatalf("backdate: %v", err)
	}
	got, err := db.ListRecoverableCallFailures(ctx, time.Now().Add(-6*time.Hour), 0, 100)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 recoverable rows (s1,s3), got %d: %+v", len(got), got)
	}
	keys := map[string]bool{}
	for _, r := range got {
		keys[r.SessionKey] = true
		if r.Status == "canceled" {
			t.Errorf("canceled row leaked: %+v", r)
		}
		if r.CreatedAt.Before(fresh.Add(-time.Minute)) {
			t.Errorf("row older than the window leaked: %+v", r)
		}
	}
	if !keys["s1"] || !keys["s3"] {
		t.Errorf("missing expected sessions: %v", keys)
	}

	// Keyset pagination: page through the same window one row at a time —
	// every page after the first starts strictly past the previous page's
	// last id, and the walk terminates with a short page.
	var walked []string
	for afterID := int64(0); ; {
		page, err := db.ListRecoverableCallFailures(ctx, time.Now().Add(-6*time.Hour), afterID, 1)
		if err != nil {
			t.Fatalf("page: %v", err)
		}
		if len(page) == 0 {
			break
		}
		walked = append(walked, page[0].SessionKey)
		afterID = page[len(page)-1].ID
	}
	if len(walked) != 2 || walked[0] != "s1" || walked[1] != "s3" {
		t.Errorf("keyset walk = %v, want [s1 s3] oldest-first", walked)
	}
}

// TestAggregateLLMCallDiagCache pins the C6 panel aggregation (拍板
// 2026-12-31): only usage-reporting rows count; the ratio inputs are
// SUM(input+cache_read+cache_creation) and SUM(cache_read); the agent
// filter scopes the window; usage-less rows contribute nothing.
func TestAggregateLLMCallDiagCache(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	seed := []LLMCallDiag{
		{AgentID: "a1", SessionKey: "s1", Status: "ok", InputTokens: 100, CacheReadTokens: 100, CacheCreationTokens: 50},
		{AgentID: "a1", SessionKey: "s2", Status: "ok", InputTokens: 0, CacheReadTokens: 40, CacheCreationTokens: 10},
		{AgentID: "a1", SessionKey: "s3", Status: "error"}, // usage-less: excluded
		{AgentID: "a2", SessionKey: "s4", Status: "ok", InputTokens: 10}, // other agent
	}
	for i := range seed {
		if err := db.RecordLLMCallDiag(ctx, seed[i]); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}

	m, err := db.AggregateLLMCallDiagCache(ctx, "a1", time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	if m.Calls != 2 {
		t.Fatalf("calls = %d, want 2 (usage-less rows excluded)", m.Calls)
	}
	// a1 rows: used = (100+100+50) + (0+40+10) = 300; read = 140; creation = 60.
	if m.UsedTotal != 300 || m.CacheReadTotal != 140 || m.CreationTotal != 60 {
		t.Fatalf("sums = %+v, want used=300 read=140 creation=60", m)
	}
	if r := m.CacheHitRatio(); r < 0.4666 || r > 0.4667 {
		t.Fatalf("cache_hit_ratio = %v, want 140/300", r)
	}
	if c := m.AvgCacheCreation(); c != 30 {
		t.Fatalf("avgCacheCreation = %v, want 60/2=30", c)
	}

	// Agent scoping.
	m2, err := db.AggregateLLMCallDiagCache(ctx, "a2", time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("aggregate a2: %v", err)
	}
	if m2.Calls != 1 || m2.UsedTotal != 10 {
		t.Fatalf("a2 scope = %+v, want 1 call used=10", m2)
	}

	// Empty window → zero metrics, not an error.
	m3, err := db.AggregateLLMCallDiagCache(ctx, "", time.Now().Add(time.Hour))
	if err != nil || m3.Calls != 0 || m3.CacheHitRatio() != 0 {
		t.Fatalf("empty window = %+v err=%v, want zero metrics", m3, err)
	}
}
