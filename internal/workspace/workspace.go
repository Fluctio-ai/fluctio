// Package workspace is the durable blob store for agent-generated artifacts
// (generated PDFs/images/audio, downloaded files, intermediate data, ...).
//
// The two implementations currently shipped are:
//   - LocalFS: writes under ~/.fluctio/workspaces/<agent>/. Default; used by
//     single-host deployments and keeps existing filesystem semantics intact.
//   - S3: writes to any S3-compatible bucket (AWS S3, MinIO, R2, B2, ...).
//     Required for stateless multi-pod deployments — any pod can read/write
//     the same object even though the filesystem is pod-local.
//
// Keep this package free of runtime deps on tools/handlers so sandbox code
// and agent code can share the same Store without pulling each other in.
package workspace

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"
)

// Store is the durable artifact store. Implementations MUST be concurrency-
// safe — two pods may hit the same key at once.
//
// Paths are agent-relative (e.g. "report.pdf", "images/cover.png"). Absolute
// paths are never passed in. Implementations are free to add their own
// namespacing (bucket prefix, directory tree, ...) below the agent scope.
//
// projectID and sessionID together name the workspace folder for one
// chat. Both implementations keep the session segment under a project —
// a chat's own files live in its per-session dir, while (projectID,
// sessionID="") names the project's shared root that every chat in the
// project reaches (see the file tools' "../" scoping). On disk:
//
//	projectID="", sessionID=""   → <root>/<agentID>/<path>
//	projectID="", sessionID="x"  → <root>/<agentID>/sessions/x/<path>
//	projectID="p", sid="x"       → <root>/<agentID>/projects/p/x/<path>
//	projectID="p", sid=""        → <root>/<agentID>/projects/p/<path>
//
// List with both empty returns EVERY object under the agent regardless
// of project/session, dependency trees included. List with a specific
// scope returns only that subtree. UI enumeration (file browser, skills
// mirror) goes through ListPrefixes instead.
type Store interface {
	Put(ctx context.Context, agentID, projectID, sessionID, path string, r io.Reader, size int64, contentType string) error

	Get(ctx context.Context, agentID, projectID, sessionID, path string) (io.ReadCloser, error)

	Stat(ctx context.Context, agentID, projectID, sessionID, path string) (*ObjectInfo, error)

	List(ctx context.Context, agentID, projectID, sessionID string) ([]ObjectInfo, error)

	// ListPrefixes enumerates the objects under one agent-relative
	// directory prefix ("" = whole agent root), paths kept agent-relative.
	// It is a UI-facing view and prunes dependency trees — build-artifact
	// dirs, __pycache__, Python virtualenvs — that List keeps returning so
	// sandbox snapshot / hydrate can persist and restore them.
	ListPrefixes(ctx context.Context, agentID, prefix string) ([]ObjectInfo, error)

	Delete(ctx context.Context, agentID, projectID, sessionID, path string) error

	// Move relocates a session's entire workspace from one (project,
	// session) scope to another. Used when a chat is dragged in or out
	// of a project: the session_id stays the same, only the projectID
	// changes (one of fromProjectID / toProjectID is "" for loose).
	// Implementations MUST refuse to overwrite a non-empty destination —
	// returning ErrMoveDestinationExists — so a slip can't merge two
	// chats' files. fromSessionID and toSessionID are usually equal
	// but kept as separate args in case a future caller wants to
	// rename the session at the same time. No-op if the source scope
	// has no objects.
	Move(ctx context.Context, agentID, fromProjectID, fromSessionID, toProjectID, toSessionID string) error

	// DeleteScope removes every object in one (project, session) workspace
	// scope — used when a chat is deleted so its files don't outlive it as
	// an orphaned subtree. Implementations must reject both ids empty (the
	// shared agent root) and keep scope-segment validation, so legacy
	// chat-id keys with '@'/'.' fail closed. Local stores drop the scope
	// directory in one RemoveAll; S3 streams batched deletes.
	DeleteScope(ctx context.Context, agentID, projectID, sessionID string) error

	SignedURL(ctx context.Context, agentID, projectID, sessionID, path string, ttl time.Duration) (string, error)
}

// ObjectInfo describes one stored object. Fields not known by a particular
// backend are zero.
type ObjectInfo struct {
	Path        string    // agent-relative
	Size        int64     // bytes, -1 when unknown
	ContentType string    // e.g. "image/png"
	ModTime     time.Time // UTC
}

// ScopeKeyPrefix returns the agent-root-relative prefix naming a (projectID,
// sessionID) scope, mirroring the layout table above:
//
//	("", "")    → ""                (agent-shared root)
//	("", "x")   → "sessions/x"      (loose chat)
//	("p", "")   → "projects/p"      (project root)
//	("p", "x")  → "projects/p/x"    (project chat)
//
// Callers that need an agent-root store key for a project/session-scoped
// path join this prefix with the path (file_shares stores agent-root keys
// so the file server resolves them via Get(agentID, "", "", key)). IDs are
// expected to be store-generated (agt_/proj_/s- charset) — no segment
// validation here; LocalFS.resolvePath enforces containment at consumption
// time.
func ScopeKeyPrefix(projectID, sessionID string) string {
	switch {
	case projectID != "" && sessionID != "":
		return "projects/" + projectID + "/" + sessionID
	case projectID != "":
		return "projects/" + projectID
	case sessionID != "":
		return "sessions/" + sessionID
	}
	return ""
}

// dirPrefix canonicalizes a caller-supplied subtree prefix to the "a/b/"
// form the backends match against; "" (whole agent root) stays "".
func dirPrefix(p string) string {
	if p == "" {
		return ""
	}
	return strings.Trim(p, "/") + "/"
}

// rejectAgentRootScope guards DeleteScope implementations: the shared
// agent root (both ids empty) is never a deletable scope.
func rejectAgentRootScope(projectID, sessionID string) error {
	if projectID == "" && sessionID == "" {
		return errors.New("workspace: refusing to delete the whole agent root")
	}
	return nil
}

// Common errors. Implementations should wrap these with fmt.Errorf("%w: ...")
// when adding context, so callers can still errors.Is() match.
var (
	ErrNotFound                = errors.New("workspace: object not found")
	ErrSignedURLUnsupported    = errors.New("workspace: signed URLs not supported by this backend")
	ErrMoveDestinationExists   = errors.New("workspace: move destination already exists")
)
