package setup

// Research canvas handlers (specs/research-canvas/SPEC.md) — the list,
// tree, and node-spawn endpoints for the per-agent research module.
// Node turns run async: handlers insert a running row and spawn a
// goroutine; the canvas page polls GET research while any node is
// still running.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fluctio-ai/fluctio/internal/agent"
	"github.com/fluctio-ai/fluctio/internal/store"
)

// researchTitleMaxRunes caps the auto title derived from the root question.
const researchTitleMaxRunes = 60

// researchTurnTimeout bounds one node turn — same wall-time budget as a
// subagent run (search + fetch iterations included).
const researchTurnTimeout = 15 * time.Minute

// researchStoppedMessage is the error text stored on a node whose turn was
// cancelled via the stop endpoint (context.Canceled from the turn ctx).
const researchStoppedMessage = "已手动停止"

// runningTurns tracks in-flight research node turns so the stop endpoint
// can cancel the underlying context — the goroutine then finishes the row
// as failed with researchStoppedMessage.
var runningTurns = struct {
	mu sync.Mutex
	m  map[string]context.CancelFunc
}{m: make(map[string]context.CancelFunc)}

// generateResearchID mints research/node ids in the platform's
// `<prefix>_<hex20>` shape (see generateProjectID).
func generateResearchID(prefix string) string {
	var buf [10]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return prefix + "_rngerror"
	}
	return prefix + "_" + hex.EncodeToString(buf[:])
}

// handleResearchList — GET /api/agents/{agentID}/research
func (s *Server) handleResearchList(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentID")
	if s.resolveAgent(r, agentID) == nil {
		jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "agent not found"})
		return
	}
	list, err := s.dataStore.ListResearches(r.Context(), agentID)
	if err != nil {
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if list == nil {
		list = []*store.Research{}
	}
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true, "researches": list})
}

// handleResearchCreate — POST /api/agents/{agentID}/research
// Body {"question": "..."} → creates the research + its root node (status
// running) and spawns the turn.
func (s *Server) handleResearchCreate(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentID")
	ag := s.resolveAgent(r, agentID)
	if ag == nil {
		jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "agent not found"})
		return
	}
	question, err := decodeResearchQuestion(r)
	if err != nil {
		jsonResponse(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	res := &store.Research{
		ID:       generateResearchID("res"),
		AgentID:  agentID,
		Title:    truncateResearchTitle(question),
		Question: question,
	}
	if err := s.dataStore.CreateResearch(r.Context(), res); err != nil {
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	nodeID, err := s.insertResearchNode(r.Context(), agentID, res.ID, "", question)
	if err != nil {
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.spawnResearchNodeTurn(ag, agentID, res.ID, nodeID, nil, question)
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true, "research": res, "nodeId": nodeID})
}

// handleResearchGet — GET /api/agents/{agentID}/research/{rid}
// Returns the research header plus every node; the canvas builds the tree
// client-side from parent_id.
func (s *Server) handleResearchGet(w http.ResponseWriter, r *http.Request) {
	agentID, rid, ok := s.resolveResearch(r)
	if !ok {
		jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "research not found"})
		return
	}
	res, err := s.dataStore.GetResearch(r.Context(), agentID, rid)
	if err != nil {
		jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "research not found"})
		return
	}
	nodes, err := s.dataStore.ListResearchNodes(r.Context(), agentID, rid)
	if err != nil {
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if nodes == nil {
		nodes = []*store.ResearchNode{}
	}
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true, "research": res, "nodes": nodes})
}

// handleResearchDelete — DELETE /api/agents/{agentID}/research/{rid}
func (s *Server) handleResearchDelete(w http.ResponseWriter, r *http.Request) {
	agentID, rid, ok := s.resolveResearch(r)
	if !ok {
		jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "research not found"})
		return
	}
	if err := s.dataStore.DeleteResearch(r.Context(), agentID, rid); err != nil {
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true})
}

