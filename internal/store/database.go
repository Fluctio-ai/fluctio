package store

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	_ "github.com/lib/pq"      // PostgreSQL driver
	_ "modernc.org/sqlite"     // SQLite driver (pure Go)
	_ "modernc.org/sqlite/vec" // sqlite-vec vector search (auto-registers vec_* SQL funcs)
)

// DBStore implements Store using a SQL database (PostgreSQL or SQLite).
type DBStore struct {
	db      *sql.DB
	dialect string // "postgres" or "sqlite"
	dsn     string // connection string; backup re-connects via pg_dump
	// agentFileRevisionKeep is the per-file revision cap; <=0 disables
	// history recording. Wired from FLUCTIO_AGENT_FILE_REVISIONS_KEEP.
	agentFileRevisionKeep int
}

// NewDBStore creates a database-backed store.
func NewDBStore(dialect, dsn string) (*DBStore, error) {
	db, err := sql.Open(driverName(dialect), dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dialect, err)
	}
	// SQLite serializes all writes through a single global lock; granting
	// 25 parallel connections makes the userland queue *deeper* without
	// adding throughput, and on a busy install (cron scheduler + web
	// traffic) it quickly stacks up SQLITE_BUSY past the busy_timeout.
	// Postgres handles real concurrency, so we keep the wider pool there.
	if dialect == "sqlite" {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	} else {
		db.SetMaxOpenConns(25)
		db.SetMaxIdleConns(5)
	}
	db.SetConnMaxLifetime(5 * time.Minute)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping %s: %w", dialect, err)
	}
	return &DBStore{db: db, dialect: dialect, dsn: dsn, agentFileRevisionKeep: DefaultAgentFileRevisionKeep}, nil
}

// DB returns the underlying *sql.DB so satellite packages (e.g.
// internal/usage) can run their own queries against the same
// connection pool without re-opening the DSN.
func (d *DBStore) DB() *sql.DB { return d.db }

// Dialect returns "postgres" or "sqlite" so satellite packages can pick
// the right placeholder syntax / upsert form for their queries.
func (d *DBStore) Dialect() string { return d.dialect }

// Source returns the DSN passed to NewDBStore. Satellite packages that
// need their own connection outside the pool — backup shells out to
// pg_dump, which wants a fresh connection — read it here instead of
// threading config through their own call paths.
func (d *DBStore) Source() string { return d.dsn }

func driverName(dialect string) string {
	switch dialect {
	case "postgres":
		return "postgres"
	case "sqlite":
		return "sqlite"
	default:
		return dialect
	}
}

// Migrate creates tables if they don't exist. The schema is the canonical
// shape — there are no in-place ALTERs because there is no installed base
// from before this rewrite.
func (d *DBStore) Migrate(ctx context.Context) error {
	// Pre-DDL renames have to run before migrationSQL — otherwise the
	// `CREATE TABLE IF NOT EXISTS <new_name>` lines below would create
	// an empty target ahead of the rename and trip the "both tables
	// exist" branch.
	if err := d.migrateRenameChatEventsToSessionEvents(ctx); err != nil {
		return fmt.Errorf("migrate chat_events → session_events: %w", err)
	}
	for _, stmt := range d.migrationSQL() {
		if _, err := d.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migrate: %w\nSQL: %s", err, stmt)
		}
	}
	if err := d.migrateAgentFilesUserID(ctx); err != nil {
		return fmt.Errorf("migrate agent_files.user_id: %w", err)
	}
	if err := d.migrateAgentsDropTemplateID(ctx); err != nil {
		return fmt.Errorf("migrate agents.template_id drop: %w", err)
	}
	if err := d.migrateAgentsDropModel(ctx); err != nil {
		return fmt.Errorf("migrate agents.model drop: %w", err)
	}
	if err := d.migrateSkillsAgentEntriesSplit(ctx); err != nil {
		return fmt.Errorf("migrate skills.agentEntries split: %w", err)
	}
	if err := d.migrateAgentFilesDropTemplate(ctx); err != nil {
		return fmt.Errorf("migrate agent_files drop template: %w", err)
	}
	if err := d.migrateUsersAppUserCols(ctx); err != nil {
		return fmt.Errorf("migrate users app_user cols: %w", err)
	}
	if err := d.migrateAPIKeysAddType(ctx); err != nil {
		return fmt.Errorf("migrate apikeys.type: %w", err)
	}
	if err := d.migrateAPIKeysAddAgentScope(ctx); err != nil {
		return fmt.Errorf("migrate apikeys.agent_scope: %w", err)
	}
	if err := d.migrateUsersAvatarURL(ctx); err != nil {
		return fmt.Errorf("migrate users.avatar_url: %w", err)
	}
	if err := d.migrateCronJobsFailureCount(ctx); err != nil {
		return fmt.Errorf("migrate cron_jobs.failure_count: %w", err)
	}
	if err := d.migrateCronJobsBackgroundDeliver(ctx); err != nil {
		return fmt.Errorf("migrate cron_jobs.background/deliver: %w", err)
	}
	if err := d.migrateDropFailureSweepCursor(ctx); err != nil {
		return fmt.Errorf("migrate drop failure sweep cursor: %w", err)
	}
	if err := d.migrateDropAgentGrants(ctx); err != nil {
		return fmt.Errorf("migrate drop agent_grants: %w", err)
	}
	if err := d.migrateSessionsAddChannelTriple(ctx); err != nil {
		return fmt.Errorf("migrate sessions channel triple: %w", err)
	}
	if err := d.migrateConfigsScopeToUserAgent(ctx); err != nil {
		return fmt.Errorf("migrate configs scope→(user_id,agent_id): %w", err)
	}
	if err := d.migrateCronJobsAddUserID(ctx); err != nil {
		return fmt.Errorf("migrate cron_jobs.user_id: %w", err)
	}
	if err := d.migrateConfigsAddScopeColumn(ctx); err != nil {
		return fmt.Errorf("migrate configs.scope: %w", err)
	}
	if err := d.migrateSessionsAddProjectID(ctx); err != nil {
		return fmt.Errorf("migrate sessions.project_id: %w", err)
	}
	if err := d.migrateIMClaims(ctx); err != nil {
		return fmt.Errorf("migrate im_claims: %w", err)
	}
	if err := d.migrateSessionMessagesAddOrigin(ctx); err != nil {
		return fmt.Errorf("migrate session_messages.origin: %w", err)
	}
	if err := d.migrateLLMCallDiagAddCache(ctx); err != nil {
		return fmt.Errorf("migrate llm_call_diag cache tokens: %w", err)
	}
	if err := d.migrateSupersedeEvents(ctx); err != nil {
		return fmt.Errorf("migrate conversation_supersede_events: %w", err)
	}
	if err := d.migrateAgentFacts(ctx); err != nil {
		return fmt.Errorf("migrate agent_facts: %w", err)
	}
	if err := d.migrateSessionMessagesLLMVisible(ctx); err != nil {
		return fmt.Errorf("migrate session_messages.llm_visible: %w", err)
	}
	if err := d.migrateRegexHooksFeedToLLM(ctx); err != nil {
		return fmt.Errorf("migrate agent_regex_hooks.feed_to_llm: %w", err)
	}
	if err := d.migrateAgentGoalsAddRouting(ctx); err != nil {
		return fmt.Errorf("migrate agent_goals routing: %w", err)
	}
	if err := d.migrateTokenUsageAddProvider(ctx); err != nil {
		return fmt.Errorf("migrate token_usage_daily.provider: %w", err)
	}
	if err := d.migrateSessionsAddChatterUserID(ctx); err != nil {
		return fmt.Errorf("migrate sessions chatter_user_id: %w", err)
	}
	if err := d.migrateSessionsAddLastSummarizedSeq(ctx); err != nil {
		return fmt.Errorf("migrate sessions.last_summarized_seq: %w", err)
	}
	if err := d.migrateSessionsAddForkColumns(ctx); err != nil {
		return fmt.Errorf("migrate sessions fork columns: %w", err)
	}
	if err := d.migrateSessionsAddChatOnly(ctx); err != nil {
		return fmt.Errorf("migrate sessions chat_only: %w", err)
	}
	if err := d.migrateSessionMessagesAddProviderModel(ctx); err != nil {
		return fmt.Errorf("migrate session_messages provider/model: %w", err)
	}
	if err := d.migrateTokenUsageAddChannelChatter(ctx); err != nil {
		return fmt.Errorf("migrate token_usage channel: %w", err)
	}
	if err := d.migrateTokenUsageDropChatter(ctx); err != nil {
		return fmt.Errorf("migrate token_usage drop chatter_user_id: %w", err)
	}
	if err := d.migrateUsersAddOwnerUserID(ctx); err != nil {
		return fmt.Errorf("migrate users.owner_user_id: %w", err)
	}
	if err := d.migrateConfigsMergeScopeID(ctx); err != nil {
		return fmt.Errorf("migrate configs scope_id: %w", err)
	}
	if err := d.migrateChannelsAddSharedIdentity(ctx); err != nil {
		return fmt.Errorf("migrate channels shared_identity: %w", err)
	}
	if err := d.migrateChannelsFromConfigs(ctx); err != nil {
		return fmt.Errorf("migrate channels from configs: %w", err)
	}
	if err := d.migrateConfigsDropLegacyColumns(ctx); err != nil {
		return fmt.Errorf("migrate configs drop legacy columns: %w", err)
	}
	if err := d.migrateConversationSummaries(ctx); err != nil {
		return fmt.Errorf("migrate conversation_summaries: %w", err)
	}
	if err := d.migrateConversationSummariesUniqueIndex(ctx); err != nil {
		return fmt.Errorf("migrate conversation_summaries unique index: %w", err)
	}
	if err := d.migrateConversationSummariesScoring(ctx); err != nil {
		return fmt.Errorf("migrate conversation_summaries scoring columns: %w", err)
	}
	if err := d.migrateConversationSummariesSegments(ctx); err != nil {
		return fmt.Errorf("migrate conversation_summaries segments column: %w", err)
	}
	if err := d.migrateConversationSummariesLifecycle(ctx); err != nil {
		return fmt.Errorf("migrate conversation_summaries lifecycle columns: %w", err)
	}
	if err := d.migrateConversationSummariesSupersededIndex(ctx); err != nil {
		return fmt.Errorf("migrate conversation_summaries superseded index: %w", err)
	}
	if err := d.migrateConversationSummariesTrustBasis(ctx); err != nil {
		return fmt.Errorf("migrate conversation_summaries basis/updated_at: %w", err)
	}
	if err := d.migrateKBWiki(ctx); err != nil {
		return fmt.Errorf("migrate kb/wiki tables: %w", err)
	}
	if err := d.migrateWikiAutoGenLastRun(ctx); err != nil {
		return fmt.Errorf("migrate wiki autogen last-run table: %w", err)
	}
	if err := d.migrateWikiPagesCardedAt(ctx); err != nil {
		return fmt.Errorf("migrate wiki_pages.carded_at: %w", err)
	}
	if err := d.migrateResearchNodeSummary(ctx); err != nil {
		return fmt.Errorf("migrate research_nodes.summary: %w", err)
	}
	if err := d.migrateArticleInsights(ctx); err != nil {
		return fmt.Errorf("migrate kb article insights table: %w", err)
	}
	if err := d.migrateKBNotesSortOrder(ctx); err != nil {
		return fmt.Errorf("migrate kb_notes.sort_order: %w", err)
	}
	if err := d.migrateKBEntryOffsets(ctx); err != nil {
		return fmt.Errorf("migrate kb_entries offsets: %w", err)
	}
	if err := d.migrateKBSourcesPipeline(ctx); err != nil {
		return fmt.Errorf("migrate kb_sources pipeline: %w", err)
	}
	if err := d.migrateDailyDiary(ctx); err != nil {
		return fmt.Errorf("migrate daily diary table: %w", err)
	}
	if err := d.migrateShelvedCandidates(ctx); err != nil {
		return fmt.Errorf("migrate shelved candidates table: %w", err)
	}
	if err := d.migrateAgentFileRevisions(ctx); err != nil {
		return fmt.Errorf("migrate agent file revisions table: %w", err)
	}
	if err := d.migrateKBCards(ctx); err != nil {
		return fmt.Errorf("migrate kb cards tables: %w", err)
	}
	if err := d.migrateRecallTuning(ctx); err != nil {
		return fmt.Errorf("migrate recall tuning tables: %w", err)
	}
	if err := d.migrateRecallEventSession(ctx); err != nil {
		return fmt.Errorf("migrate recall event session_key: %w", err)
	}
	if err := d.migrateRecallEventUser(ctx); err != nil {
		return fmt.Errorf("migrate recall event user_id: %w", err)
	}
	if err := d.migrateRecallEventAudit(ctx); err != nil {
		return fmt.Errorf("migrate recall event audit columns: %w", err)
	}
	if err := d.migrateRecallDebugEvents(ctx); err != nil {
		return fmt.Errorf("migrate recall debug events: %w", err)
	}
	if err := d.migrateRecallHardcases(ctx); err != nil {
		return fmt.Errorf("migrate recall hardcases: %w", err)
	}
	// Flatten per-user / per-chatter rows BEFORE the DROP COLUMN
	// migrations (added in Phase 1.2–1.5) so the drops can't trip a
	// PK / UNIQUE collision when multiple rows collapse onto the same
	// post-drop key. Idempotent — no-op on fresh installs and
	// already-flat databases.
	if err := d.migrateFlattenUserData(ctx); err != nil {
		return fmt.Errorf("migrate flatten user data: %w", err)
	}
	// Drop agent_files.user_id now that flatten has collapsed any
	// per-user duplicate rows onto a single winner.
	if err := d.migrateAgentFilesDropUserID(ctx); err != nil {
		return fmt.Errorf("migrate agent_files drop user_id: %w", err)
	}
	// Drop sessions.user_id + chatter_user_id now that flatten has
	// collapsed any duplicate (agent_id, session_key) rows onto a single
	// winner. PK becomes (agent_id, session_key). session_messages /
	// session_events keep their own user_id / chatter_user_id columns
	// until their own phase-1 sub-task.
	if err := d.migrateSessionsDropUserAndChatter(ctx); err != nil {
		return fmt.Errorf("migrate sessions drop user/chatter: %w", err)
	}
	// Drop session_messages.user_id (chatter_user_id stays until phase 2.4
	// — CountChatterUserMessages still reads it). PK becomes
	// (agent_id, session_key, seq).
	if err := d.migrateSessionMessagesDropUserID(ctx); err != nil {
		return fmt.Errorf("migrate session_messages drop user_id: %w", err)
	}
	// Add session_messages.rewound AFTER the drop-user_id table rebuild
	// above — that rebuild recreates the table from an explicit column
	// list, so an ALTER run before it would be silently wiped (same
	// ordering hazard as sessions.pinned below).
	if err := d.migrateSessionMessagesRewound(ctx); err != nil {
		return fmt.Errorf("migrate session_messages.rewound: %w", err)
	}
	// Drop session_events.user_id (chatter_user_id stays until phase 2.4).
	// PK becomes (agent_id, session_key, seq).
	if err := d.migrateSessionEventsDropUserID(ctx); err != nil {
		return fmt.Errorf("migrate session_events drop user_id: %w", err)
	}
	// Split vector fields (embedding/reranker/kbEmbedding/wikiEmbedding)
	// out of "memory" setting rows into "vectorization" rows. Idempotent.
	if err := d.migrateVectorConfigSplit(ctx); err != nil {
		return fmt.Errorf("migrate vector config split: %w", err)
	}
	// Drop projects + project_runtimes.user_id; PKs collapse to
	// (agent_id, project_id). flatten has already merged any dup rows.
	if err := d.migrateProjectsDropUserID(ctx); err != nil {
		return fmt.Errorf("migrate projects drop user_id: %w", err)
	}
	if err := d.migrateCronJobsDropUserID(ctx); err != nil {
		return fmt.Errorf("migrate cron_jobs drop user_id: %w", err)
	}
	if err := d.migrateIMClaimsDropOwnerUUID(ctx); err != nil {
		return fmt.Errorf("migrate im_claims drop owner_uuid: %w", err)
	}
	if err := d.migrateConversationSummariesDropUserID(ctx); err != nil {
		return fmt.Errorf("migrate conversation_summaries drop user_id: %w", err)
	}
	if err := d.migrateSessionMessagesEventsDropChatter(ctx); err != nil {
		return fmt.Errorf("migrate session_messages/events drop chatter_user_id: %w", err)
	}
	if err := d.migrateConversationSummariesDropChatter(ctx); err != nil {
		return fmt.Errorf("migrate conversation_summaries drop chatter_user_id: %w", err)
	}
	if err := d.migrateAgentsDropUserID(ctx); err != nil {
		return fmt.Errorf("migrate agents drop user_id: %w", err)
	}
	if err := d.migrateNotifications(ctx); err != nil {
		return fmt.Errorf("migrate notifications: %w", err)
	}
	// pinned columns must be added AFTER the drop-user_id table rebuilds
	// above (migrateSessionsDropUserAndChatter / migrateProjectsDropUserID
	// recreate the tables from an explicit column list that predates
	// pinned — an ALTER run before them would be silently wiped).
	if err := d.migrateSessionsAddPinned(ctx); err != nil {
		return fmt.Errorf("migrate sessions pinned: %w", err)
	}
	if err := d.migrateProjectsAddPinned(ctx); err != nil {
		return fmt.Errorf("migrate projects pinned: %w", err)
	}
	return nil
}

// migrateKBWiki creates the knowledge-base + wiki tables: kb_sources /
// kb_entries (raw chunk store; LIKE search — the source codebase never
// created the kb_entries_fts virtual table, so KBStore.searchFTS always
// errors and Search falls back to searchLike) and wiki_pages / wiki_links
// (generated wiki). Idempotent — every stmt is CREATE ... IF NOT EXISTS,
// safe on every boot. agent_id scopes every row to its owning agent.
// migrateWikiAutoGenLastRun creates the wiki_autogen_last_run table that
// records each agent's last background wiki-generation sweep timestamp.
// (Source Lununda reuses skill_evolution_state.wiki_last_run_at; Fluctio
// has no skill_evolution_state table, so this is a dedicated table instead.)
func (d *DBStore) migrateWikiAutoGenLastRun(ctx context.Context) error {
	if _, err := d.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS wiki_autogen_last_run (
		agent_id      TEXT PRIMARY KEY,
		last_run_at   TEXT NOT NULL,
		last_status   TEXT NOT NULL DEFAULT '',
		last_error    TEXT NOT NULL DEFAULT '',
		pending_after INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		return err
	}
	// Older DBs created the table without the status columns — add them idempotently.
	for _, c := range []struct{ name, decl string }{
		{"last_status", "TEXT NOT NULL DEFAULT ''"},
		{"last_error", "TEXT NOT NULL DEFAULT ''"},
		{"pending_after", "INTEGER NOT NULL DEFAULT 0"},
	} {
		has, err := d.tableHasColumn(ctx, "wiki_autogen_last_run", c.name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := d.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE wiki_autogen_last_run ADD COLUMN %s %s`, c.name, c.decl)); err != nil {
			return err
		}
	}
	return nil
}

// migrateWikiPagesCardedAt adds wiki_pages.carded_at — the cardsgen
// consumption marker (a page fed to a card pass is stamped and skipped by
// later passes; NULL = never distilled). Existing rows stay NULL so the
// whole wiki backfills through successive runs. Fresh DBs already have the
// column from migrateKBWiki; idempotent via tableHasColumn, same pattern
// as migrateKBNotesSortOrder.
func (d *DBStore) migrateWikiPagesCardedAt(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "wiki_pages", "carded_at")
	if err != nil || has {
		return err
	}
	_, err = d.db.ExecContext(ctx, `ALTER TABLE wiki_pages ADD COLUMN carded_at TIMESTAMP`)
	return err
}

// migrateResearchNodeSummary adds research_nodes.summary — the model-written
// short summary shown on collapsed canvas/outline cards. Fresh DBs get the
// column from migrationSQL; existing rows backfill to '' and the frontend
// falls back to its derived preview.
func (d *DBStore) migrateResearchNodeSummary(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "research_nodes", "summary")
	if err != nil || has {
		return err
	}
	_, err = d.db.ExecContext(ctx,
		`ALTER TABLE research_nodes ADD COLUMN summary TEXT NOT NULL DEFAULT ''`)
	return err
}

// GetWikiAutoGenLastRun returns the agent's last background wiki-generation
// run timestamp; zero Time when never run.
func (d *DBStore) GetWikiAutoGenLastRun(ctx context.Context, agentID string) (time.Time, error) {
	var s string
	err := d.db.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT last_run_at FROM wiki_autogen_last_run WHERE agent_id = %s`, d.ph(1)), agentID).Scan(&s)
	if err == sql.ErrNoRows {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if s == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339, s)
}

// SetWikiAutoGenLastRun UPSERTs the agent's last wiki-generation run.
func (d *DBStore) SetWikiAutoGenLastRun(ctx context.Context, agentID string, t time.Time) error {
	_, err := d.db.ExecContext(ctx, fmt.Sprintf(
		`INSERT INTO wiki_autogen_last_run (agent_id, last_run_at) VALUES (%s, %s)
		 ON CONFLICT (agent_id) DO UPDATE SET last_run_at = excluded.last_run_at`,
		d.ph(1), d.ph(2)), agentID, t.Format(time.RFC3339))
	return err
}

// WikiAutoGenStatus is the last background sweep outcome for one agent.
// Zero LastRunAt means the sweep has never run.
type WikiAutoGenStatus struct {
	LastRunAt    time.Time
	LastStatus   string // "" | "ok" | "partial" | "error" | "no_provider" | "no_sources"
	LastError    string
	PendingAfter int
}

// GetWikiAutoGenStatus returns the agent's last sweep outcome.
func (d *DBStore) GetWikiAutoGenStatus(ctx context.Context, agentID string) (*WikiAutoGenStatus, error) {
	var lastRun, status, lastErr string
	var pending int
	err := d.db.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT last_run_at, last_status, last_error, pending_after
		 FROM wiki_autogen_last_run WHERE agent_id = %s`, d.ph(1)),
		agentID).Scan(&lastRun, &status, &lastErr, &pending)
	if err == sql.ErrNoRows {
		return &WikiAutoGenStatus{}, nil
	}
	if err != nil {
		return nil, err
	}
	st := &WikiAutoGenStatus{LastStatus: status, LastError: lastErr, PendingAfter: pending}
	if lastRun != "" {
		if t, perr := time.Parse(time.RFC3339, lastRun); perr == nil {
			st.LastRunAt = t
		}
	}
	return st, nil
}

// SetWikiAutoGenResult UPSERTs the agent's last sweep outcome + timestamp.
func (d *DBStore) SetWikiAutoGenResult(ctx context.Context, agentID string, t time.Time, status, errMsg string, pending int) error {
	_, err := d.db.ExecContext(ctx, fmt.Sprintf(
		`INSERT INTO wiki_autogen_last_run (agent_id, last_run_at, last_status, last_error, pending_after)
		 VALUES (%s, %s, %s, %s, %s)
		 ON CONFLICT (agent_id) DO UPDATE SET
		   last_run_at = excluded.last_run_at, last_status = excluded.last_status,
		   last_error = excluded.last_error, pending_after = excluded.pending_after`,
		d.ph(1), d.ph(2), d.ph(3), d.ph(4), d.ph(5)),
		agentID, t.Format(time.RFC3339), status, errMsg, pending)
	return err
}

// CountPendingKBSources returns KB sources for the agent whose wiki_generated_at is NULL.
// includeTypes restricts the count to those content types (article/flash/todo);
// empty = all types, mirroring the wiki autogen IncludeTypes semantics.
func (d *DBStore) CountPendingKBSources(ctx context.Context, agentID string, includeTypes []string) (int, error) {
	where := fmt.Sprintf(`agent_id = %s AND wiki_generated_at IS NULL`, d.ph(1))
	args := []any{agentID}
	for _, t := range includeTypes {
		n := len(args) + 1
		where += fmt.Sprintf(` AND type = %s`, d.ph(n))
		args = append(args, t)
	}
	var n int
	err := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT COUNT(*) FROM kb_sources WHERE %s`, where),
		args...).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

func (d *DBStore) migrateIMClaims(ctx context.Context) error {
	_, err := d.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS im_claims (
		id TEXT PRIMARY KEY,
		agent_id TEXT NOT NULL,
		channel TEXT NOT NULL,
		code TEXT NOT NULL,
		intent TEXT NOT NULL,
		expires_at TIMESTAMP NOT NULL,
		used BOOLEAN NOT NULL DEFAULT FALSE,
		attempts INTEGER NOT NULL DEFAULT 0,
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`)
	return err
}

func (d *DBStore) migrateKBWiki(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS kb_sources (
			id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			title TEXT NOT NULL,
			source_type TEXT NOT NULL,
			source_ref TEXT NOT NULL,
			entry_count INTEGER NOT NULL DEFAULT 0,
			total_chars INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			wiki_generated_at TIMESTAMP,
			source_session_id TEXT NOT NULL DEFAULT '',
			source_seq_ranges TEXT NOT NULL DEFAULT '',
			wiki_dirty_at TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_sources_agent ON kb_sources (agent_id)`,
		`CREATE TABLE IF NOT EXISTS kb_entries (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			uuid TEXT,
			source_id TEXT NOT NULL,
			chunk_index INTEGER NOT NULL DEFAULT 0,
			content TEXT NOT NULL,
			agent_id TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_entries_source ON kb_entries (source_id, chunk_index)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_entries_agent ON kb_entries (agent_id)`,
		`CREATE TABLE IF NOT EXISTS wiki_pages (
			id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			page_type TEXT NOT NULL,
			slug TEXT NOT NULL,
			title TEXT NOT NULL,
			body TEXT NOT NULL,
			summary TEXT NOT NULL,
			source_ids TEXT NOT NULL,
			tags TEXT NOT NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			revision INTEGER NOT NULL DEFAULT 1,
			carded_at TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_wiki_pages_agent ON wiki_pages (agent_id)`,
		`CREATE INDEX IF NOT EXISTS idx_wiki_pages_type ON wiki_pages (agent_id, page_type)`,
		`CREATE TABLE IF NOT EXISTS wiki_links (
			src_page_id TEXT NOT NULL,
			dst_page_id TEXT NOT NULL,
			relation TEXT NOT NULL,
			weight REAL NOT NULL DEFAULT 0.5,
			PRIMARY KEY (src_page_id, dst_page_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_wiki_links_src ON wiki_links (src_page_id)`,
		`CREATE INDEX IF NOT EXISTS idx_wiki_links_dst ON wiki_links (dst_page_id)`,
		// wiki_page_embeddings stores one embedding vector per wiki page for
		// RAG-style indexExcerpt retrieval (vector-processing stage 2).
		// Separate table so wiki_pages schema/scan stays stable.
		`CREATE TABLE IF NOT EXISTS wiki_page_embeddings (
			page_id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			embedding BLOB,
			dim INTEGER NOT NULL DEFAULT 0,
			model TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_wiki_page_emb_agent ON wiki_page_embeddings (agent_id)`,
		// kb_entry_embeddings stores one embedding per raw kb_entries chunk for
		// vector recall in SearchRawKB (the LLM's second-pass raw-chunk lookup).
		`CREATE TABLE IF NOT EXISTS kb_entry_embeddings (
			entry_id INTEGER PRIMARY KEY,
			agent_id TEXT NOT NULL,
			embedding BLOB,
			dim INTEGER NOT NULL DEFAULT 0,
			model TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_entry_emb_agent ON kb_entry_embeddings (agent_id)`,
		// kb_bookmarks stores saved web links (URL + optional title/summary +
		// fetched body text so the bookmark survives link rot). Independent of
		// kb_sources because a bookmark's payload is the URL itself — an
		// external pointer that can later be promoted into a full article.
		`CREATE TABLE IF NOT EXISTS kb_bookmarks (
			id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			url TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL DEFAULT '',
			content_fetched_at TEXT NOT NULL DEFAULT '',
			source TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			promoted_to_article_id TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_bookmarks_agent ON kb_bookmarks (agent_id)`,
		// kb_bookmark_embeddings stores one embedding per bookmark, computed
		// from title+summary (short metadata, NOT the fetched body) so the
		// bookmark is discoverable by vector recall.
		`CREATE TABLE IF NOT EXISTS kb_bookmark_embeddings (
			bookmark_id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			embedding BLOB,
			dim INTEGER NOT NULL DEFAULT 0,
			model TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_bookmark_emb_agent ON kb_bookmark_embeddings (agent_id)`,
		// kb_notes stores personal notes: a markdown body plus an optional
		// whiteboard canvas. Independent of kb_sources — notes are editor
		// documents, not chunked recall corpus (no vectorization in v1).
		// whiteboard holds the Excalidraw elements JSON ('' = no board).
		`CREATE TABLE IF NOT EXISTS kb_notes (
			id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			content_md TEXT NOT NULL DEFAULT '',
			whiteboard TEXT NOT NULL DEFAULT '',
			sort_order REAL NOT NULL DEFAULT 0,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_notes_agent ON kb_notes (agent_id)`,
		// kb_note_attachments tracks uploaded files (images/documents) bound
		// to a note. Bytes live in the agent workspace under
		// notes/<note_id>/<file>; file_path stores that workspace-relative
		// path so the standard /api/agents/{id}/files/... channel serves
		// them (preview + download) with no new file plumbing.
		`CREATE TABLE IF NOT EXISTS kb_note_attachments (
			id TEXT PRIMARY KEY,
			note_id TEXT NOT NULL,
			agent_id TEXT NOT NULL,
			file_name TEXT NOT NULL,
			file_path TEXT NOT NULL,
			mime TEXT NOT NULL DEFAULT '',
			size INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_note_att_agent ON kb_note_attachments (agent_id)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_note_att_note ON kb_note_attachments (note_id)`,
	}
	for _, s := range stmts {
		if _, err := d.db.ExecContext(ctx, d.adaptDDL(s)); err != nil {
			return fmt.Errorf("kb/wiki migration: %w", err)
		}
	}
	// kb_sources content-type columns: type (article/flash/todo), todo status +
	// start/end times, and reminded_at (due-push dedup). Added idempotently so
	// older DBs get the columns without recreating the table; fresh DBs already
	// have them via the ALTER too (CREATE TABLE IF NOT EXISTS skips on existing).
	for _, c := range []struct{ name, decl string }{
		{"type", "TEXT NOT NULL DEFAULT 'article'"},
		{"status", "TEXT NOT NULL DEFAULT ''"},
		{"start_at", "TEXT NOT NULL DEFAULT ''"},
		{"end_at", "TEXT NOT NULL DEFAULT ''"},
		{"reminded_at", "TEXT NOT NULL DEFAULT ''"},
		{"source_session_id", "TEXT NOT NULL DEFAULT ''"},
		{"source_seq_ranges", "TEXT NOT NULL DEFAULT ''"},
		{"wiki_dirty_at", "TIMESTAMP"},
	} {
		has, err := d.tableHasColumn(ctx, "kb_sources", c.name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := d.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE kb_sources ADD COLUMN %s %s`, c.name, c.decl)); err != nil {
			return err
		}
	}
	// source_session_id index runs AFTER the ALTER loop so old DBs that just
	// had the column added succeed; fresh DBs already have it from CREATE.
	if _, err := d.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_kb_sources_session ON kb_sources (agent_id, source_session_id)`); err != nil {
		return err
	}
	return nil
}

// migrateKBNotesSortOrder adds kb_notes.sort_order (manual list ordering
// from the notes sidebar drag). Idempotent via tableHasColumn — same
// pattern as the kb_sources column loop above; fresh DBs already have the
// column from migrationSQL.
func (d *DBStore) migrateKBNotesSortOrder(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "kb_notes", "sort_order")
	if err != nil || has {
		return err
	}
	_, err = d.db.ExecContext(ctx, `ALTER TABLE kb_notes ADD COLUMN sort_order REAL NOT NULL DEFAULT 0`)
	return err
}

// migrateKBEntryOffsets adds kb_entries.start_offset/end_offset — the
// chunk's char span in the (governed) source text, written by IngestText
// and -1 on legacy rows / non-article ingest paths. Foundation for
// evidence anchoring (wiki facts quoting their source span) without a
// world re-ingest. Idempotent via tableHasColumn.
func (d *DBStore) migrateKBEntryOffsets(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "kb_entries", "start_offset")
	if err != nil || has {
		return err
	}
	if _, err := d.db.ExecContext(ctx, `ALTER TABLE kb_entries ADD COLUMN start_offset INTEGER NOT NULL DEFAULT -1`); err != nil {
		return err
	}
	_, err = d.db.ExecContext(ctx, `ALTER TABLE kb_entries ADD COLUMN end_offset INTEGER NOT NULL DEFAULT -1`)
	return err
}

// migrateKBSourcesPipeline adds kb_sources.orig_content + pipeline_hash.
// orig_content retains the pre-governance text so a future governance or
// chunker change can re-derive chunks (RewashSources) instead of being
// stuck with whatever the ingest-time rules produced; legacy sources keep
// the empty default and are skipped by rewash. pipeline_hash is
// kb.PipelineHash() at ingest time; a mismatch marks the source stale.
// Idempotent via tableHasColumn.
func (d *DBStore) migrateKBSourcesPipeline(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "kb_sources", "orig_content")
	if err != nil || has {
		return err
	}
	if _, err := d.db.ExecContext(ctx, `ALTER TABLE kb_sources ADD COLUMN orig_content TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	_, err = d.db.ExecContext(ctx, `ALTER TABLE kb_sources ADD COLUMN pipeline_hash TEXT NOT NULL DEFAULT ''`)
	return err
}

// migrateArticleInsights creates kb_article_insights, the 1:1 deep-reading
// table for article sources (summary / quotes / actions / sprouts stored as
// independent JSON blobs). Idempotent — CREATE IF NOT EXISTS on every boot.
func (d *DBStore) migrateArticleInsights(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS kb_article_insights (
			source_id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			summary TEXT NOT NULL DEFAULT '{}',
			quotes TEXT NOT NULL DEFAULT '[]',
			actions TEXT NOT NULL DEFAULT '[]',
			sprouts TEXT NOT NULL DEFAULT '{}',
			generated_at TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_article_insights_agent ON kb_article_insights (agent_id)`,
		// kb_pending_entries holds article writes blocked at the mid dedup
		// tier pending user confirmation (merge / create-new / skip). Swept
		// by expires_at; resolved rows are deleted on confirm.
		`CREATE TABLE IF NOT EXISTS kb_pending_entries (
			id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			kb_type TEXT NOT NULL DEFAULT 'article',
			title TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL,
			source_type TEXT NOT NULL DEFAULT '',
			source_ref TEXT NOT NULL DEFAULT '',
			source_session_id TEXT NOT NULL DEFAULT '',
			source_seq_ranges TEXT NOT NULL DEFAULT '',
			candidate_source_id TEXT NOT NULL DEFAULT '',
			candidate_title TEXT NOT NULL DEFAULT '',
			similarity REAL NOT NULL DEFAULT 0,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			expires_at TIMESTAMP NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_pending_agent ON kb_pending_entries (agent_id)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_pending_expires ON kb_pending_entries (expires_at)`,
	}
	for _, stmt := range stmts {
		if _, err := d.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migrateSessionsAddChatterUserID retrofits a chatter_user_id column
// onto sessions / session_messages / session_events. user_id continues
// to mean "UserSpace owner" (channel owner) so admin views that list
// "all sessions on my bots" keep working unchanged; chatter_user_id
// holds the actual conversation participant, which differs from
// user_id whenever an IM channel routes per-sender app_users into a
// single channel-owner UserSpace.
//
// Empty default + partial indexes preserve existing query plans for
// rows written before this column existed. Readers that want the
// chatter should COALESCE(NULLIF(chatter_user_id,”), user_id) — the
// fallback is exactly right for the web channel (user_id was already
// the chatter there) and matches the pre-fix behavior on IM (where
// every chatter was mis-attributed to the channel owner anyway).
// migrateSessionsAddChatterUserID is a no-op post single-user flatten:
// chatter_user_id has been dropped from sessions (1.3a) and is dropped
// from session_messages / session_events by the 2.4 migration. Retiring
// the historical ADD + partial indexes here stops them re-adding a column
// the drop migration removes on every boot.
func (d *DBStore) migrateSessionsAddChatterUserID(ctx context.Context) error {
	return nil
}

// migrateSessionMessagesEventsDropChatter drops chatter_user_id from
// session_messages + session_events (the index that referenced it goes
// first). Idempotent. conversation_summaries.chatter_user_id is NOT
// dropped here — it's still the recall key until phase 3.2 retires
// per-chatter recall.
func (d *DBStore) migrateSessionMessagesEventsDropChatter(ctx context.Context) error {
	for _, table := range []string{"session_messages", "session_events"} {
		has, err := d.tableHasColumn(ctx, table, "chatter_user_id")
		if err != nil {
			return err
		}
		if !has {
			continue
		}
		if _, err := d.db.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS idx_%s_by_chatter`, table)); err != nil {
			return fmt.Errorf("drop idx_%s_by_chatter: %w", table, err)
		}
		if _, err := d.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s DROP COLUMN chatter_user_id`, table)); err != nil {
			return fmt.Errorf("drop %s.chatter_user_id: %w\nSQL: ALTER TABLE %s DROP COLUMN chatter_user_id", table, err, table)
		}
	}
	return nil
}

