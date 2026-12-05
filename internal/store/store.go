// Package store is the single persistence layer for Fluctio. The database
// is mandatory (sqlite by default; postgres for production); there is no
// file-only fallback. Every per-user table requires a real users.id row;
// callers that haven't resolved a user must 401, not invent a placeholder.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// ErrNotFound is returned by Get* methods when the row does not exist. Use
// errors.Is(err, store.ErrNotFound) at call sites.
var ErrNotFound = errors.New("store: not found")

// ErrSessionHasChildren is returned by DeleteSession when another session
// was forked from this one — children merge the parent's archive prefix
// at read time, so deleting the parent would orphan every fork's history
// prefix. Caller surfaces it (HTTP 409) so the UI can prompt to delete
// the forks first.
var ErrSessionHasChildren = errors.New("session has fork children")

// ErrFileShareExhausted is returned by ConsumeFileShare when the share row
// exists but is expired or past max_uses. Caller maps it to HTTP 410.
var ErrFileShareExhausted = errors.New("file share expired or exhausted")

// Store is the unified interface for all persistent data.
//
// DEPLOYMENT SEMANTICS (single-user flatten, phase 3.2/4): Fluctio is a
// single-user product. Every authenticated caller acts as the boot-time
// owner; "user" dimensions that survive in column names are owner keys,
// not end-user isolation. Several legacy tables had user_id dropped by
// the ownership flatten (see migrateFlattenUserData), and the interface
// signatures deliberately carry (agentID, sessionKey) instead of a
// caller identity — Do NOT add per-caller filtering assumptions when
// writing new queries, and do not treat `user_id` columns as tenant
// boundaries. If per-chatter isolation becomes a product goal, this
// interface is where caller-identity parameters get re-introduced
// across every implementation (see .code-review/reports/final-overview.md
// 横切模式① for the audited gap list).
//
// Tables fall into three buckets:
//   - account-scoped (users, web_sessions, apikeys): keyed by users.id
//   - agent-scoped (agents, agent_files, cron_jobs): keyed by agents.id;
//     ownership is on agents.user_id
//   - per-(user, agent) (sessions): chat history is private to one user
//   - scope-tagged (configs): rows carry (scope, scope_id, kind, name)
type Store interface {
	// --- Users ---
	CreateUser(ctx context.Context, u *UserRecord) error
	GetUser(ctx context.Context, id string) (*UserRecord, error)
	GetUserByLogin(ctx context.Context, usernameOrEmail string) (*UserRecord, error)
	GetUserByExternal(ctx context.Context, ownerUserID, externalID string) (*UserRecord, error)
	GetUserByExternalSuffix(ctx context.Context, ownerUserID, prefix, suffix string) (*UserRecord, error)
	ListUsers(ctx context.Context) ([]UserRecord, error)
	UpdateUser(ctx context.Context, u *UserRecord) error
	DeleteUser(ctx context.Context, id string) error
	// ReassignUserData repoints every owner-scoped row from fromID to toID
	// (agents, sessions, apikeys, configs, token usage, …) so a surplus
	// user can be merged into the single owner without losing its data.
	ReassignUserData(ctx context.Context, fromID, toID string) error
	CountUsers(ctx context.Context) (int, error)

	// --- Web sessions (login cookies) ---
	CreateWebSession(ctx context.Context, sess *WebSessionRecord) error
	GetWebSession(ctx context.Context, sid string) (*WebSessionRecord, error)
	DeleteWebSession(ctx context.Context, sid string) error
	DeleteExpiredWebSessions(ctx context.Context, before time.Time) error

	// --- File shares (public /f/{token} links to workspace files) ---
	CreateFileShare(ctx context.Context, rec *FileShareRecord) error
	GetFileShare(ctx context.Context, token string) (*FileShareRecord, error)
	// ConsumeFileShare atomically increments use_count for an unexpired,
	// under-limit share and returns the row. ErrNotFound = no such token;
	// ErrFileShareExhausted = exists but expired or hit max_uses.
	ConsumeFileShare(ctx context.Context, token string, now time.Time) (*FileShareRecord, error)
	ListFileSharesByAgent(ctx context.Context, agentID string) ([]FileShareRecord, error)
	DeleteFileShare(ctx context.Context, token string) error

	// --- Mobile push devices (per user) ---
	SavePushDevice(ctx context.Context, d *PushDeviceRecord) error
	DeletePushDevice(ctx context.Context, userID, token string) error
	ListPushDevices(ctx context.Context, userID string) ([]PushDeviceRecord, error)

	// --- Notification queue (mobile direct delivery, no FCM) ---
	SaveNotification(ctx context.Context, rec *NotificationRecord) (int64, error)
	ListNotifications(ctx context.Context, userID string, sinceID int64, limit int) ([]NotificationRecord, error)
	AckNotificationsTo(ctx context.Context, userID string, lastID int64) error

	// --- IM claim codes (owner binds IM platform ID via /claim <code>) ---
	CreateIMClaim(ctx context.Context, agentID, channel, intent string) (string, error)
	RedeemIMClaim(ctx context.Context, agentID, channel, code string) (bool, error)
	GetActiveIMClaim(ctx context.Context, agentID, channel string) (*IMClaimRecord, error)
	CleanupExpiredIMClaims(ctx context.Context) (int, error)

	// --- API keys (per user) ---
	ListAPIKeys(ctx context.Context, userID string) ([]APIKeyRecord, error)
	GetAPIKey(ctx context.Context, id string) (*APIKeyRecord, error)
	CreateAPIKey(ctx context.Context, ak *APIKeyRecord) error
	DeleteAPIKey(ctx context.Context, id string) error
	RotateAPIKey(ctx context.Context, id, keyHash, keyPrefix string) error
	LookupAPIKeyByHash(ctx context.Context, keyHash string) (*APIKeyRecord, error)

	// --- Agents (atomic; agents.id is globally unique) ---
	ListAgents(ctx context.Context, ownerUserID string) ([]AgentRecord, error)
	GetAgent(ctx context.Context, agentID string) (*AgentRecord, error)
	SaveAgent(ctx context.Context, agent *AgentRecord) error
	DeleteAgent(ctx context.Context, agentID string) error
	ListAllAgents(ctx context.Context) ([]AgentRecord, error)
	// GetWikiAutoGenLastRun returns the agent's last background wiki-generation
	// run timestamp; zero Time when never run. The gateway ticker gates on
	// WikiAutoGen.Interval against this value.
	GetWikiAutoGenLastRun(ctx context.Context, agentID string) (time.Time, error)
	// SetWikiAutoGenLastRun UPSERTs the agent's last wiki-generation run.
	SetWikiAutoGenLastRun(ctx context.Context, agentID string, t time.Time) error
	// GetWikiAutoGenStatus returns the agent's last sweep outcome (timestamp +
	// status/error/pending); zero-valued WikiAutoGenStatus when never run.
	GetWikiAutoGenStatus(ctx context.Context, agentID string) (*WikiAutoGenStatus, error)
	// SetWikiAutoGenResult UPSERTs the agent's last sweep outcome + timestamp.
	SetWikiAutoGenResult(ctx context.Context, agentID string, t time.Time, status, errMsg string, pending int) error
	// CountPendingKBSources returns KB sources whose wiki_generated_at is NULL.
	// includeTypes filters by content type (article/flash/todo); empty = all.
	CountPendingKBSources(ctx context.Context, agentID string, includeTypes []string) (int, error)
	// InsertDailyDiary upserts one generated daily-diary entry (keyed agent+date).
	InsertDailyDiary(ctx context.Context, dia DailyDiary) error
	// GetDailyDiary reads one entry; returns nil when absent.
	GetDailyDiary(ctx context.Context, agentID, date string) (*DailyDiary, error)
	// ListDailyDiaries returns entries in [from,to] (YYYY-MM-DD), newest first.
	ListDailyDiaries(ctx context.Context, agentID, from, to string) ([]DailyDiary, error)

	// --- Sessions (agent-scoped — chat history keys on (agent, session)) ---
	GetSession(ctx context.Context, agentID, sessionKey string) (*SessionRecord, error)
	// GetSessionByKey loads a session by (agentID, sessionKey). Now that
	// GetSession is itself agent-scoped the two are equivalent; GetSessionByKey
	// is retained as an alias for callers that historically skipped user scoping.
	GetSessionByKey(ctx context.Context, agentID, sessionKey string) (*SessionRecord, error)
	// LookupSessionTitle returns the session's title ("" when never
	// renamed). The auto-title PostTurn hook reads this to decide
	// whether to fire — empty = OK to summarise, non-empty = leave it.
	LookupSessionTitle(ctx context.Context, agentID, sessionKey string) (string, error)
	// SessionKeyForChat resolves an IM conversation's session key from its
	// (agent, channel, account, chat) quadruple — outbound bus messages
	// carry the platform's chat id, while the dashboard and mobile app
	// address sessions by key. "" (no error) when no row matches.
	SessionKeyForChat(ctx context.Context, agentID, channel, accountID, chatID string) (string, error)
	// LookupSessionOwner returns the agent owner's user_id for the session.
	// Post-flatten the session row no longer carries its own user_id, so the
	// owner is resolved through the agents table (kept until phase 4 drops
	// agents.user_id). Used by push routing to address the owning user.
	LookupSessionOwner(ctx context.Context, agentID, sessionKey string) (string, error)
	SaveSession(ctx context.Context, agentID, sessionKey string, session *SessionRecord) error
	ListSessions(ctx context.Context, agentID string) ([]SessionMeta, error)
	// ListSessionsPaginated returns a page of session metadata ordered by
	// updated_at DESC. When agentIDs is nil every agent is included (admin
	// view); otherwise only the listed agents. Returns (rows, totalCount, err).
	ListSessionsPaginated(ctx context.Context, agentIDs []string, offset, limit int) ([]SessionMeta, int, error)
	// ListIdleSessions returns sessions under agentID whose updated_at is
	// before cutoff and message_count >= minMessages — candidates for the
	// idle-summary background sweep. The sweep double-checks updated_at
	// again before summarizing (the row may have been touched between
	// scan and processing).
	ListIdleSessions(ctx context.Context, agentID string, cutoff time.Time, minMessages int) ([]IdleSession, error)
	// SetSessionLastSummarizedSeq records the highest session_messages.seq
	// the conversation summary has covered, so the next summary trigger
	// runs incremental (only newer messages) instead of full. Stamped
	// after a successful persist by every trigger path (compact,
	// new-session, idle sweep).
	SetSessionLastSummarizedSeq(ctx context.Context, agentID, sessionKey string, seq int) error
	DeleteSession(ctx context.Context, agentID, sessionKey string) error
	RenameSession(ctx context.Context, agentID, sessionKey, title string) error
	// MoveSession reassigns a session to a different project (or
	// detaches it when projectID is ""). Used by the sidebar
	// drag-and-drop affordance. Workspace file migration is the
	// caller's responsibility — this only flips sessions.project_id.
	MoveSession(ctx context.Context, agentID, sessionKey, projectID string) error
	// SetSessionChatOnly flips a session's chat-only flag (chat_only).
	// When on, turns in that session send no tools to the LLM — pure
	// conversation mode for thinking/brainstorming without tool noise.
	SetSessionChatOnly(ctx context.Context, agentID, sessionKey string, on bool) error
	// SetSessionPinned flips a session's sidebar keep-at-top flag
	// (pinned). Pure display metadata — never read by the agent loop.
	SetSessionPinned(ctx context.Context, agentID, sessionKey string, on bool) error
	// SetProjectPinned flips a project's sidebar keep-at-top flag without
	// touching name/description or bumping updated_at — a pin-only PATCH
	// must stay position-neutral in the unpinned group's recency order.
	SetProjectPinned(ctx context.Context, agentID, projectID string, on bool) error
	// SessionChatOnly reads a session's chat-only flag. False for rows
	// created before the column existed (DEFAULT 0).
	SessionChatOnly(ctx context.Context, agentID, sessionKey string) (bool, error)
	// Research canvas CRUD (specs/research-canvas). A research is a
	// per-agent knowledge-map exploration; nodes form a tree via
	// parent_id ("" = root). Node turns run async — rows are created
	// with status=running and completed by FinishResearchNode.
	CreateResearch(ctx context.Context, r *Research) error
	ListResearches(ctx context.Context, agentID string) ([]*Research, error)
	GetResearch(ctx context.Context, agentID, researchID string) (*Research, error)
	DeleteResearch(ctx context.Context, agentID, researchID string) error
	CreateResearchNode(ctx context.Context, n *ResearchNode) error
	GetResearchNode(ctx context.Context, agentID, researchID, nodeID string) (*ResearchNode, error)
	ListResearchNodes(ctx context.Context, agentID, researchID string) ([]*ResearchNode, error)
	FinishResearchNode(ctx context.Context, agentID, researchID, nodeID,
		status, answerMD, summary, optionsJSON, sourcesJSON, errText string) error
	// SetResearchNodeSummary writes the model's short summary while the turn
	// is still running so the canvas can show it before the full answer.
	SetResearchNodeSummary(ctx context.Context, agentID, researchID, nodeID, summary string) error
	// ResetResearchNode flips a failed node back to running (retry path).
	ResetResearchNode(ctx context.Context, agentID, researchID, nodeID string) error
	// ResolveActiveSessionKey returns the most recently updated session_key
	// for the (channel, accountID, chatID) triple, or ErrNotFound. Used by
	// IM routing to pick the conversation thread an inbound message
	// belongs to without forcing the channel adapter to track session IDs.
	ResolveActiveSessionKey(ctx context.Context, agentID, channel, accountID, chatID string) (string, error)
	// LookupSessionTriple returns the (channel, accountID, chatID) for a
	// known session_key — the inverse of ResolveActiveSessionKey. Web
	// chat handlers use it to recover the chat_id when the URL only
	// carries the session_key, so workspace artifacts stay namespaced
	// under the original conversation rather than re-keyed by session.
	LookupSessionTriple(ctx context.Context, agentID, sessionKey string) (channel, accountID, chatID string, err error)
	// LookupSessionProject returns the project_id of a session_key, or
	// "" if the session is loose (no project). Used by the workspace
	// path resolver to pick projects/<id>/ over sessions/<chat>/ when
	// mounting the sandbox.
	LookupSessionProject(ctx context.Context, agentID, sessionKey string) (string, error)

	// --- Projects (per user, per agent — workspace folder grouping) ---
	//
	// A project is just (name, description) plus a stable id; the
	// workspace dir is derived from id. Sessions opt in by setting
	// project_id at create time; existing rows can be moved later by
	// updating sessions.project_id (file migration is the caller's
	// problem). DeleteProject blocks when any session still references
	// the row — callers either delete the chats first or use a soft
	// detach (clearing project_id back to '').
	ListProjects(ctx context.Context, agentID string) ([]ProjectRecord, error)
	GetProject(ctx context.Context, agentID, projectID string) (*ProjectRecord, error)
	SaveProject(ctx context.Context, p *ProjectRecord) error
	DeleteProject(ctx context.Context, agentID, projectID string) error
	CountProjectSessions(ctx context.Context, agentID, projectID string) (int, error)

	// --- Project runtimes (the live-app layer on top of a project) ---
	//
	// At most one row per (user, agent, project). Get returns
	// ErrNotFound when a project has no runtime yet. Save upserts.
	// ListAllProjectRuntimes is for the idle sweeper, which needs to
	// enumerate every live runtime regardless of owner to evict stale
	// containers — it is NOT user-scoped on purpose.
	GetProjectRuntime(ctx context.Context, agentID, projectID string) (*ProjectRuntimeRecord, error)
	SaveProjectRuntime(ctx context.Context, r *ProjectRuntimeRecord) error
	DeleteProjectRuntime(ctx context.Context, agentID, projectID string) error
	ListAllProjectRuntimes(ctx context.Context) ([]ProjectRuntimeRecord, error)

	// --- Session messages (append-only per-turn archive) ---
	//
	// Mirrors every Append into session_messages, separate from the
	// sessions.messages JSONB working set. AppendSessionMessage assigns
	// the next seq atomically inside one INSERT (COALESCE(MAX(seq),-1)+1)
	// so callers don't pass a seq. ListSessionMessages returns all rows
	// for one session in ascending seq order — that's the full history,
	// untouched by compaction. DeleteSession cascades to clean these up.
	AppendSessionMessage(ctx context.Context, agentID, sessionKey string, msg SessionMessage) error
	ListSessionMessages(ctx context.Context, agentID, sessionKey string) ([]SessionMessage, error)
	// ListSessionMessagesBySeq returns messages whose seq falls in any of
	// the supplied [start,end] ranges (inclusive), ordered by seq. Used by
	// the fetch_messages tool to retrieve the verbatim messages of a topic.
	// Scoped by (agent, session).
	ListSessionMessagesBySeq(ctx context.Context, agentID, sessionKey string, ranges [][2]int) ([]SessionMessage, error)
	// DeleteLastUserMessages deletes up to `limit` trailing
	// session_messages rows for the session, stopping at the first
	// non-user row (an unanswered pending user turn plus, when a
	// crash-heal parked one behind it, its turn-abort marker). limit
	// comes from the working-set rollback so the archive stays in
	// lockstep. Returns the number of rows deleted. Used by the web
	// chat's failed-turn rollback so a re-sent question doesn't leave
	// duplicate orphan user rows that history-reload re-renders
	// alongside the new turn.
	DeleteLastUserMessages(ctx context.Context, agentID, sessionKey string, limit int) (int64, error)
	// RewindSessionMessages tombstones every live row at/after beforeSeq
	// (rewound=TRUE) and returns how many rows changed. Rows are never
	// physically deleted: AppendSessionMessage's COALESCE(MAX(seq),-1)+1
	// must keep seeing them, or a later insert would reuse a seq that
	// diary #seq-N deep links and fork prefixes still point at.
	RewindSessionMessages(ctx context.Context, agentID, sessionKey string, beforeSeq int) (int64, error)
	// SessionMessageIsLiveUser reports beforeSeq is a live (not rewound)
	// role=user row of this session — the rewind target validation.
	SessionMessageIsLiveUser(ctx context.Context, agentID, sessionKey string, seq int) (bool, error)
	// ListSessionMessagesForLLMBefore returns non-rewound, llm_visible
	// rows with seq < beforeSeq, ascending. Used to rebuild the LLM
	// working set after a rewind — the in-memory messages carry no seq,
	// so the surviving prefix has to come from the archive.
	ListSessionMessagesForLLMBefore(ctx context.Context, agentID, sessionKey string, beforeSeq int) ([]SessionMessage, error)
	// ForkChildAtOrAfter reports a child session forked at
	// parent_fork_seq >= forkSeq. Rewinding such a parent would change
	// the child's read-only prefix, so the caller refuses with 409.
	ForkChildAtOrAfter(ctx context.Context, agentID, sessionKey string, forkSeq int) (bool, error)

	// --- Chat events (in-flight streaming deltas, persisted for resume) ---
	//
	// Every event the agent emits during a turn (content chunk,
	// tool_call, error, done) lands here with a per-session
	// auto-incremented seq. Clients that disconnect mid-turn (refresh,
	// network blip, mobile app backgrounded) reconnect with their
	// last-seen seq and receive the missed delta — without this the
	// agent's reply becomes invisible until the parent session row is
	// next loaded. Cleared by DeleteSession alongside session_messages.
	AppendSessionEvent(ctx context.Context, agentID, sessionKey, eventType string, data []byte) (int64, error)
	ListSessionEventsSince(ctx context.Context, agentID, sessionKey string, sinceSeq int64) ([]SessionEventRecord, error)
	LatestSessionEventSeq(ctx context.Context, agentID, sessionKey string) (int64, error)

	// --- Agent files ---
	//
	// SOUL.md, IDENTITY.md, MEMORY.md, AGENTS.md, BOOTSTRAP.md, etc.
	// Flattened to one row per (agentID, filename) — the per-user overlay
	// was removed when agent_files was collapsed onto the agent dimension.
	//
	// Content-changing saves also land a row in agent_file_revisions
	// (writer + reason via WithFileWriter) so history, attribution and
	// rollback survive the overwrite. List/Get below read that history.
	GetAgentFile(ctx context.Context, agentID, filename string) ([]byte, error)
	CompareAndSwapAgentFile(ctx context.Context, agentID, filename string, expect, next []byte, opts ...FileWriteOpt) (bool, error)
	SaveAgentFile(ctx context.Context, agentID, filename string, data []byte, opts ...FileWriteOpt) error
	DeleteAgentFile(ctx context.Context, agentID, filename string) error
	ListAgentFiles(ctx context.Context, agentID string) ([]string, error)
	ListAgentFileRevisions(ctx context.Context, agentID, filename string, limit int) ([]AgentFileRevision, error)
	GetAgentFileRevision(ctx context.Context, agentID, filename string, id int64) (*AgentFileRevisionDetail, error)

	// --- Configs (providers / settings live here; channels have their own table) ---
	//
	// Each row is keyed by (kind, scope_id, name) and carries a JSON
	// `data` payload.
	//
	//   kind="provider": LLM provider (name = provider key, e.g. "openai")
	//   kind="setting":  config namespace (name = "agents.defaults", "sandbox", …)
	//
	// `enabled` lets a row hide an outer-scope row in the merge.
	//
	// ListConfigs(kind, userID, agentID) derives scope_id internally and
	// returns matching rows. Pass both empty to get only system/global rows.
	ListConfigs(ctx context.Context, kind, agentID string) ([]ConfigRecord, error)
	// ListConfigsByUser returns every row of a given kind owned by userID
	// regardless of agent_id. The UserSpace assembly uses this to surface
	// channel rows where the caller is the binder on a foreign agent —
	// rows that ListConfigs(kind, userID, ownedAgentID) misses because
	// the loop only visits agents the user owns. Pass userID="" to get
	// system-scope rows (equivalent to ListConfigs(kind, "", "")).
	ListConfigsByUser(ctx context.Context, kind, userID string) ([]ConfigRecord, error)
	// QueryAllConfigs returns every row of a given kind regardless of
	// ownership. Used by the gateway boot path to register every
	// channel adapter on disk and by admin tooling that lists all
	// rows of a kind across users/agents.
	QueryAllConfigs(ctx context.Context, kind string) ([]ConfigRecord, error)
	GetConfig(ctx context.Context, id string) (*ConfigRecord, error)
	GetConfigByName(ctx context.Context, kind, agentID, name string) (*ConfigRecord, error)
	SaveConfig(ctx context.Context, c *ConfigRecord) error
	DeleteConfig(ctx context.Context, id string) error
	LookupChannelByCredential(ctx context.Context, channelType, credKey string) (*ConfigRecord, error)

	// --- Channels (IM bot bindings) ---
	ListChannels(ctx context.Context, userID, agentID string) ([]ChannelRecord, error)
	ListAllChannels(ctx context.Context) ([]ChannelRecord, error)
	GetChannel(ctx context.Context, id string) (*ChannelRecord, error)
	SaveChannel(ctx context.Context, ch *ChannelRecord) error
	DeleteChannel(ctx context.Context, id string) error
	LookupChannel(ctx context.Context, channelType, accountID string) (*ChannelRecord, error)

	// --- Cron jobs (per agent) ---
	//
	// Cron rows are owned by an agent; the executing identity is the
	// agent's user_id. List by ownerUserID joins against agents.
	ListCronJobsByAgent(ctx context.Context, agentID string) ([]CronJobRecord, error)
	GetCronJob(ctx context.Context, jobID string) (*CronJobRecord, error)
	SaveCronJob(ctx context.Context, job *CronJobRecord) error
	DeleteCronJob(ctx context.Context, jobID string) error
	GetDueCronJobs(ctx context.Context, now time.Time) ([]CronJobRecord, error)
	LockCronJob(ctx context.Context, jobID, instanceID string) (bool, error)
	UpdateCronJobRun(ctx context.Context, jobID string, lastRun, nextRun time.Time) error
	// IncrementCronJobFailure atomically bumps failure_count and returns
	// the new count. Used by the scheduler when a tick can't deliver to
	// the configured channel; the caller decides whether to delete the
	// row at threshold.
	IncrementCronJobFailure(ctx context.Context, jobID string) (int, error)
	// AdvanceCronJobFailure records a missed tick atomically: advances
	// next_run past the missed occurrence AND bumps failure_count in one
	// statement, returning the new count. Keeping the two in one update
	// is what preserves the "N consecutive missed ticks" grace semantics —
	// advancing next_run via UpdateCronJobRun would reset the counter
	// first, and not advancing at all leaves the row due so the poller
	// hot-loops and burns every retry in milliseconds.
	AdvanceCronJobFailure(ctx context.Context, jobID string, lastRun, nextRun time.Time) (int, error)
	// GetNextDueTime returns the earliest next_run across all enabled
	// cron jobs. Used by the scheduler to sleep precisely until the
	// next job is due instead of polling.
	GetNextDueTime(ctx context.Context) (time.Time, error)

	// --- Channel leases (singleton gate for polling channels) ---
	//
	// Cross-process leader election for one (channel, account_id) pair.
	// AcquireChannelLease returns true on either fresh acquisition,
	// renewal-via-acquire, or steal-after-expiry. RenewChannelLease
	// returns false (NOT an error) when the lease was lost — callers
	// must stop the underlying poller immediately to avoid duplicate
	// inbound delivery. ReleaseChannelLease deletes the row so a peer
	// can take over without waiting for TTL.
	AcquireChannelLease(ctx context.Context, channel, accountID, holderID string, ttl time.Duration) (bool, error)
	RenewChannelLease(ctx context.Context, channel, accountID, holderID string, ttl time.Duration) (bool, error)
	ReleaseChannelLease(ctx context.Context, channel, accountID, holderID string) error

	// --- Goals (per agent × session) ---
	//
	// At most one row per (agent_id, session_key); enforced by a
	// UNIQUE index. CreateGoal returns ErrGoalAlreadyExists when the
	// pair is taken; callers must DeleteGoal first to start a new one.
	CreateGoal(ctx context.Context, g *GoalRecord) error
	GetGoalBySession(ctx context.Context, agentID, sessionKey string) (*GoalRecord, error)
	// UpdateGoal writes mutable fields back. Caller-immutable fields
	// (ID, AgentID, SessionKey, OwnerUserID, Objective, CreatedAt) are
	// ignored.
	UpdateGoal(ctx context.Context, g *GoalRecord) error
	DeleteGoal(ctx context.Context, goalID string) error

	// --- Regex Hooks (per agent) ---
	ListRegexHooks(ctx context.Context, agentID string) ([]RegexHookRecord, error)
	GetRegexHook(ctx context.Context, hookID string) (*RegexHookRecord, error)
	SaveRegexHook(ctx context.Context, h *RegexHookRecord) error
	DeleteRegexHook(ctx context.Context, hookID string) error
	// ReorderRegexHooks updates sort_order for the given hook IDs in
	// the order provided (first element gets sort_order=0, etc.).
	ReorderRegexHooks(ctx context.Context, agentID string, hookIDs []string) error

	Close() error
}

