package setup

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// asyncTask tracks one background job behind an HTTP POST that used to hold
// the connection open for minutes (LLM passes, embedding reindexes). The POST
// now answers 202 immediately and the client polls the matching GET .../status
// endpoint — short requests that survive mobile gateways/CDNs and page
// reloads, instead of one long-lived connection that gets cut at 30–60s.
type asyncTask struct {
	status    string // "running" | "done" | "failed"
	errMsg    string
	result    map[string]any
	updatedAt time.Time
}

// asyncTaskView is the JSON projection of asyncTask.
type asyncTaskView struct {
	Status    string         `json:"status"`
	Error     string         `json:"error,omitempty"`
	Result    map[string]any `json:"result,omitempty"`
	UpdatedAt string         `json:"updated_at,omitempty"`
}

// asyncTaskRegistry maps a task key (kind:agent[:resource]) to the latest
// run's state. Finished entries stay around so a late poll (or a refresh
// after backgrounding) still gets the outcome; they're pruned after a day.
// All fields are guarded by the single mu.
type asyncTaskRegistry struct {
	mu        sync.Mutex
	tasks     map[string]*asyncTask
	lastPrune time.Time
}

var asyncJobs = &asyncTaskRegistry{tasks: make(map[string]*asyncTask)}

// start claims key as running. Returns false when a run is already in flight
// so the handler can answer 409 instead of double-billing an LLM/embedding
// pass.
func (r *asyncTaskRegistry) start(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t, ok := r.tasks[key]; ok && t.status == "running" {
		return false
	}
	now := time.Now()
	r.tasks[key] = &asyncTask{status: "running", updatedAt: now}
	if now.Sub(r.lastPrune) > time.Hour {
		r.lastPrune = now
		cutoff := now.Add(-24 * time.Hour)
		for k, t := range r.tasks {
			if t.status != "running" && t.updatedAt.Before(cutoff) {
				delete(r.tasks, k)
			}
		}
	}
	return true
}

func (r *asyncTaskRegistry) finish(key string, result map[string]any, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tasks[key]
	if !ok {
		return
	}
	t.updatedAt = time.Now()
	if err != nil {
		t.status, t.errMsg = "failed", err.Error()
	} else {
		t.status, t.result = "done", result
	}
}

func (r *asyncTaskRegistry) snapshot(key string) asyncTaskView {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tasks[key]
	if !ok {
		return asyncTaskView{Status: "idle"}
	}
	return asyncTaskView{
		Status:    t.status,
		Error:     t.errMsg,
		Result:    t.result,
		UpdatedAt: t.updatedAt.UTC().Format(time.RFC3339),
	}
}

// launch claims key and runs fn on a detached, timeout-bounded goroutine.
// Claiming and starting are one call so a half-finished sequence can never
// leave a key stuck in "running"; fn owns its timeout, and a panic is
// collapsed into a failed status (background goroutines don't get net/http's
// per-request recovery, so one would otherwise kill the process).
// Returns false when a run is already in flight (caller answers 409).
func (r *asyncTaskRegistry) launch(parent context.Context, key string, timeout time.Duration, fn func(context.Context) (map[string]any, error)) bool {
	if !r.start(key) {
		return false
	}
	ctx, cancel := detachedTimeout(parent, timeout)
	go func() {
		var (
			res map[string]any
			err error
		)
		defer func() {
			cancel()
			if rec := recover(); rec != nil {
				slog.Error("async task panicked", "key", key, "panic", rec)
				err = fmt.Errorf("internal error: %v", rec)
			} else if err != nil {
				// Background failures have no HTTP caller to see them —
				// record in the server log alongside the persisted status.
				slog.Warn("async task failed", "key", key, "err", err)
			}
			r.finish(key, res, err)
		}()
		res, err = fn(ctx)
	}()
	return true
}

// Task keys shared by the POST handlers and their GET .../status endpoints —
// one source so the two sides can never drift into a silent "idle".
func insightsTaskKey(agentID, sourceID string) string { return "insights:" + agentID + ":" + sourceID }
func kbMergeTaskKey(agentID, pendingID string) string { return "kbmerge:" + agentID + ":" + pendingID }
func composeTaskKey(agentID, rid string) string       { return "compose:" + agentID + ":" + rid }
func memoryReindexTaskKey(agentID string) string      { return "reindex-memory:" + agentID }
func wikiReindexTaskKey(agentID string) string        { return "reindex-wiki:" + agentID }

// writeAsyncStatus writes the current snapshot for key (idle/running/done/
// failed) as JSON.
func writeAsyncStatus(w http.ResponseWriter, key string) {
	writeJSON(w, http.StatusOK, asyncJobs.snapshot(key))
}
