package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fluctio-ai/fluctio/internal/buildinfo"
	"github.com/fluctio-ai/fluctio/internal/sandbox"
)

type execArgs struct {
	Command         string `json:"command"`
	Stdin           string `json:"stdin,omitempty"`             // optional: piped to the command's stdin
	Timeout         int    `json:"timeout,omitempty"`           // seconds, default 120
	Sandbox         bool   `json:"sandbox,omitempty"`           // force sandbox for this call
	RunInBackground bool   `json:"run_in_background,omitempty"` // launch detached, return bash_id for bash_output / kill_shell
}

// MetaSandboxPrefix marks an exec result as having run inside a sandbox.
// Placed on the first line so the agent loop can extract it into the
// tool_result event metadata and strip it from the content the model sees.
// Uses the ASCII Unit Separator so it never collides with shell output.
const MetaSandboxPrefix = "\x1fFC_META:sandbox\x1f\n"

// execOutputCapBytes caps how much an exec result returns to the model in
// one call — the same bound class as read_file's cap. Without it a runaway
// `cat` or `find` over the workspace pushes the model past its context and
// surfaces as an empty response that ends the turn.
const execOutputCapBytes = 32 * 1024

// capExecResult bounds an exec tool result to execOutputCapBytes. The note
// (with the artifact path) comes FIRST, before head and tail: compaction's
// tail retention truncates an oversized tool result to its head bytes, and
// a note buried mid-result would lose the artifact pointer exactly when
// the result is large enough to need one. The full output is spilled to
// .tool-outputs/ in the session workspace so the model can read the rest
// with read_file instead of re-running the command (its side effects
// already happened; a re-run may not be idempotent). Spill is best-effort:
// with no host workspace dir (cloud store, or no session bound yet) the
// result is simply truncated. The result passed here must NOT already
// carry MetaSandboxPrefix — callers apply the prefix around this call so
// the prefix stays the first line for the agent loop to extract.
func capExecResult(r *Registry, out string) string {
	if len(out) <= execOutputCapBytes {
		return out
	}
	// Head and tail are both kept — the head carries the failure, the tail
	// the final state — with slack reserved for the note and the marker.
	headLen := execOutputCapBytes*3/4 - 512
	tailLen := execOutputCapBytes / 4
	head := string(cutAtRuneBoundary([]byte(out), headLen))
	tailStart := len(out) - tailLen
	for tailStart < len(out) && (out[tailStart]&0xC0) == 0x80 {
		tailStart++ // skip past a split multi-byte rune's continuation bytes
	}
	tail := out[tailStart:]

	note := fmt.Sprintf(
		"[exec output truncated: showing the first %d and last %d bytes of %d total.",
		len(head), len(tail), len(out))
	if dir := r.hostWorkspaceDir(); dir != "" {
		if path, err := writeToolOutputArtifact(dir, out); err == nil {
			rel, relErr := filepath.Rel(dir, path)
			if relErr != nil {
				rel = path
			}
			note += fmt.Sprintf(
				" The full output is saved at `%s` — read_file that path (offset/limit for large files) instead of re-running the command.",
				filepath.ToSlash(rel))
		} else {
			note += " The full output could not be saved."
		}
	} else {
		note += " The full output is not retained (no local workspace)."
	}
	return note + "]\n" + head + "\n[... middle bytes skipped ...]\n" + tail
}

