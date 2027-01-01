package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"
)

// SupersedeEvent is the audit snapshot written when one summary replaces
// another (05 读侧组装, 拍板 2026-12-31: 完整版). It carries EVERYTHING the
// history timeline needs to render — old row's topic/summary/basis/times/
// session anchor plus the reason — so:
//   - the reason is queryable (06B logs were write-only),
//   - the timeline survives PruneConversationSummaries physically deleting
//     the old row after its 14-day grace (the 悬空引用 problem disappears:
//     the event IS the tombstone, with full content),
//   - the read side never has to join live summary rows to tell the story.
//
// Storage stays ID-first on conversation_summaries (superseded_by pointer,
// unchanged); this table is the read-side projection 05 calls for, written
// once at supersede time and never updated. Rows are intentionally NOT
// pruned with the summaries: a supersede history is a handful of bytes and
// its whole value is being older than the 14-day grace window.
type SupersedeEvent struct {
	ID      int64
	AgentID string
	OldID   int64
	NewID   int64
	Reason  string
	// Snapshot of the old row at supersede time.
	OldTopic      string
	OldSummary    string
	OldBasis      string
	OldKind       string
	OldUpdatedAt  time.Time
	OldCreatedAt  time.Time
	OldSessionKey string
	OldSeqStart   int
	OldSeqEnd     int
	CreatedAt     time.Time
}

// supersedeEventsColumns is the shared INSERT column list.
const supersedeEventsColumns = `(agent_id, old_id, new_id, reason,
	old_topic, old_summary, old_basis, old_kind,
	old_updated_at, old_created_at, old_session_key, old_seq_start, old_seq_end)`

// migrateSupersedeEvents creates the supersede history table (05, 拍板
// 2026-12-31). Idempotent. Events are written by
// MarkSummarySupersededWithEvent; the table has no UPDATE path.
func (d *DBStore) migrateSupersedeEvents(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS conversation_supersede_events (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			agent_id     TEXT NOT NULL,
			old_id       INTEGER NOT NULL,
			new_id       INTEGER NOT NULL,
			reason       TEXT NOT NULL DEFAULT '',
			old_topic    TEXT NOT NULL DEFAULT '',
			old_summary  TEXT NOT NULL DEFAULT '',
			old_basis    TEXT NOT NULL DEFAULT '',
			old_kind     TEXT NOT NULL DEFAULT '',
			old_updated_at  TIMESTAMP,
			old_created_at  TIMESTAMP,
			old_session_key TEXT NOT NULL DEFAULT '',
			old_seq_start   INTEGER NOT NULL DEFAULT 0,
			old_seq_end     INTEGER NOT NULL DEFAULT 0,
			created_at   TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		// The read side's entry point is always an ACTIVE summary id, so
		// the chain walk filters new_id.
		`CREATE INDEX IF NOT EXISTS idx_supersede_events_new ON conversation_supersede_events(agent_id, new_id)`,
		`CREATE INDEX IF NOT EXISTS idx_supersede_events_old ON conversation_supersede_events(agent_id, old_id)`,
	}
	for _, s := range stmts {
		if _, err := d.db.ExecContext(ctx, d.adaptDDL(s)); err != nil {
			return err
		}
	}
	return nil
}

// MarkSummarySupersededWithEvent flags oldID as replaced by newID (same
// first-supersede-wins semantics as MarkSummarySuperseded) and snapshots
// the event with the old row's full content. When the old row is already
// superseded (the UPDATE matched nothing) no event is written — a row can
// only ever be replaced once, and the event must correspond to the live
// pointer flip. The reason is free text from the extractor (06B 选项 B).
func (d *DBStore) MarkSummarySupersededWithEvent(ctx context.Context, ev SupersedeEvent) (bool, error) {
	res, err := d.db.ExecContext(ctx, fmt.Sprintf(
		`UPDATE conversation_summaries SET superseded_by = %s
		 WHERE id = %s AND agent_id = %s AND superseded_by = 0`,
		d.ph(1), d.ph(2), d.ph(3)), ev.NewID, ev.OldID, ev.AgentID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil // already superseded by someone else — no flip, no event
	}
	old, err := d.GetConversationSummariesByIDs(ctx, []int64{ev.OldID})
	if err != nil || len(old) == 0 {
		// The pointer flipped but the snapshot failed; the chain stays
		// readable via the pointer itself. Best-effort, matching the
		// supersede path's posture.
		return true, nil
	}
	o := old[0]
	_, err = d.db.ExecContext(ctx,
		`INSERT INTO conversation_supersede_events `+supersedeEventsColumns+` VALUES (`+
			d.ph(1)+", "+d.ph(2)+", "+d.ph(3)+", "+d.ph(4)+", "+d.ph(5)+", "+
			d.ph(6)+", "+d.ph(7)+", "+d.ph(8)+", "+d.ph(9)+", "+d.ph(10)+", "+
			d.ph(11)+", "+d.ph(12)+", "+d.ph(13)+")",
		ev.AgentID, ev.OldID, ev.NewID, ev.Reason,
		o.Topic, o.Summary, o.Basis, o.Kind,
		nilIfTime(o.UpdatedAt), nilIfTime(o.CreatedAt),
		o.SessionKey, o.SeqStart, o.SeqEnd)
	return true, err
}