// migrateConversationSummariesDropChatter drops
// conversation_summaries.chatter_user_id, retiring the last per-chatter
// recall dimension (phase 3.2 — single-user flatten). Recall now keys on
// (agent_id, session_key, seq_start, seq_end).
//
// Prerequisite dance on legacy installs: the unique index +
// idx_conv_summ_chatter both reference chatter_user_id, and SQLite
// refuses DROP COLUMN while an index depends on it, so both indexes go
// first. Rows that collided only by chatter_user_id are deduped to the
// newest id before the narrower unique index is recreated. Idempotent.
func (d *DBStore) migrateConversationSummariesDropChatter(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "conversation_summaries", "chatter_user_id")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	// Drop indexes that reference chatter_user_id — SQLite refuses
	// DROP COLUMN while an index depends on it. The unique index is
	// recreated on the narrower key after the column is gone.
	for _, stmt := range []string{
		`DROP INDEX IF EXISTS idx_conv_summ_chatter`,
		`DROP INDEX IF EXISTS idx_conv_summ_unique`,
	} {
		if _, err := d.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("drop conv_summ index: %w (stmt=%q)", err, stmt)
		}
	}
	// Collapse rows that now collide on the narrower key (rows that
	// differed only by chatter_user_id) so the recreated unique index
	// doesn't trip. Keep the newest id per group.
	if _, err := d.db.ExecContext(ctx, `DELETE FROM conversation_summaries WHERE id NOT IN (
		SELECT MAX(id) FROM conversation_summaries
		GROUP BY agent_id, session_key, seq_start, seq_end)`); err != nil {
		return fmt.Errorf("dedupe summaries on new key: %w", err)
	}
	if d.dialect == "postgres" {
		if _, err := d.db.ExecContext(ctx, `ALTER TABLE conversation_summaries DROP COLUMN IF EXISTS chatter_user_id`); err != nil {
			return fmt.Errorf("postgres drop conversation_summaries.chatter_user_id: %w", err)
		}
	} else {
		if _, err := d.db.ExecContext(ctx, `ALTER TABLE conversation_summaries DROP COLUMN chatter_user_id`); err != nil {
			return fmt.Errorf("drop conversation_summaries.chatter_user_id: %w\nSQL: ALTER TABLE conversation_summaries DROP COLUMN chatter_user_id", err)
		}
	}
	// Recreate the upsert unique index on the narrower key. IF NOT EXISTS
	// so a partial run that already created it doesn't trip; the legacy
	// index on chatter_user_id was dropped above.
	if _, err := d.db.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_conv_summ_unique
		ON conversation_summaries(agent_id, session_key, seq_start, seq_end)`); err != nil {
		return fmt.Errorf("recreate idx_conv_summ_unique: %w", err)
	}
	return nil
}

// migrateAgentGoalsAddRouting retrofits channel/account_id/chat_id/
// project_id onto legacy agent_goals tables. All four default to ”
// — pre-existing rows had no continuation infrastructure attached
// anyway, so the empty value just means "no routing recorded; can't
// auto-continue this goal" and TryFireContinuation bails safely.
// Idempotent.
func (d *DBStore) migrateAgentGoalsAddRouting(ctx context.Context) error {
	for _, col := range []string{"channel", "account_id", "chat_id", "project_id"} {
		has, err := d.tableHasColumn(ctx, "agent_goals", col)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := d.db.ExecContext(ctx,
			fmt.Sprintf(`ALTER TABLE agent_goals ADD COLUMN %s TEXT NOT NULL DEFAULT ''`, col)); err != nil {
			return fmt.Errorf("add column %s: %w", col, err)
		}
	}
	return nil
}

// migrateSessionMessagesAddOrigin retrofits the origin column onto
// legacy session_messages tables. Empty default = pre-existing user /
// assistant messages keep working unchanged. Non-empty marks runtime-
// injected rows (currently only "goal_context") so the WebChatHistory
// reader can skip them. Idempotent.
func (d *DBStore) migrateSessionMessagesAddOrigin(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "session_messages", "origin")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx,
		`ALTER TABLE session_messages ADD COLUMN origin TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add column: %w", err)
	}
	return nil
}

// migrateLLMCallDiagAddCache retrofits the prompt-cache token columns onto
// legacy llm_call_diag tables (C6 observability, 拍板 2026-12-31): the
// cache-hit ratio cache_read/used and the per-call cache write volume are
// the metrics the cache-rescue work is judged by. Defaults 0 backfill
// pre-feature rows. Idempotent.
func (d *DBStore) migrateLLMCallDiagAddCache(ctx context.Context) error {
	for _, col := range []string{"cache_read_tokens", "cache_creation_tokens"} {
		has, err := d.tableHasColumn(ctx, "llm_call_diag", col)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := d.db.ExecContext(ctx,
			fmt.Sprintf(`ALTER TABLE llm_call_diag ADD COLUMN %s BIGINT NOT NULL DEFAULT 0`, col)); err != nil {
			return fmt.Errorf("add column %s: %w", col, err)
		}
	}
	return nil
}

// migrateSessionMessagesLLMVisible retrofits the llm_visible column onto
// pre-feature installs. Default 1 backfills every existing archive row as
// LLM/summary-visible, so nothing already stored silently drops out of
// context after the upgrade.
func (d *DBStore) migrateSessionMessagesLLMVisible(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "session_messages", "llm_visible")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx,
		`ALTER TABLE session_messages ADD COLUMN llm_visible BOOLEAN NOT NULL DEFAULT 1`); err != nil {
		return fmt.Errorf("add llm_visible: %w", err)
	}
	return nil
}

// migrateSessionMessagesRewound retrofits the rewound tombstone column
// onto pre-feature installs. Default FALSE backfills every existing
// archive row as live. A rewind flips rows to TRUE instead of deleting
// them, so the per-session seq counter (COALESCE(MAX(seq))+1) never
// reuses a number — diary #seq-N deep links and fork prefixes stay
// pinned to the same rows. Must run AFTER migrateSessionMessagesDropUserID
// (that rebuild drops unknown columns).
func (d *DBStore) migrateSessionMessagesRewound(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "session_messages", "rewound")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx,
		`ALTER TABLE session_messages ADD COLUMN rewound BOOLEAN NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("add rewound: %w", err)
	}
	return nil
}

// migrateRegexHooksFeedToLLM retrofits the feed_to_llm column onto
// pre-feature installs. Default FALSE backfills existing hooks as "don't
// feed the LLM" — matching this feature's default, so legacy regex-hook
// turns stop polluting context going forward.
func (d *DBStore) migrateRegexHooksFeedToLLM(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "agent_regex_hooks", "feed_to_llm")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx,
		`ALTER TABLE agent_regex_hooks ADD COLUMN feed_to_llm BOOLEAN NOT NULL DEFAULT FALSE`); err != nil {
		return fmt.Errorf("add feed_to_llm: %w", err)
	}
	return nil
}

// migrateSessionMessagesAddProviderModel adds provider and model columns
// to session_messages and session_events so each row records which LLM
// produced it. Empty default preserves existing rows. Idempotent.
func (d *DBStore) migrateSessionMessagesAddProviderModel(ctx context.Context) error {
	for _, tbl := range []string{"session_messages", "session_events"} {
		for _, col := range []string{"provider", "model"} {
			has, err := d.tableHasColumn(ctx, tbl, col)
			if err != nil {
				return err
			}
			if has {
				continue
			}
			if _, err := d.db.ExecContext(ctx,
				fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s TEXT NOT NULL DEFAULT ''`, tbl, col)); err != nil {
				return fmt.Errorf("add %s.%s: %w", tbl, col, err)
			}
		}
	}
	return nil
}

// migrateTokenUsageAddProvider retrofits a `provider` column onto an
// older token_usage_daily that was created before per-provider
// breakdown shipped. Pre-release schemas only had (day, user, agent,
// session, model) in the PK, which made GROUP BY provider impossible
// (and let same-name models from different providers collide). Since
// the table only holds accrued counters that the dashboard re-reads
// every refresh, dropping it on the rare upgrade path is cheaper than
// rebuilding the PK with a SQLite "create new + copy + swap" dance.
// Idempotent: returns early if the column already exists, no-op if
// the table itself doesn't exist yet (fresh installs run the new
// CREATE TABLE in migrationSQL).
func (d *DBStore) migrateTokenUsageAddProvider(ctx context.Context) error {
	exists, err := d.tableExists(ctx, "token_usage_daily")
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	has, err := d.tableHasColumn(ctx, "token_usage_daily", "provider")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx, `DROP TABLE token_usage_daily`); err != nil {
		return fmt.Errorf("drop old token_usage_daily: %w", err)
	}
	// migrationSQL's CREATE TABLE IF NOT EXISTS will recreate it with
	// the new schema on the next pass. We rely on the fact that this
	// migration step runs AFTER migrationSQL in the same Migrate()
	// call ordering — so the table comes back with the right shape
	// before any agent traffic hits it.
	if _, err := d.db.ExecContext(ctx, `CREATE TABLE token_usage_daily (
		day DATE NOT NULL,
		user_id TEXT NOT NULL DEFAULT '',
		agent_id TEXT NOT NULL DEFAULT '',
		session_key TEXT NOT NULL DEFAULT '',
		provider TEXT NOT NULL DEFAULT '',
		model TEXT NOT NULL DEFAULT '',
		input_tokens BIGINT NOT NULL DEFAULT 0,
		output_tokens BIGINT NOT NULL DEFAULT 0,
		cache_read_tokens BIGINT NOT NULL DEFAULT 0,
		cache_create_tokens BIGINT NOT NULL DEFAULT 0,
		request_count BIGINT NOT NULL DEFAULT 0,
		PRIMARY KEY (day, user_id, agent_id, session_key, provider, model)
	)`); err != nil {
		return fmt.Errorf("recreate token_usage_daily: %w", err)
	}
	if _, err := d.db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_token_usage_agent ON token_usage_daily (agent_id, day)`); err != nil {
		return err
	}
	if _, err := d.db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_token_usage_user ON token_usage_daily (user_id, day)`); err != nil {
		return err
	}
	return nil
}

// migrateTokenUsageAddChannelChatter adds the channel column to
// token_usage_daily and token_usage_log so usage records capture which
// channel the conversation came from. chatter_user_id was retired in
// phase 2.1 (single-user flatten); migrateTokenUsageDropChatter removes
// it from legacy installs.
func (d *DBStore) migrateTokenUsageAddChannelChatter(ctx context.Context) error {
	for _, table := range []string{"token_usage_daily", "token_usage_log"} {
		exists, err := d.tableExists(ctx, table)
		if err != nil || !exists {
			continue
		}
		for _, col := range []string{"channel"} {
			has, err := d.tableHasColumn(ctx, table, col)
			if err != nil || has {
				continue
			}
			stmt := fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s TEXT NOT NULL DEFAULT ''`, table, col)
			if _, err := d.db.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("add %s.%s: %w", table, col, err)
			}
		}
	}
	return nil
}

// migrateTokenUsageDropChatter drops chatter_user_id from
// token_usage_daily + token_usage_log (phase 2.1 single-user flatten
// retired per-chatter usage tracking). Idempotent.
func (d *DBStore) migrateTokenUsageDropChatter(ctx context.Context) error {
	for _, table := range []string{"token_usage_daily", "token_usage_log"} {
		has, err := d.tableHasColumn(ctx, table, "chatter_user_id")
		if err != nil {
			return err
		}
		if !has {
			continue
		}
		if _, err := d.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s DROP COLUMN chatter_user_id`, table)); err != nil {
			return fmt.Errorf("drop %s.chatter_user_id: %w", table, err)
		}
	}
	return nil
}

// migrateUsersAddOwnerUserID adds the owner_user_id column and
// backfills it from the existing apikey_id data. Also fixes role
// (chatter vs app_user) and normalizes username/email for non-human
// users. Idempotent.
func (d *DBStore) migrateUsersAddOwnerUserID(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "users", "owner_user_id")
	if err != nil {
		return err
	}
	if !has {
		if _, err := d.db.ExecContext(ctx,
			`ALTER TABLE users ADD COLUMN owner_user_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add column: %w", err)
		}
	}
	// Backfill owner_user_id from apikey_id for rows that haven't been
	// migrated yet (owner_user_id still empty, but apikey_id is set).

	// 1. Rows with apikey_id = "owner:u_xxx" → chatter
	if _, err := d.db.ExecContext(ctx, `
		UPDATE users SET
			role = 'channel_user',
			owner_user_id = REPLACE(apikey_id, 'owner:', '')
		WHERE apikey_id LIKE 'owner:%' AND owner_user_id = ''`); err != nil {
		return fmt.Errorf("backfill chatters (owner: prefix): %w", err)
	}
	// 2. Rows with IM-channel external_id but apikey_id is a user_id
	//    (legacy platform-scoped namespace) → chatter
	for _, ch := range []string{"wechat", "telegram", "discord", "line", "feishu", "slack"} {
		if _, err := d.db.ExecContext(ctx, fmt.Sprintf(`
			UPDATE users SET
				role = 'channel_user',
				owner_user_id = apikey_id
			WHERE external_id LIKE '%s:%%' AND owner_user_id = '' AND apikey_id != ''
				AND apikey_id NOT LIKE 'owner:%%'`, ch)); err != nil {
			return fmt.Errorf("backfill chatters (%s): %w", ch, err)
		}
	}
	// 3. Remaining app_user rows with apikey_id = "k_xxx" or "ak_xxx" →
	//    look up the apikey's owner
	if _, err := d.db.ExecContext(ctx, `
		UPDATE users SET
			owner_user_id = (SELECT a.user_id FROM apikeys a WHERE a.id = users.apikey_id)
		WHERE role IN ('app_user', 'user') AND owner_user_id = ''
			AND apikey_id != '' AND (apikey_id LIKE 'k_%' OR apikey_id LIKE 'ak_%')
			AND EXISTS (SELECT 1 FROM apikeys a WHERE a.id = users.apikey_id)`); err != nil {
		return fmt.Errorf("backfill app_users (apikey lookup): %w", err)
	}
	// 4. Remaining app_user rows with apikey_id = a user_id (not owner:
	//    prefix, not k_/ak_ prefix) → apikey_id IS the owner
	if _, err := d.db.ExecContext(ctx, `
		UPDATE users SET
			role = CASE
				WHEN role = 'user' AND apikey_id != '' AND external_id != '' THEN 'app_user'
				ELSE role
			END,
			owner_user_id = apikey_id
		WHERE owner_user_id = '' AND apikey_id != ''
			AND apikey_id NOT LIKE 'owner:%'
			AND apikey_id NOT LIKE 'k_%' AND apikey_id NOT LIKE 'ak_%'`); err != nil {
		return fmt.Errorf("backfill app_users (user_id namespace): %w", err)
	}
	// 5. Rename legacy role='chatter' → 'channel_user' (from an earlier
	//    migration draft that shipped briefly).
	if _, err := d.db.ExecContext(ctx, `
		UPDATE users SET role = 'channel_user' WHERE role = 'chatter'`); err != nil {
		return fmt.Errorf("rename chatter→channel_user: %w", err)
	}
	// 6. Clean up apikey_id: channel_user rows should have empty
	//    apikey_id (they weren't created via API key). app_user rows
	//    with a user_id in apikey_id (legacy namespace) get cleared too
	//    since owner_user_id now holds that relationship. Only keep
	//    actual API key IDs (k_xxx / ak_xxx).
	if _, err := d.db.ExecContext(ctx, `
		UPDATE users SET apikey_id = ''
		WHERE owner_user_id != '' AND apikey_id != ''
			AND apikey_id NOT LIKE 'k_%' AND apikey_id NOT LIKE 'ak_%'`); err != nil {
		return fmt.Errorf("clean apikey_id: %w", err)
	}
	// 7. Normalize username/email for app_user and channel_user rows.
	if _, err := d.db.ExecContext(ctx, `
		UPDATE users SET
			username = id,
			email = id || '@' || role
		WHERE role IN ('app_user', 'channel_user')
			AND username LIKE 'ext:%'`); err != nil {
		return fmt.Errorf("normalize username/email: %w", err)
	}
	// Create index for the new lookup pattern.
	if _, err := d.db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_users_owner_external ON users (owner_user_id, external_id)`); err != nil {
		return fmt.Errorf("create index: %w", err)
	}
	return nil
}

// migrateSessionsAddProjectID adds the project_id column to legacy
// sessions tables. Empty default = "loose chat" (the existing behavior),
// non-empty = belongs to that project. Idempotent: returns early if
// the column already exists.
func (d *DBStore) migrateSessionsAddProjectID(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "sessions", "project_id")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx,
		`ALTER TABLE sessions ADD COLUMN project_id TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add column: %w", err)
	}
	return nil
}

// migrateConfigsAddScopeColumn retrofits the denormalized scope label
// column. Pre-feature configs rows have the (user_id, agent_id) pair
// but no scope hint — this adds the column and backfills it once. New
// rows are written by SaveConfig, which is the only place that can
// emit a scope value.
//
// Idempotent: returns early if the column already exists.
func (d *DBStore) migrateConfigsAddScopeColumn(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "configs", "scope")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx,
		`ALTER TABLE configs ADD COLUMN scope TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add column: %w", err)
	}
	// Backfill in one UPDATE — same CASE expression that
	// computeConfigScope encodes in Go. Both dialects support the
	// CASE WHEN form unchanged.
	if _, err := d.db.ExecContext(ctx, `UPDATE configs SET scope = CASE
		WHEN user_id != '' AND agent_id != '' THEN 'user-agent'
		WHEN user_id != ''                     THEN 'user'
		WHEN agent_id != ''                    THEN 'agent'
		ELSE 'system'
	END WHERE scope = ''`); err != nil {
		return fmt.Errorf("backfill scope: %w", err)
	}
	return nil
}

// migrateConfigsMergeScopeID adds a scope_id column that collapses
// (user_id, agent_id) into a single lookup key: whichever is non-empty
// wins (they're mutually exclusive for provider/setting rows — the only
// kinds that remain in configs now that channels have their own table).
// System rows get scope_id=”.
//
// Idempotent: skips the ALTER if the column already exists and only
// backfills rows where scope_id is still empty.
func (d *DBStore) migrateConfigsMergeScopeID(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "configs", "scope_id")
	if err != nil {
		return err
	}
	if !has {
		if _, err := d.db.ExecContext(ctx,
			`ALTER TABLE configs ADD COLUMN scope_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add scope_id column: %w", err)
		}
	}
	// Backfill: scope_id = user_id when user_id != '', else agent_id.
	// Only touch rows where scope_id is still empty to stay idempotent.
	// Skip if user_id column no longer exists (post-drop migration).
	hasUserID, err := d.tableHasColumn(ctx, "configs", "user_id")
	if err != nil {
		return err
	}
	if !hasUserID {
		// Legacy columns already dropped — backfill not needed, but
		// ensure the index exists (migrateConfigsDropLegacyColumns
		// normally handles it, but be defensive).
		if _, err := d.db.ExecContext(ctx,
			`CREATE INDEX IF NOT EXISTS idx_configs_scope ON configs (kind, scope_id)`); err != nil {
			return fmt.Errorf("create idx_configs_scope: %w", err)
		}
		return nil
	}
	if _, err := d.db.ExecContext(ctx, `UPDATE configs SET scope_id = CASE
		WHEN user_id != '' THEN user_id
		WHEN agent_id != '' THEN agent_id
		ELSE ''
	END WHERE scope_id = ''`); err != nil {
		return fmt.Errorf("backfill scope_id: %w", err)
	}
	// Assert the index now that scope_id is guaranteed to exist.
	// IF NOT EXISTS keeps it idempotent for fresh installs and re-runs.
	if _, err := d.db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_configs_scope ON configs (kind, scope_id)`); err != nil {
		return fmt.Errorf("create idx_configs_scope: %w", err)
	}
	return nil
}

// migrateRenameChatEventsToSessionEvents renames the streaming-event
// deltas table from `chat_events` to `session_events` so it shares the
// session_* prefix with `sessions` / `session_messages`. The "chat"
// label was misleading — the table also stores events for wechat /
// telegram / line / web sessions, not just web "chats".
//
// Idempotent: if the new name already exists OR the old name doesn't,
// the function is a no-op. On rename, the lookup index moves too.
func (d *DBStore) migrateRenameChatEventsToSessionEvents(ctx context.Context) error {
	hasNew, err := d.tableExists(ctx, "session_events")
	if err != nil {
		return err
	}
	if hasNew {
		return nil
	}
	hasOld, err := d.tableExists(ctx, "chat_events")
	if err != nil {
		return err
	}
	if !hasOld {
		// Defensive — fresh installs never have chat_events because
		// migrationSQL writes session_events directly. Older installs
		// that already ran this migration land on hasNew=true above.
		return nil
	}
	if _, err := d.db.ExecContext(ctx, `ALTER TABLE chat_events RENAME TO session_events`); err != nil {
		return fmt.Errorf("rename table: %w", err)
	}
	if d.dialect == "postgres" {
		_, _ = d.db.ExecContext(ctx,
			`ALTER INDEX IF EXISTS idx_chat_events_lookup RENAME TO idx_session_events_lookup`)
	} else {
		// SQLite has no ALTER INDEX RENAME on older versions; drop
		// and recreate with the new name. The DROP is best-effort —
		// it may already have been gone.
		_, _ = d.db.ExecContext(ctx, `DROP INDEX IF EXISTS idx_chat_events_lookup`)
	}
	if _, err := d.db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_session_events_lookup ON session_events (user_id, agent_id, session_key, seq)`); err != nil {
		return fmt.Errorf("recreate index: %w", err)
	}
	return nil
}

// tableExists is a small helper used by table-rename migrations.
// SQLite reads sqlite_master; Postgres uses to_regclass.
func (d *DBStore) tableExists(ctx context.Context, table string) (bool, error) {
	if d.dialect == "postgres" {
		var name *string
		err := d.db.QueryRowContext(ctx, `SELECT to_regclass($1)::text`, table).Scan(&name)
		if err != nil {
			return false, err
		}
		return name != nil, nil
	}
	var name string
	err := d.db.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return name != "", nil
}

// migrateConfigsScopeToUserAgent rewrites the configs table from the
// historical (scope, scope_id) polymorphic pair into explicit
// (user_id, agent_id) columns.
//
// Backfill rules:
//
//	scope='system'           → user_id='',           agent_id=''
//	scope='user',  scope_id=X→ user_id=X,            agent_id=''
//	scope='agent', scope_id=Y→
//	  - kind='channel' or 'setting'/name='bindings':
//	      user_id = agents.user_id (the owner; channel routes to them
//	                anyway), agent_id = Y. This finally records WHO
//	                bound the channel inside the row itself.
//	  - other kinds (provider / setting):
//	      user_id = '',          agent_id = Y
//
// The kind='setting'/name='bindings' rows are migration-deleted at the
// end — channel rows now carry their agent_id directly, so the
// indirection layer is gone.
func (d *DBStore) migrateConfigsScopeToUserAgent(ctx context.Context) error {
	hasUserID, err := d.tableHasColumn(ctx, "configs", "user_id")
	if err != nil {
		return err
	}
	if !hasUserID {
		// If credential_key is also missing, the table has already been
		// through the full lifecycle (scope→user_id→drop), so there's
		// nothing to do.
		hasCredKey, err := d.tableHasColumn(ctx, "configs", "credential_key")
		if err != nil {
			return err
		}
		if !hasCredKey {
			return nil
		}
		// Probe `scope_id` rather than `scope`: the post-refactor
		// schema reintroduces `scope` as a denormalized label, so its
		// presence no longer means "this is the legacy shape".
		hasScopeID, err := d.tableHasColumn(ctx, "configs", "scope_id")
		if err != nil {
			return err
		}
		if hasScopeID {
			if d.dialect == "postgres" {
				if err := d.migrateConfigsScopeToUserAgentPostgres(ctx); err != nil {
					return err
				}
			} else {
				if err := d.migrateConfigsScopeToUserAgentSQLite(ctx); err != nil {
					return err
				}
			}
		}
	}
	// Assert the lookup index only if user_id still exists (pre-drop
	// state). After migrateConfigsDropLegacyColumns runs, the column is
	// gone and the index would fail. The drop migration creates its own
	// idx_configs_scope index as a replacement.
	if hasUserID {
		if _, err := d.db.ExecContext(ctx,
			`CREATE INDEX IF NOT EXISTS idx_configs_lookup ON configs (kind, user_id, agent_id)`); err != nil {
			return fmt.Errorf("create configs index: %w", err)
		}
	}
	return nil
}

func (d *DBStore) migrateConfigsScopeToUserAgentPostgres(ctx context.Context) error {
	// Postgres can ALTER directly: add columns, backfill, drop index +
	// unique, drop scope columns, recreate index + unique.
	stmts := []string{
		`ALTER TABLE configs ADD COLUMN IF NOT EXISTS user_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE configs ADD COLUMN IF NOT EXISTS agent_id TEXT NOT NULL DEFAULT ''`,
		// scope=user: user_id = scope_id
		`UPDATE configs SET user_id = scope_id WHERE scope = 'user' AND user_id = ''`,
		// scope=agent + (channel or bindings): user_id = agents.user_id, agent_id = scope_id
		`UPDATE configs c SET user_id = a.user_id, agent_id = c.scope_id
		   FROM agents a
		   WHERE c.scope = 'agent' AND c.user_id = '' AND c.agent_id = ''
		     AND a.id = c.scope_id
		     AND (c.kind = 'channel' OR (c.kind = 'setting' AND c.name = 'bindings'))`,
		// scope=agent + other kinds: only set agent_id
		`UPDATE configs SET agent_id = scope_id
		   WHERE scope = 'agent' AND agent_id = ''`,
		// Drop kind=setting/name=bindings rows — bindings are now
		// implicit in channel rows' agent_id.
		`DELETE FROM configs WHERE kind = 'setting' AND name = 'bindings'`,
		`DROP INDEX IF EXISTS idx_configs_lookup`,
		`ALTER TABLE configs DROP CONSTRAINT IF EXISTS configs_kind_scope_scope_id_name_key`,
		`ALTER TABLE configs DROP COLUMN IF EXISTS scope`,
		`ALTER TABLE configs DROP COLUMN IF EXISTS scope_id`,
		`ALTER TABLE configs ADD CONSTRAINT configs_kind_user_agent_name_key UNIQUE (kind, user_id, agent_id, name)`,
		`CREATE INDEX IF NOT EXISTS idx_configs_lookup ON configs (kind, user_id, agent_id)`,
	}
	for _, s := range stmts {
		if _, err := d.db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("postgres migrate configs: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func (d *DBStore) migrateConfigsScopeToUserAgentSQLite(ctx context.Context) error {
	// SQLite can't drop / change columns in place reliably across all
	// versions in our supported range, so we copy-rename the table.
	stmts := []string{
		`CREATE TABLE configs_new (
			id TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			user_id TEXT NOT NULL DEFAULT '',
			agent_id TEXT NOT NULL DEFAULT '',
			name TEXT NOT NULL,
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			credential_key TEXT NOT NULL DEFAULT '',
			data TEXT NOT NULL DEFAULT '{}',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE (kind, user_id, agent_id, name)
		)`,
		// scope=system: both ids empty
		// scope=user:   user_id = scope_id, agent_id = ''
		// scope=agent + (channel | setting/name=bindings):
		//               user_id = agents.user_id, agent_id = scope_id
		// scope=agent + other:
		//               user_id = '', agent_id = scope_id
		// Skip kind='setting' AND name='bindings' rows — channel rows
		// now carry agent_id directly so this indirection table is
		// redundant.
		`INSERT INTO configs_new (id, kind, user_id, agent_id, name, enabled, credential_key, data, created_at, updated_at)
		   SELECT
		     c.id,
		     c.kind,
		     CASE
		       WHEN c.scope = 'user' THEN c.scope_id
		       WHEN c.scope = 'agent' AND (c.kind = 'channel' OR (c.kind = 'setting' AND c.name = 'bindings'))
		         THEN COALESCE((SELECT a.user_id FROM agents a WHERE a.id = c.scope_id), '')
		       ELSE ''
		     END AS user_id,
		     CASE
		       WHEN c.scope = 'agent' THEN c.scope_id
		       ELSE ''
		     END AS agent_id,
		     c.name, c.enabled, c.credential_key, c.data, c.created_at, c.updated_at
		   FROM configs c
		   WHERE NOT (c.kind = 'setting' AND c.name = 'bindings')`,
		`DROP TABLE configs`,
		`ALTER TABLE configs_new RENAME TO configs`,
		`DROP INDEX IF EXISTS idx_configs_lookup`,
		`CREATE INDEX IF NOT EXISTS idx_configs_lookup ON configs (kind, user_id, agent_id)`,
		`CREATE INDEX IF NOT EXISTS idx_configs_credential ON configs (kind, credential_key)`,
	}
	for _, s := range stmts {
		if _, err := d.db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("sqlite migrate configs: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateCronJobsAddUserID is a no-op post single-user flatten: cron_jobs.user_id
// was dropped in phase 1.5. The historical ADD + agents.user_id backfill is
// retired (stops re-adding a column migrateCronJobsDropUserID removes, and
// agents.user_id is itself dropped in phase 4).
func (d *DBStore) migrateCronJobsAddUserID(ctx context.Context) error {
	return nil
}

// migrateFlattenUserData collapses per-user / per-chatter rows onto a
// single row per natural key, for every table whose PRIMARY KEY or UNIQUE
// constraint still includes user_id. This is the data-preserving half of
// the single-user flattening (spec §4.7, plan Phase 1 task 1.1): it runs
// before the DROP COLUMN migrations so a drop can never trip a key
// collision when multiple rows collapse onto the same post-drop key.
//
// Strategy per group is "newest row wins" (ORDER BY updated_at DESC, with
// the physical row id as a stable tiebreaker) — matches the spec's
// "conflict → latest" resolution. Idempotent: once every group is a
// singleton the DELETE matches nothing, so re-running on an already-flat
// database (or a fresh install with empty tables) is a no-op.
//
// Tables covered:
//
//   - agent_files      PK (agent_id, user_id, filename) — real per-chatter
//                      overrides live here (USER.md / MEMORY.md), so this
//                      is where collapsing actually preserves content.
//   - sessions         PK (user_id, agent_id, session_key) — session_key
//   - session_messages PK (..., session_key, seq)          is an opaque
//   - session_events   PK (..., session_key, seq)          unique id, so
//                      cross-user dups shouldn't exist in practice; the
//                      collapse here is purely defensive.
//   - configs          UNIQUE (kind, user_id, agent_id, name) — only when
//                      the install has been through the scope→user_id
//                      migration; fresh installs on the (scope, scope_id)
//                      shape have no user_id to flatten.
//
// conversation_summaries already has its own de-dup pass
// (migrateConversationSummariesUniqueIndex) and im_claims has no user_id
// column, so neither is touched here.
func (d *DBStore) migrateFlattenUserData(ctx context.Context) error {
	rid := "rowid"
	if d.dialect == "postgres" {
		rid = "ctid"
	}
	// agent_files — collapse to (agent_id, filename). This is the table
	// with real per-chatter overrides, so collapsing matters here.
	if err := d.flattenDuplicateRows(ctx, "agent_files",
		"agent_id, filename", "updated_at DESC, "+rid+" DESC", rid); err != nil {
		return err
	}
	// sessions / session_messages / session_events — defensive collapse
	// onto (agent_id, session_key[, seq]).
	if err := d.flattenDuplicateRows(ctx, "sessions",
		"agent_id, session_key", "updated_at DESC, "+rid+" DESC", rid); err != nil {
		return err
	}
	if err := d.flattenDuplicateRows(ctx, "session_messages",
		"agent_id, session_key, seq", rid+" DESC", rid); err != nil {
		return err
	}
	if err := d.flattenDuplicateRows(ctx, "session_events",
		"agent_id, session_key, seq", rid+" DESC", rid); err != nil {
		return err
	}
	// configs — only when the user_id column exists (installs that ran
	// the scope→user_id migration). Fresh installs on the legacy
	// (scope, scope_id) shape have nothing to flatten here.
	hasUID, err := d.tableHasColumn(ctx, "configs", "user_id")
	if err != nil {
		return fmt.Errorf("flatten configs: check user_id: %w", err)
	}
	if hasUID {
		if err := d.flattenDuplicateRows(ctx, "configs",
			"kind, COALESCE(agent_id, ''), name", "updated_at DESC, "+rid+" DESC", rid); err != nil {
			return err
		}
	}
	return nil
}

// flattenDuplicateRows deletes every row whose (partBy) group contains
// more than one row, keeping only the newest per group (orderBy). rid is
// the physical row identifier — "rowid" on SQLite, "ctid" on Postgres —
// used both to address individual rows for deletion and to break ties
// when orderBy leaves two rows equal. The table's existence is checked
// first so this is safe against a table a fresh install hasn't created.
func (d *DBStore) flattenDuplicateRows(ctx context.Context, table, partBy, orderBy, rid string) error {
	exists, err := d.tableExists(ctx, table)
	if err != nil {
		return fmt.Errorf("flatten %s: check existence: %w", table, err)
	}
	if !exists {
		return nil
	}
	q := fmt.Sprintf(`DELETE FROM %s WHERE %s IN (
		SELECT %s FROM (
			SELECT %s, ROW_NUMBER() OVER (
				PARTITION BY %s
				ORDER BY %s
			) AS rn
			FROM %s
		) WHERE rn > 1
	)`, table, rid, rid, rid, partBy, orderBy, table)
	if _, err := d.db.ExecContext(ctx, q); err != nil {
		return fmt.Errorf("flatten %s: %w\nSQL: %s", table, err, q)
	}
	return nil
}

// migrateAgentFilesDropUserID rebuilds agent_files without the user_id
// column so the primary key becomes (agent_id, filename). migrateFlattenUserData
// has already collapsed any per-user duplicate rows onto a single winner,
// so the row-copy below is collision-free. Idempotent — skips the rebuild
// when user_id is already gone (already-flat install / re-run).
//
// The CREATE TABLE in migrationSQL still emits the legacy (agent_id,
// user_id, filename) shape, so a fresh install flows through here once
// to flatten it; that's cheap and keeps migrateAgentFilesUserID a no-op
// (which in turn avoids reviving user_id on a fresh schema).
func (d *DBStore) migrateAgentFilesDropUserID(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "agent_files", "user_id")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	if d.dialect == "postgres" {
		for _, s := range []string{
			`ALTER TABLE agent_files DROP CONSTRAINT IF EXISTS agent_files_pkey`,
			`ALTER TABLE agent_files ADD PRIMARY KEY (agent_id, filename)`,
			`ALTER TABLE agent_files DROP COLUMN user_id`,
		} {
			if _, err := d.db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("postgres drop agent_files.user_id: %w\nSQL: %s", err, s)
			}
		}
		return nil
	}
	for _, s := range []string{
		`CREATE TABLE agent_files_new (
			agent_id   TEXT NOT NULL,
			filename   TEXT NOT NULL,
			content    TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (agent_id, filename)
		)`,
		`INSERT INTO agent_files_new (agent_id, filename, content, updated_at)
			SELECT agent_id, filename, content, updated_at FROM agent_files`,
		`DROP TABLE agent_files`,
		`ALTER TABLE agent_files_new RENAME TO agent_files`,
	} {
		if _, err := d.db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("sqlite drop agent_files.user_id: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateSessionsDropUserAndChatter rebuilds the sessions table without
// the user_id / chatter_user_id columns so the primary key collapses to
// (agent_id, session_key). migrateFlattenUserData has already collapsed
// any duplicate (agent_id, session_key) rows onto a single winner, so the
// row-copy is collision-free. Idempotent — skips the rebuild when user_id
// is already gone.
//
// The CREATE TABLE in migrationSQL still emits the legacy shape (PK on
// user_id + chatter_user_id column), so a fresh install also flows through
// here once. session_messages / session_events keep their columns for now
// — they're dropped in their own phase-1 sub-task once their store methods
// stop referencing them.
func (d *DBStore) migrateSessionsDropUserAndChatter(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "sessions", "user_id")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	// Old indexes reference user_id / chatter_user_id and would block the
	// column drops (Postgres) or vanish with the rebuild (SQLite). Drop
	// explicitly so both dialects land in the same state.
	for _, idx := range []string{"idx_sessions_chat_active", "idx_sessions_by_chatter"} {
		if _, err := d.db.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %s`, idx)); err != nil {
			return fmt.Errorf("drop index %s: %w", idx, err)
		}
	}
	if d.dialect == "postgres" {
		for _, s := range []string{
			`ALTER TABLE sessions DROP CONSTRAINT IF EXISTS sessions_pkey`,
			`ALTER TABLE sessions ADD PRIMARY KEY (agent_id, session_key)`,
			`ALTER TABLE sessions DROP COLUMN IF EXISTS user_id`,
			`ALTER TABLE sessions DROP COLUMN IF EXISTS chatter_user_id`,
		} {
			if _, err := d.db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("postgres drop sessions user/chatter: %w\nSQL: %s", err, s)
			}
		}
	} else {
		for _, s := range []string{
			`CREATE TABLE sessions_new (
				agent_id TEXT NOT NULL,
				session_key TEXT NOT NULL,
				channel TEXT NOT NULL DEFAULT '',
				account_id TEXT NOT NULL DEFAULT '',
				chat_id TEXT NOT NULL DEFAULT '',
				project_id TEXT NOT NULL DEFAULT '',
				title TEXT NOT NULL DEFAULT '',
				messages TEXT NOT NULL DEFAULT '[]',
				message_count INTEGER NOT NULL DEFAULT 0,
				updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
				last_summarized_seq INTEGER NOT NULL DEFAULT 0,
				parent_session_key TEXT NOT NULL DEFAULT '',
				parent_fork_seq INTEGER NOT NULL DEFAULT 0,
				chat_only INTEGER NOT NULL DEFAULT 0,
				PRIMARY KEY (agent_id, session_key)
			)`,
			`INSERT INTO sessions_new (agent_id, session_key, channel, account_id, chat_id, project_id, title, messages, message_count, updated_at, last_summarized_seq, parent_session_key, parent_fork_seq, chat_only)
				SELECT agent_id, session_key, channel, account_id, chat_id, project_id, title, messages, message_count, updated_at, last_summarized_seq, parent_session_key, parent_fork_seq, chat_only FROM sessions`,
			`DROP TABLE sessions`,
			`ALTER TABLE sessions_new RENAME TO sessions`,
		} {
			if _, err := d.db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("sqlite rebuild sessions: %w\nSQL: %s", err, s)
			}
		}
	}
	// Recreate the chat-active lookup on the flattened column set.
	if _, err := d.db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_sessions_chat_active ON sessions (agent_id, channel, account_id, chat_id, updated_at DESC)`); err != nil {
		return fmt.Errorf("recreate idx_sessions_chat_active: %w", err)
	}
	return nil
}

// migrateSessionMessagesDropUserID rebuilds session_messages without the
// user_id column so the primary key becomes (agent_id, session_key, seq).
// chatter_user_id is KEPT — CountChatterUserMessages still reads it and
// is only removed in phase 2.4 alongside the chatter mechanism. The
// idx_session_messages_lookup index is dropped + recreated because it
// references user_id. Idempotent.
func (d *DBStore) migrateSessionMessagesDropUserID(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "session_messages", "user_id")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx, `DROP INDEX IF EXISTS idx_session_messages_lookup`); err != nil {
		return fmt.Errorf("drop idx_session_messages_lookup: %w", err)
	}
	if d.dialect == "postgres" {
		for _, s := range []string{
			`ALTER TABLE session_messages DROP CONSTRAINT IF EXISTS session_messages_pkey`,
			`ALTER TABLE session_messages ADD PRIMARY KEY (agent_id, session_key, seq)`,
			`ALTER TABLE session_messages DROP COLUMN IF EXISTS user_id`,
		} {
			if _, err := d.db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("postgres drop session_messages.user_id: %w\nSQL: %s", err, s)
			}
		}
	} else {
		for _, s := range []string{
			`CREATE TABLE session_messages_new (
				agent_id TEXT NOT NULL,
				session_key TEXT NOT NULL,
				seq INTEGER NOT NULL,
				role TEXT NOT NULL,
				content TEXT NOT NULL DEFAULT '',
				content_parts TEXT NOT NULL DEFAULT '',
				tool_calls TEXT NOT NULL DEFAULT '',
				tool_call_id TEXT NOT NULL DEFAULT '',
				name TEXT NOT NULL DEFAULT '',
				metadata TEXT NOT NULL DEFAULT '',
				thinking TEXT NOT NULL DEFAULT '',
				raw_assistant TEXT NOT NULL DEFAULT '',
				origin TEXT NOT NULL DEFAULT '',
				created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
				provider TEXT NOT NULL DEFAULT '',
				model TEXT NOT NULL DEFAULT '',
				llm_visible BOOLEAN NOT NULL DEFAULT 1,
				PRIMARY KEY (agent_id, session_key, seq)
			)`,
			`INSERT INTO session_messages_new (agent_id, session_key, seq, role, content, content_parts, tool_calls, tool_call_id, name, metadata, thinking, raw_assistant, origin, created_at, provider, model, llm_visible)
				SELECT agent_id, session_key, seq, role, content, content_parts, tool_calls, tool_call_id, name, metadata, thinking, raw_assistant, origin, created_at, provider, model, llm_visible FROM session_messages`,
			`DROP TABLE session_messages`,
			`ALTER TABLE session_messages_new RENAME TO session_messages`,
		} {
			if _, err := d.db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("sqlite rebuild session_messages: %w\nSQL: %s", err, s)
			}
		}
	}
	if _, err := d.db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_session_messages_lookup ON session_messages (agent_id, session_key, seq)`); err != nil {
		return fmt.Errorf("recreate idx_session_messages_lookup: %w", err)
	}
	return nil
}