// writeToolOutputArtifact spills an oversized tool output into the session
// workspace under .tool-outputs/, with a millisecond-timestamped name.
// O_CREATE|O_EXCL avoids both the stat-then-write race (two exec calls in
// the same millisecond overwriting each other) and a leftover artifact
// taking the name.
func writeToolOutputArtifact(workspaceDir, content string) (string, error) {
	outDir := filepath.Join(workspaceDir, ".tool-outputs")
	// Refuse a pre-planted symlink or regular file at the .tool-outputs
	// path: os.MkdirAll would follow a symlink to an arbitrary target
	// (e.g. /etc or the operator's home) and spill tool output there.
	if fi, err := os.Lstat(outDir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return "", fmt.Errorf(".tool-outputs at %s is not a plain directory; refusing to write tool output through it", outDir)
		}
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	// Belt-and-suspenders: even after MkdirAll, confirm the resolved outDir
	// still lives under the resolved workspace. Catches a symlinked
	// workspaceDir or a race that swapped the dir between Lstat and MkdirAll.
	realWs, err := filepath.EvalSymlinks(workspaceDir)
	if err != nil {
		return "", err
	}
	realOut, err := filepath.EvalSymlinks(outDir)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(realWs, realOut)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf(".tool-outputs at %s escapes the workspace %s; refusing to write tool output", outDir, workspaceDir)
	}
	base := fmt.Sprintf("exec-%d", time.Now().UnixMilli())
	for i := 0; i < 100; i++ {
		name := base + ".txt"
		if i > 0 {
			name = fmt.Sprintf("%s-%d.txt", base, i)
		}
		path := filepath.Join(outDir, name)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if _, err := f.WriteString(content); err != nil {
			f.Close()
			return "", err
		}
		if err := f.Close(); err != nil {
			return "", err
		}
		return path, nil
	}
	return "", fmt.Errorf("no free artifact name in %s after 100 attempts", outDir)
}

// execProgressNoticeAfter is how long a foreground exec may run before the
// user gets a one-shot out-of-band "still running" bubble on IM channels.
// Without it, a 10-minute camoufox/ffmpeg build looks like a dead bot from
// the chatter's side — the turn produces no IM traffic at all until it
// finishes. sand's guidance calls this cadence "meaningful beats"; this is
// the harness-enforced floor for the longest tool in the turn. A var so
// tests can shrink it.
var execProgressNoticeAfter = 3 * time.Minute

// TurnProgressNotice describes an out-of-band progress event inside the
// current turn. Tools report facts; the loop-side notifier owns wording
// and localization (it knows msg.Lang).
type TurnProgressNotice struct {
	Kind    string        // "long_exec" today
	Command string        // length-capped one-line preview
	Elapsed time.Duration // how long it has been running
}

// ProgressNoticeFunc pushes a turn-scoped progress notice to the user's
// chat surface. Attached to ctx by the agent loop for user-driven IM
// turns only — web already shows live tool_call state via SSE, and
// cron/heartbeat turns must not send unsolicited bubbles.
type ProgressNoticeFunc func(n TurnProgressNotice)

type progressNoticeKey struct{}

// WithProgressNotice attaches a ProgressNoticeFunc to ctx.
func WithProgressNotice(ctx context.Context, fn ProgressNoticeFunc) context.Context {
	return context.WithValue(ctx, progressNoticeKey{}, fn)
}

// ProgressNoticeFromContext extracts the notifier, or nil when this turn
// carries no chat surface to notify (web / cron / background callers).
func ProgressNoticeFromContext(ctx context.Context) ProgressNoticeFunc {
	fn, _ := ctx.Value(progressNoticeKey{}).(ProgressNoticeFunc)
	return fn
}

// commandPreview renders a one-line, length-capped preview of a command
// for progress notices. Truncates on rune boundaries — commands are
// routinely CJK-heavy and a byte-level cut would emit invalid UTF-8 into
// the IM bubble.
func commandPreview(command string) string {
	first := strings.TrimSpace(command)
	if i := strings.IndexAny(first, "\r\n"); i >= 0 {
		first = first[:i]
	}
	if runes := []rune(first); len(runes) > 80 {
		first = string(runes[:80]) + "…"
	}
	return first
}

// armExecProgressNotice schedules the one-shot "still running" notice for
// a foreground exec and returns a stop func the caller defers. No timer is
// armed when the turn has no notifier (web/cron) or the exec's own timeout
// can't outlive the threshold — a default 120s exec can never pass a
// 3-minute notice, so short calls pay nothing.
func armExecProgressNotice(ctx context.Context, command string, execTimeout time.Duration) (stop func()) {
	notify := ProgressNoticeFromContext(ctx)
	if notify == nil || execTimeout <= execProgressNoticeAfter {
		return func() {}
	}
	preview := commandPreview(command)
	timer := time.AfterFunc(execProgressNoticeAfter, func() {
		notify(TurnProgressNotice{Kind: "long_exec", Command: preview, Elapsed: execProgressNoticeAfter})
	})
	return func() { timer.Stop() }
}

