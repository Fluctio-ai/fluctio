package setup

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/fluctio-ai/fluctio/internal/auth"
	"github.com/fluctio-ai/fluctio/internal/diag"
	"github.com/fluctio-ai/fluctio/internal/store"
)

// diagReportsDir is where generated reports live — mirrors the
// diag.ReportOptions default. Kept here so list/download resolve the same
// path generation writes to.
func diagReportsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".fluctio", "diag-reports"), nil
}

// handleDiagReportGenerate runs the LLM error-report generator. Uses the
// owner's default agent as the LLM (its provider + model), so no separate
// diagnostic-model config is needed. Gated on an authenticated session.
//
// Synchronous for now: the LLM call takes a few to tens of seconds; if that
// proves a UX problem behind a proxy timeout, wrap in a job + poll (spec §5).
func (s *Server) handleDiagReportGenerate(w http.ResponseWriter, r *http.Request) {
	ident, ok := auth.FromContext(r.Context())
	if !ok {
		jsonResponse(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	space, err := s.userResolver.UserSpaceFor(ident.EffectiveUserID())
	if err != nil || space == nil || space.Agents == nil {
		jsonResponse(w, http.StatusServiceUnavailable,
			map[string]any{"error": "no agent manager available"})
		return
	}
	ag := space.Agents.DefaultAgent()
	if ag == nil {
		// No explicit default agent configured — fall back to the first
		// loaded one. The report only needs any agent's provider/model to
		// drive the LLM; which agent supplies it doesn't affect the cross-
		// agent failure overview.
		if all := space.Agents.All(); len(all) > 0 {
			ag = all[0]
		}
	}
	if ag == nil {
		jsonResponse(w, http.StatusServiceUnavailable,
			map[string]any{"error": "no agent available"})
		return
	}
	var body struct {
		Days    int    `json:"days"`
		AgentID string `json:"agentId,omitempty"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Days <= 0 {
		body.Days = 3 // align with llm_call_diag retention default
	}
	// An explicit agentId scopes the report to that agent's failures —
	// an apikey scoped by AllowedAgents must not target agents outside
	// its grant.
	if body.AgentID != "" && !ident.CanAccessAgent(body.AgentID) {
		jsonResponse(w, http.StatusForbidden, map[string]any{"error": "forbidden: agent not in caller's agent ACL"})
		return
	}
	db, ok := s.dataStore.(*store.DBStore)
	if !ok || db == nil {
		jsonResponse(w, http.StatusServiceUnavailable,
			map[string]any{"error": "requires sqlite store"})
		return
	}
	path, err := diag.GenerateReport(r.Context(), db, ag, diag.ReportOptions{
		Since:   time.Now().Add(-time.Duration(body.Days) * 24 * time.Hour),
		AgentID: body.AgentID,
	})
	if err != nil {
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{
		"path": path,
		"name": filepath.Base(path),
	})
}

// handleDiagCacheMetrics serves the C6 panel numbers (拍板 2026-12-31):
// cache_hit_ratio (cache_read / used) and avg cache_creation (the per-call
// prefix-write volume — what each prefix break costs) aggregated over the
// window, optionally scoped to one agent. GET /api/diag/cache-metrics.
func (s *Server) handleDiagCacheMetrics(w http.ResponseWriter, r *http.Request) {
	ident, ok := auth.FromContext(r.Context())
	if !ok {
		jsonResponse(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	days := 3
	if d := r.URL.Query().Get("days"); d != "" {
		if n, err := strconv.Atoi(d); err == nil && n > 0 && n <= 30 {
			days = n
		}
	}
	agentID := r.URL.Query().Get("agentId")
	if agentID != "" && !ident.CanAccessAgent(agentID) {
		jsonResponse(w, http.StatusForbidden, map[string]any{"error": "forbidden: agent not in caller's agent ACL"})
		return
	}
	db, ok := s.dataStore.(*store.DBStore)
	if !ok || db == nil {
		jsonResponse(w, http.StatusServiceUnavailable,
			map[string]any{"error": "requires sqlite store"})
		return
	}
	m, err := db.AggregateLLMCallDiagCache(r.Context(), agentID,
		time.Now().Add(-time.Duration(days)*24*time.Hour))
	if err != nil {
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{
		"days":             days,
		"calls":            m.Calls,
		"cacheHitRatio":    m.CacheHitRatio(),
		"avgCacheCreation": m.AvgCacheCreation(),
	})
}

// handleDiagReportList returns generated reports, newest first.
func (s *Server) handleDiagReportList(w http.ResponseWriter, r *http.Request) {
	dir, err := diagReportsDir()
	if err != nil {
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	entries, _ := os.ReadDir(dir)
	type report struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
		Time string `json:"time"`
	}
	var reps []report
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".md" {
			continue
		}
		// Info can fail (entry removed between ReadDir and Info, or a
		// Windows sharing/permission error) — fi would be nil and the
		// Size() deref below panics. Skip the entry instead.
		fi, err := e.Info()
		if err != nil {
			continue
		}
		reps = append(reps, report{
			Name: e.Name(),
			Size: fi.Size(),
			Time: fi.ModTime().UTC().Format(time.RFC3339),
		})
	}
	sort.Slice(reps, func(i, j int) bool { return reps[i].Time > reps[j].Time })
	jsonResponse(w, http.StatusOK, map[string]any{"reports": reps})
}

// handleDiagReportDownload serves one report file. Name is sanitized to its
// base + .md extension so a crafted path can't escape diagReportsDir.
func (s *Server) handleDiagReportDownload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" || filepath.Base(name) != name || filepath.Ext(name) != ".md" {
		http.Error(w, "invalid report name", http.StatusBadRequest)
		return
	}
	dir, err := diagReportsDir()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.ServeFile(w, r, filepath.Join(dir, name))
}

// handleDiagReportDelete removes one report file. Same name sanitization as
// download — base + .md only — so a crafted path can't escape diagReportsDir.
// 404 if the file is already gone (idempotent delete for the UI button).
func (s *Server) handleDiagReportDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" || filepath.Base(name) != name || filepath.Ext(name) != ".md" {
		jsonResponse(w, http.StatusBadRequest, map[string]any{"error": "invalid report name"})
		return
	}
	dir, err := diagReportsDir()
	if err != nil {
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if err := os.Remove(filepath.Join(dir, name)); err != nil {
		if os.IsNotExist(err) {
			jsonResponse(w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true})
}