// migrateSessionEventsDropUserID rebuilds session_events without the user_id
// column so the primary key becomes (agent_id, session_key, seq).
// chatter_user_id is KEPT until phase 2.4. Idempotent.
func (d *DBStore) migrateSessionEventsDropUserID(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "session_events", "user_id")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx, `DROP INDEX IF EXISTS idx_session_events_lookup`); err != nil {
		return fmt.Errorf("drop idx_session_events_lookup: %w", err)
	}
	if d.dialect == "postgres" {
		for _, s := range []string{
			`ALTER TABLE session_events DROP CONSTRAINT IF EXISTS session_events_pkey`,
			`ALTER TABLE session_events ADD PRIMARY KEY (agent_id, session_key, seq)`,
			`ALTER TABLE session_events DROP COLUMN IF EXISTS user_id`,
		} {
			if _, err := d.db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("postgres drop session_events.user_id: %w\nSQL: %s", err, s)
			}
		}
	} else {
		for _, s := range []string{
			`CREATE TABLE session_events_new (
				agent_id TEXT NOT NULL,
				session_key TEXT NOT NULL,
				seq INTEGER NOT NULL,
				type TEXT NOT NULL,
				data TEXT NOT NULL DEFAULT '',
				created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
				PRIMARY KEY (agent_id, session_key, seq)
			)`,
			`INSERT INTO session_events_new (agent_id, session_key, seq, type, data, created_at)
				SELECT agent_id, session_key, seq, type, data, created_at FROM session_events`,
			`DROP TABLE session_events`,
			`ALTER TABLE session_events_new RENAME TO session_events`,
		} {
			if _, err := d.db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("sqlite rebuild session_events: %w\nSQL: %s", err, s)
			}
		}
	}
	if _, err := d.db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_session_events_lookup ON session_events (agent_id, session_key, seq)`); err != nil {
		return fmt.Errorf("recreate idx_session_events_lookup: %w", err)
	}
	// idx_session_events_created backs the retention sweep's time-based prune
	// (specs/2026-07-22-session-events-retention.md). Recreated here because
	// the table was DROP+RENAME'd above, which drops every index on it.
	if _, err := d.db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_session_events_created ON session_events (created_at)`); err != nil {
		return fmt.Errorf("recreate idx_session_events_created: %w", err)
	}
	return nil
}

// migrateVectorConfigSplit copies the vector fields (embedding, reranker,
// kbEmbedding, wikiEmbedding) from each "memory" setting row into a new
// "vectorization" setting row under the same scope, so memory/KB/wiki
// retrieval can read them from their own namespace. Idempotent: skips
// scopes that already have a vectorization row; never touches the memory
// row (kept as the migration source + legacy fallback).
func (d *DBStore) migrateVectorConfigSplit(ctx context.Context) error {
	rows, err := d.db.QueryContext(ctx,
		`SELECT scope, scope_id, data FROM configs
		 WHERE kind = 'setting' AND name = 'memory'`)
	if err != nil {
		return fmt.Errorf("vector split: query memory rows: %w", err)
	}
	defer rows.Close()

	type pending struct {
		scope, scopeID, blob string
	}
	var todos []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.scope, &p.scopeID, &p.blob); err != nil {
			return fmt.Errorf("vector split: scan memory row: %w", err)
		}
		if p.blob == "" {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(p.blob), &data); err != nil {
			continue
		}
		// Only carry over rows that actually hold vector config.
		if _, has := data["embedding"]; !has {
			continue
		}
		todos = append(todos, p)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("vector split: iterate memory rows: %w", err)
	}

	for _, p := range todos {
		// Idempotent: a vectorization row already in this scope means
		// we've migrated it before.
		var existing string
		qErr := d.db.QueryRowContext(ctx,
			`SELECT data FROM configs
			 WHERE kind = 'setting' AND name = 'vectorization' AND scope_id = ?`,
			p.scopeID).Scan(&existing)
		if qErr == nil {
			continue
		}
		if !errors.Is(qErr, sql.ErrNoRows) {
			return fmt.Errorf("vector split: check existing: %w", qErr)
		}

		var data map[string]any
		_ = json.Unmarshal([]byte(p.blob), &data)
		vec := map[string]any{}
		for _, k := range []string{"embedding", "reranker", "kbEmbedding", "wikiEmbedding"} {
			if v, ok := data[k]; ok {
				vec[k] = v
			}
		}
		vecBlob, err := json.Marshal(vec)
		if err != nil {
			return fmt.Errorf("vector split: marshal vectorization: %w", err)
		}
		now := time.Now().UTC()
		if _, err := d.db.ExecContext(ctx,
			`INSERT INTO configs (id, kind, scope, scope_id, name, enabled, data, created_at, updated_at)
			 VALUES (?, 'setting', ?, ?, 'vectorization', 1, ?, ?, ?)`,
			randomConfigID(), p.scope, p.scopeID, string(vecBlob), now, now); err != nil {
			return fmt.Errorf("vector split: insert vectorization row: %w", err)
		}
	}
	return nil
}

// migrateProjectsDropUserID rebuilds projects + project_runtimes without
// the user_id column so both primary keys collapse to (agent_id, project_id).
// migrateFlattenUserData has already collapsed any dup rows. Idempotent.
func (d *DBStore) migrateProjectsDropUserID(ctx context.Context) error {
	rebuilds := []struct {
		table    string
		newCols  string
		copyCols string
	}{
		{
			table: "projects",
			newCols: `agent_id TEXT NOT NULL,
				project_id TEXT NOT NULL,
				name TEXT NOT NULL DEFAULT '',
				description TEXT NOT NULL DEFAULT '',
				created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
				updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
				PRIMARY KEY (agent_id, project_id)`,
			copyCols: `agent_id, project_id, name, description, created_at, updated_at`,
		},
		{
			table: "project_runtimes",
			newCols: `agent_id TEXT NOT NULL,
				project_id TEXT NOT NULL,
				template_ref TEXT NOT NULL DEFAULT '',
				status TEXT NOT NULL DEFAULT 'none',
				dev_port INTEGER NOT NULL DEFAULT 0,
				host_port INTEGER NOT NULL DEFAULT 0,
				preview_url TEXT NOT NULL DEFAULT '',
				container_id TEXT NOT NULL DEFAULT '',
				git_ref TEXT NOT NULL DEFAULT '',
				last_error TEXT NOT NULL DEFAULT '',
				created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
				updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
				PRIMARY KEY (agent_id, project_id)`,
			copyCols: `agent_id, project_id, template_ref, status, dev_port, host_port, preview_url, container_id, git_ref, last_error, created_at, updated_at`,
		},
	}
	for _, rb := range rebuilds {
		has, err := d.tableHasColumn(ctx, rb.table, "user_id")
		if err != nil {
			return err
		}
		if !has {
			continue
		}
		if _, err := d.db.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS idx_%s_listing`, rb.table)); err != nil {
			return fmt.Errorf("drop idx_%s_listing: %w", rb.table, err)
		}
		if d.dialect == "postgres" {
			for _, s := range []string{
				fmt.Sprintf(`ALTER TABLE %s DROP CONSTRAINT IF EXISTS %s_pkey`, rb.table, rb.table),
				fmt.Sprintf(`ALTER TABLE %s ADD PRIMARY KEY (agent_id, project_id)`, rb.table),
				fmt.Sprintf(`ALTER TABLE %s DROP COLUMN IF EXISTS user_id`, rb.table),
			} {
				if _, err := d.db.ExecContext(ctx, s); err != nil {
					return fmt.Errorf("postgres drop %s.user_id: %w\nSQL: %s", rb.table, err, s)
				}
			}
		} else {
			for _, s := range []string{
				fmt.Sprintf(`CREATE TABLE %s_new (%s)`, rb.table, rb.newCols),
				fmt.Sprintf(`INSERT INTO %s_new (%s) SELECT %s FROM %s`, rb.table, rb.copyCols, rb.copyCols, rb.table),
				fmt.Sprintf(`DROP TABLE %s`, rb.table),
				fmt.Sprintf(`ALTER TABLE %s_new RENAME TO %s`, rb.table, rb.table),
			} {
				if _, err := d.db.ExecContext(ctx, s); err != nil {
					return fmt.Errorf("sqlite rebuild %s: %w\nSQL: %s", rb.table, err, s)
				}
			}
		}
		if _, err := d.db.ExecContext(ctx,
			fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_%s_listing ON %s (agent_id, project_id, updated_at DESC)`,
				rb.table, rb.table)); err != nil {
			return fmt.Errorf("recreate idx_%s_listing: %w", rb.table, err)
		}
	}
	return nil
}

// migrateCronJobsDropUserID drops cron_jobs.user_id (PK stays id-only;
// the column was only ever a denormalized owner marker). Idempotent.
func (d *DBStore) migrateCronJobsDropUserID(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "cron_jobs", "user_id")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx, `DROP INDEX IF EXISTS idx_cron_jobs_user`); err != nil {
		return fmt.Errorf("drop idx_cron_jobs_user: %w", err)
	}
	if d.dialect == "postgres" {
		if _, err := d.db.ExecContext(ctx, `ALTER TABLE cron_jobs DROP COLUMN IF EXISTS user_id`); err != nil {
			return fmt.Errorf("postgres drop cron_jobs.user_id: %w", err)
		}
	} else {
		for _, s := range []string{
			cronJobCreateSQL("CREATE TABLE ", "cron_jobs_new", d.dialect),
			// Column list derived from the same definitions as the CREATE
			// above, so a future column can't be dropped by this rebuild.
			`INSERT INTO cron_jobs_new (` + strings.Join(cronJobAllCols, ", ") + `)
				SELECT ` + strings.Join(cronJobAllCols, ", ") + ` FROM cron_jobs`,
			`DROP TABLE cron_jobs`,
			`ALTER TABLE cron_jobs_new RENAME TO cron_jobs`,
		} {
			if _, err := d.db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("sqlite rebuild cron_jobs: %w\nSQL: %s", err, s)
			}
		}
	}
	if _, err := d.db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_cron_jobs_user ON cron_jobs (agent_id)`); err != nil {
		return fmt.Errorf("recreate idx_cron_jobs_user: %w", err)
	}
	return nil
}

// migrateIMClaimsDropOwnerUUID drops im_claims.owner_uuid (the web owner is
// implicit in single-user mode). Idempotent.
func (d *DBStore) migrateIMClaimsDropOwnerUUID(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "im_claims", "owner_uuid")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	if d.dialect == "postgres" {
		if _, err := d.db.ExecContext(ctx, `ALTER TABLE im_claims DROP COLUMN IF EXISTS owner_uuid`); err != nil {
			return fmt.Errorf("postgres drop im_claims.owner_uuid: %w", err)
		}
	} else {
		for _, s := range []string{
			`CREATE TABLE im_claims_new (
				id TEXT PRIMARY KEY,
				agent_id TEXT NOT NULL,
				channel TEXT NOT NULL,
				code TEXT NOT NULL,
				intent TEXT NOT NULL,
				expires_at TIMESTAMP NOT NULL,
				used BOOLEAN NOT NULL DEFAULT FALSE,
				attempts INTEGER NOT NULL DEFAULT 0,
				created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
			)`,
			`INSERT INTO im_claims_new (id, agent_id, channel, code, intent, expires_at, used, attempts, created_at)
				SELECT id, agent_id, channel, code, intent, expires_at, used, attempts, created_at FROM im_claims`,
			`DROP TABLE im_claims`,
			`ALTER TABLE im_claims_new RENAME TO im_claims`,
		} {
			if _, err := d.db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("sqlite rebuild im_claims: %w\nSQL: %s", err, s)
			}
		}
	}
	return nil
}

// migrateConversationSummariesDropUserID drops conversation_summaries.user_id.
// user_id was a redundant owner marker; recall keys on
// (agent_id, session_key, seq_start, seq_end) after phase 3.2. The rebuild
// keeps chatter_user_id — migrateConversationSummariesDropChatter retires
// that column (and rebuilds the indexes) in a separate step. Idempotent.
func (d *DBStore) migrateConversationSummariesDropUserID(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "conversation_summaries", "user_id")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	if d.dialect == "postgres" {
		if _, err := d.db.ExecContext(ctx, `ALTER TABLE conversation_summaries DROP COLUMN IF EXISTS user_id`); err != nil {
			return fmt.Errorf("postgres drop conversation_summaries.user_id: %w", err)
		}
		return nil
	}
	for _, s := range []string{
		`CREATE TABLE conversation_summaries_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			agent_id TEXT NOT NULL,
			session_key TEXT NOT NULL,
			chatter_user_id TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL,
			keywords TEXT NOT NULL DEFAULT '[]',
			seq_start INTEGER NOT NULL,
			seq_end INTEGER NOT NULL,
			embedding_model TEXT,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			topic TEXT NOT NULL DEFAULT '',
			importance INTEGER NOT NULL DEFAULT 0,
			access_count INTEGER NOT NULL DEFAULT 0,
			access_time_sum INTEGER NOT NULL DEFAULT 0,
			last_accessed_at TIMESTAMP,
			segments TEXT NOT NULL DEFAULT '[]'
		)`,
		`INSERT INTO conversation_summaries_new (id, agent_id, session_key, chatter_user_id, summary, keywords, seq_start, seq_end, embedding_model, created_at, topic, importance, access_count, access_time_sum, last_accessed_at, segments)
			SELECT id, agent_id, session_key, chatter_user_id, summary, keywords, seq_start, seq_end, embedding_model, created_at, topic, importance, access_count, access_time_sum, last_accessed_at, segments FROM conversation_summaries`,
		`DROP TABLE conversation_summaries`,
		`ALTER TABLE conversation_summaries_new RENAME TO conversation_summaries`,
	} {
		if _, err := d.db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("sqlite rebuild conversation_summaries: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateSessionsAddChannelTriple retrofits channel / account_id / chat_id
// onto pre-feature sessions rows. Existing session_keys followed the
// `<channel>_<chatID>` convention (web_<sid>, wechat_<openid>, …), so the
// backfill splits on the first underscore. account_id has no historical
// source — pre-feature installs only ran one bot per channel anyway, so
// leaving it ” is correct for those rows. New sessions written after
// this migration always populate the full triple explicitly.
func (d *DBStore) migrateSessionsAddChannelTriple(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "sessions", "channel")
	if err != nil {
		return err
	}
	if !has {
		for _, stmt := range []string{
			`ALTER TABLE sessions ADD COLUMN channel TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE sessions ADD COLUMN account_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE sessions ADD COLUMN chat_id TEXT NOT NULL DEFAULT ''`,
		} {
			if _, err := d.db.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("add column: %w (sql: %s)", err, stmt)
			}
		}
		// Backfill from the legacy `<channel>_<chatID>` session_key shape.
		// SQLite and Postgres both expose substr / instr-style functions;
		// we pick the dialect-appropriate one. Rows with no underscore
		// (shouldn't happen in practice but defensive) get channel='' and
		// chat_id=key.
		var backfill string
		if d.dialect == "postgres" {
			backfill = `UPDATE sessions
				SET channel = COALESCE(NULLIF(SPLIT_PART(session_key, '_', 1), ''), ''),
				    chat_id = CASE
				        WHEN POSITION('_' IN session_key) > 0
				        THEN SUBSTRING(session_key FROM POSITION('_' IN session_key) + 1)
				        ELSE session_key
				    END
				WHERE channel = '' AND chat_id = ''`
		} else {
			backfill = `UPDATE sessions
				SET channel = CASE WHEN INSTR(session_key, '_') > 0 THEN SUBSTR(session_key, 1, INSTR(session_key, '_') - 1) ELSE '' END,
				    chat_id = CASE WHEN INSTR(session_key, '_') > 0 THEN SUBSTR(session_key, INSTR(session_key, '_') + 1) ELSE session_key END
				WHERE channel = '' AND chat_id = ''`
		}
		if _, err := d.db.ExecContext(ctx, backfill); err != nil {
			return fmt.Errorf("backfill: %w", err)
		}
	}
	// Always (re)assert the index — the CREATE INDEX in migrationSQL was
	// removed because it would fire before the columns existed on legacy
	// databases. IF NOT EXISTS makes it idempotent for fresh installs.
	// user_id dropped from the key after the single-user flatten — the
	// index now leads on agent_id so IM active-session lookups stay fast.
	if _, err := d.db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_sessions_chat_active ON sessions (agent_id, channel, account_id, chat_id, updated_at DESC)`); err != nil {
		return fmt.Errorf("create index: %w", err)
	}
	return nil
}

// migrateDropAgentGrants removes the legacy per-user share table.
// Sharing now lives on agents.is_public; existing per-user grants are
// not migrated forward (the prior model wasn't shipped to general
// users). DROP TABLE IF EXISTS is idempotent and a no-op on fresh
// installs that never created the table.
func (d *DBStore) migrateDropAgentGrants(ctx context.Context) error {
	if _, err := d.db.ExecContext(ctx, `DROP TABLE IF EXISTS agent_grants`); err != nil {
		return fmt.Errorf("drop agent_grants: %w", err)
	}
	return nil
}

// migrateCronJobsFailureCount retrofits the failure_count column onto
// pre-feature installs. Default 0 backfills existing rows as "healthy"
// so the auto-delete threshold doesn't fire on first tick after the
// upgrade.
func (d *DBStore) migrateCronJobsFailureCount(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "cron_jobs", "failure_count")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx,
		`ALTER TABLE cron_jobs ADD COLUMN failure_count INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("add failure_count: %w", err)
	}
	return nil
}

// migrateDropFailureSweepCursor removes the abandoned failure-sweep scan
// cursor row. The sweep used a single monotonic watermark, which couldn't
// express per-session backoff state (it advanced past a session before the
// retry was due, so auto-retry never fired); scheduling now lives in a
// per-session in-memory cache whose truth is the session history, leaving
// this row with no reader. Idempotent.
func (d *DBStore) migrateDropFailureSweepCursor(ctx context.Context) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM configs WHERE kind = %s AND name = %s`,
			d.ph(1), d.ph(2)), KindSweep, "failure_sweep_cursor")
	if err != nil {
		return fmt.Errorf("delete failure_sweep_cursor: %w", err)
	}
	return nil
}

// migrateCronJobsBackgroundDeliver replaces the legacy `silent` bool with
// the two orthogonal delivery axes (see CronJobRecord.Background/Deliver).
// Legacy mapping: silent=true → (background=1, deliver=0);
// silent=false → (background=0, deliver=1). Fresh installs already get
// both columns from CREATE TABLE (deliver defaults to 1 — most jobs are
// built to report back). After backfilling, the silent column is dropped
// for good: single-user product, no external schema consumers.
func (d *DBStore) migrateCronJobsBackgroundDeliver(ctx context.Context) error {
	for _, col := range []struct{ name, decl string }{
		{"background", "BOOLEAN NOT NULL DEFAULT 0"},
		{"deliver", "BOOLEAN NOT NULL DEFAULT 1"},
	} {
		has, err := d.tableHasColumn(ctx, "cron_jobs", col.name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		// Postgres rejects integer literals as BOOLEAN defaults — route
		// the decl through the shared dialect mapping (DEFAULT 0/1 →
		// FALSE/TRUE).
		if _, err := d.db.ExecContext(ctx,
			fmt.Sprintf(`ALTER TABLE cron_jobs ADD COLUMN %s %s`, col.name, cronColumnDecl(col.decl, d.dialect))); err != nil {
			return fmt.Errorf("add %s: %w", col.name, err)
		}
	}
	hasSilent, err := d.tableHasColumn(ctx, "cron_jobs", "silent")
	if err != nil {
		return err
	}
	if hasSilent {
		// ADD COLUMN defaults apply to existing rows too, but the legacy
		// flag still wins: silent=1 MUST become deliver=0, or a job that
		// used to discard its reply would suddenly deliver.
		if _, err := d.db.ExecContext(ctx,
			`UPDATE cron_jobs SET background = silent, deliver = CASE WHEN silent THEN 0 ELSE 1 END`); err != nil {
			return fmt.Errorf("backfill background/deliver: %w", err)
		}
		if _, err := d.db.ExecContext(ctx, `ALTER TABLE cron_jobs DROP COLUMN silent`); err != nil {
			return fmt.Errorf("drop silent: %w", err)
		}
	}
	return nil
}

// migrateUsersAvatarURL retrofits the avatar_url column onto pre-feature
// installs. Stored as a data: URL so the file lives inline with the row
// — no separate blob store path or cleanup. Empty string means "no
// avatar"; the UI falls back to initials.
func (d *DBStore) migrateUsersAvatarURL(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "users", "avatar_url")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx,
		`ALTER TABLE users ADD COLUMN avatar_url TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add avatar_url: %w", err)
	}
	return nil
}

// migrateAPIKeysAddType retrofits the `type` column onto apikeys for
// pre-tier installs. Every legacy row was an explicit-agent-list key, so
// backfilling DEFAULT 'agent' preserves behavior — admin/user tiers can
// only be created from this point forward.
func (d *DBStore) migrateAPIKeysAddType(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "apikeys", "type")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx,
		`ALTER TABLE apikeys ADD COLUMN type TEXT NOT NULL DEFAULT 'agent'`); err != nil {
		return fmt.Errorf("add type: %w", err)
	}
	return nil
}

// migrateAPIKeysAddAgentScope retrofits the agent_scope column (csv of
// permitted agent ids; empty = all agents) onto apikeys for pre-ACL
// installs. Idempotent. Backfill is empty so legacy keys keep owner-level
// (all-agent) access — exactly what they had before.
func (d *DBStore) migrateAPIKeysAddAgentScope(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "apikeys", "agent_scope")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx,
		`ALTER TABLE apikeys ADD COLUMN agent_scope TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add agent_scope: %w", err)
	}
	return nil
}

// migrateUsersAppUserCols retrofits the apikey_id + external_id columns
// onto the users table for existing installs, and creates the partial
// unique index used for idempotent provisioning. CREATE TABLE only fires
// on a fresh DB; older databases reach this with the legacy 7-column
// users table and exit it with the new 9-column shape. Idempotent: each
// step probes for existing state before mutating.
func (d *DBStore) migrateUsersAppUserCols(ctx context.Context) error {
	hasAPIKey, err := d.tableHasColumn(ctx, "users", "apikey_id")
	if err != nil {
		return err
	}
	if !hasAPIKey {
		if _, err := d.db.ExecContext(ctx,
			`ALTER TABLE users ADD COLUMN apikey_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add apikey_id: %w", err)
		}
	}
	hasExt, err := d.tableHasColumn(ctx, "users", "external_id")
	if err != nil {
		return err
	}
	if !hasExt {
		if _, err := d.db.ExecContext(ctx,
			`ALTER TABLE users ADD COLUMN external_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add external_id: %w", err)
		}
	}
	// CREATE UNIQUE INDEX IF NOT EXISTS is supported by both backends.
	if _, err := d.db.ExecContext(ctx,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_apikey_external
			ON users (apikey_id, external_id)
			WHERE apikey_id <> '' AND external_id <> ''`); err != nil {
		return fmt.Errorf("create idx_users_apikey_external: %w", err)
	}

	// One-time, collision-safe re-key: app_users minted under the OLD scheme
	// stored the api_key id as their mint scope, which orphans the end-user
	// when the calling app rotates/replaces that key. Re-key them onto the
	// api_key's OWNER account so identity survives key rotation. Only rows
	// whose apikey_id still resolves to a real api_key are remapped; rows that
	// would collide with an already-owner-keyed sibling (same owner +
	// external_id) are skipped. Idempotent: once apikey_id holds a "u_…" owner
	// it no longer matches any apikeys.id ("k_…"), so reruns touch nothing.
	// Non-fatal: a rare unrecoverable collision (two legacy keys, same owner,
	// same external_id) is logged and left for manual reconciliation rather
	// than blocking startup.
	if _, err := d.db.ExecContext(ctx, `
		UPDATE users SET apikey_id = (SELECT a.user_id FROM apikeys a WHERE a.id = users.apikey_id)
		WHERE role = 'app_user'
		  AND apikey_id <> ''
		  AND apikey_id IN (SELECT id FROM apikeys)
		  AND NOT EXISTS (
		    SELECT 1 FROM users u2
		    WHERE u2.id <> users.id
		      AND u2.role = 'app_user'
		      AND u2.external_id = users.external_id
		      AND u2.apikey_id = (SELECT a.user_id FROM apikeys a WHERE a.id = users.apikey_id)
		  )`); err != nil {
		slog.Warn("migrate: backfill app_user owner scope failed (non-fatal)", "error", err)
	}
	return nil
}

// migrateAgentsDropUserID drops agents.user_id (phase 4 single-user
// flatten — agent is a top-level entity, no per-user ownership). The
// idx_agents_user index goes first. Idempotent.
func (d *DBStore) migrateAgentsDropUserID(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "agents", "user_id")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx, `DROP INDEX IF EXISTS idx_agents_user`); err != nil {
		return fmt.Errorf("drop idx_agents_user: %w", err)
	}
	if d.dialect == "postgres" {
		if _, err := d.db.ExecContext(ctx, `ALTER TABLE agents DROP COLUMN IF EXISTS user_id`); err != nil {
			return fmt.Errorf("postgres drop agents.user_id: %w", err)
		}
		return nil
	}
	if _, err := d.db.ExecContext(ctx, `ALTER TABLE agents DROP COLUMN user_id`); err != nil {
		return fmt.Errorf("drop agents.user_id: %w (SQL: ALTER TABLE agents DROP COLUMN user_id)", err)
	}
	return nil
}

// migrateAgentFilesDropTemplate clears the legacy user_id=” template
// rows from agent_files. Each row is reparented to the agent's owner
// when no per-user row already exists for that (agent_id, filename) —
// preserves existing content as the owner's personal copy. After this
// pass the table holds (agent_id, real_user_id, filename) tuples only;
// any "shared SOUL.md across all users" use case should live in a local
// FS file at <agent_home>/<name>, which the runtime falls back to.
// Idempotent: re-runs find no user_id=” rows and exit clean.
func (d *DBStore) migrateAgentFilesDropTemplate(ctx context.Context) error {
	// Both columns this migration touches were dropped in phase 1.2
	// (agent_files.user_id) and phase 4 (agents.user_id). Skip entirely
	// once either is gone — the template-rewrite only made sense when
	// per-user agent_files rows existed.
	if has, err := d.tableHasColumn(ctx, "agent_files", "user_id"); err != nil {
		return err
	} else if !has {
		return nil
	}
	if has, err := d.tableHasColumn(ctx, "agents", "user_id"); err != nil {
		return err
	} else if !has {
		return nil
	}
	rows, err := d.db.QueryContext(ctx,
		`SELECT agent_files.agent_id, agent_files.filename, agent_files.content, agents.user_id
			FROM agent_files
			LEFT JOIN agents ON agents.id = agent_files.agent_id
			WHERE agent_files.user_id = ''`)
	if err != nil {
		return fmt.Errorf("scan template rows: %w", err)
	}
	type tmpl struct {
		agentID, filename, content string
		ownerID                    sql.NullString
	}
	var pending []tmpl
	for rows.Next() {
		var t tmpl
		if err := rows.Scan(&t.agentID, &t.filename, &t.content, &t.ownerID); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, t)
	}
	rows.Close()
	now := time.Now().UTC()
	for _, t := range pending {
		if t.ownerID.Valid && t.ownerID.String != "" {
			// Reparent only when the owner has no row of their own
			// for this (agent_id, filename) — never clobber an
			// existing personal copy.
			var exists int
			row := d.db.QueryRowContext(ctx,
				fmt.Sprintf(`SELECT 1 FROM agent_files
					WHERE agent_id = %s AND user_id = %s AND filename = %s LIMIT 1`,
					d.ph(1), d.ph(2), d.ph(3)),
				t.agentID, t.ownerID.String, t.filename)
			if err := row.Scan(&exists); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("probe existing row: %w", err)
			}
			if exists != 1 {
				if d.dialect == "postgres" {
					if _, err := d.db.ExecContext(ctx,
						`INSERT INTO agent_files (agent_id, user_id, filename, content, updated_at)
							VALUES ($1, $2, $3, $4, $5)`,
						t.agentID, t.ownerID.String, t.filename, t.content, now); err != nil {
						return fmt.Errorf("reparent template row: %w", err)
					}
				} else {
					if _, err := d.db.ExecContext(ctx,
						`INSERT INTO agent_files (agent_id, user_id, filename, content, updated_at)
							VALUES (?, ?, ?, ?, ?)`,
						t.agentID, t.ownerID.String, t.filename, t.content, now); err != nil {
						return fmt.Errorf("reparent template row: %w", err)
					}
				}
			}
		}
	}
	if _, err := d.db.ExecContext(ctx,
		`DELETE FROM agent_files WHERE user_id = ''`); err != nil {
		return fmt.Errorf("delete template rows: %w", err)
	}
	return nil
}

// migrateSkillsAgentEntriesSplit relocates per-agent skill env overrides
// off the single user/system-scope skills.agentEntries row (a JSON blob
// keyed by agent_id, which grew unboundedly with each agent × skill)
// into one row per agent at scope=agent name=skills.entries — the same
// shape the runtime now reads via scope.GetConfigByName per agent.
// Idempotent: every legacy row found gets split + deleted in a single
// pass; subsequent runs find no legacy rows and exit clean.
func (d *DBStore) migrateSkillsAgentEntriesSplit(ctx context.Context) error {
	// Gate on `scope_id`, not `scope`: the new schema brings back a
	// `scope` column as a denormalized label, but `scope_id` is gone.
	// Probing `scope_id` reliably detects "this is a pre-feature
	// install" and avoids running the legacy SELECT against the new
	// shape.
	hasScopeID, err := d.tableHasColumn(ctx, "configs", "scope_id")
	if err != nil {
		return err
	}
	if !hasScopeID {
		return nil
	}
	rows, err := d.db.QueryContext(ctx,
		`SELECT id, scope, scope_id, data FROM configs WHERE kind='setting' AND name='skills.agentEntries'`)
	if err != nil {
		return fmt.Errorf("scan legacy: %w", err)
	}
	type legacy struct{ id, scopeID, dataJSON string }
	var legacyRows []legacy
	for rows.Next() {
		var l legacy
		var sc string
		if err := rows.Scan(&l.id, &sc, &l.scopeID, &l.dataJSON); err != nil {
			rows.Close()
			return err
		}
		_ = sc
		legacyRows = append(legacyRows, l)
	}
	rows.Close()
	now := time.Now().UTC()
	for _, l := range legacyRows {
		// data shape: { "<agent_id>": { "<skill_name>": { ...entry } } }
		var byAgent map[string]map[string]interface{}
		if err := json.Unmarshal([]byte(l.dataJSON), &byAgent); err != nil {
			// Malformed row — drop it; not worth aborting migration.
			if _, derr := d.db.ExecContext(ctx,
				fmt.Sprintf(`DELETE FROM configs WHERE id=%s`, d.ph(1)), l.id); derr != nil {
				return fmt.Errorf("drop malformed legacy row: %w", derr)
			}
			continue
		}
		for agentID, inner := range byAgent {
			if len(inner) == 0 {
				continue
			}
			cid := configRowID("setting", "agent", agentID, "skills.entries")
			innerBlob, _ := json.Marshal(inner)
			// Skip if a per-agent row already exists (manual edit, prior
			// partial migration, etc.) — don't clobber.
			var exists int
			err := d.db.QueryRowContext(ctx,
				fmt.Sprintf(`SELECT 1 FROM configs WHERE id=%s LIMIT 1`, d.ph(1)), cid).Scan(&exists)
			if err == nil {
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("check existing per-agent row: %w", err)
			}
			insert := fmt.Sprintf(`INSERT INTO configs (id, kind, scope, scope_id, name, enabled, credential_key, data, created_at, updated_at)
				VALUES (%s, 'setting', 'agent', %s, 'skills.entries', TRUE, '', %s, %s, %s)`,
				d.ph(1), d.ph(2), d.ph(3), d.ph(4), d.ph(5))
			if _, err := d.db.ExecContext(ctx, insert, cid, agentID, string(innerBlob), now, now); err != nil {
				return fmt.Errorf("insert per-agent row for %s: %w", agentID, err)
			}
		}
		if _, err := d.db.ExecContext(ctx,
			fmt.Sprintf(`DELETE FROM configs WHERE id=%s`, d.ph(1)), l.id); err != nil {
			return fmt.Errorf("drop legacy row: %w", err)
		}
	}
	return nil
}

// migrateAgentsDropModel relocates per-agent model overrides off the
// agents.model column into the configs table (kind=setting, scope=agent,
// scope_id=<aid>, name="agents.defaults", data={"model":"..."}). The
// configs path is what the runtime now reads via scope.SettingInto, so
// keeping the column would just duplicate state. Idempotent: silently
// no-ops once the column is gone.
func (d *DBStore) migrateAgentsDropModel(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "agents", "model")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	// The relocation INSERTs into configs using the legacy (scope,
	// scope_id) columns. Fresh installs that never had agents.model in
	// the first place don't reach this branch (the column-presence
	// check above already returned). But a legacy install that lost
	// the scope_id column out of order would — gate it. (scope still
	// exists post-refactor as a denormalized label, scope_id doesn't.)
	hasScopeID, err := d.tableHasColumn(ctx, "configs", "scope_id")
	if err != nil {
		return err
	}
	if !hasScopeID {
		// Legacy install in an unexpected state — drop the column so
		// the orchestrator can move on; the data was probably already
		// migrated by a prior run.
		stmt := `ALTER TABLE agents DROP COLUMN model`
		if d.dialect == "postgres" {
			stmt = `ALTER TABLE agents DROP COLUMN IF EXISTS model`
		}
		_, _ = d.db.ExecContext(ctx, stmt)
		return nil
	}
	rows, err := d.db.QueryContext(ctx, `SELECT id, model FROM agents WHERE model <> ''`)
	if err != nil {
		return fmt.Errorf("scan legacy models: %w", err)
	}
	type row struct{ id, model string }
	var legacy []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.model); err != nil {
			rows.Close()
			return err
		}
		legacy = append(legacy, r)
	}
	rows.Close()
	now := time.Now().UTC()
	for _, r := range legacy {
		// Don't overwrite an already-existing configs row — the runtime
		// has been writing there since this migration shipped, so an
		// existing row is the source of truth.
		var exists int
		err := d.db.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT 1 FROM configs WHERE kind='setting' AND scope='agent' AND scope_id=%s AND name='agents.defaults' LIMIT 1`,
				d.ph(1)),
			r.id).Scan(&exists)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check existing setting: %w", err)
		}
		cid := configRowID("setting", "agent", r.id, "agents.defaults")
		blob, _ := json.Marshal(map[string]string{"model": r.model})
		insertSQL := fmt.Sprintf(`INSERT INTO configs (id, kind, scope, scope_id, name, enabled, credential_key, data, created_at, updated_at)
			VALUES (%s, 'setting', 'agent', %s, 'agents.defaults', TRUE, '', %s, %s, %s)`,
			d.ph(1), d.ph(2), d.ph(3), d.ph(4), d.ph(5))
		if _, err := d.db.ExecContext(ctx, insertSQL, cid, r.id, string(blob), now, now); err != nil {
			return fmt.Errorf("relocate model for agent %s: %w", r.id, err)
		}
	}
	stmt := `ALTER TABLE agents DROP COLUMN model`
	if d.dialect == "postgres" {
		stmt = `ALTER TABLE agents DROP COLUMN IF EXISTS model`
	}
	if _, err := d.db.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("drop column: %w\nSQL: %s", err, stmt)
	}
	return nil
}