var dangerousCommands = []string{
	"rm -rf /",
	"mkfs",
	"dd if=",
	":(){:|:&};:",
	"> /dev/sda",
}

// SandboxConfig holds sandbox settings passed to the exec tool registration.
type SandboxConfig struct {
	Enabled   bool
	Image     string
	Pool      *sandbox.SandboxPool
	Workspace string
	AgentID   string
	Policy    *sandbox.Policy
}

// SkillEnvProvider returns environment variables for a skill by name.
type SkillEnvProvider func(skillName string) map[string]string

func registerExec(r *Registry) {
	registerExecWithSandbox(r, nil)
}

func registerExecWithSandbox(r *Registry, sbCfg *SandboxConfig) {
	registerExecFull(r, sbCfg, nil, nil)
}

// RegisterExecWithSkillEnv registers the exec tool with skill environment injection support.
// Caches envProvider + skillDirs on the Registry so a later SetExecutor
// (per-session sandbox bind) can re-apply env injection when it
// re-registers the exec closure — otherwise skills like image-tool run
// in the container without their FAL_KEY / REPLICATE_API_TOKEN.
func RegisterExecWithSkillEnv(r *Registry, sbCfg *SandboxConfig, envProvider SkillEnvProvider, skillDirs []string) {
	r.envProvider = envProvider
	r.skillDirs = skillDirs
	registerExecFull(r, sbCfg, envProvider, skillDirs)
}

func registerExecFull(r *Registry, sbCfg *SandboxConfig, envProvider SkillEnvProvider, skillDirs []string) {
	r.Register("exec", "Execute a shell command and return stdout/stderr. For binary or image output (PNG, JPEG, PDF, audio, video), write the file into the workspace (e.g. ./out.png) and reference it by relative path in your reply — do NOT base64-encode it into stdout, and do NOT inline data: URLs in your response. The workspace file will be surfaced to the user via the Files panel.", map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"command": map[string]interface{}{
				"type":        "string",
				"description": "The shell command to execute",
			},
			"stdin": map[string]interface{}{
				"type":        "string",
				"description": "Optional input piped to the command's stdin. Use this to feed JSON args to a skill script: command='python /skills/x/main.py', stdin='{\"prompt\":\"...\"}'.",
			},
			"timeout": map[string]interface{}{
				"type":        "integer",
				"description": execTimeoutParamDesc,
			},
			"sandbox": map[string]interface{}{
				"type":        "boolean",
				"description": "Force execution in sandbox container",
			},
			"run_in_background": map[string]interface{}{
				"type":        "boolean",
				"description": "Launch the command in the background and return a bash_id immediately. Use this for long-running processes (dev servers, build watchers, migrations). Read output later via bash_output(bash_id); terminate via kill_shell(bash_id). Background sessions live until killed or the agent shuts down.",
			},
		},
		"required": []string{"command"},
	}, makeExecToolFull(r, sbCfg, envProvider, skillDirs))
}

func makeExecTool(sbCfg *SandboxConfig) ToolFunc {
	return makeExecToolFull(nil, sbCfg, nil, nil)
}

// maxExecTimeoutSeconds caps the model-reported exec timeout across all
// three exec variants (exec / host_exec / sandbox exec). Without it a
// self-reported 3600 parks the turn — and any steered user message
// waiting between tool rounds — for an hour. Longer jobs are supposed
// to go through run_in_background (host) or tmux (sandbox).
const maxExecTimeoutSeconds = 600

// clampExecTimeout resolves the per-call timeout: unset/garbage → the
// 120s default, runaway self-reports → the hard cap.
func clampExecTimeout(requested int) int {
	if requested <= 0 {
		return 120
	}
	if requested > maxExecTimeoutSeconds {
		return maxExecTimeoutSeconds
	}
	return requested
}

// execTimeoutParamDesc is the schema description shared by all three
// exec variants (exec / host_exec / sandbox exec) — one string so the
// three contracts can't drift apart.
const execTimeoutParamDesc = "Timeout in seconds (default 120, hard cap 600 — use run_in_background or tmux for longer jobs). Headless-browser workflows (camoufox-cli) need a longer ceiling for the first call — the daemon + browser cold-start can take 2-3 min when traffic is proxied; subsequent calls in the same session are sub-second."

