package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LocalFS stores objects under a root directory, one subtree per agent. This
// is the default backend for single-host deployments — same on-disk layout
// the agent tools already use, so existing agents upgrade in place.
type LocalFS struct {
	// root is usually ~/.fluctio/workspaces. Objects for agent foo go to
	// <root>/foo/<path>.
	root string
}

// NewLocalFS returns a LocalFS rooted at the given directory. The directory
// is created on first Put; callers don't need to pre-create it.
func NewLocalFS(root string) *LocalFS {
	return &LocalFS{root: root}
}

// Root returns the on-disk root the LocalFS was constructed with
// (typically ~/.fluctio/workspaces). Exposed so callers that need
// to compute a host path for an external tool — e.g. "open in
// Finder" / shelling out — can join from the same anchor LocalFS
// uses internally without re-deriving it from FLUCTIO_HOME.
func (f *LocalFS) Root() string {
	return f.root
}

// LocalScopeDir implements the LocalScoper marker. Always returns
// (path, true) for LocalFS — every (agent, project, session) tuple
// has a real host directory we can reveal in Finder. S3 / R2
// implementations of Store don't implement LocalScoper, so handlers
// that probe via type-assertion get ok=false and 503 the request.
func (f *LocalFS) LocalScopeDir(agentID, projectID, sessionID string) (string, bool) {
	dir, err := f.scopeDir(agentID, projectID, sessionID)
	if err != nil {
		return "", false
	}
	return dir, true
}

// scopeDir returns the on-disk directory for a (agent, project, session)
// scope:
//
//	pid="", sid=""   →  <root>/<agent>/                          (agent-shared)
//	pid="", sid="x"  →  <root>/<agent>/sessions/x/               (loose chat)
//	pid="p", sid=""  →  <root>/<agent>/projects/p/               (project root)
//	pid="p", sid="x" →  <root>/<agent>/projects/p/x/             (project chat)
//
// Project chats keep their own subdir inside the project so two
// concurrent chats can't collide on `notes.md`, and "move chat into
// /out of project" is a single directory rename. Sandbox containers
// for project chats mount the project root (so siblings are visible
// at `/workspace/<other-sid>/...`) but cwd into the chat's subdir
// so relative writes default to the chat's own files — see
// docker_executor.go's pool.Get.
func (f *LocalFS) scopeDir(agentID, projectID, sessionID string) (string, error) {
	// Defense in depth: the IDs normally come from the store
	// (agt_/proj_/s- prefixes), but sessionID also arrives via URL
	// params. A hostile segment (".." or separators) must never steer
	// the scope dir outside the storage root before resolvePath's own
	// containment check runs — reject the request outright.
	if !safeScopeSegment(agentID) || !safeScopeSegment(projectID) || !safeScopeSegment(sessionID) {
		return "", fmt.Errorf("workspace: invalid scope segment (agentID=%q projectID=%q sessionID=%q)", agentID, projectID, sessionID)
	}
	switch {
	case projectID != "" && sessionID != "":
		return filepath.Join(f.root, agentID, "projects", projectID, sessionID), nil
	case projectID != "":
		return filepath.Join(f.root, agentID, "projects", projectID), nil
	case sessionID != "":
		return filepath.Join(f.root, agentID, "sessions", sessionID), nil
	default:
		return filepath.Join(f.root, agentID), nil
	}
}

