package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

// writeSkillFile lays down <root>/skills/<name>/SKILL.md.
func writeSkillFile(t *testing.T, root, name, body string) {
	t.Helper()
	dir := filepath.Join(root, "skills", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newSkillsRefreshAgent builds a standalone agent (no object store) whose
// skills live under a temp agent home, isolated from the dev host's own
// ~/.fluctio tree.
func newSkillsRefreshAgent(t *testing.T, prov provider.Provider) (*Agent, string) {
	t.Helper()
	t.Setenv("FLUCTIO_HOME", t.TempDir())
	home := t.TempDir()
	a := NewAgent(config.ResolvedAgent{
		ID: "skills-refresh", Home: home, Workspace: home, Model: "test/model",
		MaxTokens: 1024, MaxToolIterations: 2,
	}, prov, nil, home)
	return a, home
}

// stubLoadSkill swaps the registry's load_skill for a sentinel: a skills
// rebuild re-registers the real tool, so the sentinel surviving proves the
// rebuild did NOT happen.
func (a *Agent) stubLoadSkill() {
	a.Registry().Register("load_skill", "sentinel", map[string]any{"type": "object"},
		func(context.Context, json.RawMessage) (string, error) { return "sentinel", nil })
}

func (a *Agent) loadSkillResult(t *testing.T, name string) (string, error) {
	t.Helper()
	fn := a.Registry().GetFunc("load_skill")
	if fn == nil {
		t.Fatal("load_skill not registered")
	}
	return fn(context.Background(), json.RawMessage(`{"name":"`+name+`"}`))
}

func TestSkillsFingerprintTracksDiskChanges(t *testing.T) {
	// writeSkillFile writes under <root>/skills/ — that subdir is the
	// layer dir the fingerprint hashes.
	root := t.TempDir()
	layer := filepath.Join(root, "skills")
	empty := skillsFingerprint([]string{layer})
	writeSkillFile(t, root, "a", "A")
	withA := skillsFingerprint([]string{layer})
	if empty == withA {
		t.Fatal("adding a skill must change the fingerprint")
	}
	if skillsFingerprint([]string{layer}) != withA {
		t.Fatal("fingerprint must be stable for an unchanged tree")
	}
	writeSkillFile(t, root, "a", "A edited")
	edited := skillsFingerprint([]string{layer})
	if edited == withA {
		t.Fatal("editing SKILL.md must change the fingerprint")
	}

	// A directory without SKILL.md is not a skill (the loader's rule).
	if err := os.MkdirAll(filepath.Join(layer, "not-a-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	if skillsFingerprint([]string{layer}) != edited {
		t.Fatal("fingerprint changed although only a non-skill dir was added")
	}

	// A missing dir is an empty layer, and never a zero fingerprint (the
	// "never refreshed" sentinel is the empty string).
	if skillsFingerprint([]string{filepath.Join(layer, "missing")}) == "" {
		t.Fatal("a missing dir must still produce a fingerprint")
	}

	// Layer precedence is part of the identity: the same skill name in two
	// layers hashes differently depending on which layer wins.
	x, y := t.TempDir(), t.TempDir()
	writeSkillFile(t, x, "s", "X")
	writeSkillFile(t, y, "s", "Y")
	if skillsFingerprint([]string{filepath.Join(x, "skills"), filepath.Join(y, "skills")}) ==
		skillsFingerprint([]string{filepath.Join(y, "skills"), filepath.Join(x, "skills")}) {
		t.Fatal("layer precedence must be part of the fingerprint")
	}
}

// TestRefreshSkillsLocalPicksUpDiskChanges: without an object store the
// per-turn refresh is a no-op until the on-disk skill set changes, then the
// system-prompt catalog and load_skill follow the disk on the next turn.
func TestRefreshSkillsLocalPicksUpDiskChanges(t *testing.T) {
	t.Setenv("FLUCTIO_HOME", t.TempDir())
	home := t.TempDir()
	writeSkillFile(t, home, "alpha", "---\nname: alpha\ndescription: desc-old-xyz\n---\nALPHA")
	a := NewAgent(config.ResolvedAgent{
		ID: "skills-refresh", Home: home, Workspace: home, Model: "test/model",
		MaxTokens: 1024, MaxToolIterations: 2,
	}, &scriptedProvider{}, nil, home)
	if !strings.Contains(a.ctxBuilder.skillsSummary, "desc-old-xyz") {
		t.Fatalf("boot catalog must list alpha:\n%s", a.ctxBuilder.skillsSummary)
	}
	a.stubLoadSkill()

	// Unchanged disk: the per-turn refresh must not rebuild.
	a.refreshSkillsFromStore("")
	if got, _ := a.loadSkillResult(t, "alpha"); got != "sentinel" {
		t.Fatalf("refresh rebuilt the skills although the disk did not change (load_skill = %q)", got)
	}

	// New skill dir → catalog and load_skill see it.
	writeSkillFile(t, home, "beta", "---\nname: beta\ndescription: desc-beta-xyz\n---\nBETA-BODY")
	a.refreshSkillsFromStore("")
	if !strings.Contains(a.ctxBuilder.skillsSummary, "desc-beta-xyz") {
		t.Fatalf("catalog must list the newly added beta:\n%s", a.ctxBuilder.skillsSummary)
	}
	if got, err := a.loadSkillResult(t, "beta"); err != nil || !strings.Contains(got, "BETA-BODY") {
		t.Fatalf("load_skill(beta) after refresh = %q err=%v", got, err)
	}

	// Edited frontmatter → the catalog line follows.
	writeSkillFile(t, home, "alpha", "---\nname: alpha\ndescription: desc-new-xyz\n---\nALPHA")
	a.refreshSkillsFromStore("")
	if summary := a.ctxBuilder.skillsSummary; !strings.Contains(summary, "desc-new-xyz") || strings.Contains(summary, "desc-old-xyz") {
		t.Fatalf("catalog must show alpha's edited description:\n%s", summary)
	}

	// Removed → gone from the catalog and no longer loadable.
	if err := os.RemoveAll(filepath.Join(home, "skills", "beta")); err != nil {
		t.Fatal(err)
	}
	a.refreshSkillsFromStore("")
	if strings.Contains(a.ctxBuilder.skillsSummary, "desc-beta-xyz") {
		t.Fatalf("removed skill must leave the catalog:\n%s", a.ctxBuilder.skillsSummary)
	}
	if _, err := a.loadSkillResult(t, "beta"); err == nil {
		t.Fatal("removed skill must no longer load")
	}
}

// TestReloadWorkspaceFilesKeepsFingerprintCurrent: an explicit reload bakes
// the current disk state into the catalog, so the next per-turn refresh must
// not rebuild the same thing a second time.
func TestReloadWorkspaceFilesKeepsFingerprintCurrent(t *testing.T) {
	a, home := newSkillsRefreshAgent(t, &scriptedProvider{})
	writeSkillFile(t, home, "beta", "---\nname: beta\ndescription: desc-beta-xyz\n---\nB")
	a.ReloadWorkspaceFiles()
	a.stubLoadSkill()
	a.refreshSkillsFromStore("")
	if got, _ := a.loadSkillResult(t, "beta"); got != "sentinel" {
		t.Fatalf("refresh rebuilt after an explicit reload had already read the same disk state (load_skill = %q)", got)
	}
}

// TestTurnSeesSkillsChangedAfterBoot wires the per-turn refresh end to end:
// a skill added while the agent was running reaches the system prompt of
// the very next turn without a restart or explicit reload.
func TestTurnSeesSkillsChangedAfterBoot(t *testing.T) {
	prov := &scriptedProvider{script: []provider.Response{{Content: "ok"}}}
	a, home := newSkillsRefreshAgent(t, prov)
	writeSkillFile(t, home, "beta", "---\nname: beta\ndescription: desc-beta-xyz\n---\nB")

	a.HandleMessage(context.Background(), bus.InboundMessage{Channel: "web", ChatID: "c1", Text: "hi"})

	if prov.calls() == 0 {
		t.Fatal("the turn never reached the model")
	}
	req := prov.request(0)
	if len(req) == 0 || req[0].Role != "system" || !strings.Contains(req[0].Content, "desc-beta-xyz") {
		t.Fatalf("the system prompt must list the skill added after boot; got %d messages", len(req))
	}
}