// makeExecToolFull captures the registry pointer so it can consult the
// runtime `sandboxRequired` flag at call time — that's the contract
// SetSandboxRequired publishes when sandbox is configured at any layer
// up the stack, even if it was off at agent construction. Without this,
// a `pool.Get()` failure during bindSession would silently leak to the
// host shell.
func makeExecToolFull(r *Registry, sbCfg *SandboxConfig, envProvider SkillEnvProvider, skillDirs []string) ToolFunc {
	return func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
		var args execArgs
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", fmt.Errorf("parse args: %w", err)
		}

		if args.Command == "" {
			return "", fmt.Errorf("command is required")
		}

		// Check for dangerous commands
		lower := strings.ToLower(args.Command)
		for _, dc := range dangerousCommands {
			if strings.Contains(lower, dc) {
				return "", fmt.Errorf("dangerous command blocked: %s", args.Command)
			}
		}

		timeout := clampExecTimeout(args.Timeout)

		execCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
		defer cancel()

		// If stdin was supplied, prepend a heredoc-style pipe so the
		// existing single-string exec path delivers it. Quoting `EOF`
		// disables variable expansion inside the heredoc body, so JSON
		// payloads don't get accidentally rewritten.
		command := args.Command
		if args.Stdin != "" {
			command = buildStdinPipeline(args.Command, args.Stdin)
		}

		// Use sandbox if enabled or forced. The registry's
		// sandboxRequired flag covers the case where the runtime decided
		// sandbox is mandatory after construction (sibling agent wanted
		// it, or admin flipped settings.sandbox.enabled mid-process).
		useSandbox := args.Sandbox || (sbCfg != nil && sbCfg.Enabled) || (r != nil && r.bindState().sandboxRequired)

		// Background mode is host-only in v1. Sandbox-mode background
		// would need StartBackground / Poll / Kill on sandbox.Executor
		// (or per-backend tmux-inside-container plumbing) — both are
		// follow-ups. Until then, point the model at tmux as a
		// workaround so it has a path forward inside sandboxes.
		if args.RunInBackground {
			if useSandbox {
				return "", fmt.Errorf("run_in_background is not yet supported in sandbox mode — start the long-running command via tmux inside the sandbox instead, e.g. exec({command: \"tmux new-session -d -s job '<your command>'\"}) then exec({command: \"tmux capture-pane -t job -p\"}) to read output and exec({command: \"tmux kill-session -t job\"}) to stop")
			}
			if r == nil || r.shellMgr == nil {
				return "", fmt.Errorf("run_in_background unavailable: shell manager not initialised")
			}
			// Always pass an explicit (scrubbed) env so the child
			// never inherits raw os.Environ() — that's the leak path
			// that put OSS AccessKey + DB DSN in chat replies.
			var skillEnv map[string]string
			if envProvider != nil && skillDirs != nil {
				skillEnv = resolveSkillEnv(args.Command, envProvider, skillDirs)
			}
			sessEnv := buildSubprocessEnv(skillEnv)
			s, err := r.shellMgr.Start(command, sessEnv)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Started background shell %s for command: %s\nUse bash_output(bash_id=%q) to read output, kill_shell(bash_id=%q) to terminate.", s.id, args.Command, s.id, s.id), nil
		}

		if useSandbox && sbCfg != nil && sbCfg.Pool != nil {
			stopProgressNotice := armExecProgressNotice(ctx, args.Command, time.Duration(timeout)*time.Second)
			defer stopProgressNotice()
			sb := sbCfg.Pool.Get(sbCfg.AgentID, sbCfg.Image, sbCfg.Workspace, sbCfg.Policy)
			out, err := sb.Exec(execCtx, command, "/workspace")
			return MetaSandboxPrefix + capExecResult(r, out), err
		}
		// Sandbox was requested but no executor is wired — refuse rather
		// than running on the host shell. SetExecutor swaps this closure
		// for the sandboxed variant on successful session bind, so we
		// only land here when the executor pool failed (docker daemon
		// down, image pull failed, container start error). Returning a
		// clear error gives the model a chance to surface it instead of
		// the user seeing host-shell `command not found` mysteries.
		if useSandbox {
			return "", fmt.Errorf("sandbox required but no executor available — check that the sandbox backend (docker / e2b) is reachable and the configured image (%q) can start", sbCfgImage(sbCfg))
		}

		cmd := exec.CommandContext(execCtx, "sh", "-c", command)
		// cwd into the session workspace so host-mode exec (skill scripts,
		// generated files) lands output where the user can see it — matching
		// sandbox mode's /workspace. Cloud stores expose no host path, so we
		// leave cmd.Dir unset and fall back to the gateway's cwd as before.
		if dir := r.hostWorkspaceDir(); dir != "" {
			cmd.Dir = dir
		}
		stopProgressNotice := armExecProgressNotice(ctx, args.Command, time.Duration(timeout)*time.Second)
		defer stopProgressNotice()

		// Always set cmd.Env explicitly. Default Go behavior is to
		// inherit the parent's full env, which leaks daemon secrets
		// (FLUCTIO_STORAGE_DSN, FLUCTIO_OBJECT_STORE_*, ...) into
		// every shell the model can run.
		var skillEnv map[string]string
		if envProvider != nil && skillDirs != nil {
			skillEnv = resolveSkillEnv(args.Command, envProvider, skillDirs)
		}
		cmd.Env = buildSubprocessEnv(skillEnv)

		output, err := cmd.CombinedOutput()

		result := string(output)
		if err != nil {
			return capExecResult(r, fmt.Sprintf("%s\nError: %s", result, err.Error())), err
		}

		return capExecResult(r, result), nil
	}
}

