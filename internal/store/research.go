package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Research is one knowledge-map exploration: a root question grown into a
// tree of researched nodes. Research is a standalone per-agent surface (not
// a session mode) — see specs/research-canvas/SPEC.md.
type Research struct {
	ID        string    `json:"id"`
	AgentID   string    `json:"agent_id"`
	Title     string    `json:"title"`
	Question  string    `json:"question"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// NodeCount is populated by ListResearches only (subquery count).
	NodeCount int `json:"node_count"`
}

// Status values for research_nodes.status.
const (
	ResearchNodeRunning = "running"
	ResearchNodeDone    = "done"
	ResearchNodeFailed  = "failed"
)

// ResearchNode is one Q&A vertex in the research tree. ParentID "" = root.
// OptionsJSON holds the model's follow-up question labels (the ```options
// protocol payload); SourcesJSON holds the source gate's annotated citation
// list (url/domain/tier/dedup) written after the turn completes.
type ResearchNode struct {
	ID          string    `json:"id"`
	ResearchID  string    `json:"research_id"`
	AgentID     string    `json:"agent_id"`
	ParentID    string    `json:"parent_id"`
	Question    string    `json:"question"`
	AnswerMD    string    `json:"answer_md"`
	Summary     string    `json:"summary"`
	OptionsJSON string    `json:"options_json"`
	SourcesJSON string    `json:"sources_json"`
	Status      string    `json:"status"`
	Error       string    `json:"error"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

const researchNodeCols = `id, research_id, agent_id, COALESCE(parent_id,''), question,
	answer_md, COALESCE(summary,''), COALESCE(options_json,''), COALESCE(sources_json,''), status, COALESCE(error,''),
	created_at, updated_at`

func scanResearchNode(scanner interface{ Scan(...any) error }) (*ResearchNode, error) {
	var n ResearchNode
	if err := scanner.Scan(&n.ID, &n.ResearchID, &n.AgentID, &n.ParentID, &n.Question,
		&n.AnswerMD, &n.Summary, &n.OptionsJSON, &n.SourcesJSON, &n.Status, &n.Error,
		&n.CreatedAt, &n.UpdatedAt); err != nil {
		return nil, err
	}
	return &n, nil
}

// CreateResearch inserts the research header row. The caller owns id minting.
func (d *DBStore) CreateResearch(ctx context.Context, r *Research) error {
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO researches (id, agent_id, title, question, created_at, updated_at)
			VALUES (`+d.ph(1)+`,`+d.ph(2)+`,`+d.ph(3)+`,`+d.ph(4)+`,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		r.ID, r.AgentID, r.Title, r.Question)
	return err
}

// ListResearches returns the agent's researches, newest first, each with its
// node count for the list page.
func (d *DBStore) ListResearches(ctx context.Context, agentID string) ([]*Research, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT r.id, r.agent_id, r.title, r.question, r.created_at, r.updated_at,
			(SELECT COUNT(*) FROM research_nodes n WHERE n.research_id = r.id)
			FROM researches r WHERE r.agent_id = `+d.ph(1)+` ORDER BY r.updated_at DESC`,
		agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Research
	for rows.Next() {
		var r Research
		if err := rows.Scan(&r.ID, &r.AgentID, &r.Title, &r.Question, &r.CreatedAt, &r.UpdatedAt, &r.NodeCount); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// GetResearch reads one research header. ErrNotFound when missing.
func (d *DBStore) GetResearch(ctx context.Context, agentID, researchID string) (*Research, error) {
	var r Research
	err := d.db.QueryRowContext(ctx,
		`SELECT id, agent_id, title, question, created_at, updated_at
			FROM researches WHERE agent_id = `+d.ph(1)+` AND id = `+d.ph(2),
		agentID, researchID).Scan(&r.ID, &r.AgentID, &r.Title, &r.Question, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// DeleteResearch removes the research and its nodes in one transaction.
func (d *DBStore) DeleteResearch(ctx context.Context, agentID, researchID string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM research_nodes WHERE research_id = `+d.ph(1)+` AND agent_id = `+d.ph(2),
		researchID, agentID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM researches WHERE id = `+d.ph(1)+` AND agent_id = `+d.ph(2),
		researchID, agentID); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateResearchNode inserts a node row (typically status=running; the turn
// fills answer fields later via FinishResearchNode).
func (d *DBStore) CreateResearchNode(ctx context.Context, n *ResearchNode) error {
	_, err := d.db.ExecContext(ctx,
		`INSERT INTO research_nodes (id, research_id, agent_id, parent_id, question, status, created_at, updated_at)
			VALUES (`+d.ph(1)+`,`+d.ph(2)+`,`+d.ph(3)+`,`+d.ph(4)+`,`+d.ph(5)+`,`+d.ph(6)+`,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		n.ID, n.ResearchID, n.AgentID, n.ParentID, n.Question, n.Status)
	return err
}

// GetResearchNode reads one node. ErrNotFound when missing.
func (d *DBStore) GetResearchNode(ctx context.Context, agentID, researchID, nodeID string) (*ResearchNode, error) {
	row := d.db.QueryRowContext(ctx,
		`SELECT `+researchNodeCols+` FROM research_nodes
			WHERE agent_id = `+d.ph(1)+` AND research_id = `+d.ph(2)+` AND id = `+d.ph(3),
		agentID, researchID, nodeID)
	n, err := scanResearchNode(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return n, nil
}

// ListResearchNodes returns every node of a research (any status) in
// creation order — the canvas builds the tree client-side from parent_id.
func (d *DBStore) ListResearchNodes(ctx context.Context, agentID, researchID string) ([]*ResearchNode, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT `+researchNodeCols+` FROM research_nodes
			WHERE agent_id = `+d.ph(1)+` AND research_id = `+d.ph(2)+` ORDER BY created_at`,
		agentID, researchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ResearchNode
	for rows.Next() {
		n, err := scanResearchNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// FinishResearchNode writes the turn's outcome: answer markdown, its
// model-generated summary, follow-up options JSON, annotated sources JSON,
// and terminal status (done/failed). Also bumps the parent research's
// updated_at so the list page reorders.
func (d *DBStore) FinishResearchNode(ctx context.Context, agentID, researchID, nodeID,
	status, answerMD, summary, optionsJSON, sourcesJSON, errText string) error {
	_, err := d.db.ExecContext(ctx,
		`UPDATE research_nodes SET status = `+d.ph(1)+`, answer_md = `+d.ph(2)+`,
			summary = `+d.ph(3)+`, options_json = `+d.ph(4)+`, sources_json = `+d.ph(5)+`, error = `+d.ph(6)+`,
			updated_at = CURRENT_TIMESTAMP
			WHERE agent_id = `+d.ph(7)+` AND research_id = `+d.ph(8)+` AND id = `+d.ph(9),
		status, answerMD, summary, optionsJSON, sourcesJSON, errText, agentID, researchID, nodeID)
	if err != nil {
		return err
	}
	_, err = d.db.ExecContext(ctx,
		`UPDATE researches SET updated_at = CURRENT_TIMESTAMP WHERE id = `+d.ph(1)+` AND agent_id = `+d.ph(2),
		researchID, agentID)
	return err
}

// SetResearchNodeSummary writes the model-generated summary while the turn
// is still running. The canvas polls the tree and shows the summary on the
// running card before the full answer lands (FinishResearchNode writes it
// again with the final answer).
func (d *DBStore) SetResearchNodeSummary(ctx context.Context, agentID, researchID, nodeID, summary string) error {
	_, err := d.db.ExecContext(ctx,
		`UPDATE research_nodes SET summary = `+d.ph(1)+`
			WHERE agent_id = `+d.ph(2)+` AND research_id = `+d.ph(3)+` AND id = `+d.ph(4),
		summary, agentID, researchID, nodeID)
	return err
}

// ResetResearchNode flips a failed node back to running and clears its
// outcome fields — the retry path then re-runs the turn in place.
func (d *DBStore) ResetResearchNode(ctx context.Context, agentID, researchID, nodeID string) error {
	_, err := d.db.ExecContext(ctx,
		`UPDATE research_nodes SET status = 'running', answer_md = '', summary = '', options_json = '',
			sources_json = '', error = '', updated_at = CURRENT_TIMESTAMP
			WHERE agent_id = `+d.ph(1)+` AND research_id = `+d.ph(2)+` AND id = `+d.ph(3),
		agentID, researchID, nodeID)
	return err
}