// handleResearchNodeCreate — POST /api/agents/{agentID}/research/{rid}/nodes
// Body {"parentId": "...", "question": "..."}; parentId omitted → an
// additional root. The parent must be a done node of the same research.
func (s *Server) handleResearchNodeCreate(w http.ResponseWriter, r *http.Request) {
	agentID, rid, ok := s.resolveResearch(r)
	if !ok {
		jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "research not found"})
		return
	}
	ag := s.resolveAgent(r, agentID)
	var body struct {
		ParentID string `json:"parentId"`
		Question string `json:"question"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		jsonResponse(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "bad input JSON: " + err.Error()})
		return
	}
	question := strings.TrimSpace(body.Question)
	if question == "" {
		jsonResponse(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "question is required"})
		return
	}

	var ancestors []agent.ResearchAncestor
	if body.ParentID != "" {
		parent, err := s.dataStore.GetResearchNode(r.Context(), agentID, rid, body.ParentID)
		if err != nil {
			jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "parent node not found"})
			return
		}
		if parent.Status != store.ResearchNodeDone {
			jsonResponse(w, http.StatusConflict, map[string]any{"ok": false, "error": "parent node is not answered yet"})
			return
		}
		ancestors, err = s.researchAncestorChain(r.Context(), agentID, rid, parent)
		if err != nil {
			jsonResponse(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}

	nodeID, err := s.insertResearchNode(r.Context(), agentID, rid, body.ParentID, question)
	if err != nil {
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.spawnResearchNodeTurn(ag, agentID, rid, nodeID, ancestors, question)
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true, "nodeId": nodeID})
}

// handleResearchNodeStop — POST /api/agents/{agentID}/research/{rid}/nodes/{nodeID}/stop
// Cancels an in-flight node turn; the row flips to failed ("已手动停止")
// via the turn goroutine's finish path. 409 when the node isn't running.
func (s *Server) handleResearchNodeStop(w http.ResponseWriter, r *http.Request) {
	agentID, rid, ok := s.resolveResearch(r)
	if !ok {
		jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "research not found"})
		return
	}
	nodeID := r.PathValue("nodeID")
	if _, err := s.dataStore.GetResearchNode(r.Context(), agentID, rid, nodeID); err != nil {
		jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "node not found"})
		return
	}
	runningTurns.mu.Lock()
	cancel, ok := runningTurns.m[nodeID]
	runningTurns.mu.Unlock()
	if !ok {
		jsonResponse(w, http.StatusConflict, map[string]any{"ok": false, "error": "node is not running"})
		return
	}
	cancel()
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true})
}

// handleResearchNodeRetry — POST /api/agents/{agentID}/research/{rid}/nodes/{nodeID}/retry
// Re-runs a failed node in place: resets the row to running and re-spawns
// the turn with a freshly loaded ancestor chain.
func (s *Server) handleResearchNodeRetry(w http.ResponseWriter, r *http.Request) {
	agentID, rid, ok := s.resolveResearch(r)
	if !ok {
		jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "research not found"})
		return
	}
	ag := s.resolveAgent(r, agentID)
	nodeID := r.PathValue("nodeID")
	node, err := s.dataStore.GetResearchNode(r.Context(), agentID, rid, nodeID)
	if err != nil {
		jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "node not found"})
		return
	}
	if node.Status != store.ResearchNodeFailed {
		jsonResponse(w, http.StatusConflict, map[string]any{"ok": false, "error": "only failed nodes can be retried"})
		return
	}
	ancestors, err := s.researchAncestorChain(r.Context(), agentID, rid, node)
	if err != nil {
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if err := s.dataStore.ResetResearchNode(r.Context(), agentID, rid, nodeID); err != nil {
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.spawnResearchNodeTurn(ag, agentID, rid, nodeID, ancestors, node.Question)
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true})
}

// researchAncestorChain walks from the parent node up to the root and
// returns the premises root-first; conclusions are truncated downstream by
// buildResearchTask.
func (s *Server) researchAncestorChain(ctx context.Context, agentID, rid string, parent *store.ResearchNode) ([]agent.ResearchAncestor, error) {
	nodes, err := s.dataStore.ListResearchNodes(ctx, agentID, rid)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*store.ResearchNode, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	var chain []*store.ResearchNode
	for n := parent; n != nil; {
		chain = append(chain, n)
		if n.ParentID == "" {
			break
		}
		n = byID[n.ParentID]
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	out := make([]agent.ResearchAncestor, 0, len(chain))
	for _, n := range chain {
		out = append(out, agent.ResearchAncestor{
			Question:   n.Question,
			Conclusion: n.AnswerMD,
		})
	}
	return out, nil
}

// insertResearchNode writes a running row and returns its id.
func (s *Server) insertResearchNode(ctx context.Context, agentID, researchID, parentID, question string) (string, error) {
	n := &store.ResearchNode{
		ID:         generateResearchID("rn"),
		ResearchID: researchID,
		AgentID:    agentID,
		ParentID:   parentID,
		Question:   question,
		Status:     store.ResearchNodeRunning,
	}
	if err := s.dataStore.CreateResearchNode(ctx, n); err != nil {
		return "", err
	}
	return n.ID, nil
}

// spawnResearchNodeTurn runs the node turn off the request path and writes
// the outcome. Finish calls use a fresh context: the turn's context can
// expire (its timeout is exactly the interesting failure case) and the row
// must still be updated.
func (s *Server) spawnResearchNodeTurn(ag AgentHandle, agentID, researchID, nodeID string, ancestors []agent.ResearchAncestor, question string) {
	go func() {
		if ag == nil {
			// resolveAgent already failed — mark the row failed so the
			// canvas doesn't poll a forever-running node.
			_ = s.dataStore.FinishResearchNode(context.Background(), agentID, researchID, nodeID,
				store.ResearchNodeFailed, "", "", "", "", "agent not found")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), researchTurnTimeout)
		runningTurns.mu.Lock()
		runningTurns.m[nodeID] = cancel
		runningTurns.mu.Unlock()
		defer func() {
			cancel()
			runningTurns.mu.Lock()
			delete(runningTurns.m, nodeID)
			runningTurns.mu.Unlock()
		}()
		// The summary block streams in before the rest of the answer; write
		// it as soon as it closes so the polling canvas can show it while
		// the node is still running. Only the changed value hits the DB.
		lastSummary := ""
		onSummary := func(summary string) {
			if summary == "" || summary == lastSummary {
				return
			}
			lastSummary = summary
			if err := s.dataStore.SetResearchNodeSummary(context.Background(), agentID, researchID, nodeID, summary); err != nil {
				slog.Warn("research node summary write failed", "agent", agentID, "node", nodeID, "err", err)
			}
		}
		res, err := ag.RunResearchNodeTurn(ctx, ancestors, question, onSummary)
		finishCtx := context.Background()
		if err != nil {
			errText := err.Error()
			if errors.Is(err, context.Canceled) {
				errText = researchStoppedMessage
			}
			slog.Warn("research node turn failed", "agent", agentID, "node", nodeID, "err", err)
			_ = s.dataStore.FinishResearchNode(finishCtx, agentID, researchID, nodeID,
				store.ResearchNodeFailed, "", "", "", "", errText)
			return
		}
		// nil slices marshal as the literal "null" — normalize so the
		// stored JSON is always an array (the canvas parses these).
		if res.Options == nil {
			res.Options = []string{}
		}
		if res.Sources == nil {
			res.Sources = []agent.ResearchSource{}
		}
		optsJSON, _ := json.Marshal(res.Options)
		srcJSON, _ := json.Marshal(res.Sources)
		// The final text normally carries the summary block, but a model
		// that drafted it in an earlier tool-calling iteration can leave
		// the final split empty — keep the one already shown to the user
		// instead of clobbering it with "".
		summary := res.Summary
		if summary == "" {
			summary = lastSummary
		}
		if err := s.dataStore.FinishResearchNode(finishCtx, agentID, researchID, nodeID,
			store.ResearchNodeDone, res.AnswerMD, summary, string(optsJSON), string(srcJSON), ""); err != nil {
			slog.Warn("research node finish write failed", "agent", agentID, "node", nodeID, "err", err)
		}
	}()
}

// resolveResearch validates agent access + that the research belongs to it.
func (s *Server) resolveResearch(r *http.Request) (agentID, rid string, ok bool) {
	agentID = r.PathValue("agentID")
	rid = r.PathValue("rid")
	if s.resolveAgent(r, agentID) == nil {
		return "", "", false
	}
	if _, err := s.dataStore.GetResearch(r.Context(), agentID, rid); err != nil {
		return "", "", false
	}
	return agentID, rid, true
}

// researchComposeTimeout bounds one compose turn (LLM organize + KB tool
// writes) in the background — heavier than the insights 180s budget:
// the turn may save a note and re-read it.
const researchComposeTimeout = 10 * time.Minute

// handleResearchCompose — POST /api/agents/{agentID}/research/{rid}/compose
// Body {"nodeIds": [...], "instruction": "..."}: organizes the selected
// done nodes along their question threads into one document and lets the
// model write it into the KB via its note/flash/todo tools. Runs in the
// background (202) and the client polls GET .../compose/status — a compose
// turn takes minutes, and holding the POST open let gateway/mobile timeouts
// cancel the turn mid-write.
func (s *Server) handleResearchCompose(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentID")
	rid := r.PathValue("rid")
	// Single fetch each: resolveResearch would discard the research row the
	// turn needs (res.Question) and the handler would re-resolve the agent.
	ag := s.resolveAgent(r, agentID)
	res, err := s.dataStore.GetResearch(r.Context(), agentID, rid)
	if ag == nil || err != nil {
		jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "research not found"})
		return
	}
	var body struct {
		NodeIDs     []string `json:"nodeIds"`
		Instruction string   `json:"instruction"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		jsonResponse(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "bad input JSON: " + err.Error()})
		return
	}
	selected := make(map[string]bool, len(body.NodeIDs))
	for _, id := range body.NodeIDs {
		if id != "" {
			selected[id] = true
		}
	}
	if len(selected) == 0 {
		jsonResponse(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "select at least one node"})
		return
	}
	all, err := s.dataStore.ListResearchNodes(r.Context(), agentID, rid)
	if err != nil {
		jsonResponse(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// DFS the tree root-first so the compose material arrives in
	// question-thread order; every selected node must be answered. Two
	// passes: the node list order is unspecified, so a parent can trail
	// its children.
	byID := make(map[string]*store.ResearchNode, len(all))
	for _, n := range all {
		byID[n.ID] = n
	}
	children := make(map[string][]*store.ResearchNode)
	var roots []*store.ResearchNode
	for _, n := range all {
		if n.ParentID == "" || byID[n.ParentID] == nil {
			roots = append(roots, n)
		} else {
			children[n.ParentID] = append(children[n.ParentID], n)
		}
	}
	var picked []agent.ResearchComposeNode
	pending := 0
	var walk func(n *store.ResearchNode, path []string)
	walk = func(n *store.ResearchNode, path []string) {
		p := make([]string, len(path), len(path)+1)
		copy(p, path)
		p = append(p, n.Question)
		if selected[n.ID] {
			if n.Status != store.ResearchNodeDone {
				pending++
			} else {
				picked = append(picked, agent.ResearchComposeNode{
					Question:     n.Question,
					QuestionPath: p,
					AnswerMD:     n.AnswerMD,
				})
			}
		}
		for _, c := range children[n.ID] {
			walk(c, p)
		}
	}
	for _, root := range roots {
		walk(root, nil)
	}
	if pending > 0 {
		jsonResponse(w, http.StatusConflict, map[string]any{"ok": false, "error": fmt.Sprintf("%d selected nodes are not answered yet", pending)})
		return
	}
	if len(picked) == 0 {
		jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "no matching done nodes"})
		return
	}
	ok := asyncJobs.launch(r.Context(), composeTaskKey(agentID, rid), researchComposeTimeout, func(ctx context.Context) (map[string]any, error) {
		summary, err := ag.RunResearchComposeTurn(ctx, res.Question, picked, body.Instruction)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "summary": summary, "composed": len(picked)}, nil
	})
	if !ok {
		jsonResponse(w, http.StatusConflict, map[string]any{"ok": false, "status": "already_running", "error": "compose already running"})
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]any{"ok": true, "status": "started"})
}