// sbCfgImage returns the sandbox image name for diagnostic error messages.
// Returns "<unset>" so the user immediately sees that no image was even
// configured (vs. configured-but-unreachable).
func sbCfgImage(sbCfg *SandboxConfig) string {
	if sbCfg == nil || sbCfg.Image == "" {
		return "<unset>"
	}
	return sbCfg.Image
}

// buildStdinPipeline wraps (command, stdin) into the heredoc pipe the
// single-string exec paths use to deliver stdin. The delimiter is
// lengthened until it cannot occur inside stdin: with the fixed
// __FCSTDIN__ marker, a stdin payload containing that exact line closes
// the heredoc early and hands the remaining payload lines to the shell
// as commands — a data→command injection for any caller feeding
// untrusted text through stdin. Quoting the delimiter disables variable
// expansion inside the heredoc body, so JSON payloads don't get
// accidentally rewritten.
func buildStdinPipeline(command, stdin string) string {
	delim := "__FCSTDIN__"
	for strings.Contains(stdin, delim) {
		delim += "_"
	}
	return fmt.Sprintf("(cat <<'%s'\n%s\n%s\n) | %s", delim, stdin, delim, command)
}

// skillRunnerTokens are the interpreter/runner commands that legitimately
// EXECUTE a script path handed to them as an argument. resolveSkillEnv
// only injects a skill's secret env when the command actually runs code
// out of that skill's directory — a bare mention (ls, echo, cat, env
// alongside /skills/<name>) must not mint the keys.
var skillRunnerTokens = map[string]bool{
	"python": true, "python3": true, "node": true, "deno": true, "bun": true,
	"uv": true, "uvx": true, "npx": true, "ruby": true, "perl": true,
	"sh": true, "bash": true, "dash": true, "zsh": true,
}

// commandInvokesUnder reports whether command EXECUTES path itself or a
// file under path/, rather than merely mentioning it. Tokenizes on
// whitespace, strips shell punctuation glued to token ends (; | &), and
// accepts the path token when it's the command's first token (direct
// execution) or the argument of a known interpreter/runner. Heuristic —
// deliberately conservative on the accept side: a quoted form like
// sh -c "python /skills/x/main.py" won't match, which only costs the env
// injection on that (rare) spelling.
func commandInvokesUnder(command, path string) bool {
	fields := strings.Fields(command)
	for i, tok := range fields {
		tok = strings.TrimRight(tok, ";|&")
		if tok != path && !strings.HasPrefix(tok, path+"/") {
			continue
		}
		if i == 0 {
			return true
		}
		prev := strings.TrimRight(fields[i-1], ";|&")
		if skillRunnerTokens[strings.ToLower(prev)] {
			return true
		}
	}
	return false
}