// safeScopeSegment allows only the charset the store-generated ids use
// (agt_/proj_/s- prefixes plus alphanumerics, dash, underscore). Anything
// containing separators, dots, whitespace, or empty-with-content intent
// is rejected.
func safeScopeSegment(id string) bool {
	if id == "" {
		return true // absent segments are legal (project-only / session-only scopes)
	}
	if len(id) > 128 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// resolvePath joins scopeDir with path and rejects attempts to escape via
// ".." or via symbolic links. Sandbox containers bind-mount the scope dir
// read-write, so a chatter-driven `ln -s /etc …` inside the container
// creates real symlinks on the host side of the mount — the old "leave
// symlinks alone, users control the FS" posture predates that and let a
// read through a workspace symlink reach operator host files.
//
// The lexical path is returned as-is (os.Remove on a link still removes
// the link itself, not its target); containment is enforced on the
// symlink-resolved path.
func (f *LocalFS) resolvePath(agentID, projectID, sessionID, path string) (string, error) {
	dir, err := f.scopeDir(agentID, projectID, sessionID)
	if err != nil {
		return "", err
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	full := filepath.Join(absDir, filepath.Clean("/"+path)) // strip leading ../
	if full != absDir && !strings.HasPrefix(full, absDir+string(filepath.Separator)) {
		return "", fmt.Errorf("workspace: path %q escapes scope root", path)
	}
	resolved := full
	if r, rerr := filepath.EvalSymlinks(full); rerr == nil {
		resolved = r
	} else {
		// Create path (Put): resolve the nearest existing ancestor so a
		// symlinked parent can't smuggle the write outside the root.
		// Stop at the scope root — above it are operator dirs, and an
		// absent root means nothing (link or file) exists under it yet.
		d, tail := filepath.Dir(full), filepath.Base(full)
		for d != absDir && filepath.Dir(d) != d {
			if r, rerr := filepath.EvalSymlinks(d); rerr == nil {
				resolved = filepath.Join(r, tail)
				break
			}
			tail = filepath.Join(filepath.Base(d), tail)
			d = filepath.Dir(d)
		}
	}
	root := absDir
	if rr, rerr := filepath.EvalSymlinks(absDir); rerr == nil {
		root = rr // the operator may have symlinked the workspace root itself
	}
	under := func(p, r string) bool { return p == r || strings.HasPrefix(p, r+string(filepath.Separator)) }
	if !under(resolved, absDir) && !under(resolved, root) {
		return "", fmt.Errorf("workspace: path %q escapes scope root via symlink", path)
	}
	return full, nil
}

func (f *LocalFS) Put(ctx context.Context, agentID, projectID, sessionID, path string, r io.Reader, _ int64, _ string) error {
	full, err := f.resolvePath(agentID, projectID, sessionID, path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	// Write to a sibling temp file and rename into place: a direct
	// O_TRUNC write exposed a truncated / half-written file to concurrent
	// Get readers on any io.Copy hiccup, with no way to tell it apart
	// from a complete artifact. Rename is atomic on the same volume.
	tmp, err := os.CreateTemp(filepath.Dir(full), ".put-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := io.Copy(tmp, r); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, full); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

func (f *LocalFS) Get(ctx context.Context, agentID, projectID, sessionID, path string) (io.ReadCloser, error) {
	full, err := f.resolvePath(agentID, projectID, sessionID, path)
	if err != nil {
		return nil, err
	}
	rc, err := os.Open(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return rc, err
}

func (f *LocalFS) Stat(ctx context.Context, agentID, projectID, sessionID, path string) (*ObjectInfo, error) {
	full, err := f.resolvePath(agentID, projectID, sessionID, path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	o := objectInfo(path, info)
	return &o, nil
}

// List walks files under the scope dir. With projectID and sessionID
// both empty we walk the agent root recursively — session and project
// subtrees show up with prefixes like "sessions/<id>/file.png" or
// "projects/<id>/notes.md", which is what the admin file browser wants.
// With either set we walk only that subtree.
// buildArtifactDirs are directory names pruned from workspace walks —
// build artifacts and dependency trees the agent's file machinery must
// never enumerate. Keyed by base name; matched at any depth.
var buildArtifactDirs = map[string]bool{
	"node_modules": true,
	".git":         true,
	".output":      true,
	".vite":        true,
	".next":        true,
	".turbo":       true,
	".cache":       true,
	".pnpm-store":  true,
	".wrangler":    true,
}

// IsBuildArtifactDir reports whether a directory of this base name should
// be pruned from workspace enumeration (List here, snapshot-on-evict in
// the sandbox package). Exported so both share one definition — a
// scaffolded node project's node_modules alone is tens of thousands of
// files and would swamp every consumer.
func IsBuildArtifactDir(name string) bool { return buildArtifactDirs[name] }

func (f *LocalFS) List(ctx context.Context, agentID, projectID, sessionID string) ([]ObjectInfo, error) {
	dir, err := f.scopeDir(agentID, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	var out []ObjectInfo
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return filepath.SkipAll
			}
			return walkErr
		}
		if d.IsDir() {
			// Prune build-artifact / dependency trees. A scaffolded node
			// project's node_modules alone is tens of thousands of files;
			// enumerating it swamps every List consumer (sandbox hydrate
			// does one write per file, list_dir floods the model, sync
			// copies it all to the durable store). The running dev server
			// reads these straight off the bind mount, so pruning them
			// here is invisible to the app. Never prune the scope root.
			if p != dir && buildArtifactDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, objectInfo(filepath.ToSlash(rel), info))
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return out, nil
}

// ListPrefixes implements Store.ListPrefixes via an os.ReadDir recursion
// (walkSubtree); pruning is enumeration-only, per the interface contract.
func (f *LocalFS) ListPrefixes(ctx context.Context, agentID, prefix string) ([]ObjectInfo, error) {
	dir, err := f.scopeDir(agentID, "", "")
	if err != nil {
		return nil, err
	}
	var out []ObjectInfo
	if err := walkSubtree(ctx, dir, "", dirPrefix(prefix), &out); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return out, nil
}

// walkSubtree appends the regular files under dir — whose agent-relative
// slash path is rel, "" for the agent root — to out, reading each
// directory once with os.ReadDir and descending only where kept:
//
//   - directories inside prefix, plus the ancestors leading into it
//   - never the root itself, and never dependency trees: build-artifact
//     dirs, __pycache__, and virtualenv roots (recognised from the
//     directory's own entry list, so no per-directory marker stat)
//
// Symlinked directories are not followed — same as filepath.WalkDir.
// Cancellation is checked once per directory.
func walkSubtree(ctx context.Context, dir, rel, prefix string, out *[]ObjectInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if rel != "" && isVenvLayout(entries) {
		return nil
	}
	for _, e := range entries {
		erel := e.Name()
		if rel != "" {
			erel = rel + "/" + erel
		}
		if e.IsDir() {
			if IsBuildArtifactDir(e.Name()) || e.Name() == "__pycache__" || !inPrefixScope(erel, prefix, true) {
				continue
			}
			if err := walkSubtree(ctx, filepath.Join(dir, e.Name()), erel, prefix, out); err != nil {
				return err
			}
			continue
		}
		if !inPrefixScope(erel, prefix, false) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		*out = append(*out, objectInfo(erel, info))
	}
	return nil
}

// inPrefixScope reports whether the agent-relative slash path erel belongs
// to prefix ("" = whole root). A directory also counts when it is an
// ancestor of prefix, so the walk can reach the subtree.
func inPrefixScope(erel, prefix string, dir bool) bool {
	if prefix == "" || strings.HasPrefix(erel, prefix) {
		return true
	}
	return dir && strings.HasPrefix(prefix, erel+"/")
}

// objectInfo assembles an ObjectInfo from a path (any form — Ext reads the
// basename) and its file info; the single constructor for this file.
func objectInfo(path string, info os.FileInfo) ObjectInfo {
	return ObjectInfo{
		Path:        path,
		Size:        info.Size(),
		ContentType: mime.TypeByExtension(filepath.Ext(path)),
		ModTime:     info.ModTime().UTC(),
	}
}

// isVenvLayout reports whether a directory's own entries mark it as a
// Python virtualenv root: pyvenv.cfg (written by venv, virtualenv and uv
// alike) plus the bin / Scripts / lib subtree a real venv always has. The
// second check keeps a stray pyvenv.cfg dropped into a content directory
// from hiding that directory wholesale.
func isVenvLayout(entries []os.DirEntry) bool {
	cfg, sub := false, false
	for _, e := range entries {
		switch e.Name() {
		case "pyvenv.cfg":
			cfg = true
		case "bin", "Scripts", "lib", "Lib":
			sub = sub || e.IsDir()
		}
	}
	return cfg && sub
}

// DeleteScope drops the scope directory in one RemoveAll. scopeDir keeps
// safeScopeSegment containment, so legacy chat-id keys with '@'/'.' fail
// closed instead of escaping the workspace root.
func (f *LocalFS) DeleteScope(_ context.Context, agentID, projectID, sessionID string) error {
	if err := rejectAgentRootScope(projectID, sessionID); err != nil {
		return err
	}
	dir, err := f.scopeDir(agentID, projectID, sessionID)
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

// Move renames the source scope dir to the destination scope dir.
// LocalFS gets it for free as a single os.Rename — both source and
// destination live under the same agent root, so the kernel handles
// it atomically (within one filesystem). Refuses to clobber a
// non-empty destination so a buggy caller can't silently merge two
// chats' files; returns ErrMoveDestinationExists in that case.
//
// No-op when the source dir doesn't exist (the chat never wrote any
// workspace files yet — common for brand-new sessions). Empty
// destination dirs are removed first so MkdirAll-style placeholders
// from earlier code paths don't trip the conflict check.
func (f *LocalFS) Move(ctx context.Context, agentID, fromProjectID, fromSessionID, toProjectID, toSessionID string) error {
	src, err := f.scopeDir(agentID, fromProjectID, fromSessionID)
	if err != nil {
		return err
	}
	dst, err2 := f.scopeDir(agentID, toProjectID, toSessionID)
	if err2 != nil {
		return err2
	}
	if src == dst {
		return nil
	}
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if info, err := os.Stat(dst); err == nil {
		if info.IsDir() {
			entries, rderr := os.ReadDir(dst)
			if rderr != nil {
				return rderr
			}
			if len(entries) == 0 {
				if rmErr := os.Remove(dst); rmErr != nil {
					return rmErr
				}
			} else {
				return ErrMoveDestinationExists
			}
		} else {
			return ErrMoveDestinationExists
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.Rename(src, dst)
}

func (f *LocalFS) Delete(ctx context.Context, agentID, projectID, sessionID, path string) error {
	full, err := f.resolvePath(agentID, projectID, sessionID, path)
	if err != nil {
		return err
	}
	err = os.Remove(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// SignedURL is not supported for local files — there's nothing to sign. Call
// sites that need to hand a URL to a browser should fall through to the
// gateway's existing /api/agents/{id}/files/{path} endpoint, which streams
// the file over the authenticated channel.
func (f *LocalFS) SignedURL(ctx context.Context, agentID, projectID, sessionID, path string, ttl time.Duration) (string, error) {
	return "", ErrSignedURLUnsupported
}