// migrateAgentsDropTemplateID removes the never-read template_id column
// from existing installs. Idempotent: silently no-ops when the column
// is already gone. SQLite needs 3.35+ for DROP COLUMN — every supported
// runtime here ships well above that, so we don't fall back to rebuild.
func (d *DBStore) migrateAgentsDropTemplateID(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "agents", "template_id")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	stmt := `ALTER TABLE agents DROP COLUMN template_id`
	if d.dialect == "postgres" {
		stmt = `ALTER TABLE agents DROP COLUMN IF EXISTS template_id`
	}
	if _, err := d.db.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("drop column: %w\nSQL: %s", err, stmt)
	}
	return nil
}

// migrateAgentFilesUserID retrofits the per-user override column on
// pre-existing installs. CREATE TABLE IF NOT EXISTS only fires on a
// fresh DB, so legacy databases keep the old (agent_id, filename) PK
// until this runs. Idempotent: detects the missing column and rebuilds
// the table once. SQLite has no ALTER TABLE for changing PKs, so we
// copy-rename. Postgres can ALTER directly.
func (d *DBStore) migrateAgentFilesUserID(ctx context.Context) error {
	hasUserID, err := d.tableHasColumn(ctx, "agent_files", "user_id")
	if err != nil {
		return err
	}
	if hasUserID {
		return nil
	}
	if d.dialect == "postgres" {
		stmts := []string{
			`ALTER TABLE agent_files ADD COLUMN user_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE agent_files DROP CONSTRAINT IF EXISTS agent_files_pkey`,
			`ALTER TABLE agent_files ADD PRIMARY KEY (agent_id, user_id, filename)`,
		}
		for _, s := range stmts {
			if _, err := d.db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("postgres migrate: %w\nSQL: %s", err, s)
			}
		}
		return nil
	}
	// SQLite: rebuild the table to widen the PK.
	stmts := []string{
		`CREATE TABLE agent_files_new (
			agent_id TEXT NOT NULL,
			user_id TEXT NOT NULL DEFAULT '',
			filename TEXT NOT NULL,
			content TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (agent_id, user_id, filename)
		)`,
		`INSERT INTO agent_files_new (agent_id, user_id, filename, content, updated_at)
			SELECT agent_id, '', filename, content, updated_at FROM agent_files`,
		`DROP TABLE agent_files`,
		`ALTER TABLE agent_files_new RENAME TO agent_files`,
	}
	for _, s := range stmts {
		if _, err := d.db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("sqlite rebuild: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// tableHasColumn returns true when the named column exists on the table.
// Backend-specific: Postgres reads information_schema; SQLite uses the
// PRAGMA table_info() pseudo-table.
func (d *DBStore) tableHasColumn(ctx context.Context, table, column string) (bool, error) {
	if d.dialect == "postgres" {
		row := d.db.QueryRowContext(ctx,
			`SELECT 1 FROM information_schema.columns
				WHERE table_name = $1 AND column_name = $2 LIMIT 1`,
			table, column)
		var x int
		if err := row.Scan(&x); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}
	rows, err := d.db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (d *DBStore) migrationSQL() []string {
	return []string{
		// users holds first-party humans (role=super_admin/user) AND
		// app-provisioned end-users (role=app_user). The latter are
		// minted by an api_key on behalf of a downstream application;
		// they cannot log in (password_hash='' is rejected by the
		// password login path). apikey_id + external_id together
		// identify "which calling app, which of its end-users", and
		// the partial UNIQUE makes provisioning idempotent on that
		// pair so the same external user always resolves to the same
		// fluctio user_id.
		`CREATE TABLE IF NOT EXISTS users (
			id TEXT PRIMARY KEY,
			username TEXT NOT NULL UNIQUE,
			email TEXT NOT NULL UNIQUE,
			password_hash TEXT NOT NULL DEFAULT '',
			display_name TEXT NOT NULL DEFAULT '',
			role TEXT NOT NULL DEFAULT 'user',
			status TEXT NOT NULL DEFAULT 'active',
			apikey_id TEXT NOT NULL DEFAULT '',
			external_id TEXT NOT NULL DEFAULT '',
			avatar_url TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		// Idempotency lookup for app_user provisioning lives in
		// migrateUsersAppUserCols, not here — on existing installs the
		// CREATE TABLE above is a no-op and the apikey_id column
		// doesn't exist yet, so the index has to wait until the
		// column-add step has run.
		`CREATE TABLE IF NOT EXISTS web_sessions (
			sid TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			expires_at TIMESTAMP NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_web_sessions_user ON web_sessions (user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_web_sessions_expires ON web_sessions (expires_at)`,
		`CREATE TABLE IF NOT EXISTS push_devices (
			user_id TEXT NOT NULL,
			token TEXT NOT NULL,
			platform TEXT NOT NULL DEFAULT 'ios',
			environment TEXT NOT NULL DEFAULT '',
			bundle_id TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (user_id, token)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_push_devices_user ON push_devices (user_id)`,
		// type values: "admin" (single-user mode — every key is
		// owner-level). The column is retained for display continuity.
		`CREATE TABLE IF NOT EXISTS apikeys (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			name TEXT NOT NULL DEFAULT '',
			key_hash TEXT NOT NULL,
			key_prefix TEXT NOT NULL DEFAULT '',
			type TEXT NOT NULL DEFAULT 'agent',
			agent_scope TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_apikeys_user ON apikeys (user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_apikeys_key_hash ON apikeys (key_hash)`,
		`CREATE TABLE IF NOT EXISTS agents (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL DEFAULT '',
			config TEXT NOT NULL DEFAULT '{}',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		// channel / account_id / chat_id together identify the
		// (channel-type, channel-instance, conversation) the session
		// belongs to. Multiple session_keys can share that triple — the
		// active one for IM routing is the row with the latest
		// updated_at, which is what `idx_sessions_chat_active` accelerates.
		// session_key is the per-session opaque id (PK), independent of
		// the triple, so a `/new` command in IM mints a fresh row under
		// the same (channel, account_id, chat_id).
		`CREATE TABLE IF NOT EXISTS sessions (
			user_id TEXT NOT NULL,
			agent_id TEXT NOT NULL,
			session_key TEXT NOT NULL,
			channel TEXT NOT NULL DEFAULT '',
			account_id TEXT NOT NULL DEFAULT '',
			chat_id TEXT NOT NULL DEFAULT '',
			project_id TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			messages TEXT NOT NULL DEFAULT '[]',
			message_count INTEGER NOT NULL DEFAULT 0,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			last_summarized_seq INTEGER NOT NULL DEFAULT 0,
			-- Fork: a session forked from another inherits the parent's
			-- session_messages archive [0..parent_fork_seq] as a prefix
			-- (merged into LLM context + history at read time, never
			-- copied). Empty parent_session_key = a normal non-fork
			-- session; parent_fork_seq is ignored in that case.
			parent_session_key TEXT NOT NULL DEFAULT '',
			parent_fork_seq INTEGER NOT NULL DEFAULT 0,
			-- chat_only: pure-conversation mode for this session. When on,
			-- turns send no tools to the LLM (no function calling at all —
			-- built-ins, MCP, plugins). History replays verbatim; providers
			-- accept tool-trace history without a tools param (verified
			-- against z.ai anthropic-messages and DeepSeek responses APIs).
			chat_only INTEGER NOT NULL DEFAULT 0,
			-- pinned: user-marked "keep at top of the sidebar" flag. Pure
			-- display metadata — the list endpoints order pinned DESC,
			-- updated_at DESC; the agent loop never reads it.
			pinned INTEGER NOT NULL DEFAULT 0,
			-- chatter_user_id is the actual conversation participant. For
			-- web / dashboard chats it equals user_id (= the logged-in
			-- user). For IM channels with per-sender app_users it's the
			-- minted chatter row; user_id remains the channel-owner /
			-- UserSpace owner for backward-compat with admin views that
			-- list "all sessions on my bots". Empty on rows written
			-- before this column existed — readers should COALESCE to
			-- user_id in that case.
			chatter_user_id TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (user_id, agent_id, session_key)
		)`,
		// Index creation is moved to migrateSessionsAddChannelTriple so
		// it runs *after* the column-add ALTERs on legacy databases. If
		// it lived here, an upgrade install would try to create an index
		// referencing columns that the legacy table doesn't have yet.
		// session_messages is the append-only archive of every turn ever
		// written to a session. The sessions row above stores the
		// LLM-facing working set (post-compaction); session_messages
		// stores the original full history so UI / audit / multi-tenant
		// recovery has a source of truth that compaction never touches.
		// seq is a per-session monotonic counter assigned at INSERT time
		// via COALESCE(MAX(seq), -1)+1 so callers don't need a separate
		// SELECT round-trip. Composite PK doubles as the natural order.
		`CREATE TABLE IF NOT EXISTS session_messages (
			user_id TEXT NOT NULL,
			agent_id TEXT NOT NULL,
			session_key TEXT NOT NULL,
			seq INTEGER NOT NULL,
			role TEXT NOT NULL,
			content TEXT NOT NULL DEFAULT '',
			content_parts TEXT NOT NULL DEFAULT '',
			tool_calls TEXT NOT NULL DEFAULT '',
			tool_call_id TEXT NOT NULL DEFAULT '',
			name TEXT NOT NULL DEFAULT '',
			metadata TEXT NOT NULL DEFAULT '',
			thinking TEXT NOT NULL DEFAULT '',
			raw_assistant TEXT NOT NULL DEFAULT '',
			-- origin marks runtime-injected rows (currently only
			-- "goal_context"). Empty = real user / assistant exchange.
			-- WebChatHistory + FTS skip non-empty origin to keep
			-- synthetic prompts out of user-visible / searchable views.
			origin TEXT NOT NULL DEFAULT '',
			-- llm_visible: 1 (default) feeds the LLM working set + summary;
			-- 0 marks runtime-intercepted turns (regex-hook matches with
			-- FeedToLLM=false) that stay in the archive for the web UI but
			-- are filtered out of context/summary/recall queries.
			llm_visible BOOLEAN NOT NULL DEFAULT 1,
			-- rewound: 1 marks a row dropped by an in-place rewind (the
			-- web "resend from here" flow). Tombstoned, never deleted, so
			-- the seq counter never reuses a number — see
			-- RewindSessionMessages.
			rewound BOOLEAN NOT NULL DEFAULT 0,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			-- chatter_user_id mirrors sessions.chatter_user_id — see that
			-- comment for semantics. Stored per row so a per-chatter
			-- query doesn't have to join through sessions.
			chatter_user_id TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (user_id, agent_id, session_key, seq)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_session_messages_lookup ON session_messages (user_id, agent_id, session_key, seq)`,
		// session_events is the real-time event stream the agent emits
		// during a turn (content chunks, tool_call, error, done).
		// Persisted so that a client that refreshes / reconnects
		// mid-turn can resume from its last-seen seq instead of
		// missing the in-flight delta. seq is per-(user, agent,
		// session) and assigned on INSERT via COALESCE(MAX(seq),-1)+1
		// — same pattern as session_messages. Compaction never
		// touches this table; the row only goes away when the parent
		// session is deleted (DeleteSession cascade).
		`CREATE TABLE IF NOT EXISTS session_events (
				user_id TEXT NOT NULL,
				agent_id TEXT NOT NULL,
				session_key TEXT NOT NULL,
				seq INTEGER NOT NULL,
				type TEXT NOT NULL,
				data TEXT NOT NULL DEFAULT '',
				created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
				-- chatter_user_id mirrors sessions.chatter_user_id — see
				-- that comment for semantics.
				chatter_user_id TEXT NOT NULL DEFAULT '',
				PRIMARY KEY (user_id, agent_id, session_key, seq)
			)`,
		`CREATE INDEX IF NOT EXISTS idx_session_events_lookup ON session_events (user_id, agent_id, session_key, seq)`,
		// idx_session_events_created backs the retention sweep's time-based
		// DELETE (specs/2026-07-22-session-events-retention.md). Without it
		// the prune scans the whole table; this index keeps the candidate
		// lookup index-driven.
		`CREATE INDEX IF NOT EXISTS idx_session_events_created ON session_events (created_at)`,
		// agent_files holds the agent's own files: SOUL.md, IDENTITY.md,
		// MEMORY.md, AGENTS.md, BOOTSTRAP.md, etc.
		//
		// user_id splits "agent template" from "per-user override":
		//   user_id='' — shared template, edited by the agent owner via
		//                the Customize page, visible to every chatter
		//                that didn't author their own override
		//   user_id=u_xxx — that user's personal copy (USER.md / MEMORY.md
		//                during chat, or a Personalize-for-me override)
		// Read path picks `user_id IN (chatter, '') ORDER BY user_id DESC
		// LIMIT 1`, so a user-specific row wins and missing rows fall
		// back to the template.
		`CREATE TABLE IF NOT EXISTS agent_files (
			agent_id TEXT NOT NULL,
			user_id TEXT NOT NULL DEFAULT '',
			filename TEXT NOT NULL,
			content TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (agent_id, user_id, filename)
		)`,
		// configs uses (user_id, agent_id) as the ownership pair, matching
		// agent_files / sessions / session_messages / session_events. The
		// older (scope, scope_id) pair is gone — scope was redundant
		// because the (user_id, agent_id) combo already encodes it:
		//   ('', '')   = system / global
		//   (X, '')    = user X's private config
		//   ('', Y)    = agent Y's "official" config (anyone using Y inherits)
		//   (X, Y)     = user X's per-agent override on agent Y — the
		//                multi-tenant case; lets two users sharing a
		//                public agent each bind their own channel.
		`CREATE TABLE IF NOT EXISTS configs (
			id TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			scope TEXT NOT NULL DEFAULT '',
			scope_id TEXT NOT NULL DEFAULT '',
			name TEXT NOT NULL,
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			data TEXT NOT NULL DEFAULT '{}',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE (kind, scope_id, name)
		)`,
		// idx_configs_lookup creation moved to
		// migrateConfigsScopeToUserAgent so it runs after the column-add
		// step on legacy databases (where the columns it references
		// don't exist yet at this point in migrationSQL). Fresh installs
		// hit the IF NOT EXISTS path inside the migrator and still get
		// the index.
		//
		// idx_configs_scope likewise deferred to migrateConfigsMergeScopeID
		// — on legacy databases scope_id does not exist yet at this point.
		cronJobCreateSQL("CREATE TABLE IF NOT EXISTS ", "cron_jobs", d.dialect),
		// idx_cron_jobs_user creation is moved to migrateCronJobsAddUserID
		// so legacy installs hit it after the column-add ALTER. Fresh
		// installs reach the same code path via Migrate's full sweep.
		`CREATE INDEX IF NOT EXISTS idx_cron_jobs_schedule ON cron_jobs (enabled, next_run)`,
		`CREATE INDEX IF NOT EXISTS idx_cron_jobs_agent ON cron_jobs (agent_id)`,
		// Historical name, kept for parity with installs that went through
		// the user_id column drop (which re-created it after its table
		// rebuild). Same column as idx_cron_jobs_agent.
		`CREATE INDEX IF NOT EXISTS idx_cron_jobs_user ON cron_jobs (agent_id)`,
		// projects groups sessions that share a workspace folder. PK
		// matches sessions: a project is "user X's working folder on
		// agent Y", same private-per-user ownership model. The on-disk
		// workspace dir lives at workspaces/<agent>/projects/<pid>/ and
		// is shared by every session whose project_id equals pid; the
		// per-session sessions/<chat>/ subdir is bypassed for project
		// sessions so files persist across chats inside the project.
		`CREATE TABLE IF NOT EXISTS projects (
			user_id TEXT NOT NULL,
			agent_id TEXT NOT NULL,
			project_id TEXT NOT NULL,
			name TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			-- pinned: sidebar display flag, same meaning as sessions.pinned.
			pinned INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (user_id, agent_id, project_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_projects_listing ON projects (agent_id, project_id, updated_at DESC)`,
		// project_runtimes is the live-app layer on top of a project: at
		// most one running instance (long-lived sandbox + dev server +
		// preview URL) per project. Same PK as projects — a runtime is
		// 1:1 with its project and shares its ownership. Kept in a
		// separate table so the existing project feature is untouched;
		// dropping every row here degrades gracefully to "no previews",
		// it never affects chat grouping or workspace files.
		`CREATE TABLE IF NOT EXISTS project_runtimes (
			user_id TEXT NOT NULL,
			agent_id TEXT NOT NULL,
			project_id TEXT NOT NULL,
			template_ref TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'none',
			dev_port INTEGER NOT NULL DEFAULT 0,
			host_port INTEGER NOT NULL DEFAULT 0,
			preview_url TEXT NOT NULL DEFAULT '',
			container_id TEXT NOT NULL DEFAULT '',
			git_ref TEXT NOT NULL DEFAULT '',
			last_error TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (user_id, agent_id, project_id)
		)`,
		// agent_goals backs the /goal feature: one persistent objective
		// per (agent, session). The UNIQUE (agent_id, session_key)
		// constraint is the source of truth for "this session already
		// has a goal" — CreateGoal translates the conflict into
		// ErrGoalAlreadyExists.
		`CREATE TABLE IF NOT EXISTS agent_goals (
			id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			session_key TEXT NOT NULL,
			owner_user_id TEXT NOT NULL,
			-- Routing tuple, stamped at create time so a continuation
			-- can publish onto the same bus address the original turn
			-- arrived on. Mirrors cron_jobs' channel/chat_id columns.
			channel TEXT NOT NULL DEFAULT '',
			account_id TEXT NOT NULL DEFAULT '',
			chat_id TEXT NOT NULL DEFAULT '',
			project_id TEXT NOT NULL DEFAULT '',
			objective TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			token_budget BIGINT,
			tokens_used BIGINT NOT NULL DEFAULT 0,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_goals_session ON agent_goals (agent_id, session_key)`,
		// researches / research_nodes back the per-agent research-canvas
		// module: one knowledge-map exploration per row, grown from a root
		// question into a tree of researched nodes (parent_id NULL = root).
		// Standalone surface, deliberately not keyed to sessions — the
		// canvas page reads the whole node list and builds the tree
		// client-side from parent_id. status: running (turn in flight),
		// done, failed (error carries the reason). options_json /
		// sources_json are filled by FinishResearchNode after the turn.
		`CREATE TABLE IF NOT EXISTS researches (
			id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			question TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_researches_listing ON researches (agent_id, updated_at DESC)`,
		`CREATE TABLE IF NOT EXISTS research_nodes (
			id TEXT PRIMARY KEY,
			research_id TEXT NOT NULL,
			agent_id TEXT NOT NULL,
			parent_id TEXT,
			question TEXT NOT NULL,
			answer_md TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL DEFAULT '',
			options_json TEXT NOT NULL DEFAULT '',
			sources_json TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'running',
			error TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_research_nodes_tree ON research_nodes (agent_id, research_id)`,
		// token_usage_daily is the per-(day, user, agent, session,
		// provider, model) counter behind the admin Usage dashboard.
		// Every successful LLM Chat / ChatStream lands one row via
		// UPSERT — see internal/usage.SQLMeter. Empty user_id is
		// preserved on write (admin-owned or cron-fired agents) and
		// rendered as "system" in the UI. Provider is the per-agent
		// override key (e.g. "anthropic-messages"); "" means the agent
		// used the shared provider with no override. The PK is the
		// six-tuple so GROUP BY any subset rolls up cleanly without
		// extra indexing.
		`CREATE TABLE IF NOT EXISTS token_usage_daily (
			day DATE NOT NULL,
			user_id TEXT NOT NULL DEFAULT '',
			agent_id TEXT NOT NULL DEFAULT '',
			session_key TEXT NOT NULL DEFAULT '',
			provider TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			input_tokens BIGINT NOT NULL DEFAULT 0,
			output_tokens BIGINT NOT NULL DEFAULT 0,
			cache_read_tokens BIGINT NOT NULL DEFAULT 0,
			cache_create_tokens BIGINT NOT NULL DEFAULT 0,
			request_count BIGINT NOT NULL DEFAULT 0,
			channel TEXT NOT NULL DEFAULT '',
			chatter_user_id TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (day, user_id, agent_id, session_key, provider, model)
		)`,
		// Range scans on day are the dominant query (24h/7d/30d filter)
		// — the PK starts with day so SQLite/Postgres both use it without
		// a secondary index. The extra indexes below speed up
		// non-time-prefixed lookups (e.g. "all rows for agent X across
		// all time") when the table grows.
		`CREATE INDEX IF NOT EXISTS idx_token_usage_agent ON token_usage_daily (agent_id, day)`,
		`CREATE INDEX IF NOT EXISTS idx_token_usage_user ON token_usage_daily (user_id, day)`,
		// quotas stores per-user monthly token/request ceilings set by
		// upstream SaaS apps (e.g. weclaw) via PUT /v1/quota. The agent
		// loop checks this before every LLM call so channel messages
		// that arrive when the user is over-limit get a friendly
		// rejection. One row per user_id; UPSERT on write.
		`CREATE TABLE IF NOT EXISTS quotas (
			user_id TEXT NOT NULL PRIMARY KEY,
			monthly_token_limit BIGINT NOT NULL DEFAULT 0,
			monthly_request_limit BIGINT NOT NULL DEFAULT 0,
			reset_day INTEGER NOT NULL DEFAULT 1,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		// token_usage_log is the append-only per-LLM-call audit trail.
		// Unlike token_usage_daily (which UPSERTs into daily buckets),
		// this table INSERTs one row per provider.Chat / ChatStream
		// call so upstream SaaS apps can show "this message cost N
		// tokens" in their billing UI. session_key + created_at let
		// callers correlate with session_messages for a full picture.
		// No AUTOINCREMENT — SQLite rowid alias auto-increments;
		// Postgres uses GENERATED BY DEFAULT on the INTEGER PRIMARY KEY.
		`CREATE TABLE IF NOT EXISTS token_usage_log (
			user_id TEXT NOT NULL DEFAULT '',
			agent_id TEXT NOT NULL DEFAULT '',
			session_key TEXT NOT NULL DEFAULT '',
			provider TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			input_tokens BIGINT NOT NULL DEFAULT 0,
			output_tokens BIGINT NOT NULL DEFAULT 0,
			cache_read_tokens BIGINT NOT NULL DEFAULT 0,
			cache_create_tokens BIGINT NOT NULL DEFAULT 0,
			duration_ms BIGINT NOT NULL DEFAULT 0,
			channel TEXT NOT NULL DEFAULT '',
			chatter_user_id TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_token_usage_log_user ON token_usage_log (user_id, created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_token_usage_log_session ON token_usage_log (user_id, agent_id, session_key)`,
		// llm_call_diag is the per-LLM-call diagnostic trail (distinct from
		// token_usage_log's billing role): records BOTH successful and FAILED
		// calls with status / http_status / error / tool_call fingerprints so
		// agent failures are attributable. No user_id column (single-user) so
		// the flatten migrations leave it untouched. Short-lived — pruned by
		// runLLMCallDiagRetention. See specs/2026-07-22-llm-call-observability.md.
		`CREATE TABLE IF NOT EXISTS llm_call_diag (
			id INTEGER PRIMARY KEY,
			agent_id TEXT NOT NULL DEFAULT '',
			session_key TEXT NOT NULL DEFAULT '',
			provider TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT '',
			http_status INTEGER NOT NULL DEFAULT 0,
			error_msg TEXT NOT NULL DEFAULT '',
			duration_ms BIGINT NOT NULL DEFAULT 0,
			tool_call_count INTEGER NOT NULL DEFAULT 0,
			response_chars INTEGER NOT NULL DEFAULT 0,
			request_msg_count INTEGER NOT NULL DEFAULT 0,
			has_image INTEGER NOT NULL DEFAULT 0,
			input_tokens BIGINT NOT NULL DEFAULT 0,
			output_tokens BIGINT NOT NULL DEFAULT 0,
			cache_read_tokens BIGINT NOT NULL DEFAULT 0,
			cache_creation_tokens BIGINT NOT NULL DEFAULT 0,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_llm_call_diag_created ON llm_call_diag (created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_llm_call_diag_status ON llm_call_diag (status, created_at)`,
		// channel_leases gates polling / persistent-connection channel
		// adapters (WeChat, Telegram, Discord, Slack, Feishu long-conn)
		// to one process at a time. Without it, two cloud replicas
		// sharing the same bot token would both long-poll the upstream
		// server and the user would receive every reply twice. The
		// leaseholder renews periodically; on crash the lease expires
		// and another instance takes over. See channels.Manager and
		// channels.runWithLease.
		`CREATE TABLE IF NOT EXISTS channel_leases (
			channel TEXT NOT NULL,
			account_id TEXT NOT NULL,
			holder_id TEXT NOT NULL,
			expires_at TIMESTAMP NOT NULL,
			PRIMARY KEY (channel, account_id)
		)`,
		// channels is the dedicated IM bot binding table. Extracted from
		// configs (kind='channel') so channel entities have their own
		// lifecycle, credentials, and routing independent of config rows.
		`CREATE TABLE IF NOT EXISTS channels (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL DEFAULT '',
			agent_id TEXT NOT NULL DEFAULT '',
			type TEXT NOT NULL,
			account_id TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			bot_token TEXT NOT NULL DEFAULT '',
			base_url TEXT NOT NULL DEFAULT '',
			platform_user_id TEXT NOT NULL DEFAULT '',
			shared_identity INTEGER NOT NULL DEFAULT 0,
			data TEXT NOT NULL DEFAULT '{}',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE (type, account_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_channels_user ON channels (user_id, agent_id)`,
		// Regex Hooks: per-agent message interception rules that bypass
		// the LLM and execute a CLI command instead.
		`CREATE TABLE IF NOT EXISTS agent_regex_hooks (
			id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			name TEXT NOT NULL,
			pattern TEXT NOT NULL,
			cli_command TEXT NOT NULL,
			sort_order INTEGER NOT NULL DEFAULT 0,
			continue_on_match BOOLEAN NOT NULL DEFAULT FALSE,
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			show_error BOOLEAN NOT NULL DEFAULT TRUE,
			error_message TEXT NOT NULL DEFAULT '',
			-- feed_to_llm: when false (default) a matched hook's exchange
			-- is written to session_messages with llm_visible=0 so it
			-- shows in web history but stays out of the LLM working set.
			feed_to_llm BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_regex_hooks_agent ON agent_regex_hooks (agent_id, sort_order)`,
		// file_shares backs capability-limited public links to single
		// workspace files (GET /f/{token}, no auth). One row per link; the
		// random token is the only credential and carries no path/agent
		// information. path is the agent-root store key (including the
		// sessions/<sid>/ or projects/<pid>/ prefix) so the file server
		// resolves it via workspaceStore.Get(agentID, "", "", path).
		// expires_at NULL = permanent; max_uses 0 = unlimited; both are
		// enforced in ConsumeFileShare's single conditional UPDATE.
		`CREATE TABLE IF NOT EXISTS file_shares (
			token TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			path TEXT NOT NULL,
			created_by TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			expires_at TIMESTAMP NULL,
			max_uses INTEGER NOT NULL DEFAULT 0,
			use_count INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_file_shares_agent ON file_shares (agent_id)`,
		`CREATE INDEX IF NOT EXISTS idx_file_shares_expires ON file_shares (expires_at)`,
	}
}

func (d *DBStore) Close() error {
	return d.db.Close()
}

// ph returns the correct placeholder for the dialect.
// rowidCol returns the physical row identifier for bounded-delete /
// order-by-subquery patterns. SQLite exposes rowid on ordinary tables;
// Postgres has none but provides ctid, which serves the same role here
// (migrateFlattenUserData already uses ctid for the same reason).
func (d *DBStore) rowidCol() string {
	if d.dialect == "postgres" {
		return "ctid"
	}
	return "rowid"
}

// adaptDDL translates SQLite-isms in hand-written DDL to the active
// dialect. Postgres rejects AUTOINCREMENT (use BIGSERIAL) and BLOB (use
// BYTEA); both appear throughout the hand-maintained migration statements,
// which is what made a fresh Postgres install fail Migrate on the kb/wiki
// and cards tables. Everything else in those statements is compatible.
// No-op on SQLite. Scanning/parameterizing works unchanged: []byte maps to
// BYTEA, and BIGSERIAL ids scan into int64 like INTEGER PRIMARY KEY did.
func (d *DBStore) adaptDDL(stmt string) string {
	if d.dialect != "postgres" {
		return stmt
	}
	stmt = strings.ReplaceAll(stmt, "INTEGER PRIMARY KEY AUTOINCREMENT", "BIGSERIAL PRIMARY KEY")
	stmt = strings.ReplaceAll(stmt, " BLOB", " BYTEA")
	return stmt
}

func (d *DBStore) ph(n int) string {
	if d.dialect == "postgres" {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

// Ph is the exported form of ph for packages that build their own SQL
// against a DBStore (cardsgen run markers, gateway card-push markers) —
// one dialect dispatcher instead of per-caller closures.
func (d *DBStore) Ph(n int) string { return d.ph(n) }

// scanErr wraps sql.ErrNoRows in our public ErrNotFound.
func scanErr(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// --- Users ---

// userColumns is the canonical select list — keep ordering aligned with
// the Scan calls below so adding a column means editing both lines.
const userColumns = `id, username, email, password_hash, display_name, role, status, apikey_id, external_id, avatar_url, created_at, updated_at, owner_user_id`

func scanUser(scanner interface{ Scan(dest ...any) error }) (*UserRecord, error) {
	var u UserRecord
	if err := scanner.Scan(&u.ID, &u.Username, &u.Email, &u.PasswordHash, &u.DisplayName, &u.Role, &u.Status, &u.APIKeyID, &u.ExternalID, &u.AvatarURL, &u.CreatedAt, &u.UpdatedAt, &u.OwnerUserID); err != nil {
		return nil, err
	}
	return &u, nil
}

func (d *DBStore) CreateUser(ctx context.Context, u *UserRecord) error {
	now := time.Now().UTC()
	if u.CreatedAt.IsZero() {
		u.CreatedAt = now
	}
	u.UpdatedAt = now
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`INSERT INTO users (id, username, email, password_hash, display_name, role, status, apikey_id, external_id, avatar_url, created_at, updated_at, owner_user_id)
			VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)`,
			d.ph(1), d.ph(2), d.ph(3), d.ph(4), d.ph(5), d.ph(6), d.ph(7), d.ph(8), d.ph(9), d.ph(10), d.ph(11), d.ph(12), d.ph(13)),
		u.ID, u.Username, u.Email, u.PasswordHash, u.DisplayName, u.Role, u.Status, u.APIKeyID, u.ExternalID, u.AvatarURL, u.CreatedAt, u.UpdatedAt, u.OwnerUserID)
	return err
}

func (d *DBStore) GetUser(ctx context.Context, id string) (*UserRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT `+userColumns+` FROM users WHERE id = %s`, d.ph(1)), id)
	u, err := scanUser(row)
	if err != nil {
		return nil, scanErr(err)
	}
	return u, nil
}

func (d *DBStore) GetUserByLogin(ctx context.Context, usernameOrEmail string) (*UserRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT `+userColumns+` FROM users WHERE username = %s OR email = %s LIMIT 1`, d.ph(1), d.ph(2)),
		usernameOrEmail, usernameOrEmail)
	u, err := scanUser(row)
	if err != nil {
		return nil, scanErr(err)
	}
	return u, nil
}

// GetUserByExternal looks up an app_user/chatter by (owner_user_id, external_id).
// Returns ErrNotFound when nothing matches — used by the lazy-mint
// flow on api_key chat calls and by the explicit provisioning endpoint
// to make creation idempotent on re-entry.
func (d *DBStore) GetUserByExternal(ctx context.Context, ownerUserID, externalID string) (*UserRecord, error) {
	if ownerUserID == "" || externalID == "" {
		return nil, ErrNotFound
	}
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT `+userColumns+` FROM users WHERE owner_user_id = %s AND external_id = %s ORDER BY created_at ASC LIMIT 1`,
			d.ph(1), d.ph(2)),
		ownerUserID, externalID)
	u, err := scanUser(row)
	if err != nil {
		return nil, scanErr(err)
	}
	return u, nil
}

// GetUserByExternalSuffix looks up an app_user/chatter by owner + external_id
// suffix match. Used by resolveChatter to find legacy chatter rows whose
// external_id is "channel:accountID:platformUserID" when only
// "channel:" and ":platformUserID" are known (accountID changed on bot
// reconnect). Returns the most recently created match.
func (d *DBStore) GetUserByExternalSuffix(ctx context.Context, ownerUserID, prefix, suffix string) (*UserRecord, error) {
	if ownerUserID == "" || prefix == "" || suffix == "" {
		return nil, ErrNotFound
	}
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT `+userColumns+` FROM users
			WHERE owner_user_id = %s AND external_id LIKE %s AND external_id LIKE %s
			ORDER BY created_at DESC LIMIT 1`,
			d.ph(1), d.ph(2), d.ph(3)),
		ownerUserID, prefix+"%", "%"+suffix)
	u, err := scanUser(row)
	if err != nil {
		return nil, scanErr(err)
	}
	return u, nil
}

func (d *DBStore) ListUsers(ctx context.Context) ([]UserRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT `+userColumns+` FROM users ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserRecord
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

func (d *DBStore) UpdateUser(ctx context.Context, u *UserRecord) error {
	u.UpdatedAt = time.Now().UTC()
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`UPDATE users SET username = %s, email = %s, password_hash = %s, display_name = %s,
			role = %s, status = %s, avatar_url = %s, updated_at = %s WHERE id = %s`,
			d.ph(1), d.ph(2), d.ph(3), d.ph(4), d.ph(5), d.ph(6), d.ph(7), d.ph(8), d.ph(9)),
		u.Username, u.Email, u.PasswordHash, u.DisplayName, u.Role, u.Status, u.AvatarURL, u.UpdatedAt, u.ID)
	return err
}

func (d *DBStore) DeleteUser(ctx context.Context, id string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// First, find every agent owned by this user — we'll cascade through
	// per-agent state (cron, agent_files, sessions, configs) before
	// dropping the agents themselves.
	rows, err := tx.QueryContext(ctx,
		fmt.Sprintf("SELECT id FROM agents WHERE user_id = %s", d.ph(1)), id)
	if err != nil {
		return err
	}
	var ownedAgents []string
	for rows.Next() {
		var aid string
		if err := rows.Scan(&aid); err != nil {
			rows.Close()
			return err
		}
		ownedAgents = append(ownedAgents, aid)
	}
	rows.Close()
	for _, aid := range ownedAgents {
		for _, t := range []string{"agent_files", "sessions", "session_messages", "session_events", "cron_jobs"} {
			if _, err := tx.ExecContext(ctx,
				fmt.Sprintf("DELETE FROM %s WHERE agent_id = %s", t, d.ph(1)), aid); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf("DELETE FROM configs WHERE scope_id = %s OR scope_id LIKE %s", d.ph(1), d.ph(2)),
			aid, "%/"+aid); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf("DELETE FROM agents WHERE user_id = %s", d.ph(1)), id); err != nil {
		return err
	}
	// Per-user state that's not agent-scoped (agent_files is now agent-only).
	// Filter by actual column presence: the ownership flatten drops user_id
	// from some of these tables on legacy databases.
	withUID, err := d.tablesWithUserID(ctx, []string{"web_sessions", "apikeys", "sessions", "session_messages", "session_events"})
	if err != nil {
		return err
	}
	for _, t := range withUID {
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf("DELETE FROM %s WHERE user_id = %s", t, d.ph(1)), id); err != nil {
			return err
		}
	}
	// Drop this user's scoped config rows. configs has no user_id column —
	// user-scoped rows carry the user id in scope_id. (agent-scoped rows
	// use scope_id=agent_id, which can't collide with a user id.)
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf("DELETE FROM configs WHERE scope_id = %s", d.ph(1)), id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf("DELETE FROM users WHERE id = %s", d.ph(1)), id); err != nil {
		return err
	}
	return tx.Commit()
}

// tablesWithUserID filters the given tables down to those that actually
// have a user_id column in the current database. The ownership flatten
// drops user_id from several tables on legacy databases (agent_files,
// sessions, session_messages, session_events, cron_jobs,
// conversation_summaries), while fresh installs still create them with
// the column — DeleteUser and ReassignUserData must not emit SQL that
// references a dropped column, or boot-time single-owner enforcement
// fails outright on every flattened install.
func (d *DBStore) tablesWithUserID(ctx context.Context, tables []string) ([]string, error) {
	var out []string
	for _, t := range tables {
		has, err := d.tableHasColumn(ctx, t, "user_id")
		if err != nil {
			return nil, err
		}
		if has {
			out = append(out, t)
		}
	}
	return out, nil
}

func (d *DBStore) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// ReassignUserData repoints every owner-scoped row from fromID to toID. Used
// by single-owner enforcement at boot to merge a surplus super-admin into
// the configured owner before deleting the surplus row. Only owner-dimension
// columns move: user_id on owner-scoped tables, owner_user_id on agent_goals
// (agent owner) and users (chatter→owner pointer). chatter_user_id /
// platform_user_id are end-user identities and are deliberately left alone.
//
// Wrapped in one transaction so a mid-way failure rolls back cleanly instead
// of leaving half-migrated ownership.
func (d *DBStore) ReassignUserData(ctx context.Context, fromID, toID string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Filter by actual column presence: the ownership flatten drops
	// user_id from several of these tables on legacy databases, and an
	// UPDATE referencing the dropped column would abort the boot-time
	// merge before it starts.
	withUID, err := d.tablesWithUserID(ctx, []string{
		"web_sessions", "push_devices", "apikeys", "agents",
		"sessions", "session_messages", "session_events",
		"agent_files", "cron_jobs", "projects", "project_runtimes",
		"token_usage_daily", "quotas", "token_usage_log",
		"channels", "conversation_summaries",
	})
	if err != nil {
		return err
	}
	for _, t := range withUID {
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf("UPDATE %s SET user_id = %s WHERE user_id = %s", t, d.ph(1), d.ph(2)),
			toID, fromID); err != nil {
			return err
		}
	}
	// configs has no user_id column; user-scoped rows carry the user id in
	// scope_id. (agent-scoped rows use scope_id=agent_id, which never
	// collides with a user id thanks to the u_/agt_ prefix split, so this
	// UPDATE only touches the user-scoped rows we want to move.)
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf("UPDATE configs SET scope_id = %s WHERE scope_id = %s", d.ph(1), d.ph(2)),
		toID, fromID); err != nil {
		return err
	}
	for _, t := range []string{"agent_goals", "users"} {
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf("UPDATE %s SET owner_user_id = %s WHERE owner_user_id = %s", t, d.ph(1), d.ph(2)),
			toID, fromID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// --- Web sessions ---

func (d *DBStore) CreateWebSession(ctx context.Context, s *WebSessionRecord) error {
	if s.CreatedAt.IsZero() {
		s.CreatedAt = time.Now().UTC()
	}
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`INSERT INTO web_sessions (sid, user_id, created_at, expires_at) VALUES (%s, %s, %s, %s)`,
			d.ph(1), d.ph(2), d.ph(3), d.ph(4)),
		s.SID, s.UserID, s.CreatedAt, s.ExpiresAt)
	return err
}

func (d *DBStore) GetWebSession(ctx context.Context, sid string) (*WebSessionRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT sid, user_id, created_at, expires_at FROM web_sessions WHERE sid = %s`, d.ph(1)), sid)
	var s WebSessionRecord
	if err := row.Scan(&s.SID, &s.UserID, &s.CreatedAt, &s.ExpiresAt); err != nil {
		return nil, scanErr(err)
	}
	return &s, nil
}

func (d *DBStore) DeleteWebSession(ctx context.Context, sid string) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM web_sessions WHERE sid = %s`, d.ph(1)), sid)
	return err
}

// DeleteWebSessionsByUserExcept drops every session for userID except
// keepSID ("" drops all). Password changes call it so other devices'
// cookies die with the old credential.
func (d *DBStore) DeleteWebSessionsByUserExcept(ctx context.Context, userID, keepSID string) error {
	if keepSID != "" {
		_, err := d.db.ExecContext(ctx,
			fmt.Sprintf(`DELETE FROM web_sessions WHERE user_id = %s AND sid != %s`, d.ph(1), d.ph(2)),
			userID, keepSID)
		return err
	}
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM web_sessions WHERE user_id = %s`, d.ph(1)),
		userID)
	return err
}

func (d *DBStore) DeleteExpiredWebSessions(ctx context.Context, before time.Time) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM web_sessions WHERE expires_at < %s`, d.ph(1)), before)
	return err
}

// --- File shares (public /f/{token} links) ---

func (d *DBStore) CreateFileShare(ctx context.Context, rec *FileShareRecord) error {
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	// expires_at NULL = permanent: pass a nil-typed value, not a zero
	// time.Time, so the driver writes SQL NULL.
	var expires any
	if rec.ExpiresAt != nil {
		expires = *rec.ExpiresAt
	}
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`INSERT INTO file_shares (token, agent_id, path, created_by, created_at, expires_at, max_uses, use_count)
			VALUES (%s, %s, %s, %s, %s, %s, %s, %s)`,
			d.ph(1), d.ph(2), d.ph(3), d.ph(4), d.ph(5), d.ph(6), d.ph(7), d.ph(8)),
		rec.Token, rec.AgentID, rec.Path, rec.CreatedBy, rec.CreatedAt, expires, rec.MaxUses, rec.UseCount)
	return err
}

func (d *DBStore) GetFileShare(ctx context.Context, token string) (*FileShareRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT token, agent_id, path, created_by, created_at, expires_at, max_uses, use_count FROM file_shares WHERE token = %s`, d.ph(1)),
		token)
	rec, err := scanFileShare(row)
	if err != nil {
		return nil, scanErr(err)
	}
	return rec, nil
}

// ConsumeFileShare atomically bumps use_count for a share that is both
// unexpired and under its use limit, and returns the updated row. The
// expiry + limit guards live in the same conditional UPDATE as the
// increment, so an expired share never burns a use and concurrent readers
// can never exceed max_uses (SQLite serialises on the single write conn;
// Postgres row-locks the row). RowsAffected==0 falls back to a read to
// distinguish ErrNotFound from ErrFileShareExhausted.
func (d *DBStore) ConsumeFileShare(ctx context.Context, token string, now time.Time) (*FileShareRecord, error) {
	res, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`UPDATE file_shares SET use_count = use_count + 1
			WHERE token = %s AND (max_uses = 0 OR use_count < max_uses) AND (expires_at IS NULL OR expires_at > %s)`,
			d.ph(1), d.ph(2)),
		token, now)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		rec, rerr := d.GetFileShare(ctx, token)
		if rerr != nil {
			return nil, rerr // ErrNotFound (or scan failure)
		}
		return rec, ErrFileShareExhausted
	}
	return d.GetFileShare(ctx, token)
}

func (d *DBStore) ListFileSharesByAgent(ctx context.Context, agentID string) ([]FileShareRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT token, agent_id, path, created_by, created_at, expires_at, max_uses, use_count
			FROM file_shares WHERE agent_id = %s ORDER BY created_at DESC`, d.ph(1)),
		agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileShareRecord
	for rows.Next() {
		rec, err := scanFileShare(rows)
		if err != nil {
			return nil, scanErr(err)
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

func (d *DBStore) DeleteFileShare(ctx context.Context, token string) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM file_shares WHERE token = %s`, d.ph(1)), token)
	return err
}