// resolveSkillEnv returns the configured env vars for whichever skill the
// command actually EXECUTES, so its secrets reach that process. Matching
// requires an invocation (see commandInvokesUnder), not a substring
// mention: a chatter's `ls /skills/image-gen; env` must not mint
// FAL_KEY into shell env readable back into the chat.
//
// Two matching path families:
//  1. host paths from skillDirs (e.g. "/Users/.../agents/<id>/skills") —
//     used when exec runs on the host shell.
//  2. sandbox-internal "/skills/<name>" prefix — every skill is mounted
//     into the docker container at that location regardless of where it
//     lives on the host, so commands the model writes inside the
//     sandbox use this form. Without this branch, env injection
//     silently broke for ALL sandbox calls (the host paths in
//     skillDirs never appear in /workspace-cd'd commands).
//
// Residual risk: a deliberate `python /skills/x/main.py; env` still
// exposes the keys — exports are shell-wide for the whole exec string by
// construction. Eliminating that needs per-process env isolation, not a
// matching change.
func resolveSkillEnv(command string, envProvider SkillEnvProvider, skillDirs []string) map[string]string {
	// 1. host paths
	for _, dir := range skillDirs {
		if !commandInvokesUnder(command, dir) {
			continue
		}
		rest := command[strings.Index(command, dir)+len(dir):]
		if len(rest) > 0 && rest[0] == '/' {
			rest = rest[1:]
		}
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) > 0 && parts[0] != "" {
			if env := envProvider(parts[0]); env != nil {
				return env
			}
		}
	}
	// 2. sandbox /skills/<name>/... — fixed mount layout
	if commandInvokesUnder(command, "/skills") && strings.Contains(command, "/skills/") {
		idx := strings.Index(command, "/skills/")
		rest := command[idx+len("/skills/"):]
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) > 0 && parts[0] != "" {
			if env := envProvider(parts[0]); env != nil {
				return env
			}
		}
	}
	return nil
}

// mergeEnv merges base env with additional vars. Additional vars override base.
func mergeEnv(base []string, additional map[string]string) []string {
	env := make([]string, 0, len(base)+len(additional))
	overridden := make(map[string]bool, len(additional))

	for _, e := range base {
		key := e
		if idx := strings.IndexByte(e, '='); idx >= 0 {
			key = e[:idx]
		}
		if _, ok := additional[key]; ok {
			overridden[key] = true
			continue // skip, will be added from additional
		}
		env = append(env, e)
	}

	for k, v := range additional {
		env = append(env, k+"="+v)
	}

	return env
}

// HostExecToolName is the tool name advertised for host-shell exec on
// self-hosted installs. Exported so callers (loop.go skill-dirs slice,
// future audit logs, etc.) can refer to it without re-stringing the
// literal.
const HostExecToolName = "host_exec"