// handleResearchComposeStatus reports the in-flight/last compose state for a
// research so the client can poll while the background turn runs.
func (s *Server) handleResearchComposeStatus(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentID")
	rid := r.PathValue("rid")
	if s.resolveAgent(r, agentID) == nil {
		jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "research not found"})
		return
	}
	key := composeTaskKey(agentID, rid)
	v := asyncJobs.snapshot(key)
	if v.Status == "idle" {
		// A key only exists after a POST that already resolved the research,
		// so only an idle/unknown one pays for the DB existence check.
		if _, err := s.dataStore.GetResearch(r.Context(), agentID, rid); err != nil {
			jsonResponse(w, http.StatusNotFound, map[string]any{"ok": false, "error": "research not found"})
			return
		}
	}
	writeJSON(w, http.StatusOK, v)
}

// decodeResearchQuestion reads {"question": "..."} bodies.
func decodeResearchQuestion(r *http.Request) (string, error) {
	var body struct {
		Question string `json:"question"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		if errors.Is(err, io.EOF) {
			return "", errors.New("question is required")
		}
		return "", errors.New("bad input JSON: " + err.Error())
	}
	q := strings.TrimSpace(body.Question)
	if q == "" {
		return "", errors.New("question is required")
	}
	return q, nil
}

// truncateResearchTitle derives the list-page title from the root question.
func truncateResearchTitle(q string) string {
	r := []rune(strings.TrimSpace(q))
	if len(r) > researchTitleMaxRunes {
		return string(r[:researchTitleMaxRunes]) + "…"
	}
	return string(r)
}