// scanFileShare reads one file_shares row from a *sql.Row or *sql.Rows
// (both satisfy the shared Scan method set).
func scanFileShare(sc interface{ Scan(dest ...any) error }) (*FileShareRecord, error) {
	var rec FileShareRecord
	var expires sql.NullTime
	if err := sc.Scan(&rec.Token, &rec.AgentID, &rec.Path, &rec.CreatedBy, &rec.CreatedAt, &expires, &rec.MaxUses, &rec.UseCount); err != nil {
		return nil, err
	}
	if expires.Valid {
		t := expires.Time
		rec.ExpiresAt = &t
	}
	return &rec, nil
}

// PruneExpiredFileShares deletes file_shares rows past their expires_at, in
// bounded batches. Permanent rows (expires_at NULL) are never touched.
// Deliberately not on the store.Store interface — the retention sweep
// reaches it via a *DBStore type assertion (see
// gateway_fileshare_retention.go), same pattern as PruneSessionEvents.
func (d *DBStore) PruneExpiredFileShares(ctx context.Context, before time.Time, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = 500
	}
	var total int64
	for {
		res, err := d.db.ExecContext(ctx,
			fmt.Sprintf(`DELETE FROM file_shares
				WHERE token IN (
					SELECT token FROM file_shares
					WHERE expires_at IS NOT NULL AND expires_at < %s
					LIMIT %s
				)`, d.ph(1), d.ph(2)),
			before, batchSize)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n < int64(batchSize) {
			break
		}
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		default:
		}
	}
	return total, nil
}

// --- Mobile push devices ---

func (d *DBStore) SavePushDevice(ctx context.Context, dev *PushDeviceRecord) error {
	if dev == nil {
		return errors.New("store: push device is nil")
	}
	if dev.UserID == "" || dev.Token == "" {
		return errors.New("store: push device requires user_id and token")
	}
	now := time.Now().UTC()
	if dev.CreatedAt.IsZero() {
		dev.CreatedAt = now
	}
	dev.UpdatedAt = now
	if d.dialect == "postgres" {
		_, err := d.db.ExecContext(ctx,
			`INSERT INTO push_devices (user_id, token, platform, environment, bundle_id, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)
			 ON CONFLICT (user_id, token) DO UPDATE SET
			   platform=$3, environment=$4, bundle_id=$5, updated_at=$7`,
			dev.UserID, dev.Token, dev.Platform, dev.Environment, dev.BundleID, dev.CreatedAt, dev.UpdatedAt)
		return err
	}
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO push_devices (user_id, token, platform, environment, bundle_id, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (user_id, token) DO UPDATE SET
		   platform=excluded.platform, environment=excluded.environment, bundle_id=excluded.bundle_id, updated_at=excluded.updated_at`,
		dev.UserID, dev.Token, dev.Platform, dev.Environment, dev.BundleID, dev.CreatedAt, dev.UpdatedAt)
	return err
}

func (d *DBStore) DeletePushDevice(ctx context.Context, userID, token string) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM push_devices WHERE user_id = %s AND token = %s`, d.ph(1), d.ph(2)),
		userID, token)
	return err
}

func (d *DBStore) ListPushDevices(ctx context.Context, userID string) ([]PushDeviceRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT user_id, token, platform, environment, bundle_id, created_at, updated_at FROM push_devices WHERE user_id = %s ORDER BY updated_at DESC`, d.ph(1)),
		userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PushDeviceRecord, 0)
	for rows.Next() {
		var dev PushDeviceRecord
		if err := rows.Scan(&dev.UserID, &dev.Token, &dev.Platform, &dev.Environment, &dev.BundleID, &dev.CreatedAt, &dev.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, dev)
	}
	return out, rows.Err()
}

// parseAgentScope decodes the agent_scope column (comma-separated agent
// ids). Empty string → nil, meaning "all agents" (the default).
func parseAgentScope(v string) []string {
	if v == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// formatAgentScope encodes a scope slice back into the column form.
func formatAgentScope(ids []string) string {
	return strings.Join(ids, ",")
}

// --- API keys ---

func (d *DBStore) ListAPIKeys(ctx context.Context, userID string) ([]APIKeyRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT id, user_id, name, key_hash, key_prefix, type, agent_scope, created_at FROM apikeys WHERE user_id = %s ORDER BY created_at`, d.ph(1)),
		userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIKeyRecord
	for rows.Next() {
		var ak APIKeyRecord
		var scope string
		if err := rows.Scan(&ak.ID, &ak.UserID, &ak.Name, &ak.KeyHash, &ak.KeyPrefix, &ak.Type, &scope, &ak.CreatedAt); err != nil {
			return nil, err
		}
		ak.AgentIDs = parseAgentScope(scope)
		out = append(out, ak)
	}
	return out, rows.Err()
}

func (d *DBStore) GetAPIKey(ctx context.Context, id string) (*APIKeyRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT id, user_id, name, key_hash, key_prefix, type, agent_scope, created_at FROM apikeys WHERE id = %s`, d.ph(1)), id)
	var ak APIKeyRecord
	var scope string
	if err := row.Scan(&ak.ID, &ak.UserID, &ak.Name, &ak.KeyHash, &ak.KeyPrefix, &ak.Type, &scope, &ak.CreatedAt); err != nil {
		return nil, scanErr(err)
	}
	ak.AgentIDs = parseAgentScope(scope)
	return &ak, nil
}

func (d *DBStore) CreateAPIKey(ctx context.Context, ak *APIKeyRecord) error {
	if ak.CreatedAt.IsZero() {
		ak.CreatedAt = time.Now().UTC()
	}
	if ak.Type == "" {
		ak.Type = "agent"
	}
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`INSERT INTO apikeys (id, user_id, name, key_hash, key_prefix, type, agent_scope, created_at) VALUES (%s, %s, %s, %s, %s, %s, %s, %s)`,
			d.ph(1), d.ph(2), d.ph(3), d.ph(4), d.ph(5), d.ph(6), d.ph(7), d.ph(8)),
		ak.ID, ak.UserID, ak.Name, ak.KeyHash, ak.KeyPrefix, ak.Type, formatAgentScope(ak.AgentIDs), ak.CreatedAt)
	return err
}

func (d *DBStore) DeleteAPIKey(ctx context.Context, id string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM apikeys WHERE id = %s`, d.ph(1)), id); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DBStore) RotateAPIKey(ctx context.Context, id, keyHash, keyPrefix string) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`UPDATE apikeys SET key_hash = %s, key_prefix = %s WHERE id = %s`,
			d.ph(1), d.ph(2), d.ph(3)),
		keyHash, keyPrefix, id)
	return err
}

func (d *DBStore) LookupAPIKeyByHash(ctx context.Context, keyHash string) (*APIKeyRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT id, user_id, name, key_hash, key_prefix, type, agent_scope, created_at FROM apikeys WHERE key_hash = %s`, d.ph(1)),
		keyHash)
	var ak APIKeyRecord
	var scope string
	if err := row.Scan(&ak.ID, &ak.UserID, &ak.Name, &ak.KeyHash, &ak.KeyPrefix, &ak.Type, &scope, &ak.CreatedAt); err != nil {
		return nil, scanErr(err)
	}
	ak.AgentIDs = parseAgentScope(scope)
	return &ak, nil
}

// --- Agents ---

const agentSelectCols = `id, name, config, created_at, updated_at`

func (d *DBStore) ListAgents(ctx context.Context, ownerUserID string) ([]AgentRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT `+agentSelectCols+` FROM agents ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAgents(rows)
}

func (d *DBStore) GetAgent(ctx context.Context, agentID string) (*AgentRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT `+agentSelectCols+` FROM agents WHERE id = %s`, d.ph(1)), agentID)
	var ag AgentRecord
	var cfgStr string
	if err := row.Scan(&ag.ID, &ag.Name, &cfgStr, &ag.CreatedAt, &ag.UpdatedAt); err != nil {
		return nil, scanErr(err)
	}
	json.Unmarshal([]byte(cfgStr), &ag.Config)
	return &ag, nil
}

func (d *DBStore) SaveAgent(ctx context.Context, agent *AgentRecord) error {
	if agent.ID == "" {
		return errors.New("store: agent.id is required")
	}
	cfgData, _ := json.Marshal(agent.Config)
	now := time.Now().UTC()
	if agent.CreatedAt.IsZero() {
		agent.CreatedAt = now
	}
	agent.UpdatedAt = now
	if d.dialect == "postgres" {
		_, err := d.db.ExecContext(ctx,
			`INSERT INTO agents (id, name, config, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (id) DO UPDATE
				SET name=$2, config=$3, updated_at=$5`,
			agent.ID, agent.Name, string(cfgData), agent.CreatedAt, agent.UpdatedAt)
		return err
	}
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO agents (id, name, config, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET
			  name=excluded.name,
			  config=excluded.config,
			  updated_at=excluded.updated_at`,
		agent.ID, agent.Name, string(cfgData), agent.CreatedAt, agent.UpdatedAt)
	return err
}

func (d *DBStore) DeleteAgent(ctx context.Context, agentID string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, t := range []string{
		"agent_files",
		"agent_file_revisions",
		"sessions",
		"session_messages",
		"session_events",
		"cron_jobs",
		"projects",
		"project_runtimes",
		"agent_goals",
		"researches",
		"research_nodes",
	} {
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`DELETE FROM %s WHERE agent_id = %s`, t, d.ph(1)), agentID); err != nil {
			return err
		}
	}
	// Drop every config row pointing at this agent — official agent rows
	// (scope_id=X) and per-user agent overrides (scope_id=user/X).
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM configs WHERE scope_id = %s OR scope_id LIKE %s`, d.ph(1), d.ph(2)),
		agentID, "%/"+agentID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM agents WHERE id = %s`, d.ph(1)), agentID); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DBStore) ListAllAgents(ctx context.Context) ([]AgentRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT `+agentSelectCols+` FROM agents ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAgents(rows)
}

func scanAgents(rows *sql.Rows) ([]AgentRecord, error) {
	var out []AgentRecord
	for rows.Next() {
		var ag AgentRecord
		var cfgStr string
		if err := rows.Scan(&ag.ID, &ag.Name, &cfgStr, &ag.CreatedAt, &ag.UpdatedAt); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(cfgStr), &ag.Config)
		out = append(out, ag)
	}
	return out, rows.Err()
}

// --- Sessions ---

func (d *DBStore) GetSession(ctx context.Context, agentID, sessionKey string) (*SessionRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT messages, channel, account_id, chat_id, project_id, updated_at, last_summarized_seq, parent_session_key, parent_fork_seq FROM sessions WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2)),
		agentID, sessionKey)
	var msgsStr string
	var rec SessionRecord
	if err := row.Scan(&msgsStr, &rec.Channel, &rec.AccountID, &rec.ChatID, &rec.ProjectID, &rec.UpdatedAt, &rec.LastSummarizedSeq, &rec.ParentSessionKey, &rec.ParentForkSeq); err != nil {
		return nil, scanErr(err)
	}
	json.Unmarshal([]byte(msgsStr), &rec.Messages)
	return &rec, nil
}

// LookupSessionOwner returns the owner user_id for the given session.
// Single-user flatten: the owner is the unique super_admin account, so we
// no longer JOIN agents.user_id (which phase 4 drops). agentID/sessionKey
// are kept on the signature for callers that still pass them; the owner
// is agent-independent under single-user. Used by push routing.
func (d *DBStore) LookupSessionOwner(ctx context.Context, agentID, sessionKey string) (string, error) {
	_ = agentID
	_ = sessionKey
	var uid string
	err := d.db.QueryRowContext(ctx,
		`SELECT id FROM users WHERE role = 'super_admin' ORDER BY created_at LIMIT 1`).Scan(&uid)
	if err != nil {
		return "", scanErr(err)
	}
	return uid, nil
}

// SessionKeyForChat resolves the session key for an IM conversation from
// its (agent, channel, account, chat) quadruple. Outbound bus messages
// carry only ChatID — the IM platform's chat id — while the dashboard and
// the mobile app address sessions by session_key, so the notification
// mirror needs this translation to build a working deep link and to ask
// "is anyone viewing that session". Returns "" (no error) when no row
// matches, which is the normal case for a chat that never got a session.
func (d *DBStore) SessionKeyForChat(ctx context.Context, agentID, channel, accountID, chatID string) (string, error) {
	var key string
	err := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT session_key FROM sessions WHERE agent_id = %s AND channel = %s AND account_id = %s AND chat_id = %s ORDER BY updated_at DESC LIMIT 1`,
			d.ph(1), d.ph(2), d.ph(3), d.ph(4)),
		agentID, channel, accountID, chatID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return key, nil
}

// GetSessionByKey loads a session by (agentID, sessionKey) without
// user_id scoping. Safe because session_key is globally unique.
func (d *DBStore) GetSessionByKey(ctx context.Context, agentID, sessionKey string) (*SessionRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT messages, channel, account_id, chat_id, project_id, updated_at, parent_session_key, parent_fork_seq FROM sessions WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2)),
		agentID, sessionKey)
	var msgsStr string
	var rec SessionRecord
	if err := row.Scan(&msgsStr, &rec.Channel, &rec.AccountID, &rec.ChatID, &rec.ProjectID, &rec.UpdatedAt, &rec.ParentSessionKey, &rec.ParentForkSeq); err != nil {
		return nil, scanErr(err)
	}
	json.Unmarshal([]byte(msgsStr), &rec.Messages)
	return &rec, nil
}

// SaveSession upserts the session row. Channel / AccountID / ChatID /
// ProjectID are written on INSERT only; the ON CONFLICT branch
// deliberately preserves the existing values so a callback that didn't
// know the triple (e.g. compaction calling ReplaceMessages) can't
// accidentally clear it. Flattened: keyed on (agent_id, session_key).
func (d *DBStore) SaveSession(ctx context.Context, agentID, sessionKey string, session *SessionRecord) error {
	msgsData, _ := json.Marshal(session.Messages)
	now := time.Now().UTC()
	count := len(session.Messages)
	if d.dialect == "postgres" {
		_, err := d.db.ExecContext(ctx,
			`INSERT INTO sessions (agent_id, session_key, channel, account_id, chat_id, project_id, messages, message_count, updated_at, parent_session_key, parent_fork_seq)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
				ON CONFLICT (agent_id, session_key) DO UPDATE
				SET messages=$7, message_count=$8, updated_at=$9`,
			agentID, sessionKey, session.Channel, session.AccountID, session.ChatID, session.ProjectID,
			string(msgsData), count, now, session.ParentSessionKey, session.ParentForkSeq)
		return err
	}
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO sessions (agent_id, session_key, channel, account_id, chat_id, project_id, messages, message_count, updated_at, parent_session_key, parent_fork_seq)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (agent_id, session_key) DO UPDATE SET
			  messages=excluded.messages, message_count=excluded.message_count, updated_at=excluded.updated_at`,
		agentID, sessionKey, session.Channel, session.AccountID, session.ChatID, session.ProjectID,
		string(msgsData), count, now, session.ParentSessionKey, session.ParentForkSeq)
	return err
}

// ListSessions returns session metadata for one agent. Ordering is
// DISPLAY order (pinned first, then updated_at DESC) — not pure recency.
// Every non-UI consumer today is order-insensitive; if you need strict
// time order, use ListSessionsPaginated.
func (d *DBStore) ListSessions(ctx context.Context, agentID string) ([]SessionMeta, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT session_key, '' AS user_id, channel, account_id, chat_id, project_id, title, message_count, updated_at, COALESCE(chat_only,0), COALESCE(pinned,0) FROM sessions
			WHERE agent_id = %s ORDER BY COALESCE(pinned,0) DESC, updated_at DESC`, d.ph(1)),
		agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var metas []SessionMeta
	for rows.Next() {
		var m SessionMeta
		var chatOnly, pinned int
		if err := rows.Scan(&m.Key, &m.UserID, &m.Channel, &m.AccountID, &m.ChatID, &m.ProjectID, &m.Title, &m.MessageCount, &m.UpdatedAt, &chatOnly, &pinned); err != nil {
			return nil, err
		}
		m.ChatOnly = chatOnly != 0
		m.Pinned = pinned != 0
		metas = append(metas, m)
	}
	return metas, rows.Err()
}

func (d *DBStore) ListSessionsPaginated(ctx context.Context, agentIDs []string, offset, limit int) ([]SessionMeta, int, error) {
	var where string
	var args []any
	if agentIDs != nil {
		if len(agentIDs) == 0 {
			return nil, 0, nil
		}
		phs := make([]string, len(agentIDs))
		args = make([]any, len(agentIDs))
		for i, id := range agentIDs {
			phs[i] = d.ph(i + 1)
			args[i] = id
		}
		where = `WHERE agent_id IN (` + strings.Join(phs, ",") + `)`
	}
	// Total count.
	var total int
	countQ := `SELECT COUNT(*) FROM sessions ` + where
	if err := d.db.QueryRowContext(ctx, countQ, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	// Page query.
	dataQ := fmt.Sprintf(`SELECT session_key, '' AS user_id, agent_id, channel, account_id, chat_id, project_id, title, message_count, updated_at, COALESCE(chat_only,0)
		FROM sessions %s ORDER BY updated_at DESC LIMIT %d OFFSET %d`, where, limit, offset)
	rows, err := d.db.QueryContext(ctx, dataQ, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var metas []SessionMeta
	for rows.Next() {
		var m SessionMeta
		var agentID string
		var chatOnly int
		if err := rows.Scan(&m.Key, &m.UserID, &agentID, &m.Channel, &m.AccountID, &m.ChatID, &m.ProjectID, &m.Title, &m.MessageCount, &m.UpdatedAt, &chatOnly); err != nil {
			return nil, 0, err
		}
		m.AgentID = agentID
		m.ChatOnly = chatOnly != 0
		metas = append(metas, m)
	}
	return metas, total, rows.Err()
}

// LookupSessionTriple is ResolveActiveSessionKey's inverse: given a
// session_key (the canonical row id), return the (channel, accountID,
// chatID) it belongs to. Used by handlers that take a session_key from
// a URL and need the original chat_id — e.g. to keep workspace files
// namespaced by the conversation rather than the session.
func (d *DBStore) LookupSessionTriple(ctx context.Context, agentID, sessionKey string) (string, string, string, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT channel, account_id, chat_id FROM sessions
			WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2)),
		agentID, sessionKey)
	var ch, acc, ci string
	if err := row.Scan(&ch, &acc, &ci); err != nil {
		return "", "", "", scanErr(err)
	}
	return ch, acc, ci, nil
}

// LookupSessionProject returns the project_id of a session_key (or "")
// — the workspace path resolver consults this to decide between
// projects/<id>/ and sessions/<chat>/ for the sandbox mount.
func (d *DBStore) LookupSessionProject(ctx context.Context, agentID, sessionKey string) (string, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT project_id FROM sessions
			WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2)),
		agentID, sessionKey)
	var pid string
	if err := row.Scan(&pid); err != nil {
		return "", scanErr(err)
	}
	return pid, nil
}

// ResolveActiveSessionKey returns the most recently updated session_key
// for the (channel, account_id, chat_id) triple within (user, agent), or
// ErrNotFound. The triple is the natural address for IM routing — IM
// adapters carry no session id of their own, so the gateway picks the
// freshest thread when a message arrives. `/new` mints a fresh row that
// then wins the ORDER BY on subsequent resolves.
func (d *DBStore) ResolveActiveSessionKey(ctx context.Context, agentID, channel, accountID, chatID string) (string, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT session_key FROM sessions
			WHERE agent_id = %s
			  AND channel = %s AND account_id = %s AND chat_id = %s
			ORDER BY updated_at DESC LIMIT 1`,
			d.ph(1), d.ph(2), d.ph(3), d.ph(4)),
		agentID, channel, accountID, chatID)
	var key string
	if err := row.Scan(&key); err == nil {
		return key, nil
	}
	// Fallback for IM channels: when the bot is re-scanned the
	// accountID changes (e.g. iLink assigns a new bot ID) but the
	// chatID (platform user openid) stays the same. Try matching by
	// (channel, chatID) only so the conversation continues in the
	// existing session instead of minting a fresh one. Also widen
	// user_id to include child app_users (the session may have been
	// created under a different app_user or the web user).
	if channel != "" && channel != "web" && channel != "api" && channel != "shared" {
		row = d.db.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT session_key FROM sessions
				WHERE agent_id = %s AND channel = %s AND chat_id = %s
				ORDER BY updated_at DESC LIMIT 1`,
				d.ph(1), d.ph(2), d.ph(3)),
			agentID, channel, chatID)
		if err := row.Scan(&key); err == nil {
			return key, nil
		}
	}
	return "", ErrNotFound
}

func (d *DBStore) DeleteSession(ctx context.Context, agentID, sessionKey string) error {
	// Refuse to delete a session that other sessions forked from —
	// children merge this parent's archive prefix at read time, so
	// dropping the parent would orphan every fork's history prefix.
	// Caller surfaces ErrSessionHasChildren (HTTP 409) so the UI can
	// prompt to delete the forks first.
	var children int
	if err := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT COUNT(*) FROM sessions WHERE agent_id = %s AND parent_session_key = %s`,
			d.ph(1), d.ph(2)),
		agentID, sessionKey).Scan(&children); err != nil {
		return err
	}
	if children > 0 {
		return ErrSessionHasChildren
	}
	for _, t := range []string{"session_messages", "session_events"} {
		if _, err := d.db.ExecContext(ctx,
			fmt.Sprintf(`DELETE FROM %s WHERE agent_id = %s AND session_key = %s`,
				t, d.ph(1), d.ph(2)),
			agentID, sessionKey); err != nil {
			return err
		}
	}
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM sessions WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2)),
		agentID, sessionKey)
	return err
}

// AppendSessionMessage writes one message to the per-session archive.
// seq is computed atomically inside the INSERT via
// `COALESCE(MAX(seq), -1) + 1`, so two concurrent appenders racing on
// the same session can't collide on the unique key — the second insert
// reads MAX after the first commits. Multi-pod safety relies on the
// engine's write serialization (sqlite global, postgres MVCC + the
// composite PK uniqueness check on commit).
// AppendSessionMessage writes one message to the per-session archive.
// seq is computed atomically inside the INSERT via
// `COALESCE(MAX(seq), -1) + 1`, so two concurrent appenders racing on
// the same session can't collide on the unique key — the second insert
// reads MAX after the first commits. Multi-pod safety relies on the
// engine's write serialization (sqlite global, postgres MVCC + the
// composite PK uniqueness check on commit).
//
// chatter_user_id is still written from ctx until phase 2.4 removes the
// chatter dimension; user_id is gone post-flatten.
func (d *DBStore) AppendSessionMessage(ctx context.Context, agentID, sessionKey string, msg SessionMessage) error {
	contentParts, _ := json.Marshal(msg.ContentParts)
	toolCalls, _ := json.Marshal(msg.ToolCalls)
	metadata, _ := json.Marshal(msg.Metadata)
	rawAssistant := string(msg.RawAssistant)
	ts := msg.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	if d.dialect == "postgres" {
		_, err := d.db.ExecContext(ctx,
			`INSERT INTO session_messages
				(agent_id, session_key, seq, role, content, content_parts, tool_calls, tool_call_id, name, metadata, thinking, raw_assistant, origin, created_at, provider, model, llm_visible)
			SELECT $1, $2, COALESCE(MAX(seq), -1) + 1, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16
				FROM session_messages
				WHERE agent_id = $1 AND session_key = $2`,
			agentID, sessionKey,
			msg.Role, msg.Content, string(contentParts), string(toolCalls),
			msg.ToolCallID, msg.Name, string(metadata), msg.Thinking, rawAssistant, msg.Origin, ts,
			msg.Provider, msg.Model, msg.LLMVisible)
		return err
	}
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO session_messages
			(agent_id, session_key, seq, role, content, content_parts, tool_calls, tool_call_id, name, metadata, thinking, raw_assistant, origin, created_at, provider, model, llm_visible)
		SELECT ?, ?, COALESCE(MAX(seq), -1) + 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
			FROM session_messages
			WHERE agent_id = ? AND session_key = ?`,
		agentID, sessionKey,
		msg.Role, msg.Content, string(contentParts), string(toolCalls),
		msg.ToolCallID, msg.Name, string(metadata), msg.Thinking, rawAssistant, msg.Origin, ts,
		msg.Provider, msg.Model, msg.LLMVisible,
		agentID, sessionKey)
	return err
}

// DeleteLastUserMessages deletes up to `limit` trailing session_messages
// rows for the session, stopping at the first non-user row — an unanswered
// pending user turn plus, when a crash-heal parked one directly behind it,
// its turn-abort marker (also role=user). limit comes from the working-set
// rollback (Session.RollbackLastUser), so the archive stays in lockstep
// with what the working set dropped. Returns the number of rows deleted
// (0 = no-op). The SELECT + DELETE run in one tx so a concurrent append
// can't slip a new last row in between. Used by the web chat's
// failed-turn rollback.
func (d *DBStore) DeleteLastUserMessages(ctx context.Context, agentID, sessionKey string, limit int) (int64, error) {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	sel := fmt.Sprintf(`SELECT seq, role FROM session_messages
		 WHERE agent_id = %s AND session_key = %s AND rewound = FALSE
		 ORDER BY seq DESC LIMIT 1`, d.ph(1), d.ph(2))
	del := fmt.Sprintf(`DELETE FROM session_messages
		 WHERE agent_id = %s AND session_key = %s AND seq = %s`, d.ph(1), d.ph(2), d.ph(3))

	var deleted int64
	for i := 0; i < limit; i++ {
		var seq int64
		var role string
		err = tx.QueryRowContext(ctx, sel, agentID, sessionKey).Scan(&seq, &role)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			return deleted, err
		}
		if role != "user" {
			break
		}
		if _, err := tx.ExecContext(ctx, del, agentID, sessionKey, seq); err != nil {
			return deleted, err
		}
		deleted++
	}
	if err := tx.Commit(); err != nil {
		return deleted, err
	}
	return deleted, nil
}

