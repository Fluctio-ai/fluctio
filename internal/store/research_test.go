package store

import (
	"context"
	"testing"
)

// TestResearchRoundTrip covers the research-canvas store path: header
// create/list/get, node create with parent linkage, finish write, cascade
// delete, and agent-wide purge via DeleteAgent.
func TestResearchRoundTrip(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	res := &Research{ID: "res_t1", AgentID: "agt_test", Title: "内存条涨价", Question: "为什么最近内存条涨价？"}
	if err := db.CreateResearch(ctx, res); err != nil {
		t.Fatalf("create research: %v", err)
	}

	root := &ResearchNode{ID: "rn_t1", ResearchID: res.ID, AgentID: res.AgentID, Question: res.Question, Status: ResearchNodeRunning}
	if err := db.CreateResearchNode(ctx, root); err != nil {
		t.Fatalf("create root node: %v", err)
	}
	if _, err := db.GetResearchNode(ctx, res.AgentID, res.ID, root.ID); err != nil {
		t.Fatalf("get root node: %v", err)
	}

	// finish the root, then spawn a child under it
	if err := db.SetResearchNodeSummary(ctx, res.AgentID, res.ID, root.ID, "早期摘要"); err != nil {
		t.Fatalf("set early summary: %v", err)
	}
	if err := db.FinishResearchNode(ctx, res.AgentID, res.ID, root.ID,
		ResearchNodeDone, "答案[1](https://example.com/a)", "摘要", `["追问一","追问二"]`, `[{"url":"https://example.com/a","domain":"example.com","tier":3,"independent":true}]`, ""); err != nil {
		t.Fatalf("finish root: %v", err)
	}
	child := &ResearchNode{ID: "rn_t2", ResearchID: res.ID, AgentID: res.AgentID, ParentID: root.ID, Question: "追问一", Status: ResearchNodeRunning}
	if err := db.CreateResearchNode(ctx, child); err != nil {
		t.Fatalf("create child: %v", err)
	}

	got, err := db.GetResearch(ctx, res.AgentID, res.ID)
	if err != nil {
		t.Fatalf("get research: %v", err)
	}
	if got.Title != res.Title {
		t.Fatalf("title mismatch: %q", got.Title)
	}

	nodes, err := db.ListResearchNodes(ctx, res.AgentID, res.ID)
	if err != nil {
		t.Fatalf("list nodes: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("want 2 nodes, got %d", len(nodes))
	}
	fin := nodes[0]
	if fin.Status != ResearchNodeDone || fin.OptionsJSON == "" || fin.SourcesJSON == "" || fin.Summary != "摘要" {
		t.Fatalf("root node not finished properly: %+v", fin)
	}

	list, err := db.ListResearches(ctx, res.AgentID)
	if err != nil {
		t.Fatalf("list researches: %v", err)
	}
	if len(list) != 1 || list[0].NodeCount != 2 {
		t.Fatalf("list: want 1 research with 2 nodes, got %+v", list)
	}

	// not found paths
	if _, err := db.GetResearch(ctx, "agt_other", res.ID); err != ErrNotFound {
		t.Fatalf("want ErrNotFound for other agent, got %v", err)
	}

	// delete cascades nodes
	if err := db.DeleteResearch(ctx, res.AgentID, res.ID); err != nil {
		t.Fatalf("delete research: %v", err)
	}
	if n, err := db.ListResearchNodes(ctx, res.AgentID, res.ID); err != nil || len(n) != 0 {
		t.Fatalf("nodes not cascaded: n=%d err=%v", len(n), err)
	}
}

// TestDeleteAgentPurgesResearch verifies the DeleteAgent cascade covers
// both research tables.
func TestDeleteAgentPurgesResearch(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	ctx := context.Background()

	res := &Research{ID: "res_t2", AgentID: "agt_gone", Title: "t", Question: "q"}
	if err := db.CreateResearch(ctx, res); err != nil {
		t.Fatalf("create research: %v", err)
	}
	node := &ResearchNode{ID: "rn_t3", ResearchID: res.ID, AgentID: res.AgentID, Question: "q", Status: ResearchNodeRunning}
	if err := db.CreateResearchNode(ctx, node); err != nil {
		t.Fatalf("create node: %v", err)
	}
	if err := db.DeleteAgent(ctx, res.AgentID); err != nil {
		t.Fatalf("delete agent: %v", err)
	}
	if list, err := db.ListResearches(ctx, res.AgentID); err != nil || len(list) != 0 {
		t.Fatalf("researches not purged: n=%d err=%v", len(list), err)
	}
	if nodes, err := db.ListResearchNodes(ctx, res.AgentID, res.ID); err != nil || len(nodes) != 0 {
		t.Fatalf("nodes not purged: n=%d err=%v", len(nodes), err)
	}
}