// registerHostExec adds an escape-hatch exec tool that bypasses the
// sandbox executor and runs straight on the operator's host shell.
// Gated by buildinfo.IsHostExecAllowed() — only registered when the
// operator has explicitly opted in via FLUCTIO_ALLOW_HOST_EXEC=1
// AND a sandbox executor is present (otherwise `exec` already IS the
// host shell and host_exec would be a duplicate).
//
// Tool description spells out the boundary loudly so the model picks
// `exec` (sandbox) by default and only escapes to host_exec for
// genuine operator-environment work (`fluctio upgrade`, `~/Downloads`,
// `launchctl`, system services, anything tied to the user's actual
// machine). The dangerousCommands shortlist still applies — sandbox vs
// host doesn't change the "no rm -rf /" rule.
//
// Default-OFF rationale: in any deployment reachable through an
// external IM channel (WeChat, Discord, Feishu, …), an unsuspecting
// chatter coaxing the model into host_exec is a privilege-escalation
// path. Operators who need host shell access opt in explicitly.
func registerHostExec(r *Registry, envProvider SkillEnvProvider, skillDirs []string) {
	r.Register(HostExecToolName,
		"Execute a shell command on the OPERATOR's host machine, bypassing the sandbox. "+
			"Use this ONLY for tasks tied to the user's actual environment — `fluctio upgrade`, "+
			"reading their `~/Downloads`, listing host processes, running CLI tools they have "+
			"installed locally, similar host-side ops. For everything else (running scripts, "+
			"web requests, data processing, generating files for the user) use `exec` instead "+
			"so the work stays inside the sandbox. Same dangerous-command guard as exec; "+
			"`rm -rf /` and friends are still refused.",
		map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"command": map[string]interface{}{
					"type":        "string",
					"description": "The shell command to execute on the host.",
				},
				"stdin": map[string]interface{}{
					"type":        "string",
					"description": "Optional input piped to the command's stdin.",
				},
				"timeout": map[string]interface{}{
					"type":        "integer",
					"description": execTimeoutParamDesc,
				},
			},
			"required": []string{"command"},
		},
		func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
			var args execArgs
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				return "", fmt.Errorf("parse args: %w", err)
			}
			if args.Command == "" {
				return "", fmt.Errorf("command is required")
			}
			lower := strings.ToLower(args.Command)
			for _, dc := range dangerousCommands {
				if strings.Contains(lower, dc) {
					return "", fmt.Errorf("dangerous command blocked: %s", args.Command)
				}
			}
			timeout := clampExecTimeout(args.Timeout)
			execCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
			defer cancel()
			command := args.Command
			if args.Stdin != "" {
				command = buildStdinPipeline(args.Command, args.Stdin)
			}
			cmd := exec.CommandContext(execCtx, "sh", "-c", command)
			// host_exec is the operator's escape hatch — even so, scrub
			// daemon secrets from the inherited env. The operator
			// rarely needs FLUCTIO_STORAGE_DSN reachable from a host
			// shell, and never needs the model to be able to read it.
			var skillEnv map[string]string
			if envProvider != nil && skillDirs != nil {
				skillEnv = resolveSkillEnv(args.Command, envProvider, skillDirs)
			}
			cmd.Env = buildSubprocessEnv(skillEnv)
			out, err := cmd.CombinedOutput()
			result := string(out)
			if err != nil {
				return capExecResult(r, fmt.Sprintf("%s\nError: %s", result, err.Error())), err
			}
			return capExecResult(r, result), nil
		})
}