// RewindSessionMessages tombstones every live row at/after beforeSeq.
// Soft delete is deliberate: AppendSessionMessage allocates seq via
// COALESCE(MAX(seq),-1)+1 over ALL rows, so physically deleting would
// hand the same numbers to later inserts — diary #seq-N deep links and
// fork prefixes would then point at different messages. Idempotent:
// already-rewound rows are left alone.
func (d *DBStore) RewindSessionMessages(ctx context.Context, agentID, sessionKey string, beforeSeq int) (int64, error) {
	res, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`UPDATE session_messages SET rewound = TRUE
			WHERE agent_id = %s AND session_key = %s AND seq >= %s AND rewound = FALSE`,
			d.ph(1), d.ph(2), d.ph(3)),
		agentID, sessionKey, beforeSeq)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SessionMessageIsLiveUser reports whether beforeSeq is a live
// (not rewound) role=user row of this session — the rewind target
// validation. Fork-inherited prefix rows are negative seqs and live in
// the parent's archive, so they fail this check naturally.
func (d *DBStore) SessionMessageIsLiveUser(ctx context.Context, agentID, sessionKey string, seq int) (bool, error) {
	var n int
	err := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT COUNT(*) FROM session_messages
			WHERE agent_id = %s AND session_key = %s AND seq = %s AND role = 'user' AND rewound = FALSE`,
			d.ph(1), d.ph(2), d.ph(3)),
		agentID, sessionKey, seq).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ListSessionMessagesForLLMBefore returns the surviving LLM-visible
// prefix (seq < beforeSeq) used to rebuild a session's working set
// after a rewind. The in-memory messages carry no seq (Session.Append
// doesn't write the archive-assigned one back), so the prefix has to
// be reconstructed from the archive.
func (d *DBStore) ListSessionMessagesForLLMBefore(ctx context.Context, agentID, sessionKey string, beforeSeq int) ([]SessionMessage, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT seq, role, content, content_parts, tool_calls, tool_call_id, name, metadata, thinking, raw_assistant, origin, created_at, provider, model, llm_visible
			FROM session_messages
			WHERE agent_id = %s AND session_key = %s AND rewound = FALSE AND llm_visible = TRUE AND seq < %s
			ORDER BY seq ASC`, d.ph(1), d.ph(2), d.ph(3)),
		agentID, sessionKey, beforeSeq)
	if err != nil {
		return nil, err
	}
	return scanSessionMessages(rows)
}

// ForkChildAtOrAfter reports whether any child session was forked from
// this one at parent_fork_seq >= forkSeq — i.e. it inherits a prefix
// that reaches into the range a rewind would drop. (parent_fork_seq is
// the fork's endpoint index into the parent's archive, matching
// ParentPrefixMessages' slice semantics.)
func (d *DBStore) ForkChildAtOrAfter(ctx context.Context, agentID, sessionKey string, forkSeq int) (bool, error) {
	var n int
	err := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT COUNT(*) FROM sessions
			WHERE agent_id = %s AND parent_session_key = %s AND parent_fork_seq >= %s`,
			d.ph(1), d.ph(2), d.ph(3)),
		agentID, sessionKey, forkSeq).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// AppendSessionEvent persists one streaming-event delta and returns the
// assigned seq. seq is per-(user, agent, session) — same pattern as
// session_messages — and is allocated atomically inside a transaction
// so concurrent appenders (e.g. fan-out + replay) can't collide on the
// PK. Used by reconnecting clients to skip past events they've
// already rendered.
func (d *DBStore) AppendSessionEvent(ctx context.Context, agentID, sessionKey, eventType string, data []byte) (int64, error) {
	if agentID == "" || sessionKey == "" {
		return 0, errors.New("store: AppendSessionEvent requires agent_id, session_key")
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var seq int64
	if d.dialect == "postgres" {
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(seq), -1) + 1 FROM session_events
				WHERE agent_id = $1 AND session_key = $2`,
			agentID, sessionKey).Scan(&seq); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_events (agent_id, session_key, seq, type, data, created_at)
				VALUES ($1, $2, $3, $4, $5, $6)`,
			agentID, sessionKey, seq, eventType, string(data), time.Now().UTC()); err != nil {
			return 0, err
		}
	} else {
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(seq), -1) + 1 FROM session_events
				WHERE agent_id = ? AND session_key = ?`,
			agentID, sessionKey).Scan(&seq); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_events (agent_id, session_key, seq, type, data, created_at)
				VALUES (?, ?, ?, ?, ?, ?)`,
			agentID, sessionKey, seq, eventType, string(data), time.Now().UTC()); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return seq, nil
}

// ListSessionEventsSince returns every chat event with seq strictly
// greater than sinceSeq, ascending. Pass sinceSeq=-1 to get all.
func (d *DBStore) ListSessionEventsSince(ctx context.Context, agentID, sessionKey string, sinceSeq int64) ([]SessionEventRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT seq, type, data, created_at FROM session_events
			WHERE agent_id = %s AND session_key = %s AND seq > %s
			ORDER BY seq ASC`,
			d.ph(1), d.ph(2), d.ph(3)),
		agentID, sessionKey, sinceSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionEventRecord
	for rows.Next() {
		var rec SessionEventRecord
		var dataStr string
		if err := rows.Scan(&rec.Seq, &rec.Type, &dataStr, &rec.CreatedAt); err != nil {
			return nil, err
		}
		rec.AgentID = agentID
		rec.SessionKey = sessionKey
		if dataStr != "" {
			rec.Data = []byte(dataStr)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// LatestSessionEventSeq returns the highest seq for the session, or -1 if
// none. Surfaced to clients via the chat history response so they
// know where to subscribe from on a fresh page load.
func (d *DBStore) LatestSessionEventSeq(ctx context.Context, agentID, sessionKey string) (int64, error) {
	var seq sql.NullInt64
	err := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT MAX(seq) FROM session_events
			WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2)),
		agentID, sessionKey).Scan(&seq)
	if err != nil {
		return -1, err
	}
	if !seq.Valid {
		return -1, nil
	}
	return seq.Int64, nil
}

// PruneSessionEvents deletes session_events rows older than before, in bounded
// batches so a large backlog doesn't hold the write lock in one long
// transaction. Returns the total rows deleted. session_events is the in-flight
// turn stream; old rows are safe to drop because history lives in
// session_messages. Deliberately not on the store.Store interface — the
// retention sweep reaches it via a *DBStore type assertion (see
// gateway_session_events_retention.go), so no-op test stores don't stub it.
func (d *DBStore) PruneSessionEvents(ctx context.Context, before time.Time, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = 1000
	}
	// created_at is written by SQLite's DEFAULT CURRENT_TIMESTAMP as a
	// "YYYY-MM-DD HH:MM:SS" UTC string. Format `before` the same way so the
	// comparison matches how rows are stored, independent of how the driver
	// serialises time.Time (which can differ and silently break the compare).
	beforeStr := before.UTC().Format("2006-01-02 15:04:05")
	rid := d.rowidCol()
	var total int64
	for {
		res, err := d.db.ExecContext(ctx,
			fmt.Sprintf(`DELETE FROM session_events
				WHERE %s IN (
					SELECT %s FROM session_events
					WHERE created_at < %s
					ORDER BY %s
					LIMIT %s
				)`, rid, rid, d.ph(1), rid, d.ph(2)),
			beforeStr, batchSize)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n < int64(batchSize) {
			break
		}
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		default:
		}
	}
	return total, nil
}

// LLMCallDiag is one row of the per-LLM-call diagnostic trail. Unlike
// token_usage_log (billing), this captures BOTH successful and failed calls
// so agent failures are attributable. Populated by the agent loop at every
// provider.Chat/ChatStream site; pruned on a retention window by the gateway
// sweep. No UserID — single-user, and omitting it keeps the flatten migrations
// off this table.
type LLMCallDiag struct {
	AgentID         string
	SessionKey      string
	Provider        string
	Model           string
	Status          string // "ok" | "error" | "timeout" | "canceled"
	HTTPStatus      int    // 0 = N/A (network-layer failure, no HTTP response)
	ErrorMsg        string
	DurationMs      int64
	ToolCallCount   int
	ResponseChars   int
	RequestMsgCount int
	HasImage        bool
	InputTokens     int
	OutputTokens    int
	// Prompt-cache accounting (C6): cache_hit_ratio = CacheReadTokens /
	// (Input+CacheRead+CacheCreation) is the metric the cache-rescue work
	// is judged by; CacheCreationTokens is what a prefix break costs.
	CacheReadTokens     int
	CacheCreationTokens int
}

// RecordLLMCallDiag appends one diagnostic row. Callers treat the error as
// best-effort (log + continue) — diagnostics must never break the agent turn.
func (d *DBStore) RecordLLMCallDiag(ctx context.Context, rec LLMCallDiag) error {
	hasImage := 0
	if rec.HasImage {
		hasImage = 1
	}
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`INSERT INTO llm_call_diag
			(agent_id, session_key, provider, model, status, http_status,
			 error_msg, duration_ms, tool_call_count, response_chars,
			 request_msg_count, has_image, input_tokens, output_tokens,
			 cache_read_tokens, cache_creation_tokens)
			VALUES (%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s)`,
			d.ph(1), d.ph(2), d.ph(3), d.ph(4), d.ph(5), d.ph(6),
			d.ph(7), d.ph(8), d.ph(9), d.ph(10), d.ph(11), d.ph(12),
			d.ph(13), d.ph(14), d.ph(15), d.ph(16)),
		rec.AgentID, rec.SessionKey, rec.Provider, rec.Model, rec.Status, rec.HTTPStatus,
		rec.ErrorMsg, rec.DurationMs, rec.ToolCallCount, rec.ResponseChars,
		rec.RequestMsgCount, hasImage, rec.InputTokens, rec.OutputTokens,
		rec.CacheReadTokens, rec.CacheCreationTokens)
	return err
}

// CacheMetrics aggregates the prompt-cache columns of llm_call_diag over a
// window (C6 panel, 拍板 2026-12-31). Only rows that report usage count —
// usage-less providers contribute nothing to the ratio by definition.
type CacheMetrics struct {
	Calls          int   `json:"calls"`          // rows with reported usage
	UsedTotal      int64 `json:"usedTotal"`      // SUM(input + cache_read + cache_creation)
	CacheReadTotal int64 `json:"cacheReadTotal"` // SUM(cache_read) — the cache-hit numerator
	CreationTotal  int64 `json:"cacheCreationTotal"`
}

// CacheHitRatio is read / used; 0 when no usage was recorded.
func (m CacheMetrics) CacheHitRatio() float64 {
	if m.UsedTotal <= 0 {
		return 0
	}
	return float64(m.CacheReadTotal) / float64(m.UsedTotal)
}

// AvgCacheCreation is the per-call prefix-write volume — what every prefix
// break costs, averaged over the window. 0 when no usage was recorded.
func (m CacheMetrics) AvgCacheCreation() float64 {
	if m.Calls <= 0 {
		return 0
	}
	return float64(m.CreationTotal) / float64(m.Calls)
}

// AggregateLLMCallDiagCache sums the cache columns over the window
// (created_at >= since), optionally scoped to one agent ("" = all agents).
func (d *DBStore) AggregateLLMCallDiagCache(ctx context.Context, agentID string, since time.Time) (CacheMetrics, error) {
	sinceStr := since.UTC().Format("2006-01-02 15:04:05")
	where := `WHERE created_at >= ` + d.ph(1) +
		` AND (input_tokens > 0 OR cache_read_tokens > 0 OR cache_creation_tokens > 0)`
	args := []any{sinceStr}
	if agentID != "" {
		where += ` AND agent_id = ` + d.ph(2)
		args = append(args, agentID)
	}
	var m CacheMetrics
	err := d.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(input_tokens + cache_read_tokens + cache_creation_tokens), 0),
		        COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_creation_tokens), 0)
		 FROM llm_call_diag `+where, args...).
		Scan(&m.Calls, &m.UsedTotal, &m.CacheReadTotal, &m.CreationTotal)
	if err == sql.ErrNoRows {
		return m, nil
	}
	return m, err
}

// PruneLLMCallDiag deletes llm_call_diag rows older than before, in bounded
// batches. Same shape as PruneSessionEvents. created_at is a SQLite
// CURRENT_TIMESTAMP string, so `before` is formatted to match.
func (d *DBStore) PruneLLMCallDiag(ctx context.Context, before time.Time, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = 1000
	}
	beforeStr := before.UTC().Format("2006-01-02 15:04:05")
	rid := d.rowidCol()
	var total int64
	for {
		res, err := d.db.ExecContext(ctx,
			fmt.Sprintf(`DELETE FROM llm_call_diag
				WHERE %s IN (
					SELECT %s FROM llm_call_diag
					WHERE created_at < %s
					ORDER BY %s
					LIMIT %s
				)`, rid, rid, d.ph(1), rid, d.ph(2)),
			beforeStr, batchSize)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n < int64(batchSize) {
			break
		}
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		default:
		}
	}
	return total, nil
}

// LLMCallDiagRow is the read-back shape of one llm_call_diag row (adds ID +
// CreatedAt vs the write-only LLMCallDiag). Returned by ListLLMCallDiagBySession
// for the failure-attribution diagnostic.
type LLMCallDiagRow struct {
	ID                  int64
	AgentID             string
	SessionKey          string
	Provider            string
	Model               string
	Status              string
	HTTPStatus          int
	ErrorMsg            string
	DurationMs          int64
	ToolCallCount       int
	ResponseChars       int
	RequestMsgCount     int
	HasImage            bool
	InputTokens         int
	OutputTokens        int
	CacheReadTokens     int
	CacheCreationTokens int
	CreatedAt           time.Time
}

// llmCallDiagCols is the shared SELECT list for the llm_call_diag readers
// below — one list so a new column can't drift between them (the same
// discipline as cronSelectCols).
const llmCallDiagCols = `id, agent_id, session_key, provider, model, status,
	http_status, error_msg, duration_ms, tool_call_count, response_chars,
	request_msg_count, has_image, input_tokens, output_tokens,
	cache_read_tokens, cache_creation_tokens, created_at`

// queryLLMCallDiag runs one llm_call_diag SELECT (llmCallDiagCols) and scans
// the rows; the caller owns the WHERE/ORDER/LIMIT tail.
func (d *DBStore) queryLLMCallDiag(ctx context.Context, q string, args ...any) ([]LLMCallDiagRow, error) {
	rows, err := d.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LLMCallDiagRow
	for rows.Next() {
		var r LLMCallDiagRow
		var hasImg int
		if err := rows.Scan(&r.ID, &r.AgentID, &r.SessionKey, &r.Provider, &r.Model,
			&r.Status, &r.HTTPStatus, &r.ErrorMsg, &r.DurationMs, &r.ToolCallCount,
			&r.ResponseChars, &r.RequestMsgCount, &hasImg, &r.InputTokens, &r.OutputTokens,
			&r.CacheReadTokens, &r.CacheCreationTokens, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.HasImage = hasImg != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListLLMCallDiagBySession returns every diagnostic row for one session in
// ascending created_at order. Feeds the LLM-call side of a failure timeline
// (debug why-failed).
func (d *DBStore) ListLLMCallDiagBySession(ctx context.Context, sessionKey string) ([]LLMCallDiagRow, error) {
	return d.queryLLMCallDiag(ctx,
		fmt.Sprintf(`SELECT `+llmCallDiagCols+` FROM llm_call_diag WHERE session_key = %s ORDER BY created_at ASC`, d.ph(1)),
		sessionKey)
}

// ListRecoverableCallFailures returns the failure rows worth looking at
// for failure RECOVERY, keyset-paginated oldest-first (id-ascending;
// afterID=0 starts from the oldest row): a user-cancelled call
// ('canceled' — a Stop, not a provider problem) never produces a
// turn-error chain, and the id cursor lets the caller walk a mass
// outage past one page without rescanning. Kept separate from
// ListFailedLLMCalls so the error-report generator's newest-first
// overview stays unchanged.
func (d *DBStore) ListRecoverableCallFailures(ctx context.Context, since time.Time, afterID int64, limit int) ([]LLMCallDiagRow, error) {
	sinceStr := since.UTC().Format("2006-01-02 15:04:05")
	return d.queryLLMCallDiag(ctx,
		fmt.Sprintf(`SELECT `+llmCallDiagCols+` FROM llm_call_diag
			WHERE status NOT IN ('ok', 'canceled') AND session_key != ''
			  AND created_at >= %s AND id > %s
			ORDER BY id ASC LIMIT %s`, d.ph(1), d.ph(2), d.ph(3)),
		sinceStr, afterID, limit)
}

// ListFailedLLMCalls returns llm_call_diag rows with status != 'ok' within
// the time window, newest first. agentID="" means all agents. Feeds the
// error-report generator's failure-overview + representative-case selection.
// created_at is a SQLite CURRENT_TIMESTAMP string, so `since` is formatted
// to match (same convention as the prune path).
func (d *DBStore) ListFailedLLMCalls(ctx context.Context, since time.Time, agentID string, limit int) ([]LLMCallDiagRow, error) {
	sinceStr := since.UTC().Format("2006-01-02 15:04:05")
	q := `SELECT ` + llmCallDiagCols + ` FROM llm_call_diag WHERE status != 'ok' AND created_at >= ` + d.ph(1)
	args := []any{sinceStr}
	if agentID != "" {
		q += fmt.Sprintf(" AND agent_id = %s", d.ph(2))
		args = append(args, agentID)
	}
	q += fmt.Sprintf(" ORDER BY created_at DESC LIMIT %s", d.ph(len(args)+1))
	args = append(args, limit)
	return d.queryLLMCallDiag(ctx, q, args...)
}

// ListSessionMessages returns every archived turn for one session in
// ascending seq order. Empty slice on a session that has no archive
// yet (e.g. rows pre-dating the table). Callers that want a fallback
// to sessions.messages should check len() and decide.
func (d *DBStore) ListSessionMessages(ctx context.Context, agentID, sessionKey string) ([]SessionMessage, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT seq, role, content, content_parts, tool_calls, tool_call_id, name, metadata, thinking, raw_assistant, origin, created_at, provider, model, llm_visible
			FROM session_messages
			WHERE agent_id = %s AND session_key = %s AND rewound = FALSE
			ORDER BY seq ASC`, d.ph(1), d.ph(2)),
		agentID, sessionKey)
	if err != nil {
		return nil, err
	}
	return scanSessionMessages(rows)
}

// scanSessionMessages decodes rows selected with the standard
// session_messages column list (seq … llm_visible) and closes them.
func scanSessionMessages(rows *sql.Rows) ([]SessionMessage, error) {
	defer rows.Close()
	var out []SessionMessage
	for rows.Next() {
		var m SessionMessage
		var contentParts, toolCalls, metadata, rawAssistant string
		if err := rows.Scan(&m.Seq, &m.Role, &m.Content, &contentParts, &toolCalls, &m.ToolCallID, &m.Name, &metadata, &m.Thinking, &rawAssistant, &m.Origin, &m.Timestamp, &m.Provider, &m.Model, &m.LLMVisible); err != nil {
			return nil, err
		}
		if contentParts != "" && contentParts != "null" {
			var v interface{}
			if json.Unmarshal([]byte(contentParts), &v) == nil {
				m.ContentParts = v
			}
		}
		if toolCalls != "" && toolCalls != "null" {
			var v interface{}
			if json.Unmarshal([]byte(toolCalls), &v) == nil {
				m.ToolCalls = v
			}
		}
		if metadata != "" && metadata != "null" {
			_ = json.Unmarshal([]byte(metadata), &m.Metadata)
		}
		if rawAssistant != "" && rawAssistant != "null" {
			m.RawAssistant = json.RawMessage(rawAssistant)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// FirstUserTurns returns up to maxTurns minimal user messages for a
// session, seq-ascending, with only the fields the web-session listing's
// preview/thumbnail needs (Seq/Role/Content/ContentParts/Origin/
// Timestamp). ListWebSessions used to decode every row of every message
// archive per session just to find the first displayable user turn —
// the N+1 behind the dashboard's sessions list.
func (d *DBStore) FirstUserTurns(ctx context.Context, agentID, sessionKey string, maxTurns int) ([]SessionMessage, error) {
	if maxTurns <= 0 {
		maxTurns = 5
	}
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT seq, content, content_parts, origin, created_at
			FROM session_messages
			WHERE agent_id = %s AND session_key = %s AND role = %s AND rewound = FALSE
			ORDER BY seq ASC LIMIT %s`, d.ph(1), d.ph(2), d.ph(3), d.ph(4)),
		agentID, sessionKey, "user", maxTurns)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionMessage
	for rows.Next() {
		var m SessionMessage
		var contentParts string
		if err := rows.Scan(&m.Seq, &m.Content, &contentParts, &m.Origin, &m.Timestamp); err != nil {
			return nil, err
		}
		m.Role = "user"
		if contentParts != "" && contentParts != "null" {
			var v interface{}
			if json.Unmarshal([]byte(contentParts), &v) == nil {
				m.ContentParts = v
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListSessionMessagesByAgentAndTimeRange returns every message across ALL
// of an agent's sessions whose created_at falls in [from, to), ordered by
// time then seq so callers see a chronological timeline. Each row's
// SessionKey is populated (the per-session readers leave it empty).
//
// Used by the daily-diary generator, which must read the day's actual
// conversation. It cannot use conversation_summaries: incremental
// compaction rewrites a whole session's summary rows under one fresh
// created_at, so a long IM session's summary mixes several days under a
// single timestamp and cannot be sliced by day.
func (d *DBStore) ListSessionMessagesByAgentAndTimeRange(ctx context.Context, agentID string, from, to time.Time) ([]SessionMessage, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT session_key, seq, role, content, content_parts, tool_calls, tool_call_id, name, metadata, thinking, raw_assistant, origin, created_at, provider, model, llm_visible
			FROM session_messages
			WHERE agent_id = %s AND created_at >= %s AND created_at < %s AND rewound = FALSE
			ORDER BY created_at ASC, seq ASC`,
			d.ph(1), d.ph(2), d.ph(3)),
		agentID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionMessage
	for rows.Next() {
		var m SessionMessage
		var contentParts, toolCalls, metadata, rawAssistant string
		if err := rows.Scan(&m.SessionKey, &m.Seq, &m.Role, &m.Content, &contentParts, &toolCalls, &m.ToolCallID, &m.Name, &metadata, &m.Thinking, &rawAssistant, &m.Origin, &m.Timestamp, &m.Provider, &m.Model, &m.LLMVisible); err != nil {
			return nil, err
		}
		if contentParts != "" && contentParts != "null" {
			var v interface{}
			if json.Unmarshal([]byte(contentParts), &v) == nil {
				m.ContentParts = v
			}
		}
		if toolCalls != "" && toolCalls != "null" {
			var v interface{}
			if json.Unmarshal([]byte(toolCalls), &v) == nil {
				m.ToolCalls = v
			}
		}
		if metadata != "" && metadata != "null" {
			_ = json.Unmarshal([]byte(metadata), &m.Metadata)
		}
		if rawAssistant != "" && rawAssistant != "null" {
			m.RawAssistant = json.RawMessage(rawAssistant)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (d *DBStore) RenameSession(ctx context.Context, agentID, sessionKey, title string) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`UPDATE sessions SET title = %s WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2), d.ph(3)),
		title, agentID, sessionKey)
	return err
}

// SetSessionChatOnly flips a session's pure-conversation flag. When on,
// the agent loop sends no tools with LLM requests for this session.
func (d *DBStore) SetSessionChatOnly(ctx context.Context, agentID, sessionKey string, on bool) error {
	v := 0
	if on {
		v = 1
	}
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`UPDATE sessions SET chat_only = %s WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2), d.ph(3)),
		v, agentID, sessionKey)
	return err
}

// SetSessionPinned flips a session's sidebar keep-at-top flag.
func (d *DBStore) SetSessionPinned(ctx context.Context, agentID, sessionKey string, on bool) error {
	v := 0
	if on {
		v = 1
	}
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`UPDATE sessions SET pinned = %s WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2), d.ph(3)),
		v, agentID, sessionKey)
	return err
}

// SetProjectPinned flips a project's sidebar keep-at-top flag. Unlike
// SaveProject it writes only the pinned column — no updated_at bump — so
// unpinning drops the project back to its pre-pin recency position
// instead of floating it to the top of the unpinned group.
func (d *DBStore) SetProjectPinned(ctx context.Context, agentID, projectID string, on bool) error {
	v := 0
	if on {
		v = 1
	}
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`UPDATE projects SET pinned = %s WHERE agent_id = %s AND project_id = %s`,
			d.ph(1), d.ph(2), d.ph(3)),
		v, agentID, projectID)
	return err
}

// SessionChatOnly reads the chat-only flag; false when the row is
// missing (treated as a normal session).
func (d *DBStore) SessionChatOnly(ctx context.Context, agentID, sessionKey string) (bool, error) {
	var v int
	err := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT COALESCE(chat_only,0) FROM sessions WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2)),
		agentID, sessionKey).Scan(&v)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return v != 0, nil
}

// LookupSessionTitle returns the session's title, or "" when the row is
// missing / title never set. Used by the auto-title PostTurn hook to
// skip sessions the user already named.
func (d *DBStore) LookupSessionTitle(ctx context.Context, agentID, sessionKey string) (string, error) {
	var title string
	err := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT COALESCE(title,'') FROM sessions WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2)),
		agentID, sessionKey).Scan(&title)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return title, err
}

// MoveSession flips a session's project_id. Empty string detaches the
// session from its current project (drag-out to "Chats"). The caller
// must have already migrated the workspace files and validated that
// projectID, when non-empty, is a real project the user owns under
// this agent — this method only touches the sessions row.
func (d *DBStore) MoveSession(ctx context.Context, agentID, sessionKey, projectID string) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`UPDATE sessions SET project_id = %s WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2), d.ph(3)),
		projectID, agentID, sessionKey)
	return err
}

// --- Agent files ---
//
// SOUL.md / IDENTITY.md / MEMORY.md / AGENTS.md / BOOTSTRAP.md / etc.
// Keyed on (agent_id, user_id, filename). Every row carries a real
// user_id — there is no shared template row.
//
// Read path: prefer the caller's own row; fall back to the agent
// owner's row when the caller has no override. This lets non-owner
// callers (other humans the agent is shared with, or app_user accounts
// minted on behalf of a downstream app's end-users) inherit the
// owner's customized SOUL.md / IDENTITY.md while still being able to
// fork their own MEMORY.md / USER.md by saving — saves always go to
// the caller's exact row, never the owner's. The runtime additionally
// falls through to a local FS file at <agent_home>/<name> for installs
// that want a global default for an agent.

// GetAgentFile returns the (agent_id, filename) row, or ErrNotFound.
// Flattened: one row per (agent, filename); the per-user overlay is gone.
func (d *DBStore) GetAgentFile(ctx context.Context, agentID, filename string) ([]byte, error) {
	if agentID == "" {
		return nil, errors.New("store: GetAgentFile requires agent_id")
	}
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT content FROM agent_files
			WHERE agent_id = %s AND filename = %s`,
			d.ph(1), d.ph(2)),
		agentID, filename)
	var content string
	if err := row.Scan(&content); err != nil {
		return nil, scanErr(err)
	}
	return []byte(content), nil
}

var agentFileLocks sync.Map // agentID\x00filename -> *sync.Mutex

// AgentFileLock serializes read-modify-write cycles on one agent file
// within this process (memory tidy vs itself).
func AgentFileLock(agentID, filename string) *sync.Mutex {
	key := agentID + "\x00" + filename
	mu, _ := agentFileLocks.LoadOrStore(key, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// CompareAndSwapAgentFile atomically replaces the file when its content
// still matches expect. Under the per-file process lock the read-compare-
// write window is closed, so a concurrent writer between the check and
// the save can no longer silently lose (or lose) either side's bytes.
func (d *DBStore) CompareAndSwapAgentFile(ctx context.Context, agentID, filename string, expect, next []byte, opts ...FileWriteOpt) (bool, error) {
	mu := AgentFileLock(agentID, filename)
	mu.Lock()
	defer mu.Unlock()
	current, err := d.GetAgentFile(ctx, agentID, filename)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return false, err
	}
	if !bytes.Equal(current, expect) {
		return false, nil
	}
	if err := d.SaveAgentFile(ctx, agentID, filename, next, opts...); err != nil {
		return false, err
	}
	return true, nil
}

// SaveAgentFile writes the (agent_id, filename) row (upsert). The
// DO UPDATE's WHERE clause makes same-byte writes no-ops (no updated_at
// bump, no revision), and the affected-row count gates the revision
// insert — one statement replaces the old read-then-write pre-check,
// which also double-read the row on every CAS path. Content changes are
// recorded in agent_file_revisions in the same transaction: the save
// and its history commit or roll back together.
func (d *DBStore) SaveAgentFile(ctx context.Context, agentID, filename string, data []byte, opts ...FileWriteOpt) error {
	if agentID == "" {
		return errors.New("store: SaveAgentFile requires agent_id")
	}
	o := applyFileWriteOpts(opts)
	now := time.Now().UTC()
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var res sql.Result
	if d.dialect == "postgres" {
		res, err = tx.ExecContext(ctx,
			`INSERT INTO agent_files (agent_id, filename, content, updated_at)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (agent_id, filename) DO UPDATE SET content=$3, updated_at=$4
				WHERE agent_files.content <> $3`,
			agentID, filename, string(data), now)
	} else {
		res, err = tx.ExecContext(ctx,
			`INSERT INTO agent_files (agent_id, filename, content, updated_at)
				VALUES (?, ?, ?, ?)
				ON CONFLICT (agent_id, filename) DO UPDATE SET
				  content=excluded.content, updated_at=excluded.updated_at
				WHERE agent_files.content <> excluded.content`,
			agentID, filename, string(data), now)
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return tx.Commit()
	}
	if err := d.recordAgentFileRevision(ctx, tx, agentID, filename, data, o); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DBStore) DeleteAgentFile(ctx context.Context, agentID, filename string) error {
	if agentID == "" {
		return errors.New("store: DeleteAgentFile requires agent_id")
	}
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM agent_files WHERE agent_id = %s AND filename = %s`,
			d.ph(1), d.ph(2)),
		agentID, filename)
	return err
}

// ListAgentFiles returns the filenames stored for agent_id.
func (d *DBStore) ListAgentFiles(ctx context.Context, agentID string) ([]string, error) {
	if agentID == "" {
		return nil, errors.New("store: ListAgentFiles requires agent_id")
	}
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT filename FROM agent_files
			WHERE agent_id = %s ORDER BY filename`,
			d.ph(1)),
		agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, rows.Err()
}

// --- Scoped configs (providers + channels + settings) ---

// ListConfigs returns all rows of the given (kind, scope) tuple. When
// scopeID is empty, it matches any scope_id within the scope — used by
// boot-time enumeration paths (registerChannelsFromStore) that want
// "every agent's channels" across all users without enumerating users
// first. Existing callers that pass a real scopeID continue to get
// exact-match semantics. System rows have scope_id="" anyway so
// system-scope queries are unaffected by this widening.
const configSelectCols = `id, kind, scope, scope_id, name, enabled, data, created_at, updated_at`

func (d *DBStore) ListConfigs(ctx context.Context, kind, agentID string) ([]ConfigRecord, error) {
	scopeID := computeScopeID("", agentID)
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT `+configSelectCols+`
			FROM configs WHERE kind = %s AND scope_id = %s ORDER BY name`,
			d.ph(1), d.ph(2)),
		kind, scopeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanConfigs(rows)
}

func (d *DBStore) ListConfigsByUser(ctx context.Context, kind, userID string) ([]ConfigRecord, error) {
	// scope_id contains the userID for user-scoped rows. For user-agent
	// rows scope_id is "userID/agentID", so we use a prefix match.
	if userID == "" {
		// System rows: scope_id = ''.
		rows, err := d.db.QueryContext(ctx,
			fmt.Sprintf(`SELECT `+configSelectCols+`
				FROM configs WHERE kind = %s AND scope_id = '' ORDER BY name`,
				d.ph(1)),
			kind)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		return scanConfigs(rows)
	}
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT `+configSelectCols+`
			FROM configs WHERE kind = %s AND (scope_id = %s OR scope_id LIKE %s) ORDER BY name`,
			d.ph(1), d.ph(2), d.ph(3)),
		kind, userID, userID+"/%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanConfigs(rows)
}

func (d *DBStore) QueryAllConfigs(ctx context.Context, kind string) ([]ConfigRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT `+configSelectCols+`
			FROM configs WHERE kind = %s ORDER BY scope_id, name`,
			d.ph(1)),
		kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanConfigs(rows)
}

func (d *DBStore) GetConfig(ctx context.Context, id string) (*ConfigRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT `+configSelectCols+` FROM configs WHERE id = %s`, d.ph(1)), id)
	return scanConfigRow(row)
}

func (d *DBStore) GetConfigByName(ctx context.Context, kind, agentID, name string) (*ConfigRecord, error) {
	scopeID := computeScopeID("", agentID)
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT `+configSelectCols+`
			FROM configs WHERE kind = %s AND scope_id = %s AND name = %s`,
			d.ph(1), d.ph(2), d.ph(3)),
		kind, scopeID, name)
	return scanConfigRow(row)
}

func (d *DBStore) SaveConfig(ctx context.Context, c *ConfigRecord) error {
	if c.Kind == "" || c.Name == "" {
		return errors.New("store: SaveConfig requires kind and name")
	}
	// Compute scope and scope_id from (UserID, AgentID) convenience
	// fields when they're set. These fields are kept on the Go struct
	// for backward compat with callers but are NOT persisted as columns.
	c.Scope = computeConfigScope(c.UserID, c.AgentID)
	if c.ScopeID == "" {
		c.ScopeID = computeScopeID(c.UserID, c.AgentID)
	}
	now := time.Now().UTC()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	c.UpdatedAt = now
	if c.ID == "" {
		c.ID = randomConfigID()
	}
	dataBytes, _ := json.Marshal(c.Data)
	if d.dialect == "postgres" {
		_, err := d.db.ExecContext(ctx,
			`INSERT INTO configs (id, kind, scope, scope_id, name, enabled, data, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
				ON CONFLICT (kind, scope_id, name) DO UPDATE SET
				  scope=$3, enabled=$6, data=$7, updated_at=$9`,
			c.ID, c.Kind, c.Scope, c.ScopeID, c.Name, c.Enabled, string(dataBytes), c.CreatedAt, c.UpdatedAt)
		return err
	}
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO configs (id, kind, scope, scope_id, name, enabled, data, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (kind, scope_id, name) DO UPDATE SET
			  scope=excluded.scope, enabled=excluded.enabled,
			  data=excluded.data, updated_at=excluded.updated_at`,
		c.ID, c.Kind, c.Scope, c.ScopeID, c.Name, c.Enabled, string(dataBytes), c.CreatedAt, c.UpdatedAt)
	return err
}

// randomConfigID generates an opaque id for a new configs row. Format
// matches the historical hex-derived shape so anything keying off the
// `sc_` prefix in logs / dashboards keeps recognizing it.
func randomConfigID() string {
	var b [10]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		// fall back to time-derived bytes — collision is fine here, the
		// natural-key upsert is what enforces uniqueness.
		now := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(now >> (i * 8))
		}
	}
	return "sc_" + hex.EncodeToString(b[:])
}

func (d *DBStore) DeleteConfig(ctx context.Context, id string) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM configs WHERE id = %s`, d.ph(1)), id)
	return err
}

func (d *DBStore) LookupChannelByCredential(ctx context.Context, channelType, credKey string) (*ConfigRecord, error) {
	// credential_key column has been removed; channels now live in
	// the channels table. Return ErrNotFound so callers fall through
	// to their channels-table code path.
	return nil, ErrNotFound
}

