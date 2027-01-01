package store

// 06 选项 A · facts 小表（拍板 2026-12-31：暂缓项按用户指示重启，13 号基准
// 就位后立即安排——本实现与基准同批落地）。事实是"用户明确说过的可变标量"
// 的确定性存储：key 点分小写（refund.fee / shipping.saturday）、可选 scope
// 隔离（prod/dev/…）。与摘要级取代（superseded_by 指针）互补：facts 提供
// 字段级粒度 + key 等值的确定性召回路，摘要仍负责叙事。
//
// 防误覆盖（06 拍板四条，写侧执行）：
//   - 只认明确修订语义（提取 prompt 负责；这里只存结果）
//   - scope 隔离：同名 key 不同 scope 不互覆
//   - 同 key 同 scope 同值 → 只刷新 updated_at（不产生新行）
//   - 新值 → 插新行 + 旧行 superseded_by_fact_id（ID-only，旧行永不改写）

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// ErrFactAuthorityDenied is returned when a new fact would supersede an
// active fact of HIGHER basis authority (07-4 同权规则 applies to facts
// too: user_stated is never overwritten by assistant_inferred).
var ErrFactAuthorityDenied = errors.New("fact supersede denied by authority gate")

// Fact is one stored scalar fact row.
type Fact struct {
	ID        int64
	AgentID   string
	Key       string // 点分小写，如 refund.fee
	Scope     string // 可选隔离维度；'' = 无 scope
	Value     string
	Basis     string // 07 信任分级（继承提取 topic 的 basis）
	SummaryID int64  // 产生这条 fact 的摘要行（溯源）
	CreatedAt time.Time
	UpdatedAt time.Time
	// SupersededByFactID: 0 = active（当前生效值）。
	SupersededByFactID int64
}

// NormalizeFactKey sanitizes an LLM-proposed key: lowercase, trim, collapse
// whitespace, keep only [a-z0-9._-]. Empty after cleanup → invalid (caller
// drops the fact).
func NormalizeFactKey(key string) string {
	s := strings.ToLower(strings.TrimSpace(key))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('.')
		}
	}
	return strings.Trim(b.String(), ".-")
}

