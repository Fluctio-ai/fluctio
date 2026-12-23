package agent

// slash_skill.go wires /skill — the in-chat half of the skill write-approval
// gate. The agent stages edits into <agentHome>/skills-pending/ via
// skill_manage or the skills learner; this command lets the chatter review
// and activate them from any channel (web composer, IM) without opening a
// terminal, mirroring `fluctio skill approve|reject|diff`:
//
//	/skill                list staged edits
//	/skill approve <name> move pending → live (+ reload, + object-store mirror)
//	/skill reject <name>  drop a staged edit
//	/skill diff <name>    show the staged file next to the live one
//
// Admin-gated like /model: approving changes the agent's capabilities.

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/skills"
)

// slashSkill routes /skill subcommands. No args lists the pending queue;
// every subcommand needs a skill name, so a bare "/skill <unknown>" or a
// missing name falls through to the usage reminder.
func (a *Agent) slashSkill(msg bus.InboundMessage, args []string) slashResult {
	if len(args) == 0 {
		return a.slashSkillList(msg)
	}
	if len(args) < 2 {
		return slashResult{handled: true, reply: slashT(msg.Lang, "skill.usage")}
	}
	switch args[0] {
	case "approve", "reject":
		return a.slashSkillApply(msg, args[0], args[1])
	case "diff":
		return a.slashSkillDiff(msg, args[1])
	default:
		return slashResult{handled: true, reply: slashT(msg.Lang, "skill.usage")}
	}
}

func (a *Agent) slashSkillList(msg bus.InboundMessage) slashResult {
	entries, err := skills.ListPending(a.homePath)
	if err != nil {
		return slashResult{handled: true, reply: slashTf(msg.Lang, "skill.error", err)}
	}
	if len(entries) == 0 {
		return slashResult{handled: true, reply: slashT(msg.Lang, "skill.none")}
	}
	var rows strings.Builder
	for _, e := range entries {
		rows.WriteString(slashTf(msg.Lang, "skill.row", e.Name, truncateSlash(emptyDash(e.Meta.Description), 60), skillActionLabel(msg.Lang, e.Meta.Action)) + "\n")
	}
	return slashResult{handled: true, reply: slashTf(msg.Lang, "skill.list", len(entries), rows.String())}
}

// slashSkillApply handles approve / reject. Approve mirrors the skill to the
// object store (when one is wired) and hot-reloads the agent so the skill is
// live for the very next message — same primitives the CLI's approve uses.
func (a *Agent) slashSkillApply(msg bus.InboundMessage, op, name string) slashResult {
	if op == "approve" {
		if _, err := skills.ApprovePending(a.homePath, name); err != nil {
			return slashResult{handled: true, reply: slashTf(msg.Lang, "skill.error", err)}
		}
		a.mirrorApprovedSkill(name)
		a.ReloadWorkspaceFiles()
		return slashResult{handled: true, refreshSkillPending: true, reply: slashTf(msg.Lang, "skill.approved", name)}
	}
	if err := skills.RejectPending(a.homePath, name); err != nil {
		return slashResult{handled: true, reply: slashTf(msg.Lang, "skill.error", err)}
	}
	return slashResult{handled: true, refreshSkillPending: true, reply: slashTf(msg.Lang, "skill.rejected", name)}
}

// slashSkillDiff renders the staged file next to the live one so the chatter
// can review what they're approving.
func (a *Agent) slashSkillDiff(msg bus.InboundMessage, name string) slashResult {
	d, err := skills.ReadPendingDiff(a.homePath, name)
	if err != nil {
		return slashResult{handled: true, reply: slashTf(msg.Lang, "skill.error", err)}
	}
	var sb strings.Builder
	sb.WriteString(slashTf(msg.Lang, "skill.diff_header", name, skillActionLabel(msg.Lang, d.Action)))
	switch {
	case d.Pending != "":
		sb.WriteString("\n\n" + slashT(msg.Lang, "skill.diff_pending") + "\n\n" + d.Pending)
	case d.Action == skills.ActionDelete:
		sb.WriteString("\n\n" + slashT(msg.Lang, "skill.diff_delete_note"))
	case d.Action == skills.ActionRemoveFile:
		sb.WriteString("\n\n" + slashTf(msg.Lang, "skill.diff_removefile_note", d.File))
	}
	if d.Live != "" {
		sb.WriteString("\n\n---\n\n" + slashT(msg.Lang, "skill.diff_live") + "\n\n" + d.Live)
	}
	return slashResult{handled: true, reply: sb.String()}
}

// mirrorApprovedSkill pushes the just-approved skill to the object store so
// sibling pods hydrate it and this pod's next-turn reconcile doesn't prune it
// as a local-only dir. Delete-first so a delete / remove_file approval leaves
// nothing behind to be re-hydrated. Best-effort like every other OSS mirror
// site: a failure logs and the skill still works on this pod.
func (a *Agent) mirrorApprovedSkill(name string) {
	if a.workspaceStore == nil || a.agentID == "" {
		return
	}
	ctx := context.Background()
	liveRoot := filepath.Join(a.homePath, "skills")
	if err := skills.DeleteSkillUp(ctx, a.workspaceStore, a.agentID, name); err != nil {
		slog.Warn("approve: remote skill cleanup failed", "agent", a.agentID, "skill", name, "error", err)
	}
	if _, err := os.Stat(filepath.Join(liveRoot, name)); err == nil {
		if err := skills.SyncSkillUp(ctx, a.workspaceStore, a.agentID, name, liveRoot); err != nil {
			slog.Warn("approve: mirror skill to object store failed", "agent", a.agentID, "skill", name, "error", err)
		}
	}
}

// skillActionLabel renders the localized one-word action for a pending
// entry. "edit" shares patch's label (they're aliases — both stage a whole
// SKILL.md replacement).
func skillActionLabel(lang, action string) string {
	switch action {
	case skills.ActionCreate:
		return slashT(lang, "skill.action.create")
	case skills.ActionPatch, skills.ActionEdit:
		return slashT(lang, "skill.action.patch")
	case skills.ActionDelete:
		return slashT(lang, "skill.action.delete")
	case skills.ActionWriteFile:
		return slashT(lang, "skill.action.write_file")
	case skills.ActionRemoveFile:
		return slashT(lang, "skill.action.remove_file")
	default:
		return action
	}
}

// buildSkillPendingOptions renders the pending-skill prompt options for the
// skill_pending chat event: one Approve / Reject / Review triple per staged
// skill, each option a /skill command the web front-end sends on tap (same
// shape auth_prompt uses; primary marks the default-action button). IM users
// see the command syntax in the agent's relayed reply instead.
func buildSkillPendingOptions(names []string) []map[string]any {
	var out []map[string]any
	for _, name := range names {
		out = append(out,
			map[string]any{"cmd": "/skill approve " + name, "label_zh": "通过 " + name, "label_en": "Approve", "primary": true},
			map[string]any{"cmd": "/skill reject " + name, "label_zh": "拒绝 " + name, "label_en": "Reject"},
			map[string]any{"cmd": "/skill diff " + name, "label_zh": "查看 " + name, "label_en": "Review"},
		)
	}
	return out
}