// configRowID produces a stable id for a (kind, scope, scope_id,
// name) tuple. Used by legacy migrations (migrateAgentsDropModel,
// migrateSkillsAgentEntriesSplit) that wrote rows under the OLD column
// layout — those callers compute IDs from the legacy 4-tuple and we
// preserve the function so the historical ids stay reproducible. New
// callers go through SaveConfig + the natural-key upsert instead.
func configRowID(kind, scope, scopeID, name string) string {
	h := sha256.New()
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write([]byte(scope))
	h.Write([]byte{0})
	h.Write([]byte(scopeID))
	h.Write([]byte{0})
	h.Write([]byte(name))
	return "sc_" + hex.EncodeToString(h.Sum(nil)[:10])
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanConfigRow(row rowScanner) (*ConfigRecord, error) {
	var c ConfigRecord
	var dataStr string
	if err := row.Scan(&c.ID, &c.Kind, &c.Scope, &c.ScopeID, &c.Name, &c.Enabled, &dataStr, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, scanErr(err)
	}
	json.Unmarshal([]byte(dataStr), &c.Data)
	// Populate convenience fields from scope for backward compat.
	switch c.Scope {
	case "user":
		c.UserID = c.ScopeID
	case "agent":
		c.AgentID = c.ScopeID
	case "user-agent":
		// user-agent rows encode "userID/agentID" in scope_id.
		if idx := strings.Index(c.ScopeID, "/"); idx >= 0 {
			c.UserID = c.ScopeID[:idx]
			c.AgentID = c.ScopeID[idx+1:]
		}
	}
	return &c, nil
}

func scanConfigs(rows *sql.Rows) ([]ConfigRecord, error) {
	var out []ConfigRecord
	for rows.Next() {
		var c ConfigRecord
		var dataStr string
		if err := rows.Scan(&c.ID, &c.Kind, &c.Scope, &c.ScopeID, &c.Name, &c.Enabled, &dataStr, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(dataStr), &c.Data)
		switch c.Scope {
		case "user":
			c.UserID = c.ScopeID
		case "agent":
			c.AgentID = c.ScopeID
		case "user-agent":
			if idx := strings.Index(c.ScopeID, "/"); idx >= 0 {
				c.UserID = c.ScopeID[:idx]
				c.AgentID = c.ScopeID[idx+1:]
			}
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// --- Channels (IM bot bindings) ---

const channelSelectCols = `id, user_id, agent_id, type, account_id, enabled, bot_token, base_url, platform_user_id, shared_identity, data, created_at, updated_at`

func (d *DBStore) ListChannels(ctx context.Context, userID, agentID string) ([]ChannelRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT `+channelSelectCols+`
			FROM channels WHERE user_id = %s AND agent_id = %s ORDER BY type, account_id`,
			d.ph(1), d.ph(2)),
		userID, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanChannels(rows)
}

func (d *DBStore) ListAllChannels(ctx context.Context) ([]ChannelRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT `+channelSelectCols+` FROM channels ORDER BY user_id, agent_id, type`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanChannels(rows)
}

func (d *DBStore) GetChannel(ctx context.Context, id string) (*ChannelRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT `+channelSelectCols+` FROM channels WHERE id = %s`, d.ph(1)), id)
	return scanChannelRow(row)
}

func (d *DBStore) SaveChannel(ctx context.Context, ch *ChannelRecord) error {
	if ch.Type == "" || ch.AccountID == "" {
		return errors.New("store: SaveChannel requires type and accountId")
	}
	now := time.Now().UTC()
	if ch.CreatedAt.IsZero() {
		ch.CreatedAt = now
	}
	ch.UpdatedAt = now
	if ch.ID == "" {
		ch.ID = randomChannelID()
	}
	dataBytes, _ := json.Marshal(ch.Data)
	// Convert bools to int for PostgreSQL INTEGER columns.
	enabledInt := 0
	if ch.Enabled {
		enabledInt = 1
	}
	sharedIdent := 0
	if ch.SharedIdentity {
		sharedIdent = 1
	}
	if d.dialect == "postgres" {
		_, err := d.db.ExecContext(ctx,
			`INSERT INTO channels (id, user_id, agent_id, type, account_id, enabled, bot_token, base_url, platform_user_id, shared_identity, data, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
				ON CONFLICT (type, account_id) DO UPDATE SET
				  user_id=$2, agent_id=$3, enabled=$6, bot_token=$7, base_url=$8,
				  platform_user_id=$9, shared_identity=$10, data=$11, updated_at=$13`,
			ch.ID, ch.UserID, ch.AgentID, ch.Type, ch.AccountID, enabledInt, ch.BotToken, ch.BaseURL, ch.PlatformUserID, sharedIdent, string(dataBytes), ch.CreatedAt, ch.UpdatedAt)
		return err
	}
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO channels (id, user_id, agent_id, type, account_id, enabled, bot_token, base_url, platform_user_id, shared_identity, data, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (type, account_id) DO UPDATE SET
			  user_id=excluded.user_id, agent_id=excluded.agent_id, enabled=excluded.enabled,
			  bot_token=excluded.bot_token, base_url=excluded.base_url,
			  platform_user_id=excluded.platform_user_id, shared_identity=excluded.shared_identity,
			  data=excluded.data, updated_at=excluded.updated_at`,
		ch.ID, ch.UserID, ch.AgentID, ch.Type, ch.AccountID, enabledInt, ch.BotToken, ch.BaseURL, ch.PlatformUserID, sharedIdent, string(dataBytes), ch.CreatedAt, ch.UpdatedAt)
	return err
}

func (d *DBStore) DeleteChannel(ctx context.Context, id string) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM channels WHERE id = %s`, d.ph(1)), id)
	return err
}

func (d *DBStore) LookupChannel(ctx context.Context, channelType, accountID string) (*ChannelRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT `+channelSelectCols+`
			FROM channels WHERE type = %s AND account_id = %s LIMIT 1`,
			d.ph(1), d.ph(2)),
		channelType, accountID)
	return scanChannelRow(row)
}

func randomChannelID() string {
	var b [10]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		now := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(now >> (i * 8))
		}
	}
	return "ch_" + hex.EncodeToString(b[:])
}

func scanChannelRow(row rowScanner) (*ChannelRecord, error) {
	var c ChannelRecord
	var dataStr string
	var enabledInt, sharedIdent int
	if err := row.Scan(&c.ID, &c.UserID, &c.AgentID, &c.Type, &c.AccountID, &enabledInt, &c.BotToken, &c.BaseURL, &c.PlatformUserID, &sharedIdent, &dataStr, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, scanErr(err)
	}
	c.Enabled = enabledInt != 0
	c.SharedIdentity = sharedIdent != 0
	json.Unmarshal([]byte(dataStr), &c.Data)
	return &c, nil
}

func scanChannels(rows *sql.Rows) ([]ChannelRecord, error) {
	var out []ChannelRecord
	for rows.Next() {
		var c ChannelRecord
		var dataStr string
		var enabledInt, sharedIdent int
		if err := rows.Scan(&c.ID, &c.UserID, &c.AgentID, &c.Type, &c.AccountID, &enabledInt, &c.BotToken, &c.BaseURL, &c.PlatformUserID, &sharedIdent, &dataStr, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		c.Enabled = enabledInt != 0
		c.SharedIdentity = sharedIdent != 0
		json.Unmarshal([]byte(dataStr), &c.Data)
		out = append(out, c)
	}
	return out, rows.Err()
}

// migrateChannelsFromConfigs copies kind='channel' configs rows into the
// new channels table. Skipped when the channels table already has data
// (i.e. migration already ran). Old configs rows are kept for rollback.
func (d *DBStore) migrateChannelsFromConfigs(ctx context.Context) error {
	exists, err := d.tableExists(ctx, "channels")
	if err != nil || !exists {
		return err
	}
	// Skip the copy if channels table already has data.
	var count int
	if err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM channels`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	// Read all channel configs.
	configRows, err := d.db.QueryContext(ctx,
		`SELECT `+configSelectCols+` FROM configs WHERE kind = 'channel'`)
	if err != nil {
		return err
	}
	defer configRows.Close()
	configs, err := scanConfigs(configRows)
	if err != nil {
		return err
	}
	for _, cfg := range configs {
		// Each config row may have multiple accounts in its data JSON.
		// Extract them and create one channel row per account.
		var cc struct {
			BotToken string                     `json:"botToken"`
			BaseURL  string                     `json:"baseUrl"`
			Accounts map[string]json.RawMessage `json:"accounts"`
		}
		if blob, merr := json.Marshal(cfg.Data); merr == nil {
			_ = json.Unmarshal(blob, &cc)
		}
		if len(cc.Accounts) == 0 {
			// Single-bot legacy shape: one channel row with credential_key as accountID.
			ch := &ChannelRecord{
				ID:        randomChannelID(),
				UserID:    cfg.UserID,
				AgentID:   cfg.AgentID,
				Type:      cfg.Name,
				AccountID: cfg.CredentialKey,
				Enabled:   cfg.Enabled,
				BotToken:  cc.BotToken,
				BaseURL:   cc.BaseURL,
				Data:      cfg.Data,
				CreatedAt: cfg.CreatedAt,
				UpdatedAt: cfg.UpdatedAt,
			}
			if ch.AccountID == "" {
				ch.AccountID = cfg.Name // fallback
			}
			if err := d.SaveChannel(ctx, ch); err != nil {
				slog.Warn("migrate channel from config failed",
					"config_id", cfg.ID, "type", cfg.Name, "error", err)
			}
			continue
		}
		// Multi-account: one channel row per account entry.
		for accountID, rawAcct := range cc.Accounts {
			var acct struct {
				BotToken string `json:"botToken"`
				BaseURL  string `json:"baseUrl"`
				UserID   string `json:"userId"`
			}
			_ = json.Unmarshal(rawAcct, &acct)
			botToken := acct.BotToken
			if botToken == "" {
				botToken = cc.BotToken
			}
			baseURL := acct.BaseURL
			if baseURL == "" {
				baseURL = cc.BaseURL
			}
			ch := &ChannelRecord{
				ID:             randomChannelID(),
				UserID:         cfg.UserID,
				AgentID:        cfg.AgentID,
				Type:           cfg.Name,
				AccountID:      accountID,
				Enabled:        cfg.Enabled,
				BotToken:       botToken,
				BaseURL:        baseURL,
				PlatformUserID: acct.UserID,
				Data:           cfg.Data,
				CreatedAt:      cfg.CreatedAt,
				UpdatedAt:      cfg.UpdatedAt,
			}
			if err := d.SaveChannel(ctx, ch); err != nil {
				slog.Warn("migrate channel from config failed",
					"config_id", cfg.ID, "type", cfg.Name, "account", accountID, "error", err)
			}
		}
	}
	if len(configs) > 0 {
		slog.Info("migrated channel configs to channels table", "count", len(configs))
		// Clean up: delete channel rows from configs after successful copy.
		if _, err := d.db.ExecContext(ctx, `DELETE FROM configs WHERE kind = 'channel'`); err != nil {
			slog.Warn("failed to clean channel rows from configs", "error", err)
		}
	}
	return nil
}

// migrateConfigsDropLegacyColumns removes the user_id, agent_id, and
// credential_key columns from configs. These are redundant: scope_id
// replaces user_id+agent_id, and credential_key was only used by
// channels which now have their own table.
//
// Idempotent: skips if user_id column no longer exists.
func (d *DBStore) migrateConfigsDropLegacyColumns(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "configs", "user_id")
	if err != nil {
		return err
	}
	if !has {
		// Already migrated — nothing to do.
		return nil
	}

	if d.dialect == "postgres" {
		// Recompute scope_id for user-agent rows before dropping the columns.
		if _, err := d.db.ExecContext(ctx,
			`UPDATE configs SET scope_id = user_id || '/' || agent_id
			 WHERE user_id != '' AND agent_id != ''`); err != nil {
			return fmt.Errorf("postgres recompute scope_id: %w", err)
		}
		// Postgres supports ALTER TABLE DROP COLUMN directly.
		stmts := []string{
			`ALTER TABLE configs DROP CONSTRAINT IF EXISTS configs_kind_user_id_agent_id_name_key`,
			`DROP INDEX IF EXISTS idx_configs_lookup`,
			`DROP INDEX IF EXISTS idx_configs_credential`,
			`ALTER TABLE configs DROP COLUMN IF EXISTS user_id`,
			`ALTER TABLE configs DROP COLUMN IF EXISTS agent_id`,
			`ALTER TABLE configs DROP COLUMN IF EXISTS credential_key`,
			`CREATE UNIQUE INDEX IF NOT EXISTS configs_kind_scope_id_name_key ON configs (kind, scope_id, name)`,
			`CREATE INDEX IF NOT EXISTS idx_configs_scope ON configs (kind, scope_id)`,
		}
		for _, s := range stmts {
			if _, err := d.db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("postgres migrate configs drop legacy: %w\nSQL: %s", err, s)
			}
		}
		return nil
	}

	// SQLite: rebuild the table via copy-rename.
	stmts := []string{
		`CREATE TABLE configs_new (
			id TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			scope TEXT NOT NULL DEFAULT '',
			scope_id TEXT NOT NULL DEFAULT '',
			name TEXT NOT NULL,
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			data TEXT NOT NULL DEFAULT '{}',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE (kind, scope_id, name)
		)`,
		// Recompute scope_id: user-agent rows (both user_id and agent_id
		// non-empty) get "user_id/agent_id"; other rows keep scope_id as-is.
		`INSERT INTO configs_new (id, kind, scope, scope_id, name, enabled, data, created_at, updated_at)
		   SELECT id, kind, scope,
		     CASE WHEN user_id != '' AND agent_id != '' THEN user_id || '/' || agent_id
		          ELSE scope_id END,
		     name, enabled, data, created_at, updated_at
		   FROM configs`,
		`DROP TABLE configs`,
		`ALTER TABLE configs_new RENAME TO configs`,
		`DROP INDEX IF EXISTS idx_configs_lookup`,
		`DROP INDEX IF EXISTS idx_configs_credential`,
		`CREATE INDEX IF NOT EXISTS idx_configs_scope ON configs (kind, scope_id)`,
	}
	for _, s := range stmts {
		if _, err := d.db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("sqlite migrate configs drop legacy: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateChannelsAddSharedIdentity retrofits a shared_identity column
// onto the channels table. Default 0 (off) — each platform sender gets
// an isolated chatter. When set to 1, inbound messages use the channel
// owner's user_id as chatter so sessions and memory are shared across
// the owner's personal channels.
func (d *DBStore) migrateChannelsAddSharedIdentity(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "channels", "shared_identity")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	_, err = d.db.ExecContext(ctx,
		`ALTER TABLE channels ADD COLUMN shared_identity INTEGER NOT NULL DEFAULT 0`)
	return err
}

// --- Cron jobs ---

// cronSelectCols is derived from cronJobColumnDefs (cron_schema.go); the
// Scan calls in GetCronJob / scanCronJobs follow the same order.
var cronSelectCols = strings.Join(cronJobReadCols, ", ")

func (d *DBStore) ListCronJobsByAgent(ctx context.Context, agentID string) ([]CronJobRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT `+cronSelectCols+` FROM cron_jobs WHERE agent_id = %s ORDER BY created_at`, d.ph(1)),
		agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCronJobs(rows)
}

func (d *DBStore) GetCronJob(ctx context.Context, jobID string) (*CronJobRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT `+cronSelectCols+` FROM cron_jobs WHERE id = %s`, d.ph(1)), jobID)
	var j CronJobRecord
	var lastRun, nextRun sql.NullTime
	if err := row.Scan(&j.ID, &j.AgentID, &j.Name, &j.Type, &j.Schedule, &j.Message, &j.Channel, &j.ChatID, &j.AccountID, &j.Timezone, &j.Enabled, &lastRun, &nextRun, &j.FailureCount, &j.Background, &j.Deliver, &j.CreatedAt); err != nil {
		return nil, scanErr(err)
	}
	if lastRun.Valid {
		j.LastRun = &lastRun.Time
	}
	if nextRun.Valid {
		j.NextRun = &nextRun.Time
	}
	return &j, nil
}

func (d *DBStore) SaveCronJob(ctx context.Context, job *CronJobRecord) error {
	if job.AgentID == "" {
		return errors.New("store: cron job.agent_id is required")
	}
	if job.CreatedAt.IsZero() {
		job.CreatedAt = time.Now().UTC()
	}
	_, err := d.db.ExecContext(ctx, cronJobInsertSQL(d.dialect),
		job.ID, job.AgentID, job.Name, job.Type, job.Schedule, job.Message, job.Channel, job.ChatID, job.AccountID, job.Timezone, job.Enabled, job.LastRun, job.NextRun, job.Background, job.Deliver, job.CreatedAt)
	return err
}

func (d *DBStore) DeleteCronJob(ctx context.Context, jobID string) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM cron_jobs WHERE id = %s`, d.ph(1)), jobID)
	return err
}

func (d *DBStore) GetDueCronJobs(ctx context.Context, now time.Time) ([]CronJobRecord, error) {
	var rows *sql.Rows
	var err error
	if d.dialect == "postgres" {
		rows, err = d.db.QueryContext(ctx,
			`SELECT `+cronSelectCols+` FROM cron_jobs WHERE enabled = true AND next_run <= $1 ORDER BY next_run`, now)
	} else {
		rows, err = d.db.QueryContext(ctx,
			`SELECT `+cronSelectCols+` FROM cron_jobs WHERE enabled = 1 AND next_run <= ? ORDER BY next_run`, now)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCronJobs(rows)
}

func (d *DBStore) LockCronJob(ctx context.Context, jobID, instanceID string) (bool, error) {
	now := time.Now()
	fiveMinAgo := now.Add(-5 * time.Minute)
	var res sql.Result
	var err error
	if d.dialect == "postgres" {
		res, err = d.db.ExecContext(ctx,
			`UPDATE cron_jobs SET locked_by=$1, locked_at=$2 WHERE id=$3 AND (locked_by IS NULL OR locked_at < $4)`,
			instanceID, now, jobID, fiveMinAgo)
	} else {
		res, err = d.db.ExecContext(ctx,
			`UPDATE cron_jobs SET locked_by=?, locked_at=? WHERE id=? AND (locked_by IS NULL OR locked_at < ?)`,
			instanceID, now, jobID, fiveMinAgo)
	}
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (d *DBStore) UpdateCronJobRun(ctx context.Context, jobID string, lastRun, nextRun time.Time) error {
	// A successful tick clears failure_count too — the row only
	// auto-deletes on a *consecutive* run of misses.
	if d.dialect == "postgres" {
		_, err := d.db.ExecContext(ctx,
			`UPDATE cron_jobs SET last_run=$1, next_run=$2, failure_count=0, locked_by=NULL, locked_at=NULL WHERE id=$3`,
			lastRun, nextRun, jobID)
		return err
	}
	_, err := d.db.ExecContext(ctx,
		`UPDATE cron_jobs SET last_run=?, next_run=?, failure_count=0, locked_by=NULL, locked_at=NULL WHERE id=?`,
		lastRun, nextRun, jobID)
	return err
}

// IncrementCronJobFailure atomically bumps failure_count and returns
// the new total. Also clears the lock so the next tick is free to
// retry (or, if the caller decides to delete the row at threshold,
// the row goes away cleanly without a stuck lock).
func (d *DBStore) IncrementCronJobFailure(ctx context.Context, jobID string) (int, error) {
	if d.dialect == "postgres" {
		var n int
		err := d.db.QueryRowContext(ctx,
			`UPDATE cron_jobs SET failure_count = failure_count + 1, locked_by=NULL, locked_at=NULL
				WHERE id = $1 RETURNING failure_count`, jobID).Scan(&n)
		if err != nil {
			return 0, scanErr(err)
		}
		return n, nil
	}
	if _, err := d.db.ExecContext(ctx,
		`UPDATE cron_jobs SET failure_count = failure_count + 1, locked_by=NULL, locked_at=NULL WHERE id=?`,
		jobID); err != nil {
		return 0, err
	}
	var n int
	if err := d.db.QueryRowContext(ctx, `SELECT failure_count FROM cron_jobs WHERE id = ?`, jobID).Scan(&n); err != nil {
		return 0, scanErr(err)
	}
	return n, nil
}

// AdvanceCronJobFailure records a missed tick in one statement: next_run
// moves to the caller-supplied time and failure_count increments, so the
// grace counter survives the advancement (see Store.AdvanceCronJobFailure).
func (d *DBStore) AdvanceCronJobFailure(ctx context.Context, jobID string, lastRun, nextRun time.Time) (int, error) {
	if d.dialect == "postgres" {
		var n int
		err := d.db.QueryRowContext(ctx,
			`UPDATE cron_jobs SET last_run=$1, next_run=$2, failure_count = failure_count + 1, locked_by=NULL, locked_at=NULL
			 WHERE id=$3 RETURNING failure_count`, lastRun, nextRun, jobID).Scan(&n)
		if err != nil {
			return 0, scanErr(err)
		}
		return n, nil
	}
	if _, err := d.db.ExecContext(ctx,
		`UPDATE cron_jobs SET last_run=?, next_run=?, failure_count = failure_count + 1, locked_by=NULL, locked_at=NULL WHERE id=?`,
		lastRun, nextRun, jobID); err != nil {
		return 0, err
	}
	var n int
	if err := d.db.QueryRowContext(ctx, `SELECT failure_count FROM cron_jobs WHERE id = ?`, jobID).Scan(&n); err != nil {
		return 0, scanErr(err)
	}
	return n, nil
}

func (d *DBStore) GetNextDueTime(ctx context.Context) (time.Time, error) {
	var q string
	if d.dialect == "postgres" {
		// Postgres returns a proper timestamp — sql.NullTime works.
		q = `SELECT MIN(next_run) FROM cron_jobs WHERE enabled = true AND next_run IS NOT NULL`
		var t sql.NullTime
		if err := d.db.QueryRowContext(ctx, q).Scan(&t); err != nil {
			return time.Time{}, err
		}
		if !t.Valid {
			return time.Time{}, nil
		}
		return t.Time, nil
	}
	// SQLite returns MIN() as a string — scan into NullString, then parse.
	q = `SELECT MIN(next_run) FROM cron_jobs WHERE enabled = 1 AND next_run IS NOT NULL`
	var s sql.NullString
	if err := d.db.QueryRowContext(ctx, q).Scan(&s); err != nil {
		return time.Time{}, err
	}
	if !s.Valid || s.String == "" {
		return time.Time{}, nil
	}
	return parseTimeString(s.String), nil
}

// --- Channel leases ---
//
// Cross-process singleton gate for polling / persistent-connection
// channel adapters. The pattern is one row per (channel, account_id);
// the holder writes its instanceID into holder_id and renews
// expires_at on a periodic tick. A peer wanting to take over has to
// wait until expires_at has passed — at that point the same upsert
// query atomically rotates the row to the new holder.

// AcquireChannelLease attempts to take the (channel, accountID) lease
// for `ttl`. Returns true only when the row was either absent, already
// held by holderID (renew), or expired (steal). A concurrent acquirer
// that loses the race gets (false, nil) — not an error.
func (d *DBStore) AcquireChannelLease(ctx context.Context, channel, accountID, holderID string, ttl time.Duration) (bool, error) {
	now := time.Now()
	expires := now.Add(ttl)
	if d.dialect == "postgres" {
		// ON CONFLICT updates the row only when the previous holder's
		// lease has expired OR we already hold it (renew). The WHERE
		// clause is essential — without it, a second instance would
		// steal the lease the moment its INSERT collided.
		res, err := d.db.ExecContext(ctx,
			`INSERT INTO channel_leases (channel, account_id, holder_id, expires_at)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (channel, account_id) DO UPDATE
				SET holder_id = EXCLUDED.holder_id, expires_at = EXCLUDED.expires_at
				WHERE channel_leases.expires_at < $5 OR channel_leases.holder_id = $3`,
			channel, accountID, holderID, expires, now)
		if err != nil {
			return false, err
		}
		n, _ := res.RowsAffected()
		return n > 0, nil
	}
	// SQLite path: ON CONFLICT DO UPDATE ... WHERE is supported in
	// modernc.org/sqlite (SQLite 3.24+). Same semantics as the PG
	// branch above; placeholder syntax differs.
	res, err := d.db.ExecContext(ctx,
		`INSERT INTO channel_leases (channel, account_id, holder_id, expires_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT (channel, account_id) DO UPDATE
			SET holder_id = excluded.holder_id, expires_at = excluded.expires_at
			WHERE channel_leases.expires_at < ? OR channel_leases.holder_id = ?`,
		channel, accountID, holderID, expires, now, holderID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// RenewChannelLease extends an already-held lease. Returns false (not
// an error) when the row's holder_id no longer matches — meaning the
// previous holder's TTL elapsed and a peer took over while we were
// off-cpu. Callers MUST treat false as "stop polling immediately": the
// peer is now driving inbound for this (channel, account_id) pair.
func (d *DBStore) RenewChannelLease(ctx context.Context, channel, accountID, holderID string, ttl time.Duration) (bool, error) {
	expires := time.Now().Add(ttl)
	var res sql.Result
	var err error
	if d.dialect == "postgres" {
		res, err = d.db.ExecContext(ctx,
			`UPDATE channel_leases SET expires_at = $1
				WHERE channel = $2 AND account_id = $3 AND holder_id = $4`,
			expires, channel, accountID, holderID)
	} else {
		res, err = d.db.ExecContext(ctx,
			`UPDATE channel_leases SET expires_at = ?
				WHERE channel = ? AND account_id = ? AND holder_id = ?`,
			expires, channel, accountID, holderID)
	}
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ReleaseChannelLease voluntarily drops the lease so a peer can pick
// it up on its next acquire attempt without waiting for TTL. Bounded
// by holder_id so a stale Release from an evicted instance can't
// accidentally invalidate the current holder's row.
func (d *DBStore) ReleaseChannelLease(ctx context.Context, channel, accountID, holderID string) error {
	var err error
	if d.dialect == "postgres" {
		_, err = d.db.ExecContext(ctx,
			`DELETE FROM channel_leases WHERE channel = $1 AND account_id = $2 AND holder_id = $3`,
			channel, accountID, holderID)
	} else {
		_, err = d.db.ExecContext(ctx,
			`DELETE FROM channel_leases WHERE channel = ? AND account_id = ? AND holder_id = ?`,
			channel, accountID, holderID)
	}
	return err
}

// --- Projects ---

func (d *DBStore) ListProjects(ctx context.Context, agentID string) ([]ProjectRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT project_id, name, description, created_at, updated_at, COALESCE(pinned,0) FROM projects
			WHERE agent_id = %s ORDER BY COALESCE(pinned,0) DESC, updated_at DESC`,
			d.ph(1)),
		agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProjectRecord
	for rows.Next() {
		p := ProjectRecord{AgentID: agentID}
		var pinned int
		if err := rows.Scan(&p.ID, &p.Name, &p.Description, &p.CreatedAt, &p.UpdatedAt, &pinned); err != nil {
			return nil, err
		}
		p.Pinned = pinned != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

func (d *DBStore) GetProject(ctx context.Context, agentID, projectID string) (*ProjectRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT name, description, COALESCE(pinned,0), created_at, updated_at FROM projects
			WHERE agent_id = %s AND project_id = %s`,
			d.ph(1), d.ph(2)),
		agentID, projectID)
	p := ProjectRecord{AgentID: agentID, ID: projectID}
	var pinned int
	if err := row.Scan(&p.Name, &p.Description, &pinned, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return nil, scanErr(err)
	}
	p.Pinned = pinned != 0
	return &p, nil
}

// SaveProject upserts. created_at is preserved on update; updated_at
// is bumped every write. Empty name is allowed at the row level — the
// HTTP handler enforces non-empty so we don't double-validate here.
// Pinned round-trips through the upsert so a read-modify-write (the
// PATCH handler) preserves it, and the sidebar pin toggle can set it.
func (d *DBStore) SaveProject(ctx context.Context, p *ProjectRecord) error {
	if p.AgentID == "" || p.ID == "" {
		return errors.New("store: SaveProject requires agent_id, project_id")
	}
	now := time.Now().UTC()
	pin := 0
	if p.Pinned {
		pin = 1
	}
	if d.dialect == "postgres" {
		_, err := d.db.ExecContext(ctx,
			`INSERT INTO projects (agent_id, project_id, name, description, pinned, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $6)
				ON CONFLICT (agent_id, project_id) DO UPDATE
				SET name=$3, description=$4, pinned=$5, updated_at=$6`,
			p.AgentID, p.ID, p.Name, p.Description, pin, now)
		return err
	}
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO projects (agent_id, project_id, name, description, pinned, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (agent_id, project_id) DO UPDATE SET
			  name=excluded.name, description=excluded.description, pinned=excluded.pinned, updated_at=excluded.updated_at`,
		p.AgentID, p.ID, p.Name, p.Description, pin, now, now)
	return err
}

// DeleteProject removes the row. Caller must ensure no sessions still
// reference it (via CountProjectSessions); this method does not check
// because the handler decides the policy (block vs cascade) — the
// store stays mechanical.
func (d *DBStore) DeleteProject(ctx context.Context, agentID, projectID string) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM projects WHERE agent_id = %s AND project_id = %s`,
			d.ph(1), d.ph(2)),
		agentID, projectID)
	return err
}

func (d *DBStore) CountProjectSessions(ctx context.Context, agentID, projectID string) (int, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT COUNT(*) FROM sessions WHERE agent_id = %s AND project_id = %s`,
			d.ph(1), d.ph(2)),
		agentID, projectID)
	var n int
	if err := row.Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// --- Project runtimes (live-app layer) ---

const projectRuntimeCols = `template_ref, status, dev_port, host_port, preview_url, container_id, git_ref, last_error, created_at, updated_at`

func scanProjectRuntime(r *ProjectRuntimeRecord, sc func(...any) error) error {
	return sc(&r.TemplateRef, &r.Status, &r.DevPort, &r.HostPort, &r.PreviewURL,
		&r.ContainerID, &r.GitRef, &r.LastError, &r.CreatedAt, &r.UpdatedAt)
}

func (d *DBStore) GetProjectRuntime(ctx context.Context, agentID, projectID string) (*ProjectRuntimeRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT `+projectRuntimeCols+` FROM project_runtimes
			WHERE agent_id = %s AND project_id = %s`,
			d.ph(1), d.ph(2)),
		agentID, projectID)
	rec := ProjectRuntimeRecord{AgentID: agentID, ProjectID: projectID}
	if err := scanProjectRuntime(&rec, row.Scan); err != nil {
		return nil, scanErr(err)
	}
	return &rec, nil
}

// SaveProjectRuntime upserts. created_at is preserved on update;
// updated_at is bumped every write. Status defaults to 'none' at the
// row level if the caller left it empty.
func (d *DBStore) SaveProjectRuntime(ctx context.Context, r *ProjectRuntimeRecord) error {
	if r.AgentID == "" || r.ProjectID == "" {
		return errors.New("store: SaveProjectRuntime requires agent_id, project_id")
	}
	if r.Status == "" {
		r.Status = "none"
	}
	now := time.Now().UTC()
	if d.dialect == "postgres" {
		_, err := d.db.ExecContext(ctx,
			`INSERT INTO project_runtimes (agent_id, project_id, template_ref, status, dev_port, host_port, preview_url, container_id, git_ref, last_error, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11)
				ON CONFLICT (agent_id, project_id) DO UPDATE SET
				  template_ref=$3, status=$4, dev_port=$5, host_port=$6, preview_url=$7,
				  container_id=$8, git_ref=$9, last_error=$10, updated_at=$11`,
			r.AgentID, r.ProjectID, r.TemplateRef, r.Status, r.DevPort, r.HostPort,
			r.PreviewURL, r.ContainerID, r.GitRef, r.LastError, now)
		return err
	}
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO project_runtimes (agent_id, project_id, template_ref, status, dev_port, host_port, preview_url, container_id, git_ref, last_error, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (agent_id, project_id) DO UPDATE SET
			  template_ref=excluded.template_ref, status=excluded.status, dev_port=excluded.dev_port,
			  host_port=excluded.host_port, preview_url=excluded.preview_url, container_id=excluded.container_id,
			  git_ref=excluded.git_ref, last_error=excluded.last_error, updated_at=excluded.updated_at`,
		r.AgentID, r.ProjectID, r.TemplateRef, r.Status, r.DevPort, r.HostPort,
		r.PreviewURL, r.ContainerID, r.GitRef, r.LastError, now, now)
	return err
}

func (d *DBStore) DeleteProjectRuntime(ctx context.Context, agentID, projectID string) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM project_runtimes WHERE agent_id = %s AND project_id = %s`,
			d.ph(1), d.ph(2)),
		agentID, projectID)
	return err
}

// ListAllProjectRuntimes returns every runtime row across all owners.
// Used by the idle sweeper to evict stale containers; deliberately not
// user-scoped.
func (d *DBStore) ListAllProjectRuntimes(ctx context.Context) ([]ProjectRuntimeRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT agent_id, project_id, `+projectRuntimeCols+` FROM project_runtimes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProjectRuntimeRecord
	for rows.Next() {
		var rec ProjectRuntimeRecord
		if err := rows.Scan(&rec.AgentID, &rec.ProjectID,
			&rec.TemplateRef, &rec.Status, &rec.DevPort, &rec.HostPort, &rec.PreviewURL,
			&rec.ContainerID, &rec.GitRef, &rec.LastError, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// parseTimeString tries common time formats that modernc.org/sqlite may
// produce for TIMESTAMP columns (RFC3339, RFC3339Nano, and the Go default
// format that older code paths wrote).
func parseTimeString(s string) time.Time {
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func scanCronJobs(rows *sql.Rows) ([]CronJobRecord, error) {
	var jobs []CronJobRecord
	for rows.Next() {
		var j CronJobRecord
		var lastRun, nextRun sql.NullTime
		if err := rows.Scan(&j.ID, &j.AgentID, &j.Name, &j.Type, &j.Schedule, &j.Message, &j.Channel, &j.ChatID, &j.AccountID, &j.Timezone, &j.Enabled, &lastRun, &nextRun, &j.FailureCount, &j.Background, &j.Deliver, &j.CreatedAt); err != nil {
			return nil, err
		}
		if lastRun.Valid {
			j.LastRun = &lastRun.Time
		}
		if nextRun.Valid {
			j.NextRun = &nextRun.Time
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// --- Agent goals ---
//
// All goal columns ride together on every CRUD path — mutations happen
// via "read, mutate domain object, write back" rather than partial
// updates. Keeps the per-turn accounting logic in Go rather than
// scattered across UPDATE … SET fragments.
//
// Legacy columns (last_accounted_token_usage / time_used_seconds /
// last_accounted_at / safety_max_iterations / iterations) still exist
// on old SQLite databases — they're not in the current CREATE TABLE
// and the SQL below neither reads nor writes them.
const goalSelectCols = `id, agent_id, session_key, owner_user_id, channel, account_id, chat_id, project_id, objective, status, token_budget, tokens_used, created_at, updated_at`

func (d *DBStore) CreateGoal(ctx context.Context, g *GoalRecord) error {
	if g.AgentID == "" || g.SessionKey == "" {
		return errors.New("store: goal.agent_id and session_key are required")
	}
	if g.OwnerUserID == "" {
		return errors.New("store: goal.owner_user_id is required")
	}
	now := time.Now().UTC()
	if g.CreatedAt.IsZero() {
		g.CreatedAt = now
	}
	if g.UpdatedAt.IsZero() {
		g.UpdatedAt = now
	}
	if g.Status == "" {
		g.Status = "active"
	}
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`INSERT INTO agent_goals (id, agent_id, session_key, owner_user_id, channel, account_id, chat_id, project_id, objective, status, token_budget, tokens_used, created_at, updated_at)
			VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)`,
			d.ph(1), d.ph(2), d.ph(3), d.ph(4), d.ph(5), d.ph(6), d.ph(7), d.ph(8), d.ph(9), d.ph(10), d.ph(11), d.ph(12), d.ph(13), d.ph(14)),
		g.ID, g.AgentID, g.SessionKey, g.OwnerUserID,
		g.Channel, g.AccountID, g.ChatID, g.ProjectID,
		g.Objective, g.Status,
		g.TokenBudget, g.TokensUsed, g.CreatedAt, g.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrGoalAlreadyExists
		}
		return err
	}
	return nil
}

func (d *DBStore) GetGoalBySession(ctx context.Context, agentID, sessionKey string) (*GoalRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT `+goalSelectCols+` FROM agent_goals WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2)),
		agentID, sessionKey)
	return scanGoal(row)
}

func (d *DBStore) UpdateGoal(ctx context.Context, g *GoalRecord) error {
	if g.ID == "" {
		return errors.New("store: goal.id is required for UpdateGoal")
	}
	g.UpdatedAt = time.Now().UTC()
	res, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`UPDATE agent_goals
			SET status = %s, token_budget = %s, tokens_used = %s, updated_at = %s
			WHERE id = %s`,
			d.ph(1), d.ph(2), d.ph(3), d.ph(4), d.ph(5)),
		g.Status, g.TokenBudget, g.TokensUsed, g.UpdatedAt, g.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (d *DBStore) DeleteGoal(ctx context.Context, goalID string) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM agent_goals WHERE id = %s`, d.ph(1)), goalID)
	return err
}

// scanGoal reads one row (from QueryRow) into a GoalRecord. Returns
// ErrNotFound (via scanErr) when the query matched nothing.
func scanGoal(row *sql.Row) (*GoalRecord, error) {
	var g GoalRecord
	var tokenBudget sql.NullInt64
	if err := row.Scan(&g.ID, &g.AgentID, &g.SessionKey, &g.OwnerUserID,
		&g.Channel, &g.AccountID, &g.ChatID, &g.ProjectID,
		&g.Objective, &g.Status,
		&tokenBudget, &g.TokensUsed, &g.CreatedAt, &g.UpdatedAt); err != nil {
		return nil, scanErr(err)
	}
	if tokenBudget.Valid {
		g.TokenBudget = &tokenBudget.Int64
	}
	return &g, nil
}

// isUniqueViolation reports whether err is a UNIQUE-constraint
// violation in either Postgres (SQLSTATE 23505) or SQLite (substring
// "UNIQUE constraint failed"). Both drivers expose enough detail in
// the error text to identify this without importing driver packages.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	// Postgres lib/pq surfaces "pq: duplicate key value violates unique constraint"
	if strings.Contains(msg, "duplicate key value") {
		return true
	}
	// modernc.org/sqlite reports "UNIQUE constraint failed: <table>.<col>"
	if strings.Contains(msg, "UNIQUE constraint failed") {
		return true
	}
	return false
}

// --- Regex Hooks ---

const regexHookCols = `id, agent_id, name, pattern, cli_command, sort_order, continue_on_match, enabled, show_error, error_message, feed_to_llm, created_at, updated_at`

func (d *DBStore) ListRegexHooks(ctx context.Context, agentID string) ([]RegexHookRecord, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT `+regexHookCols+` FROM agent_regex_hooks WHERE agent_id = %s ORDER BY sort_order`, d.ph(1)),
		agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hooks []RegexHookRecord
	for rows.Next() {
		var h RegexHookRecord
		if err := rows.Scan(&h.ID, &h.AgentID, &h.Name, &h.Pattern, &h.CLICommand, &h.SortOrder, &h.ContinueOnMatch, &h.Enabled, &h.ShowError, &h.ErrorMessage, &h.FeedToLLM, &h.CreatedAt, &h.UpdatedAt); err != nil {
			return nil, err
		}
		hooks = append(hooks, h)
	}
	return hooks, rows.Err()
}

