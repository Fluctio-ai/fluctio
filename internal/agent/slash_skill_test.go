package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/agent/tools"
	"github.com/fluctio-ai/fluctio/internal/skills"
)

// newSkillTestAgent wires an Agent far enough for the /skill handlers.
// FLUCTIO_HOME is pointed at a temp dir so ReloadWorkspaceFiles's loader
// never scans the dev host's real skills tree, and homePath/homeDir point
// at another temp dir so skills/ and skills-pending/ are self-contained.
func newSkillTestAgent(t *testing.T) *Agent {
	t.Helper()
	t.Setenv("FLUCTIO_HOME", t.TempDir())
	home := t.TempDir()
	return &Agent{
		name:        "skill-test",
		ownerUserID: "user-1",
		homePath:    home,
		homeDir:     home,
		registry:    tools.NewRegistry(home, home),
	}
}

func stageCreate(t *testing.T, home, name, body string) {
	t.Helper()
	if err := skills.WritePending(home, name, []byte(body), skills.PendingMeta{Source: "test", Action: skills.ActionCreate}); err != nil {
		t.Fatalf("WritePending %s: %v", name, err)
	}
}

func TestSlashSkillListEmpty(t *testing.T) {
	a := newSkillTestAgent(t)
	res := a.slashSkill(webMsg(), nil)
	if !res.handled || !strings.Contains(res.reply, "没有待审批") {
		t.Fatalf("slashSkill(nil) = %+v, want the empty notice", res)
	}
}

func TestSlashSkillList(t *testing.T) {
	a := newSkillTestAgent(t)
	stageCreate(t, a.homePath, "demo", "---\nname: demo\ndescription: does things\n---\nbody")
	res := a.slashSkill(webMsg(), nil)
	if !res.handled || !strings.Contains(res.reply, "demo") {
		t.Fatalf("slashSkill = %+v, want demo listed", res)
	}
}

// TestSlashSkillApproveActivatesAndReloads covers the full approve path:
// pending → live, staged entry gone, and the running agent able to
// load_skill the skill immediately (ReloadWorkspaceFiles re-registered it).
func TestSlashSkillApproveActivatesAndReloads(t *testing.T) {
	a := newSkillTestAgent(t)
	body := "---\nname: demo\ndescription: does things\n---\nUNIQUE-BODY"
	stageCreate(t, a.homePath, "demo", body)

	res := a.slashSkill(webMsg(), []string{"approve", "demo"})
	if !res.handled || !strings.Contains(res.reply, "demo") {
		t.Fatalf("slashSkill approve = %+v", res)
	}
	live, err := os.ReadFile(filepath.Join(a.homePath, "skills", "demo", "SKILL.md"))
	if err != nil || !strings.Contains(string(live), "UNIQUE-BODY") {
		t.Fatalf("live SKILL.md after approve: %q err=%v", live, err)
	}
	entries, err := skills.ListPending(a.homePath)
	if err != nil || len(entries) != 0 {
		t.Fatalf("ListPending after approve = %v (err=%v), want empty", entries, err)
	}
	fn := a.registry.GetFunc("load_skill")
	if fn == nil {
		t.Fatal("load_skill not registered after approve reload")
	}
	raw, _ := json.Marshal(map[string]string{"name": "demo"})
	got, err := fn(context.Background(), raw)
	if err != nil || !strings.Contains(got, "UNIQUE-BODY") {
		t.Fatalf("load_skill(demo) after approve = %q err=%v", got, err)
	}
}

func TestSlashSkillRejectDropsStagedEdit(t *testing.T) {
	a := newSkillTestAgent(t)
	stageCreate(t, a.homePath, "demo", "body")
	res := a.slashSkill(webMsg(), []string{"reject", "demo"})
	if !res.handled || !strings.Contains(res.reply, "demo") {
		t.Fatalf("slashSkill reject = %+v", res)
	}
	entries, err := skills.ListPending(a.homePath)
	if err != nil || len(entries) != 0 {
		t.Fatalf("ListPending after reject = %v err=%v", entries, err)
	}
	if _, err := os.Stat(filepath.Join(a.homePath, "skills", "demo")); !os.IsNotExist(err) {
		t.Fatalf("reject must not touch live skills, err=%v", err)
	}
}