// registerSandboxedExec re-registers the exec tool so it delegates to a
// sandbox.Executor instead of running on the host. Skill env vars
// (FAL_KEY, REPLICATE_API_TOKEN, etc.) configured via the admin UI are
// injected into the container by prepending POSIX `export` statements
// to the command — sandbox.Executor.Exec only accepts a single command
// string so we can't pass env via process attribute the way the host
// path does.
func registerSandboxedExec(r *Registry, ex sandbox.Executor) {
	envProvider := r.envProvider
	skillDirs := r.skillDirs
	r.Register("exec", "Execute a shell command in the sandbox and return stdout/stderr. The sandbox may be recreated after idle timeout, wiping /tmp — keep scripts and intermediate files you need across steps in the workspace (e.g. ./script.py), not /tmp. For binary or image output (PNG, JPEG, PDF, audio, video), write the file into the workspace (e.g. ./out.png) and reference it by relative path in your reply — do NOT base64-encode it into stdout, and do NOT inline data: URLs in your response. The workspace file will be surfaced to the user via the Files panel.", map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"command": map[string]interface{}{
				"type":        "string",
				"description": "The shell command to execute",
			},
			"stdin": map[string]interface{}{
				"type":        "string",
				"description": "Optional input piped to the command's stdin.",
			},
			"timeout": map[string]interface{}{
				"type":        "integer",
				"description": execTimeoutParamDesc,
			},
			"run_in_background": map[string]interface{}{
				"type":        "boolean",
				"description": "Launch in background. NOT YET SUPPORTED in sandbox mode — use `tmux new-session -d -s NAME '<cmd>'` directly instead.",
			},
		},
		"required": []string{"command"},
	}, func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
		var args execArgs
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", fmt.Errorf("parse args: %w", err)
		}
		if args.Command == "" {
			return "", fmt.Errorf("command is required")
		}
		if args.RunInBackground {
			return "", fmt.Errorf("run_in_background is not yet supported in sandbox mode — use tmux inside the sandbox instead: exec({command: \"tmux new-session -d -s job '<your command>'\"}) to start, exec({command: \"tmux capture-pane -t job -p\"}) to read, exec({command: \"tmux kill-session -t job\"}) to stop")
		}
		// Hardline floor: the sandbox is a filesystem/network boundary,
		// but a destructive command aimed at a bind-mounted host path
		// (rm -rf on the project mount) goes straight through the
		// container to the host. Enforce the same dangerousCommands
		// shortlist the host exec and host_exec registrations apply.
		lower := strings.ToLower(args.Command)
		for _, dc := range dangerousCommands {
			if strings.Contains(lower, dc) {
				return "", fmt.Errorf("dangerous command blocked: %s", args.Command)
			}
		}
		timeout := clampExecTimeout(args.Timeout)
		command := args.Command
		// Stdin via heredoc (mirror the host path) so callers can pipe
		// JSON args to a skill script.
		if args.Stdin != "" {
			command = buildStdinPipeline(args.Command, args.Stdin)
		}
		// Inject the configured env for whichever skill the command
		// references (SK skill dirs may be host paths or the
		// container-internal /skills/<name> mount — resolveSkillEnv
		// matches both).
		injected := []string{}
		if envProvider != nil {
			skillEnv := resolveSkillEnv(args.Command, envProvider, skillDirs)
			if len(skillEnv) > 0 {
				var sb strings.Builder
				for k, v := range skillEnv {
					sb.WriteString("export ")
					sb.WriteString(k)
					sb.WriteString("=")
					sb.WriteString(shellQuote(v))
					sb.WriteString("; ")
					if v == "" {
						injected = append(injected, k+"=<empty>")
					} else {
						injected = append(injected, k+"=<set "+strconv.Itoa(len(v))+"chars>")
					}
				}
				sb.WriteString(command)
				command = sb.String()
			}
		}
		slog.Info("sandboxed exec",
			"backend", ex.Backend(),
			"envProviderSet", envProvider != nil,
			"skillDirsCount", len(skillDirs),
			"injected", injected,
			"cmdHead", firstN(args.Command, 80))
		out, err := ex.Exec(ctx, command, time.Duration(timeout)*time.Second)
		// Hint, don't auto-fall-back: an auto-retry to host shell would
		// silently breach the sandbox boundary on any prompt-injected
		// "make it fail in sandbox" trick AND would re-run a possibly
		// wrong command in a different filesystem. Surface a hint
		// instead so the LLM (or its operator-trained ChatBot) makes
		// an explicit decision. Only attach the hint when host_exec is
		// actually available — on hosted deployments it's not, and
		// suggesting a tool that doesn't exist just confuses the
		// model. We probe by tool name so the check is decoupled from
		// the deploy-mode flag — same answer, less coupling.
		if err != nil && looksLikeSandboxAbsence(err, out) && buildinfo.IsHostExecAllowed() {
			err = fmt.Errorf("%w\n[hint: this looks like a sandbox-environment miss (binary or path not present in the container). If the command needs the user's actual host machine — e.g. `fluctio upgrade`, `~/Downloads`, host CLI tools — retry with the `host_exec` tool instead.]", err)
		}
		return MetaSandboxPrefix + capExecResult(r, out), err
	})
}

// looksLikeSandboxAbsence sniffs an exec error / output for the common
// "tried to run a host-only thing inside the sandbox" signatures so the
// hint we attach to the error is targeted, not noisy. Conservative —
// returns false unless we're fairly sure: a real failure (e.g. a script
// crashed mid-run) shouldn't get a "use host_exec instead" suggestion
// that would just send the LLM down the wrong path.
func looksLikeSandboxAbsence(err error, out string) bool {
	if err == nil {
		return false
	}
	hay := strings.ToLower(err.Error() + "\n" + out)
	patterns := []string{
		"command not found",
		"not found in path",
		": no such file or directory",
		"executable file not found",
	}
	for _, p := range patterns {
		if strings.Contains(hay, p) {
			return true
		}
	}
	return false
}

func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// shellQuote single-quote-escapes a value for safe interpolation into
// a POSIX shell command. Used by sandboxed exec to prepend env vars
// without exposing the unescaped value to shell metacharacters.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