// supersedeHistoryDepthCap bounds the chain walk; the first-supersede-wins
// guard makes chains linear in practice, so the cap only defends against
// pathological data.
const supersedeHistoryDepthCap = 10

// ListSupersedeHistory walks the supersede chain BACKWARD from an active
// summary id and returns every event reachable through it, oldest first —
// the "变化过程" timeline. The walk follows old_id → next new_id transitively
// (A→B, B→C all end at C, so C's history contains both edges), stops at the
// depth cap, and never needs the live summary rows: every event carries its
// own snapshot, so physically-pruned mid-chain rows don't break it.
func (d *DBStore) ListSupersedeHistory(ctx context.Context, agentID string, activeID int64, limit int) ([]SupersedeEvent, error) {
	if limit <= 0 {
		limit = 20
	}
	chain := map[int64]bool{activeID: true}
	frontier := map[int64]bool{activeID: true}
	var out []SupersedeEvent
	for depth := 0; depth < supersedeHistoryDepthCap && len(frontier) > 0; depth++ {
		events, err := d.supersedeEventsByNewIDs(ctx, agentID, frontier)
		if err != nil {
			return nil, err
		}
		frontier = map[int64]bool{}
		for _, e := range events {
			out = append(out, e)
			if !chain[e.OldID] {
				chain[e.OldID] = true
				frontier[e.OldID] = true
			}
		}
	}
	// Timeline order: oldest supersede first; same-second ties (the common
	// case for a rule flipped twice in one turn) break by old_id — the
	// chain order matches the timeline order by construction.
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].OldID < out[j].OldID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// CountSupersedeHistory returns each active summary's supersede-chain length
// without loading event snapshots. All roots share one frontier query per
// depth, so rendering the default memory_search hit list costs at most the
// chain depth in DB round trips rather than hits × depth.
func (d *DBStore) CountSupersedeHistory(ctx context.Context, agentID string, activeIDs []int64, limit int) (map[int64]int, error) {
	counts := map[int64]int{}
	if len(activeIDs) == 0 {
		return counts, nil
	}
	if limit <= 0 {
		limit = 20
	}
	frontiers := make(map[int64]map[int64]bool, len(activeIDs))
	for _, id := range activeIDs {
		frontiers[id] = map[int64]bool{id: true}
	}
	type link struct{ oldID, newID int64 }
	for depth := 0; depth < supersedeHistoryDepthCap; depth++ {
		allNew := map[int64]bool{}
		for _, frontier := range frontiers {
			for id := range frontier {
				allNew[id] = true
			}
		}
		if len(allNew) == 0 {
			break
		}
		ids := make([]int64, 0, len(allNew))
		for id := range allNew {
			ids = append(ids, id)
		}
		q := `SELECT old_id, new_id FROM conversation_supersede_events WHERE agent_id = ` + d.ph(1) + ` AND new_id IN (`
		args := []any{agentID}
		for i, id := range ids {
			if i > 0 {
				q += ", "
			}
			q += d.ph(len(args) + 1)
			args = append(args, id)
		}
		q += `)`
		rows, err := d.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		var links []link
		for rows.Next() {
			var l link
			if err := rows.Scan(&l.oldID, &l.newID); err != nil {
				rows.Close()
				return nil, err
			}
			links = append(links, l)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		for root, frontier := range frontiers {
			next := map[int64]bool{}
			for _, l := range links {
				if frontier[l.newID] {
					counts[root]++
					next[l.oldID] = true
				}
			}
			frontiers[root] = next
		}
	}
	for id, n := range counts {
		if n > limit {
			counts[id] = limit
		}
	}
	return counts, nil
}

// supersedeEventsByNewIDs fetches events whose new_id is in one frontier.
func (d *DBStore) supersedeEventsByNewIDs(ctx context.Context, agentID string, chain map[int64]bool) ([]SupersedeEvent, error) {
	ids := make([]int64, 0, len(chain))
	for id := range chain {
		ids = append(ids, id)
	}
	q := `SELECT id, agent_id, old_id, new_id, reason,
		old_topic, old_summary, old_basis, old_kind,
		old_updated_at, old_created_at, old_session_key, old_seq_start, old_seq_end, created_at
		FROM conversation_supersede_events WHERE agent_id = ` + d.ph(1) + ` AND new_id IN (`
	args := []any{agentID}
	for i, id := range ids {
		if i > 0 {
			q += ", "
		}
		q += d.ph(len(args) + 1)
		args = append(args, id)
	}
	q += `)`
	rows, err := d.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SupersedeEvent
	for rows.Next() {
		var e SupersedeEvent
		var oldUpd, oldCreated sql.NullTime
		if err := rows.Scan(&e.ID, &e.AgentID, &e.OldID, &e.NewID, &e.Reason,
			&e.OldTopic, &e.OldSummary, &e.OldBasis, &e.OldKind,
			&oldUpd, &oldCreated, &e.OldSessionKey, &e.OldSeqStart, &e.OldSeqEnd, &e.CreatedAt); err != nil {
			return nil, err
		}
		if oldUpd.Valid {
			e.OldUpdatedAt = oldUpd.Time
		}
		if oldCreated.Valid {
			e.OldCreatedAt = oldCreated.Time
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// nilIfTime maps the zero time to SQL NULL (nullable snapshot columns).
func nilIfTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// LiftSupersededIDs resolves the SUPERSEDED rows among ids to their ACTIVE
// heads (05 head-lift for the vector lane) and returns just those heads, in
// undefined order. Ids that are active themselves or belong to another
// agent are skipped — the caller fetches active rows on its own and merges
// via AppendLiftedHeads (which also sets MatchedViaSuperseded). Chains are
// walked through superseded_by (bounded, broken chains dropped).
func (d *DBStore) LiftSupersededIDs(ctx context.Context, agentID string, ids []int64) ([]ConversationSummary, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := d.GetConversationSummariesByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	var superseded []ConversationSummary
	for _, r := range rows {
		if r.AgentID == agentID && r.SupersededBy != 0 {
			superseded = append(superseded, r)
		}
	}
	return d.resolveSupersededHeads(ctx, agentID, superseded), nil
}

// GetActiveSummariesWithHeads fetches ids once and returns both the rows
// that are already active and the active heads of any superseded rows. It is
// the shared vector-lane read path: callers no longer fetch the active rows
// and then repeat the same fetch just to resolve lifted heads.
func (d *DBStore) GetActiveSummariesWithHeads(ctx context.Context, agentID string, ids []int64) ([]ConversationSummary, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := d.GetConversationSummariesByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	active := make([]ConversationSummary, 0, len(rows))
	var superseded []ConversationSummary
	for _, r := range rows {
		if r.AgentID != agentID {
			continue
		}
		if r.SupersededBy == 0 {
			active = append(active, r)
		} else {
			superseded = append(superseded, r)
		}
	}
	return AppendLiftedHeads(active, d.resolveSupersededHeads(ctx, agentID, superseded)), nil
}

// AppendLiftedHeads appends to candidates every head not already present,
// each flagged MatchedViaSuperseded — the one merge for both head-lift
// lanes (the FTS search in this package and the vector lane in agent/tools),
// so the old row's active head joins the pool exactly once.
func AppendLiftedHeads(candidates, heads []ConversationSummary) []ConversationSummary {
	have := make(map[int64]bool, len(candidates)+len(heads))
	for _, c := range candidates {
		have[c.ID] = true
	}
	for _, h := range heads {
		if !have[h.ID] {
			have[h.ID] = true
			h.MatchedViaSuperseded = true
			candidates = append(candidates, h)
		}
	}
	return candidates
}