func TestSlashSkillDiffShowsBothVersions(t *testing.T) {
	a := newSkillTestAgent(t)
	if err := os.MkdirAll(filepath.Join(a.homePath, "skills", "demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.homePath, "skills", "demo", "SKILL.md"), []byte("OLD"), 0o644); err != nil {
		t.Fatal(err)
	}
	stageCreate(t, a.homePath, "demo", "NEW")
	res := a.slashSkill(webMsg(), []string{"diff", "demo"})
	if !res.handled || !strings.Contains(res.reply, "OLD") || !strings.Contains(res.reply, "NEW") {
		t.Fatalf("slashSkill diff = %+v", res)
	}
}

func TestSlashSkillErrors(t *testing.T) {
	a := newSkillTestAgent(t)
	res := a.slashSkill(webMsg(), []string{"approve", "ghost"})
	if !res.handled || !strings.Contains(res.reply, "ghost") {
		t.Fatalf("approve ghost = %+v", res)
	}
	res = a.slashSkill(webMsg(), []string{"diff", "../escape"})
	if !res.handled || !strings.Contains(res.reply, "../escape") {
		t.Fatalf("diff traversal = %+v", res)
	}
	res = a.slashSkill(webMsg(), []string{"frobnicate"})
	if !res.handled || !strings.Contains(res.reply, "/skill") {
		t.Fatalf("unknown subcommand = %+v, want usage", res)
	}
}

// TestEmitSkillPendingNotice covers the skill_pending event: post-turn it
// only fires while something is staged; the announceEmpty form reports an
// empty queue so clients drop the prompt /skill just resolved.
func TestEmitSkillPendingNotice(t *testing.T) {
	a := newSkillTestAgent(t)
	events := make(chan ChatEvent, 4)
	ctx := ContextWithChatEvents(context.Background(), events)

	a.emitSkillPendingNotice(ctx, false)
	if len(events) != 0 {
		t.Fatal("an idle queue must not announce post-turn")
	}

	stageCreate(t, a.homePath, "demo", "body")
	stageCreate(t, a.homePath, "other", "body")
	a.emitSkillPendingNotice(ctx, false)
	evt := <-events
	if evt.Type != "skill_pending" || evt.Data["count"] != 2 {
		t.Fatalf("event = %+v, want skill_pending with count 2", evt)
	}
	opts, _ := evt.Data["options"].([]map[string]any)
	wantCmds := []string{
		"/skill approve demo", "/skill reject demo", "/skill diff demo",
		"/skill approve other", "/skill reject other", "/skill diff other",
	}
	if len(opts) != len(wantCmds) {
		t.Fatalf("options = %+v, want %d entries", opts, len(wantCmds))
	}
	for i, cmd := range wantCmds {
		if opts[i]["cmd"] != cmd {
			t.Fatalf("options[%d].cmd = %v, want %q", i, opts[i]["cmd"], cmd)
		}
	}
	// Approve entries are the default-action button; the rest are not.
	if opts[0]["primary"] != true || opts[1]["primary"] == true || opts[2]["primary"] == true {
		t.Fatalf("primary flag wrong: %+v", opts[:3])
	}

	for _, name := range []string{"demo", "other"} {
		if err := skills.RejectPending(a.homePath, name); err != nil {
			t.Fatalf("RejectPending %s: %v", name, err)
		}
	}
	a.emitSkillPendingNotice(ctx, true)
	evt = <-events
	if evt.Type != "skill_pending" || evt.Data["count"] != 0 {
		t.Fatalf("event = %+v, want skill_pending with count 0", evt)
	}
}

// TestSlashSkillResolveRefreshesPrompt: approve / reject results ask the
// caller to re-announce the queue so the chat prompt doesn't linger.
func TestSlashSkillResolveRefreshesPrompt(t *testing.T) {
	a := newSkillTestAgent(t)
	stageCreate(t, a.homePath, "demo", "body")
	stageCreate(t, a.homePath, "other", "body")

	if res := a.slashSkill(webMsg(), []string{"approve", "demo"}); !res.refreshSkillPending {
		t.Fatal("approve must flag refreshSkillPending")
	}
	if res := a.slashSkill(webMsg(), []string{"reject", "other"}); !res.refreshSkillPending {
		t.Fatal("reject must flag refreshSkillPending")
	}
	// Read-only subcommands and failed mutations must not.
	if res := a.slashSkill(webMsg(), []string{"approve", "ghost"}); res.refreshSkillPending {
		t.Fatal("a failed approve must not flag refreshSkillPending")
	}
	if res := a.slashSkill(webMsg(), nil); res.refreshSkillPending {
		t.Fatal("list must not flag refreshSkillPending")
	}
}