func (d *DBStore) GetRegexHook(ctx context.Context, hookID string) (*RegexHookRecord, error) {
	row := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT `+regexHookCols+` FROM agent_regex_hooks WHERE id = %s`, d.ph(1)), hookID)
	var h RegexHookRecord
	if err := row.Scan(&h.ID, &h.AgentID, &h.Name, &h.Pattern, &h.CLICommand, &h.SortOrder, &h.ContinueOnMatch, &h.Enabled, &h.ShowError, &h.ErrorMessage, &h.FeedToLLM, &h.CreatedAt, &h.UpdatedAt); err != nil {
		return nil, scanErr(err)
	}
	return &h, nil
}

func (d *DBStore) SaveRegexHook(ctx context.Context, h *RegexHookRecord) error {
	now := time.Now()
	if h.CreatedAt.IsZero() {
		h.CreatedAt = now
	}
	h.UpdatedAt = now
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`INSERT INTO agent_regex_hooks (%s) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)
			ON CONFLICT(id) DO UPDATE SET name=%s, pattern=%s, cli_command=%s, sort_order=%s, continue_on_match=%s, enabled=%s, show_error=%s, error_message=%s, feed_to_llm=%s, updated_at=%s`,
			regexHookCols,
			d.ph(1), d.ph(2), d.ph(3), d.ph(4), d.ph(5), d.ph(6), d.ph(7), d.ph(8), d.ph(9), d.ph(10), d.ph(11), d.ph(12), d.ph(13),
			d.ph(14), d.ph(15), d.ph(16), d.ph(17), d.ph(18), d.ph(19), d.ph(20), d.ph(21), d.ph(22), d.ph(23)),
		h.ID, h.AgentID, h.Name, h.Pattern, h.CLICommand, h.SortOrder, h.ContinueOnMatch, h.Enabled, h.ShowError, h.ErrorMessage, h.FeedToLLM, h.CreatedAt, h.UpdatedAt,
		h.Name, h.Pattern, h.CLICommand, h.SortOrder, h.ContinueOnMatch, h.Enabled, h.ShowError, h.ErrorMessage, h.FeedToLLM, h.UpdatedAt)
	return err
}

func (d *DBStore) DeleteRegexHook(ctx context.Context, hookID string) error {
	_, err := d.db.ExecContext(ctx,
		fmt.Sprintf(`DELETE FROM agent_regex_hooks WHERE id = %s`, d.ph(1)), hookID)
	return err
}

func (d *DBStore) ReorderRegexHooks(ctx context.Context, agentID string, hookIDs []string) error {
	for i, id := range hookIDs {
		if _, err := d.db.ExecContext(ctx,
			fmt.Sprintf(`UPDATE agent_regex_hooks SET sort_order = %s WHERE id = %s AND agent_id = %s`, d.ph(1), d.ph(2), d.ph(3)),
			i, id, agentID); err != nil {
			return err
		}
	}
	return nil
}

// ListSessionMessagesBySeq returns messages whose seq falls in any of
// the supplied [start,end] ranges (inclusive), ordered by seq. Used by
// the fetch_messages tool to retrieve the verbatim messages of a topic,
// which may span several disjoint ranges in an interleaved conversation.
func (d *DBStore) ListSessionMessagesBySeq(ctx context.Context, agentID, sessionKey string, ranges [][2]int) ([]SessionMessage, error) {
	if len(ranges) == 0 {
		return nil, nil
	}
	// Build "(seq >= ? AND seq <= ?)" per range with dialect-correct
	// placeholders, OR'd together. Caller is expected to have merged
	// overlaps (fetch_messages.normalizeSegments does).
	orClauses := make([]string, len(ranges))
	args := make([]any, 0, len(ranges)+3)
	args = append(args, agentID, sessionKey)
	ph := 3
	for i, rg := range ranges {
		orClauses[i] = fmt.Sprintf("(seq >= %s AND seq <= %s)", d.ph(ph), d.ph(ph+1))
		args = append(args, rg[0], rg[1])
		ph += 2
	}
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT seq, role, content, content_parts, tool_calls, tool_call_id, name, metadata, thinking, raw_assistant, origin, created_at
			FROM session_messages
			WHERE agent_id = %s AND session_key = %s AND llm_visible = TRUE AND rewound = FALSE
			  AND (%s)
			ORDER BY seq ASC`,
			d.ph(1), d.ph(2), strings.Join(orClauses, " OR ")),
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionMessage
	for rows.Next() {
		var m SessionMessage
		var contentParts, toolCalls, metadata, rawAssistant string
		if err := rows.Scan(&m.Seq, &m.Role, &m.Content, &contentParts, &toolCalls, &m.ToolCallID, &m.Name, &metadata, &m.Thinking, &rawAssistant, &m.Origin, &m.Timestamp); err != nil {
			return nil, err
		}
		if contentParts != "" && contentParts != "null" {
			var v interface{}
			if json.Unmarshal([]byte(contentParts), &v) == nil {
				m.ContentParts = v
			}
		}
		if toolCalls != "" && toolCalls != "null" {
			var v interface{}
			if json.Unmarshal([]byte(toolCalls), &v) == nil {
				m.ToolCalls = v
			}
		}
		if metadata != "" && metadata != "null" {
			var v map[string]interface{}
			if json.Unmarshal([]byte(metadata), &v) == nil {
				m.Metadata = v
			}
		}
		if rawAssistant != "" && rawAssistant != "null" {
			m.RawAssistant = json.RawMessage(rawAssistant)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// migrateConversationSummaries creates the tables that back the
// cross-session memory recall system:
//
//	conversation_summaries       — main table (1 row per extracted summary)
//	conversation_summaries_vec   — vec0 virtual table for vector recall (1024-dim, SQLite)
//	conversation_summaries_meta  — key-value metadata (model switching detection)
//
// SQLite path uses sqlite-vec (vec0). Postgres path uses pgvector —
// pgvector must be installed (CREATE EXTENSION vector) before this runs.
// The vec0 table is skipped on Postgres; the embedding column lives
// directly on conversation_summaries with an HNSW index.
func (d *DBStore) migrateConversationSummaries(ctx context.Context) error {
	hasTable, err := d.tableExists(ctx, "conversation_summaries")
	if err != nil {
		return fmt.Errorf("check conversation_summaries existence: %w", err)
	}
	if hasTable {
		return nil // idempotent
	}

	if d.dialect == "postgres" {
		pgStmts := []string{
			`CREATE TABLE IF NOT EXISTS conversation_summaries (
				id SERIAL PRIMARY KEY,
				agent_id TEXT NOT NULL,
				session_key TEXT NOT NULL,
				summary TEXT NOT NULL,
				keywords TEXT NOT NULL DEFAULT '[]',
				seq_start INTEGER NOT NULL,
				seq_end INTEGER NOT NULL,
				embedding_model TEXT,
				embedding vector(1024),
				created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
			)`,
			`CREATE INDEX IF NOT EXISTS idx_conv_summ_session
				ON conversation_summaries(agent_id, session_key)`,
			`CREATE TABLE IF NOT EXISTS conversation_summaries_meta (
				key TEXT PRIMARY KEY,
				value TEXT NOT NULL
			)`,
		}
		for _, s := range pgStmts {
			if _, err := d.db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("migrate conversation_summaries (pg): %w (stmt=%q)", err, s)
			}
		}
		// HNSW index on embedding — wrapped in a check because pgvector
		// extension or the index may already exist.
		_, _ = d.db.ExecContext(ctx,
			`CREATE INDEX IF NOT EXISTS idx_conv_summ_emb
				ON conversation_summaries USING hnsw (embedding vector_cosine_ops)`)
		return nil
	}

	// SQLite path
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS conversation_summaries (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			agent_id TEXT NOT NULL,
			session_key TEXT NOT NULL,
			summary TEXT NOT NULL,
			keywords TEXT NOT NULL DEFAULT '[]',
			seq_start INTEGER NOT NULL,
			seq_end INTEGER NOT NULL,
			embedding_model TEXT,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_conv_summ_session
			ON conversation_summaries(agent_id, session_key)`,

		// No FTS5 table — keyword recall uses LIKE on the main table
		// (unicode61 can't match CJK substrings, so an FTS index added no
		// value and its delete trigger was buggy).

		`CREATE VIRTUAL TABLE conversation_summaries_vec USING vec0(
			summary_id INTEGER PRIMARY KEY,
			embedding float[1024]
		)`,

		`CREATE TABLE IF NOT EXISTS conversation_summaries_meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
	}

	for _, s := range stmts {
		if _, err := d.db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("migrate conversation_summaries (sqlite): %w (stmt=%q)", err, s)
		}
	}
	return nil
}

// migrateDailyDiary creates the daily_diary table backing the per-agent
// daily-diary generator. Pure relational (no vector/FTS), so one CREATE
// statement covers both pg and sqlite.
func (d *DBStore) migrateDailyDiary(ctx context.Context) error {
	if _, err := d.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS daily_diary (
		agent_id TEXT NOT NULL,
		date TEXT NOT NULL,
		overview TEXT,
		themes TEXT,
		blindspots TEXT,
		shelved TEXT,
		archives TEXT,
		model TEXT,
		generated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (agent_id, date)
	)`); err != nil {
		return fmt.Errorf("migrate daily_diary: %w", err)
	}
	// shelved column for pre-existing DBs (fresh ones have it from CREATE).
	// Same tableHasColumn-gated ALTER pattern as kb_sources.
	if has, err := d.tableHasColumn(ctx, "daily_diary", "shelved"); err != nil {
		return fmt.Errorf("migrate daily_diary: %w", err)
	} else if !has {
		if _, err := d.db.ExecContext(ctx, `ALTER TABLE daily_diary ADD COLUMN shelved TEXT`); err != nil {
			return fmt.Errorf("migrate daily_diary (shelved): %w", err)
		}
	}
	// diary_shelved_push_runs records one daily shelved-ledger push per
	// (agent, date): the push sweep's once-a-day dedup stamp (same role as
	// kb_card_push_runs for the cards digest).
	if _, err := d.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS diary_shelved_push_runs (
		agent_id TEXT NOT NULL,
		date TEXT NOT NULL,
		pushed_count INTEGER NOT NULL DEFAULT 0,
		channel TEXT NOT NULL DEFAULT '',
		pushed_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (agent_id, date)
	)`); err != nil {
		return fmt.Errorf("migrate daily_diary (push runs): %w", err)
	}
	// diary_blindspot_push_runs: same dedup stamp for the blindspot nudge,
	// keyed on the diary's date (one push per diary, whatever its content).
	if _, err := d.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS diary_blindspot_push_runs (
		agent_id TEXT NOT NULL,
		date TEXT NOT NULL,
		pushed_count INTEGER NOT NULL DEFAULT 0,
		channel TEXT NOT NULL DEFAULT '',
		pushed_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (agent_id, date)
	)`); err != nil {
		return fmt.Errorf("migrate daily_diary (blindspot push runs): %w", err)
	}
	return nil
}

// migrateShelvedCandidates creates the shelved_candidates table — open
// loops (deferred topics, promises, unanswered questions) noticed by the
// conversation summary extractor. The (session_key, seq) pair points back
// into session_messages; the raw excerpt is not duplicated here. The
// unique key makes re-extraction of the same window idempotent.
func (d *DBStore) migrateShelvedCandidates(ctx context.Context) error {
	if _, err := d.db.ExecContext(ctx, d.adaptDDL(`CREATE TABLE IF NOT EXISTS shelved_candidates (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		agent_id TEXT NOT NULL,
		kind TEXT NOT NULL,
		status TEXT NOT NULL,
		topic TEXT NOT NULL,
		context TEXT,
		reason TEXT,
		session_key TEXT NOT NULL,
		seq INTEGER NOT NULL,
		since TEXT NOT NULL,
		last_seen_at TIMESTAMP,
		source TEXT NOT NULL,
		extractor TEXT,
		action_kind TEXT,
		action_ref TEXT,
		action_prompt TEXT,
		snooze_until TIMESTAMP,
		resolved_at TIMESTAMP,
		resolution TEXT,
		merged_into INTEGER,
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(agent_id, session_key, seq, kind)
	)`)); err != nil {
		return fmt.Errorf("migrate shelved_candidates: %w", err)
	}
	if _, err := d.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_shelved_candidates_open
		ON shelved_candidates (agent_id, status, since)`); err != nil {
		return fmt.Errorf("migrate shelved_candidates (index): %w", err)
	}
	// The diary's "picked back up today" query filters resolved_at, which
	// the open index does not cover.
	if _, err := d.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_shelved_candidates_resolved
		ON shelved_candidates (agent_id, status, resolved_at)`); err != nil {
		return fmt.Errorf("migrate shelved_candidates (resolved index): %w", err)
	}
	// shelved_extract_retries queues windows whose shelved section arrived
	// malformed while the topic summary itself succeeded (so
	// last_summarized_seq advanced and the window would never be re-read).
	// The next summary for that session re-runs shelved-only extraction.
	if _, err := d.db.ExecContext(ctx, d.adaptDDL(`CREATE TABLE IF NOT EXISTS shelved_extract_retries (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		agent_id TEXT NOT NULL,
		session_key TEXT NOT NULL,
		seq_start INTEGER NOT NULL,
		seq_end INTEGER NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		last_error TEXT,
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(agent_id, session_key, seq_start, seq_end)
	)`)); err != nil {
		return fmt.Errorf("migrate shelved_extract_retries: %w", err)
	}
	if err := d.backfillShelvedCandidates(ctx); err != nil {
		return fmt.Errorf("migrate shelved_candidates (backfill): %w", err)
	}
	return nil
}

// backfillShelvedCandidates imports the latest diary ledger's open entries
// into the candidate table the first time an agent has none — the
// switchover point from the legacy daily_diary.shelved chain to the single
// candidate ledger. Idempotent: the has-rows probe and ON CONFLICT.
func (d *DBStore) backfillShelvedCandidates(ctx context.Context) error {
	rows, err := d.db.QueryContext(ctx, `SELECT agent_id, shelved FROM daily_diary
		WHERE shelved IS NOT NULL AND shelved <> '' AND shelved <> '[]'
		ORDER BY date DESC`)
	if err != nil {
		return err
	}
	type legacyLedger struct {
		agentID string
		raw     string
	}
	var ledgers []legacyLedger
	for rows.Next() {
		var l legacyLedger
		if err := rows.Scan(&l.agentID, &l.raw); err != nil {
			rows.Close()
			return err
		}
		ledgers = append(ledgers, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, l := range ledgers {
		if seen[l.agentID] {
			continue
		}
		seen[l.agentID] = true
		has, err := d.HasShelvedCandidates(ctx, l.agentID)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		var entries []DiaryShelved
		if err := json.Unmarshal([]byte(l.raw), &entries); err != nil {
			continue
		}
		for _, e := range entries {
			if e.Status != "open" || e.Topic == "" || e.Session == "" {
				continue
			}
			if _, err := d.db.ExecContext(ctx, fmt.Sprintf(`INSERT INTO shelved_candidates
				(agent_id, kind, status, topic, context, reason, session_key, seq, since,
				 last_seen_at, source, extractor, created_at, updated_at)
				VALUES (%s,%s,%s,%s,%s,%s,%s,%s,%s,CURRENT_TIMESTAMP,%s,%s,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)
				ON CONFLICT(agent_id, session_key, seq, kind) DO NOTHING`,
				d.ph(1), d.ph(2), d.ph(3), d.ph(4), d.ph(5), d.ph(6), d.ph(7), d.ph(8), d.ph(9),
				d.ph(10), d.ph(11)),
				l.agentID, "deferred", "open", e.Topic, e.Context, "", e.Session, e.Seq, e.Since,
				"legacy_backfill", "legacy"); err != nil {
				return err
			}
		}
	}
	return nil
}

// migrateKBCards creates the spaced-repetition Q&A card tables:
//
//   - kb_cards: one generated or hand-written flashcard. source_type is
//     "diary" (source_ref = the YYYY-MM-DD diary entry), "wiki"
//     (source_ref = wiki_pages.id) or "manual". Interval scheduling is
//     Ebbinghaus-lite: interval_index walks CardIntervals (1/2/4/7/15/30
//     days) on a "remembered" grade, "fuzzy" re-waits the same interval,
//     "forgot" resets to day 1. due_at '' = not scheduled; status walks
//     active → mastered (all intervals done) / archived.
//   - kb_card_reviews: one row per graded review — the card detail's
//     timeline plus the streak computation source.
//   - kb_card_embeddings: one embedding per card (question+answer), the
//     vector leg of generation-time dedup (keyword fallback is built in).
//
// Idempotent — CREATE IF NOT EXISTS on every boot, same pattern as
// migrateArticleInsights.
func (d *DBStore) migrateKBCards(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS kb_cards (
			id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			question TEXT NOT NULL,
			answer TEXT NOT NULL DEFAULT '',
			source_type TEXT NOT NULL DEFAULT 'manual',
			source_ref TEXT NOT NULL DEFAULT '',
			source_excerpt TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'active',
			interval_index INTEGER NOT NULL DEFAULT 0,
			due_at TEXT NOT NULL DEFAULT '',
			last_reviewed_at TEXT NOT NULL DEFAULT '',
			review_count INTEGER NOT NULL DEFAULT 0,
			lapse_count INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_cards_agent ON kb_cards (agent_id, status)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_cards_due ON kb_cards (agent_id, status, due_at)`,
		`CREATE TABLE IF NOT EXISTS kb_card_reviews (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			card_id TEXT NOT NULL,
			agent_id TEXT NOT NULL,
			grade TEXT NOT NULL,
			prev_interval_index INTEGER NOT NULL DEFAULT 0,
			new_interval_index INTEGER NOT NULL DEFAULT 0,
			new_due_at TEXT NOT NULL DEFAULT '',
			reviewed_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_card_reviews_card ON kb_card_reviews (card_id)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_card_reviews_time ON kb_card_reviews (agent_id, reviewed_at)`,
		`CREATE TABLE IF NOT EXISTS kb_card_embeddings (
			card_id TEXT PRIMARY KEY,
			agent_id TEXT NOT NULL,
			embedding BLOB,
			dim INTEGER NOT NULL DEFAULT 0,
			model TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_kb_card_emb_agent ON kb_card_embeddings (agent_id)`,
		// kb_card_gen_runs records one nightly generation pass per
		// (agent, date): the nightly sweep's idempotency marker (an
		// existing row skips re-generation) plus a creation log.
		`CREATE TABLE IF NOT EXISTS kb_card_gen_runs (
			agent_id TEXT NOT NULL,
			date TEXT NOT NULL,
			created INTEGER NOT NULL DEFAULT 0,
			model TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (agent_id, date)
		)`,
		// kb_card_push_runs records one daily due-card push per
		// (agent, date): the push sweep's once-a-day dedup stamp.
		`CREATE TABLE IF NOT EXISTS kb_card_push_runs (
			agent_id TEXT NOT NULL,
			date TEXT NOT NULL,
			pushed_count INTEGER NOT NULL DEFAULT 0,
			channel TEXT NOT NULL DEFAULT '',
			pushed_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (agent_id, date)
		)`,
	}
	for _, stmt := range stmts {
		if _, err := d.db.ExecContext(ctx, d.adaptDDL(stmt)); err != nil {
			return fmt.Errorf("migrate kb_cards: %w", err)
		}
	}
	return nil
}

// migrateConversationSummariesUniqueIndex backfills a unique composite
// index onto an existing conversation_summaries table so the
// InsertConversationSummary upsert (ON CONFLICT) works. It runs on every
// boot (idempotent) and cleans up data that would otherwise violate the
// unique constraint:
//
//  1. Collapse duplicate (agent,session,seq_start,seq_end) groups to the
//     newest id (pre-upsert code could have written dups; rows that
//     differed only by chatter_user_id collapse onto the same key now).
//  2. Drop vec0 orphans left behind by step 1 (SQLite only — Postgres
//     embeds the vector in the main row).
//  3. CREATE UNIQUE INDEX IF NOT EXISTS on
//     (agent_id, session_key, seq_start, seq_end).
//
// chatter_user_id is no longer part of the key (single-user flatten,
// phase 3.2). Historical installs still carrying the column have it
// dropped by migrateConversationSummariesDropChatter, which force-rebuilds
// this index on the narrower key (IF NOT EXISTS would otherwise skip on
// a name collision with the legacy index).
func (d *DBStore) migrateConversationSummariesUniqueIndex(ctx context.Context) error {
	hasTable, err := d.tableExists(ctx, "conversation_summaries")
	if err != nil {
		return err
	}
	if !hasTable {
		return nil
	}

	// Drop the legacy FTS5 table + its triggers. The FTS index was never
	// queried (keyword recall uses LIKE) and the delete trigger was buggy
	// — it passed summary_id where FTS5 expects rowid, so every DELETE on
	// conversation_summaries errored with "SQL logic error". Dropping
	// them unblocks the cleanup DELETEs below and removes dead weight.
	for _, drop := range []string{
		`DROP TRIGGER IF EXISTS conv_summ_ad`,
		`DROP TRIGGER IF EXISTS conv_summ_ai`,
		`DROP TABLE IF EXISTS conversation_summaries_fts`,
	} {
		if _, err := d.db.ExecContext(ctx, drop); err != nil {
			return fmt.Errorf("drop legacy FTS (%q): %w", drop, err)
		}
	}

	if _, err := d.db.ExecContext(ctx, `DELETE FROM conversation_summaries WHERE id NOT IN (
		SELECT MAX(id) FROM conversation_summaries
		GROUP BY agent_id, session_key, seq_start, seq_end)`); err != nil {
		return fmt.Errorf("dedupe summaries: %w", err)
	}
	if d.dialect != "postgres" {
		if _, err := d.db.ExecContext(ctx,
			`DELETE FROM conversation_summaries_vec WHERE summary_id NOT IN
			 (SELECT id FROM conversation_summaries)`); err != nil {
			// vec table may not exist on a fresh install where
			// migrateConversationSummaries hasn't created it yet — non-fatal.
			slog.Debug("conversation_summaries_vec orphan cleanup skipped", "error", err)
		}
	}

	switch d.dialect {
	case "postgres":
		_, err = d.db.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_conv_summ_unique
			ON conversation_summaries(agent_id, session_key, seq_start, seq_end)`)
	default:
		_, err = d.db.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_conv_summ_unique
			ON conversation_summaries(agent_id, session_key, seq_start, seq_end)`)
	}
	if err != nil {
		return fmt.Errorf("create unique index: %w", err)
	}
	return nil
}

// migrateConversationSummariesScoring adds the importance / access_count /
// last_accessed_at columns to an existing conversation_summaries table.
// These back the three-factor recall score (importance×recency×access)
// and reinforcement. Idempotent — skips columns that already exist.
// Legacy rows get importance=0 / access_count=0, treated as neutral by
// the scorer.
func (d *DBStore) migrateConversationSummariesScoring(ctx context.Context) error {
	hasTable, err := d.tableExists(ctx, "conversation_summaries")
	if err != nil {
		return err
	}
	if !hasTable {
		return nil
	}
	type col struct {
		name, decl string
	}
	columns := []col{
		{"importance", "INTEGER NOT NULL DEFAULT 0"},
		{"access_count", "INTEGER NOT NULL DEFAULT 0"},
		{"access_time_sum", "INTEGER NOT NULL DEFAULT 0"},
		{"last_accessed_at", "TIMESTAMP"},
	}
	for _, c := range columns {
		has, err := d.tableHasColumn(ctx, "conversation_summaries", c.name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := d.db.ExecContext(ctx, fmt.Sprintf(
			`ALTER TABLE conversation_summaries ADD COLUMN %s %s`, c.name, c.decl)); err != nil {
			return fmt.Errorf("add column %s: %w", c.name, err)
		}
	}
	return nil
}

// migrateConversationSummariesSegments adds the topic + segments columns
// that back topic-segmented summaries. `segments` is a JSON array of
// [seq_start, seq_end] pairs — a single topic in an interleaved
// conversation often spans several disjoint seq ranges. Legacy rows get
// '[]' and fall back to seq_start/seq_end; fetch_messages treats an
// empty segments list as the single range [seq_start, seq_end].
func (d *DBStore) migrateConversationSummariesSegments(ctx context.Context) error {
	hasTable, err := d.tableExists(ctx, "conversation_summaries")
	if err != nil {
		return err
	}
	if !hasTable {
		return nil
	}
	type col struct {
		name, decl string
	}
	columns := []col{
		{"topic", "TEXT NOT NULL DEFAULT ''"},
		{"segments", "TEXT NOT NULL DEFAULT '[]'"},
	}
	for _, c := range columns {
		has, err := d.tableHasColumn(ctx, "conversation_summaries", c.name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := d.db.ExecContext(ctx, fmt.Sprintf(
			`ALTER TABLE conversation_summaries ADD COLUMN %s %s`, c.name, c.decl)); err != nil {
			return fmt.Errorf("add column %s: %w", c.name, err)
		}
	}
	return nil
}

// migrateSessionsAddLastSummarizedSeq adds the last_summarized_seq column
// to sessions, tracking how far the conversation summary has progressed
// so the next trigger runs incremental instead of full. Idempotent.
// migrateConversationSummariesLifecycle adds the memory-lifecycle columns:
//   - kind: "durable" (stable fact/preference/decision — kept and preferred)
//     vs "episodic" (one-off session event — first candidate for pruning).
//   - superseded_by: id of the summary row that replaced this one (0 =
//     active). Superseded rows drop out of recall so contradictory states
//     (e.g. "installed skill X" later followed by "removed skill X")
//     don't both surface.
// Idempotent via tableHasColumn, same pattern as Scoring/Segments.
func (d *DBStore) migrateConversationSummariesLifecycle(ctx context.Context) error {
	hasTable, err := d.tableExists(ctx, "conversation_summaries")
	if err != nil {
		return err
	}
	if !hasTable {
		return nil
	}
	type col struct {
		name, decl string
	}
	columns := []col{
		{"kind", "TEXT NOT NULL DEFAULT 'episodic'"},
		{"superseded_by", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, c := range columns {
		has, err := d.tableHasColumn(ctx, "conversation_summaries", c.name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := d.db.ExecContext(ctx, fmt.Sprintf(
			`ALTER TABLE conversation_summaries ADD COLUMN %s %s`, c.name, c.decl)); err != nil {
			return fmt.Errorf("add column %s: %w", c.name, err)
		}
	}
	return nil
}

// migrateConversationSummariesTrustBasis adds the trust/authority and
// time-semantics columns (07/08, 拍板 2026-12-31):
//   - basis: who asserted the content — "user_stated" / "approved_decision"
//     / "assistant_inferred" / "evidence". Empty default = legacy row, which
//     every reader treats as user_stated (旧行为不变).
//   - updated_at: refreshed on every incremental rewrite (upsert); legacy
//     rows backfill from created_at so display never shows a zero time.
//
// Idempotent via tableHasColumn, same pattern as Lifecycle.
func (d *DBStore) migrateConversationSummariesTrustBasis(ctx context.Context) error {
	hasTable, err := d.tableExists(ctx, "conversation_summaries")
	if err != nil {
		return err
	}
	if !hasTable {
		return nil
	}
	if has, err := d.tableHasColumn(ctx, "conversation_summaries", "basis"); err != nil {
		return err
	} else if !has {
		if _, err := d.db.ExecContext(ctx,
			`ALTER TABLE conversation_summaries ADD COLUMN basis TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add column basis: %w", err)
		}
	}
	if has, err := d.tableHasColumn(ctx, "conversation_summaries", "updated_at"); err != nil {
		return err
	} else if !has {
		if _, err := d.db.ExecContext(ctx,
			`ALTER TABLE conversation_summaries ADD COLUMN updated_at TIMESTAMP`); err != nil {
			return fmt.Errorf("add column updated_at: %w", err)
		}
		if _, err := d.db.ExecContext(ctx,
			`UPDATE conversation_summaries SET updated_at = created_at WHERE updated_at IS NULL`); err != nil {
			return fmt.Errorf("backfill updated_at: %w", err)
		}
	}
	return nil
}

// migrateConversationSummariesSupersededIndex adds the partial index the 05
// head-lift's superseded-candidate search needs: every recall runs that
// second LIKE search, and without the index it walked the agent's whole
// summary set (LIKE '%x%' can't use an index). (agent_id, created_at)
// restricted to superseded rows also serves the query's ORDER BY, so the
// planner prefers it over the session-key index. Idempotent; runs after
// Lifecycle so superseded_by exists on pre-05 databases too.
func (d *DBStore) migrateConversationSummariesSupersededIndex(ctx context.Context) error {
	if _, err := d.db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_conv_summ_superseded
		 ON conversation_summaries(agent_id, created_at) WHERE superseded_by != 0`); err != nil {
		return fmt.Errorf("create idx_conv_summ_superseded: %w", err)
	}
	return nil
}

func (d *DBStore) migrateSessionsAddLastSummarizedSeq(ctx context.Context) error {
	has, err := d.tableHasColumn(ctx, "sessions", "last_summarized_seq")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if _, err := d.db.ExecContext(ctx,
		`ALTER TABLE sessions ADD COLUMN last_summarized_seq INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("add column last_summarized_seq: %w", err)
	}
	return nil
}

// migrateSessionsAddForkColumns retrofits parent_session_key +
// parent_fork_seq onto sessions so a chat can fork from another. The
// forked session inherits the parent's archive[0..parent_fork_seq] as
// a read-only prefix merged into LLM context + history at read time
// (never copied). Empty parent_session_key = normal non-fork session.
func (d *DBStore) migrateSessionsAddForkColumns(ctx context.Context) error {
	if has, err := d.tableHasColumn(ctx, "sessions", "parent_session_key"); err != nil {
		return err
	} else if !has {
		if _, err := d.db.ExecContext(ctx,
			`ALTER TABLE sessions ADD COLUMN parent_session_key TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add column parent_session_key: %w", err)
		}
	}
	if has, err := d.tableHasColumn(ctx, "sessions", "parent_fork_seq"); err != nil {
		return err
	} else if !has {
		if _, err := d.db.ExecContext(ctx,
			`ALTER TABLE sessions ADD COLUMN parent_fork_seq INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("add column parent_fork_seq: %w", err)
		}
	}
	return nil
}

// migrateSessionsAddChatOnly retrofits the chat_only column so a session
// can be flipped into pure-conversation mode (no tools sent to the LLM).
// Default 0 = normal agent behavior; older rows are untouched.
func (d *DBStore) migrateSessionsAddChatOnly(ctx context.Context) error {
	if has, err := d.tableHasColumn(ctx, "sessions", "chat_only"); err != nil {
		return err
	} else if !has {
		if _, err := d.db.ExecContext(ctx,
			`ALTER TABLE sessions ADD COLUMN chat_only INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("add column chat_only: %w", err)
		}
	}
	return nil
}

// migrateSessionsAddPinned retrofits the sessions.pinned column (sidebar
// keep-at-top flag). Runs after the drop-user_id table rebuilds so the
// rebuild's fixed column list can't wipe it — see the call site.
func (d *DBStore) migrateSessionsAddPinned(ctx context.Context) error {
	if has, err := d.tableHasColumn(ctx, "sessions", "pinned"); err != nil {
		return err
	} else if !has {
		if _, err := d.db.ExecContext(ctx,
			`ALTER TABLE sessions ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("add column pinned: %w", err)
		}
	}
	return nil
}

// migrateProjectsAddPinned retrofits the projects.pinned column (sidebar
// keep-at-top flag). Same placement constraint as migrateSessionsAddPinned.
func (d *DBStore) migrateProjectsAddPinned(ctx context.Context) error {
	if has, err := d.tableHasColumn(ctx, "projects", "pinned"); err != nil {
		return err
	} else if !has {
		if _, err := d.db.ExecContext(ctx,
			`ALTER TABLE projects ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("add column pinned: %w", err)
		}
	}
	return nil
}

func (d *DBStore) SetSessionLastSummarizedSeq(ctx context.Context, agentID, sessionKey string, seq int) error {
	if d.dialect == "postgres" {
		_, err := d.db.ExecContext(ctx,
			`UPDATE sessions SET last_summarized_seq=$1 WHERE agent_id=$2 AND session_key=$3`,
			seq, agentID, sessionKey)
		return err
	}
	_, err := d.db.ExecContext(ctx,
		`UPDATE sessions SET last_summarized_seq=? WHERE agent_id=? AND session_key=?`,
		seq, agentID, sessionKey)
	return err
}

// SessionSummaryState reads just the two scalars the lazy-refresh check
// needs: how far the summary progressed and when the session was last
// touched. GetSession loads and JSON-parses the entire messages column for
// the same check — on every turn. Zero values when the row is missing.
func (d *DBStore) SessionSummaryState(ctx context.Context, agentID, sessionKey string) (lastSummarizedSeq int, updatedAt time.Time, err error) {
	err = d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT last_summarized_seq, updated_at FROM sessions WHERE agent_id = %s AND session_key = %s`,
			d.ph(1), d.ph(2)),
		agentID, sessionKey).Scan(&lastSummarizedSeq, &updatedAt)
	if err == sql.ErrNoRows {
		return 0, time.Time{}, nil
	}
	return lastSummarizedSeq, updatedAt, err
}

// ListIdleSessions returns summary-sweep candidates: quiet (updated_at
// before cutoff), meaty enough (message_count >= minMessages), and not
// fully summarized yet. The heartbeat exclusion skips background cron
// sessions (channel=heartbeat, chat=cron_<jobID>) — the same job fires
// the same template daily, so summarizing them yields near-identical
// memory rows that pollute cross-session recall. Foreground cron jobs
// run in the bound real conversation (its own channel) and stay in.
func (d *DBStore) ListIdleSessions(ctx context.Context, agentID string, cutoff time.Time, minMessages int) ([]IdleSession, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT session_key, message_count, updated_at FROM sessions
			WHERE agent_id = %s AND updated_at < %s AND message_count >= %s
			AND last_summarized_seq < message_count - 1
			AND channel != 'heartbeat'
			ORDER BY updated_at ASC`,
			d.ph(1), d.ph(2), d.ph(3)),
		agentID, cutoff, minMessages)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IdleSession
	for rows.Next() {
		var s IdleSession
		if err := rows.Scan(&s.SessionKey, &s.MessageCount, &s.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

var _ Store = (*DBStore)(nil)
