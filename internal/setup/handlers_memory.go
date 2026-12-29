package setup

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/embedding"
	"github.com/fluctio-ai/fluctio/internal/memoryindex"
	"github.com/fluctio-ai/fluctio/internal/scope"
	"github.com/fluctio-ai/fluctio/internal/store"
)

// --- /api/agents/{id}/memory (GET/PUT) ---
//
// Reads/writes the agent-scope "memory" override row (MemoryCfg JSON).
// The web Wiki page uses these to persist memory.wikiAutoGen (the background
// auto-generation toggle + interval). Gated by the caller's agent ACL via
// requireAgentOwner (session users always pass; a scoped apikey must have
// this agent in its AllowedAgents), matching the reindex endpoint below.

func (s *Server) handleGetAgentMemory(w http.ResponseWriter, r *http.Request) {
	// ACL-gate like the neighboring reindex endpoint: an apikey scoped to
	// other agents must not read this agent's memory config.
	id := r.PathValue("id")
	if s.requireAgentOwner(w, r, id) == nil {
		return
	}
	var mem config.MemoryCfg
	if s.dataStore != nil {
		_ = scope.SettingInto(r.Context(), s.dataStore, "memory", id, &mem)
	}
	writeJSON(w, http.StatusOK, map[string]any{"memory": mem})
}

func (s *Server) handleUpdateAgentMemory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.requireAgentOwner(w, r, id) == nil {
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	// A missing/non-object "memory" key must not reach SaveSetting: empty
	// data is treated as a row delete there, so `{}` would silently wipe
	// the agent's whole memory config. Require the section explicitly.
	mem, ok := body["memory"].(map[string]any)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": `body must contain a "memory" object`})
		return
	}
	if err := scope.SaveSetting(r.Context(), s.dataStore, "", id, "memory", mem); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- /api/memory/test-embedding + /api/memory/test-reranker ---
//
// These take the form's inline credentials (not the saved row) so an
// operator can verify a half-entered config before saving — mirrors the
// Models page's /api/test-provider. A short request-scoped timeout keeps
// a hung endpoint from wedging the call.

type testEmbeddingRequest struct {
	APIBase    string `json:"apiBase"`
	APIKey     string `json:"apiKey"`
	Model      string `json:"model"`
	Dim        int    `json:"dim"`
	DimEnabled bool   `json:"dimEnabled"`
}

type testRerankerRequest struct {
	APIBase string `json:"apiBase"`
	APIKey  string `json:"apiKey"`
	Model   string `json:"model"`
}

func (s *Server) handleTestEmbedding(w http.ResponseWriter, r *http.Request) {
	var req testEmbeddingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid request"})
		return
	}
	emb := embedding.NewOpenAICompatEmbedder(req.APIBase, req.APIKey, req.Model, req.Dim, req.DimEnabled)
	if !emb.Available() {
		jsonResponse(w, http.StatusOK, map[string]any{"ok": false, "error": "apiBase and apiKey are required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	vecs, err := emb.Embed(ctx, []string{"hello world"})
	if err != nil || len(vecs) != 1 {
		msg := "embedding call failed"
		if err != nil {
			msg = err.Error()
		}
		jsonResponse(w, http.StatusOK, map[string]any{"ok": false, "error": msg})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true, "dim": len(vecs[0])})
}

func (s *Server) handleTestReranker(w http.ResponseWriter, r *http.Request) {
	var req testRerankerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid request"})
		return
	}
	rr := embedding.NewJinaReranker(req.APIBase, req.APIKey, req.Model)
	if !rr.Available() {
		jsonResponse(w, http.StatusOK, map[string]any{"ok": false, "error": "apiBase and apiKey are required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	scored, err := rr.Rerank(ctx, "hello", []string{"hello world", "totally unrelated"}, 1)
	if err != nil {
		jsonResponse(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true, "results": len(scored)})
}

// --- /api/agents/{id}/memory/reindex (POST) ---
//
// Force re-vectorize every conversation summary for one agent: clears
// the agent's existing vectors, re-embeds all summaries in the background,
// and returns 202 immediately — the client polls GET .../reindex/status for
// the outcome. Per-call pacing keeps it from hammering the embedding API;
// for huge backlogs an operator should rely on the background loop instead.
// Owner-only.
func (s *Server) handleReindexAgentMemory(w http.ResponseWriter, r *http.Request) {
	if !s.requireWritable(w, r) {
		return
	}
	id := r.PathValue("id")
	rec := s.requireAgentOwner(w, r, id)
	if rec == nil {
		return
	}
	db, ok := s.dataStore.(*store.DBStore)
	if !ok || db == nil {
		jsonResponse(w, http.StatusOK, map[string]any{"ok": false, "error": "vector store not available"})
		return
	}

	// Resolve the agent's effective embedding config (system→owner→agent).
	var vec config.VectorCfg
	if err := scope.SettingInto(r.Context(), db, "vectorization", id, &vec); err != nil {
		jsonResponse(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if !vec.Embedding.Enabled {
		jsonResponse(w, http.StatusOK, map[string]any{"ok": false, "error": "embedding not enabled for this agent"})
		return
	}
	ec := vec.Embedding
	emb := embedding.NewOpenAICompatEmbedder(ec.APIBase, ec.APIKey, ec.Model, ec.Dim, ec.DimEnabled)
	if !emb.Available() {
		jsonResponse(w, http.StatusOK, map[string]any{"ok": false, "error": "apiBase and apiKey are required"})
		return
	}

	// A full re-embed of many summaries + per-call pacing can take minutes,
	// so it runs detached in the shared async job registry.
	ok = asyncJobs.launch(r.Context(), memoryReindexTaskKey(id), 10*time.Minute, func(ctx context.Context) (map[string]any, error) {
		res, err := memoryindex.Reindex(ctx, db, emb, id, true, 200*time.Millisecond)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "processed": res.Processed, "failed": res.Failed}, nil
	})
	if !ok {
		jsonResponse(w, http.StatusConflict, map[string]any{"ok": false, "error": "reindex already running"})
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]any{"ok": true, "status": "started"})
}

// handleReindexAgentMemoryStatus reports the in-flight/last memory reindex
// state for one agent (idle/running/done/failed + processed/failed counts).
func (s *Server) handleReindexAgentMemoryStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "missing agent id", http.StatusBadRequest)
		return
	}
	writeAsyncStatus(w, memoryReindexTaskKey(id))
}
