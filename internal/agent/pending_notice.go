package agent

import (
	"context"
	"log/slog"

	"github.com/fluctio-ai/fluctio/internal/skills"
)

// pendingSkillNames returns the sorted names of skills currently staged in
// the PENDING approval dir under agentHome (i.e. written by skill_manage or
// the skills learner but not yet activated via `/skill approve` — or the
// CLI equivalent).
//
// Returns an empty (non-nil) slice when there are no pending skills —
// including when the dir does not exist yet (a fresh agent). This makes the
// result safe to length-check without a separate existence probe.
//
// Used by runPostTurn to surface a "N skills pending approval" notice to
// the chatter right after a turn finishes, without forcing them to poll the
// CLI. The names slice rides on a ChatEvent payload so the frontend can
// render the count and surface quick approve/reject actions.
func pendingSkillNames(agentHome string) ([]string, error) {
	entries, err := skills.ListPending(agentHome)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name)
	}
	return names, nil
}

// emitSkillPendingNotice emits the skill_pending chat event: the staged
// skill names plus one Approve / Reject / Review option triple each, so the
// web front-end renders a tappable approval prompt (same shape as
// auth_prompt — every option is a /skill command). runPostTurn passes
// announceEmpty=false so an idle queue stays silent; /skill approve|reject
// passes true so clients drop (or shrink) the prompt it just resolved.
func (a *Agent) emitSkillPendingNotice(ctx context.Context, announceEmpty bool) {
	names, err := pendingSkillNames(a.homePath)
	if err != nil {
		slog.Warn("skill_pending notice: list failed", "agent", a.name, "error", err)
		return
	}
	if len(names) == 0 && !announceEmpty {
		return
	}
	emitEvent(ctx, ChatEvent{
		Type: "skill_pending",
		Data: map[string]any{
			"count":   len(names),
			"names":   names,
			"options": buildSkillPendingOptions(names),
		},
	})
}