// migrateAgentFacts creates the facts table (06 选项 A). Idempotent.
func (d *DBStore) migrateAgentFacts(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS agent_facts (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			agent_id   TEXT NOT NULL,
			key        TEXT NOT NULL,
			scope      TEXT NOT NULL DEFAULT '',
			value      TEXT NOT NULL,
			basis      TEXT NOT NULL DEFAULT '',
			summary_id INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			superseded_by_fact_id INTEGER NOT NULL DEFAULT 0
		)`,
		// The recall lanes read (agent, key, scope) active rows; the write
		// path supersedes by the same triple.
		`CREATE INDEX IF NOT EXISTS idx_agent_facts_active ON agent_facts(agent_id, key, scope, superseded_by_fact_id)`,
		`CREATE INDEX IF NOT EXISTS idx_agent_facts_summary ON agent_facts(summary_id)`,
	}
	for _, s := range stmts {
		if _, err := d.db.ExecContext(ctx, d.adaptDDL(s)); err != nil {
			return err
		}
	}
	return nil
}

// UpsertFact writes one fact under the 防误覆盖 rules. Returns the row id
// backing the fact now (new row, or the surviving row on a same-value
// refresh) and whether the write landed. Non-transactional on purpose: the
// lookup-then-insert races are serialized at the SQLite layer by
// max_open_conns=1, and a torn write leaves two active rows — which the
// read side de-duplicates by (key, scope) newest-first anyway.
func (d *DBStore) UpsertFact(ctx context.Context, f Fact) (int64, error) {
	key := NormalizeFactKey(f.Key)
	if key == "" || strings.TrimSpace(f.Value) == "" {
		return 0, nil
	}
	// Active row with the same (agent, key, scope)?
	var (
		activeID    int64
		activeValue string
		activeBasis string
	)
	err := d.db.QueryRowContext(ctx,
		`SELECT id, value, basis FROM agent_facts
		 WHERE agent_id = `+d.ph(1)+` AND key = `+d.ph(2)+` AND scope = `+d.ph(3)+` AND superseded_by_fact_id = 0`,
		f.AgentID, key, f.Scope).Scan(&activeID, &activeValue, &activeBasis)
	switch {
	case err == nil && strings.TrimSpace(activeValue) == strings.TrimSpace(f.Value):
		// Same value → refresh updated_at only (不产生新行)。
		_, uerr := d.db.ExecContext(ctx,
			`UPDATE agent_facts SET updated_at = CURRENT_TIMESTAMP, summary_id = `+d.ph(1)+
				` WHERE id = `+d.ph(2), f.SummaryID, activeID)
		return activeID, uerr
	case err == nil:
		// 07-4 authority gate: a weaker basis must not overwrite a
		// stronger one (user_stated is never replaced by
		// assistant_inferred). Same-tier or higher proceeds.
		if SummaryBasisAuthority(f.Basis) < SummaryBasisAuthority(activeBasis) {
			return 0, ErrFactAuthorityDenied
		}
		// New value → insert + supersede the old row (ID-only pointer).
		newID, ierr := d.insertFactRow(ctx, f, key)
		if ierr != nil {
			return 0, ierr
		}
		if _, uerr := d.db.ExecContext(ctx,
			`UPDATE agent_facts SET superseded_by_fact_id = `+d.ph(1)+
				` WHERE id = `+d.ph(2)+` AND superseded_by_fact_id = 0`, newID, activeID); uerr != nil {
			return newID, uerr
		}
		return newID, nil
	default:
		// No active row → plain insert.
		return d.insertFactRow(ctx, f, key)
	}
}

func (d *DBStore) insertFactRow(ctx context.Context, f Fact, key string) (int64, error) {
	var id int64
	err := d.db.QueryRowContext(ctx,
		`INSERT INTO agent_facts (agent_id, key, scope, value, basis, summary_id)
		 VALUES (`+d.ph(1)+", "+d.ph(2)+", "+d.ph(3)+", "+d.ph(4)+", "+d.ph(5)+", "+d.ph(6)+`)
		 RETURNING id`,
		f.AgentID, key, f.Scope, f.Value, f.Basis, f.SummaryID).Scan(&id)
	return id, err
}

// ListActiveFacts returns the agent's current-value rows (superseded
// rows excluded), newest updated first. Recall is scope-blind and shows
// the scope tag; write-side upsert is scope-scoped.
func (d *DBStore) ListActiveFacts(ctx context.Context, agentID string, limit int) ([]Fact, error) {
	if limit <= 0 {
		limit = 10
	}
	q := `SELECT id, key, scope, value, basis, summary_id, created_at, updated_at, superseded_by_fact_id
		FROM agent_facts WHERE agent_id = ` + d.ph(1) + ` AND superseded_by_fact_id = 0
		ORDER BY updated_at DESC LIMIT ` + d.ph(2)
	rows, err := d.db.QueryContext(ctx, q, agentID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanFacts(rows)
}

// ListActiveFactKeys returns up to limit distinct active keys for an agent,
// sorted — it feeds the extraction prompt's ACTIVE FACT KEYS list (06: 把已有
// active facts 的 key 列表喂给提取模型防 key 漂移). A non-positive limit uses
// the prompt's default cap of 30.
func (d *DBStore) ListActiveFactKeys(ctx context.Context, agentID string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 30
	}
	rows, err := d.db.QueryContext(ctx,
		`SELECT DISTINCT key FROM agent_facts
		 WHERE agent_id = `+d.ph(1)+` AND superseded_by_fact_id = 0
		 ORDER BY key LIMIT `+d.ph(2), agentID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func scanFacts(rows *sql.Rows) ([]Fact, error) {
	var out []Fact
	for rows.Next() {
		var f Fact
		if err := rows.Scan(&f.ID, &f.Key, &f.Scope, &f.Value, &f.Basis,
			&f.SummaryID, &f.CreatedAt, &f.UpdatedAt, &f.SupersededByFactID); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListFactsForQuery is the deterministic fact-recall lane (06A 召回:
// "memory_search 与 [MEM] 多一路当前生效事实"). A fact matches when either
// (a) its key's segments overlap the query tokens (english keys against
// english queries), or (b) its PARENT summary's topic/keywords overlap —
// the parent carries the conversation's language, so a Chinese query
// reaches a fact keyed refund.fee through its summary's 退款/费率 keywords.
// Parent summaries may have been pruned; those facts still match via (a).
func (d *DBStore) ListFactsForQuery(ctx context.Context, agentID, query string, limit int) ([]Fact, error) {
	if limit <= 0 {
		limit = 4
	}
	queryToks := tokenizeSummarySet(query)
	if len(queryToks) == 0 {
		return nil, nil
	}
	facts, err := d.ListActiveFacts(ctx, agentID, 200)
	if err != nil {
		return nil, err
	}
	if len(facts) == 0 {
		return nil, nil
	}
	// Key matches are cheap and need no parent row. Only unmatched facts
	// pay for the batched parent-summary lookup used by the language-side
	// match; key-only matches also keep their original updated_at order.
	keyMatches := make([]bool, len(facts))
	ids := make([]int64, 0, len(facts))
	seen := map[int64]bool{}
	for i, f := range facts {
		for _, seg := range strings.Split(NormalizeFactKey(f.Key), ".") {
			if seg != "" && queryToks[seg] {
				keyMatches[i] = true
				break
			}
		}
		if !keyMatches[i] && f.SummaryID > 0 && !seen[f.SummaryID] {
			seen[f.SummaryID] = true
			ids = append(ids, f.SummaryID)
		}
	}
	parentToks := map[int64]map[string]bool{}
	if len(ids) > 0 {
		parents, perr := d.GetConversationSummariesByIDs(ctx, ids)
		if perr == nil {
			for _, p := range parents {
				parentToks[p.ID] = tokenizeSummarySet(p.Topic + " " + strings.Join(p.Keywords, " "))
			}
		}
	}
	var out []Fact
	for i, f := range facts {
		match := keyMatches[i]
		if !match {
			if pt, ok := parentToks[f.SummaryID]; ok && intersectCountSummary(queryToks, pt) > 0 {
				match = true
			}
		}
		if match {
			out = append(out, f)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}