// ErrGoalAlreadyExists is returned by CreateGoal when the
// (agent_id, session_key) UNIQUE constraint trips. Callers translate
// this to a user-visible "clear the existing goal first" error.
var ErrGoalAlreadyExists = errors.New("goal already exists for this session")

// UserRecord is one row of the users table.
//
// Roles: "super_admin" | "user" are first-party humans who log in via
// password / token. "app_user" is provisioned by an api_key on behalf of
// a downstream application; for these rows APIKeyID identifies the key
// that minted them and ExternalID is the calling app's own user
// identifier (free-form). Together they give each external end-user a
// stable fluctio user_id without anyone logging in.
type UserRecord struct {
	ID           string `json:"id"`
	Username     string `json:"username"`
	Email        string `json:"email"`
	PasswordHash string `json:"-"`
	DisplayName  string `json:"displayName,omitempty"`
	Role         string `json:"role"`   // "super_admin" | "user" | "app_user"
	Status       string `json:"status"` // "active" | "disabled"
	APIKeyID     string `json:"apikeyId,omitempty"`
	ExternalID   string `json:"externalId,omitempty"`
	// OwnerUserID links this user to its parent:
	//   app_user  → the user who created the API key that provisioned this row
	//   chatter   → the channel owner (the user/app_user whose agent the chatter talks to)
	//   super_admin / user → empty (top-level)
	OwnerUserID string `json:"ownerUserId,omitempty"`
	// AvatarURL is a self-contained data: URL ("data:image/png;base64,...")
	// stored inline to avoid a separate blob path. Cap is enforced by the
	// handler at write time (256KB by default). Empty means "no avatar"
	// — UI falls back to initials.
	AvatarURL string    `json:"avatarUrl,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// WebSessionRecord backs cookie-based login state.
type WebSessionRecord struct {
	SID       string    `json:"sid"`
	UserID    string    `json:"userId"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// FileShareRecord is one row of file_shares — a capability-limited public
// link (GET /f/{token}, no login) to a single workspace file. ExpiresAt nil
// = permanent; MaxUses 0 = unlimited.
type FileShareRecord struct {
	Token     string     `json:"token"`
	AgentID   string     `json:"agentId"`
	Path      string     `json:"path"`
	CreatedBy string     `json:"createdBy"`
	CreatedAt time.Time  `json:"createdAt"`
	ExpiresAt *time.Time `json:"expiresAt"`
	MaxUses   int        `json:"maxUses"`
	UseCount  int        `json:"useCount"`
}

// PushDeviceRecord stores one mobile push destination for a user.
type PushDeviceRecord struct {
	UserID      string    `json:"userId"`
	Token       string    `json:"token"`
	Platform    string    `json:"platform"`
	Environment string    `json:"environment"`
	BundleID    string    `json:"bundleId,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// APIKeyRecord is one row of the apikeys table. KeyHash is SHA256(token);
// the plaintext is shown to the caller exactly once at create/rotate.
//
// Type is the key's authority tier:
// In single-user mode every key is "admin" (owner-level).
type APIKeyRecord struct {
	ID        string `json:"id"`
	UserID    string `json:"userId"`
	Name      string `json:"name,omitempty"`
	KeyHash   string `json:"-"`
	KeyPrefix string `json:"keyPrefix,omitempty"`
	Type      string `json:"type"`
	// AgentIDs is the per-agent ACL: when non-empty, this key may only
	// operate on the listed agents. Empty (the default) = all agents
	// (owner-level), preserving legacy behavior. Stored as agent_scope
	// (comma-separated) in the apikeys table.
	AgentIDs  []string  `json:"agentIds,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// AgentRecord is the persisted state for one agent. agents.id is globally
// unique; UserID is who owns the agent. The agent itself is the atomic
// unit — sessions, cron jobs, and apikey ACLs all reference agents.id
// directly, never (user_id, agent_id).
// Per-agent model overrides used to live in agents.model; they now live
// in configs as kind=setting, scope=agent, scope_id=<aid>, name=
// "agents.defaults", which is the same path system + user defaults take.
// Resolution happens in loadUserSpace via scope.SettingInto.
type AgentRecord struct {
	ID        string                 `json:"id"`
	UserID    string                 `json:"userId"`
	Name      string                 `json:"name"`
	Config    map[string]interface{} `json:"config,omitempty"`
	CreatedAt time.Time              `json:"createdAt"`
	UpdatedAt time.Time              `json:"updatedAt"`
}

// SessionRecord holds a conversation session.
//
// Channel / AccountID / ChatID identify the upstream conversation this
// session belongs to (e.g. ("wechat", "<bot account id>", "<openid>") or
// ("web", "", "<frontend session id>")). These are persisted once on
// INSERT and never overwritten by an UPDATE — a session's home doesn't
// move once it's created. Multiple session rows can share the same
// triple; the active one for IM routing is resolved by max(updated_at).
type SessionRecord struct {
	Channel   string `json:"channel,omitempty"`
	AccountID string `json:"accountId,omitempty"`
	ChatID    string `json:"chatId,omitempty"`
	// ProjectID groups sessions sharing a workspace folder; empty =
	// loose chat (each session gets its own per-chat sandbox dir).
	// Like the channel triple it's persisted on INSERT only and
	// preserved on UPDATE.
	ProjectID string           `json:"projectId,omitempty"`
	Messages  []SessionMessage `json:"messages"`
	UpdatedAt time.Time        `json:"updatedAt"`
	// LastSummarizedSeq is the highest session_messages.seq the
	// conversation summary has covered. 0 = never summarized (full
	// extraction next trigger); >0 = next extraction is incremental
	// (only messages with seq > this value). Managed by the summary
	// path, independent of Messages.
	LastSummarizedSeq int `json:"lastSummarizedSeq,omitempty"`
	// ParentSessionKey / ParentForkSeq mark this session as a fork:
	// the session inherits the parent's session_messages archive
	// [0..ParentForkSeq] as a read-only prefix to its own messages
	// (LLM context + history merge it in dynamically, never copied),
	// so a forked chat sees a continuous conversation without
	// duplicating archive rows. Empty ParentSessionKey = a normal
	// non-fork session (ParentForkSeq ignored).
	ParentSessionKey string `json:"parentSessionKey,omitempty"`
	ParentForkSeq    int    `json:"parentForkSeq,omitempty"`
}

// IdleSession is a session that hasn't been touched since a cutoff,
// with enough messages to be worth summarizing. Used by the idle-
// summary background sweep.
type IdleSession struct {
	SessionKey   string
	MessageCount int
	UpdatedAt    time.Time
}

// SessionMessage is a single message in a session.
type SessionMessage struct {
	// Seq is the message's position in session_messages (0-based,
	// COALESCE(MAX(seq),-1)+1). Populated by ListSessionMessages /
	// ListSessionMessagesBySeq; zero on freshly-constructed rows that
	// haven't been appended yet. Carries the true DB seq up to the
	// summary path so topic segments point at real rows.
	Seq          int                    `json:"seq,omitempty"`
	Role         string                 `json:"role"`
	Content      string                 `json:"content"`
	ContentParts interface{}            `json:"contentParts,omitempty"`
	ToolCalls    interface{}            `json:"toolCalls,omitempty"`
	ToolCallID   string                 `json:"toolCallId,omitempty"`
	Name         string                 `json:"name,omitempty"`
	Metadata     map[string]interface{} `json:"metadata,omitempty"`
	Timestamp    time.Time              `json:"timestamp"`
	Thinking     string                 `json:"thinking,omitempty"`
	RawAssistant json.RawMessage        `json:"rawAssistant,omitempty"`
	// Origin mirrors provider.Message.Origin — empty for genuine user
	// / assistant messages, non-empty for runtime-injected ones
	// (currently only "goal_context"). Stored as a column on
	// session_messages (see migrateSessionMessagesAddOrigin).
	Origin string `json:"origin,omitempty"`
	// Provider and Model record which LLM produced this message.
	// Only set on role="assistant" messages. Empty on user/tool rows
	// and on rows written before this column existed.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// LLMVisible mirrors the session_messages.llm_visible column. True
	// (the default, column DEFAULT 1) means the row feeds the LLM working
	// set and conversation summary. False marks runtime-intercepted turns
	// (regex-hook matches with FeedToLLM=false) that live in the archive
	// for the web UI but are filtered out of context/summary/recall.
	LLMVisible bool `json:"llmVisible,omitempty"`
	// SessionKey is the session this message belongs to. Populated only by
	// cross-session readers (ListSessionMessagesByAgentAndTimeRange); the
	// per-session queries leave it empty since the caller already knows the
	// key. Used by the diary generator to map LLM source indices back to
	// (session, seq) clickable segments.
	SessionKey string `json:"sessionKey,omitempty"`
}

// SessionEventRecord is one row of session_events — a single delta the
// agent emitted during a turn. Data is opaque JSON whose shape depends
// on Type ("content", "tool_call", "error", "done", ...).
type SessionEventRecord struct {
	UserID     string    `json:"userId,omitempty"`
	AgentID    string    `json:"agentId,omitempty"`
	SessionKey string    `json:"sessionKey,omitempty"`
	Seq        int64     `json:"seq"`
	Type       string    `json:"type"`
	Data       []byte    `json:"data,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

// SessionOwnerPair is one (user_id, agent_id) tuple returned by
// ListSessionOwnerPairs — represents "this user has at least one
// session with this agent." The admin Chats view fans out per pair to
// pull each chatter's session list, so non-owner conversations on
// public agents (where session.user_id ≠ agent.user_id) get surfaced.
type SessionOwnerPair struct {
	UserID  string `json:"userId"`
	AgentID string `json:"agentId"`
}

// SessionMeta is summary info for a session (for listing).
type SessionMeta struct {
	Key          string `json:"key"`
	UserID       string `json:"userId,omitempty"`  // session owner (may differ from the listing caller when child app_users are included)
	AgentID      string `json:"agentId,omitempty"` // populated by ListSessionsPaginated
	Channel      string `json:"channel,omitempty"`
	AccountID    string `json:"accountId,omitempty"`
	ChatID       string `json:"chatId,omitempty"`
	ProjectID    string `json:"projectId,omitempty"`
	Title        string `json:"title,omitempty"`
	MessageCount int    `json:"messageCount"`
	// ChatOnly mirrors sessions.chat_only — true when this session runs
	// in pure-conversation mode (no tools sent to the LLM). Surfaced so
	// the chat UI can render its toggle in the right state on reload.
	ChatOnly bool `json:"chatOnly,omitempty"`
	// Pinned mirrors sessions.pinned — the user's keep-at-top flag for
	// the sidebar list. Pure display metadata.
	Pinned    bool      `json:"pinned,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// ProjectRecord is a per-(user, agent) named workspace folder. Sessions
// reference a project via sessions.project_id; every session in the
// same project mounts workspaces/<agent>/projects/<id>/ as its sandbox
// /workspace, so files are shared across the project's chats.
//
// A project is private to its creator (the user_id, agent_id pair),
// matching SessionRecord's ownership model — different users sharing
// the same agent each have their own projects, never seeing each
// other's.
type ProjectRecord struct {
	UserID      string `json:"-"`
	AgentID     string `json:"-"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Pinned is the sidebar keep-at-top flag. Pure display metadata —
	// the projects listing orders pinned first, then updated_at DESC.
	Pinned    bool      `json:"pinned,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// ProjectRuntimeRecord is the live-app layer that sits ON TOP of a
// ProjectRecord — at most one per (user, agent, project). The
// ProjectRecord owns the source tree (the shared workspace folder);
// this record owns the *running instance* of that source: a long-lived
// sandbox container, a dev server, and a preview URL. The two are
// deliberately separate tables so the existing project feature (chat
// grouping + shared files) keeps its exact semantics and the coding-
// agent runtime is purely additive.
//
// Lifecycle of Status:
//
//	none        — record exists but nothing is provisioned yet
//	scaffolding — template is being copied into the workspace
//	starting    — sandbox is up, dev server is booting
//	running     — dev server is serving; PreviewURL is live
//	sleeping    — container evicted to save compute; Wake re-creates it
//	crashed     — dev server exited non-zero; LastError has the detail
type ProjectRuntimeRecord struct {
	UserID      string `json:"-"`
	AgentID     string `json:"-"`
	ProjectID   string `json:"projectId"`
	TemplateRef string `json:"templateRef,omitempty"`
	Status      string `json:"status"`
	// DevPort is the container-internal port the dev server listens on
	// (e.g. 3000 for ShipAny). HostPort is the host-published port the
	// preview gateway reverse-proxies to; 0 means not currently
	// published (sleeping / never started). PreviewURL is the
	// user-facing URL the gateway resolves to HostPort.
	DevPort    int    `json:"devPort,omitempty"`
	HostPort   int    `json:"hostPort,omitempty"`
	PreviewURL string `json:"previewUrl,omitempty"`
	// ContainerID is the long-lived sandbox container backing this
	// runtime. Empty when sleeping/none. Stored so a process restart can
	// re-adopt or clean up orphaned containers.
	ContainerID string `json:"-"`
	// GitRef is the commit the agent snapshotted after the last turn, so
	// Revert can roll the workspace back a step.
	GitRef    string    `json:"gitRef,omitempty"`
	LastError string    `json:"lastError,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Kinds for ConfigRecord.
const (
	KindProvider = "provider"
	KindChannel  = "channel"
	KindSetting  = "setting"
	// KindSweep holds the background sweeps' own bookkeeping rows (scan
	// watermarks, notification dedupe). Not user-facing configuration.
	KindSweep = "sweep"
)

// ConfigRecord is one row of the configs table — the unified
// home for providers and namespaced settings (channels have their
// own table now).
//
//   - kind says which family this row belongs to
//   - scope_id is the single lookup key derived from (UserID, AgentID);
//     whichever is non-empty wins. System rows have scope_id=””.
//   - name is the lookup handle inside that family (provider key or
//     setting namespace)
//   - data is the family-specific JSON payload
type ConfigRecord struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Scope is a denormalized label derived from (UserID, AgentID).
	// "system" / "user" / "agent" / "user-agent". The storage layer is
	// the single writer — SaveConfig always recomputes and overwrites
	// whatever the caller passed, so the column can't drift out of
	// sync with the (user_id, agent_id) source of truth. Kept so DB
	// dumps and ad-hoc queries (`WHERE scope='system'`) stay readable
	// without parsing the empty/non-empty pattern of the id columns.
	Scope string `json:"scope,omitempty"`
	// ScopeID collapses (UserID, AgentID) into a single lookup key:
	// whichever is non-empty wins (they're mutually exclusive for
	// provider/setting rows). System rows have ScopeID="". The column
	// enables single-column WHERE filters instead of the two-column
	// (user_id, agent_id) pair. UserID and AgentID are kept for
	// backward compatibility but ScopeID is the canonical lookup key.
	ScopeID string `json:"scopeId,omitempty"`
	// UserID and AgentID are convenience fields populated from
	// scope/scope_id on read and used to compute scope_id on write.
	// They are NOT persisted as DB columns.
	UserID  string `json:"userId,omitempty"`
	AgentID string `json:"agentId,omitempty"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	// CredentialKey is a legacy convenience field. No longer persisted
	// as a DB column (channels have their own table now). Kept on the
	// struct so callers that synthesize ConfigRecord for hot-register
	// don't break.
	CredentialKey string                 `json:"credentialKey,omitempty"`
	Data          map[string]interface{} `json:"data,omitempty"`
	CreatedAt     time.Time              `json:"createdAt"`
	UpdatedAt     time.Time              `json:"updatedAt"`
}

// ChannelRecord is one row of the channels table — a bound IM bot.
type ChannelRecord struct {
	ID             string `json:"id"`
	UserID         string `json:"userId"`    // who bound this channel
	AgentID        string `json:"agentId"`   // which agent it routes to
	Type           string `json:"type"`      // wechat / telegram / discord / slack / line / feishu
	AccountID      string `json:"accountId"` // bot unique identifier (credential_key equivalent)
	Enabled        bool   `json:"enabled"`
	BotToken       string `json:"botToken,omitempty"`
	BaseURL        string `json:"baseUrl,omitempty"`
	PlatformUserID string `json:"platformUserId,omitempty"` // scanner's platform ID (WeChat openID)
	// SharedIdentity, when true, makes all inbound messages on this
	// channel use the channel owner's user_id as the chatter identity
	// instead of minting a per-platform u_xxx chatter. This lets the
	// owner share sessions and memory across multiple personal channels
	// (e.g. WeChat + Feishu + Telegram all resolving as the same user).
	// Default false — each platform sender gets an isolated chatter.
	SharedIdentity bool                   `json:"sharedIdentity"`
	Data           map[string]interface{} `json:"data,omitempty"` // extra config (accounts map, etc.)
	CreatedAt      time.Time              `json:"createdAt"`
	UpdatedAt      time.Time              `json:"updatedAt"`
}

// computeConfigScope derives the scope label from the (userID, agentID)
// ownership pair. Single source of truth for the Scope column —
// SaveConfig calls this before every write, so any divergence between
// the columns and the label means a code path that bypassed SaveConfig
// (which shouldn't exist outside of test-only ad-hoc INSERTs).
func computeConfigScope(userID, agentID string) string {
	switch {
	case userID != "" && agentID != "":
		return "user-agent"
	case userID != "":
		return "user"
	case agentID != "":
		return "agent"
	default:
		return "system"
	}
}

// computeScopeID derives the single-column lookup key from (userID,
// agentID). The encoding matches LegacyScopeID: user-agent rows use
// "userID/agentID" so the two halves are recoverable on read.
func computeScopeID(userID, agentID string) string {
	switch {
	case userID != "" && agentID != "":
		return userID + "/" + agentID
	case userID != "":
		return userID
	case agentID != "":
		return agentID
	default:
		return ""
	}
}

// LegacyScope returns the scope label suitable for the HTTP-layer
// (scope, scopeId) JSON shape. Reads the persisted column when set;
// falls back to recomputing for rows that pre-date the column-add
// migration / are constructed in tests via raw INSERT.
func (r ConfigRecord) LegacyScope() string {
	if r.Scope != "" {
		return r.Scope
	}
	return computeConfigScope(r.UserID, r.AgentID)
}

// LegacyScopeID is the scopeID half of LegacyScope. For per-(user,
// agent) rows it returns "user_id/agent_id" so the JSON consumer has
// enough to round-trip.
func (r ConfigRecord) LegacyScopeID() string {
	switch {
	case r.UserID != "" && r.AgentID != "":
		return r.UserID + "/" + r.AgentID
	case r.UserID != "":
		return r.UserID
	case r.AgentID != "":
		return r.AgentID
	default:
		return ""
	}
}

// GoalRecord is the persisted shape of a /goal target. One per
// (agent, session) — UNIQUE index enforces it. See
// internal/agent/goal for the domain type and rationale.
type GoalRecord struct {
	ID          string `json:"id"`
	AgentID     string `json:"agentId"`
	SessionKey  string `json:"sessionKey"`
	OwnerUserID string `json:"ownerUserId"`

	// Routing tuple — see goal.Goal for the rationale. Continuations
	// publish onto this address so the prompt lands in the right chat.
	Channel   string `json:"channel,omitempty"`
	AccountID string `json:"accountId,omitempty"`
	ChatID    string `json:"chatId,omitempty"`
	ProjectID string `json:"projectId,omitempty"`

	Objective string `json:"objective"`
	Status    string `json:"status"` // active | paused | budget_limited | complete

	// TokenBudget is nil for unbounded goals. Stored as a nullable
	// BIGINT column.
	TokenBudget *int64 `json:"tokenBudget,omitempty"`
	TokensUsed  int64  `json:"tokensUsed"`

	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type RegexHookRecord struct {
	ID              string `json:"id"`
	AgentID         string `json:"agentId"`
	Name            string `json:"name"`
	Pattern         string `json:"pattern"`
	CLICommand      string `json:"cliCommand"`
	SortOrder       int    `json:"sortOrder"`
	ContinueOnMatch bool   `json:"continueOnMatch"`
	Enabled         bool   `json:"enabled"`
	ShowError       bool   `json:"showError"`
	ErrorMessage    string `json:"errorMessage,omitempty"`
	// FeedToLLM controls whether a matched hook's exchange (user command,
	// synthetic tool_call, tool result, CLI reply) enters the LLM-facing
	// working set and conversation summary. Default false: regex-hook
	// turns bypass the LLM entirely, so they are written to session_messages
	// with llm_visible=0 (hidden from context/summary/recall) but still
	// shown in web history. Set true for hooks whose output the model
	// should remember on later turns.
	FeedToLLM bool      `json:"feedToLLM"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// CronJobRecord holds a scheduled job. agent_id is mandatory; user_id is
// also stored so "list a user's crons" doesn't need a join against
// agents and ownership checks can short-circuit.
type CronJobRecord struct {
	ID        string     `json:"id"`
	UserID    string     `json:"userId,omitempty"`
	AgentID   string     `json:"agentId"`
	Name      string     `json:"name"`
	Type      string     `json:"type"`
	Schedule  string     `json:"schedule"`
	Message   string     `json:"message"`
	Channel   string     `json:"channel"`
	ChatID    string     `json:"chatId"`
	AccountID string     `json:"accountId"`
	Timezone  string     `json:"timezone"`
	Enabled   bool       `json:"enabled"`
	LastRun   *time.Time `json:"lastRun,omitempty"`
	NextRun   *time.Time `json:"nextRun,omitempty"`
	// FailureCount is the number of consecutive fire-attempts whose
	// destination channel was missing/unreachable. UpdateCronJobRun
	// resets it to 0; IncrementCronJobFailure bumps it. The scheduler
	// deletes the row once it crosses an internal threshold.
	FailureCount int `json:"failureCount,omitempty"`
	// Background + Deliver are the two orthogonal delivery axes that
	// replaced the old single `silent` bool (which bound "runs in its own
	// cron_<id> session" and "reply is discarded" together, making the
	// common "background task that still reports back" shape impossible —
	// the dead-letter trap). Legacy rows migrated: silent=true →
	// (Background=true, Deliver=false); silent=false → (false, true).
	//
	// Background=true fires the job on the internal heartbeat channel into
	// its own cron_<id> session instead of the bound conversation.
	// Deliver=true routes the job's reply to (Channel, AccountID, ChatID)
	// even when it ran in the background.
	Background bool      `json:"background"`
	Deliver    bool      `json:"deliver"`
	CreatedAt  time.Time `json:"createdAt"`
}

// StorageType identifies the storage backend.
type StorageType string

const (
	StoragePostgres StorageType = "postgres"
	StorageSQLite   StorageType = "sqlite"
)

// StorageConfig holds DB credentials. Populated from FLUCTIO_STORAGE_* env vars at boot.
type StorageConfig struct {
	Type        StorageType `json:"type"`
	DSN         string      `json:"dsn,omitempty"`
	AutoMigrate bool        `json:"autoMigrate,omitempty"`
}
