package agent

import (
	"strings"
	"testing"
)

// TestClassifyToolErrorEnvMissingShapes pins the per-shape env_missing hints.
// All three shapes share one category (callers and the failure-streak logic
// key on it), but the fix differs and the hint has to name the right one.
// The sandbox-scratch case is the 2026-12-05 production failure: a script
// wrote /tmp/check.png inside the sandbox and the host-side vision tool was
// asked to read that path.
func TestClassifyToolErrorEnvMissingShapes(t *testing.T) {
	cases := []struct {
		name        string
		in          string
		wantCat     string
		wantSubs    []string
		notWantSubs []string
	}{
		{
			name:        "python module absent: install, no path talk",
			in:          "Error: exit status 1\nTraceback (most recent call last):\nModuleNotFoundError: No module named 'pyipp'",
			wantCat:     "env_missing",
			wantSubs:    []string{"pip install"},
			notWantSubs: []string{"/workspace"},
		},
		{
			name:        "dash command-not-found (print-chain binary absent)",
			in:          "sh: 1: cupsfilter: not found\nError: exit status 127",
			wantCat:     "env_missing",
			wantSubs:    []string{"替代命令"},
			notWantSubs: []string{"/workspace"},
		},
		{
			name:        "sandbox scratch file read by a host-side tool",
			in:          "vision: stat image \"/tmp/check.png\": stat /tmp/check.png: no such file or directory",
			wantCat:     "env_missing",
			wantSubs:    []string{"沙盒临时目录", "/workspace", "vision"},
			notWantSubs: []string{"pip install"},
		},
		{
			name:        "ordinary path: check the path first",
			in:          "open /workspace/notes/x.md: no such file or directory",
			wantCat:     "env_missing",
			wantSubs:    []string{"核对路径"},
			notWantSubs: []string{"沙盒临时目录"},
		},
		{
			name:     "both shapes in one traceback: both hints, command first",
			in:       "Traceback (most recent call last):\nFileNotFoundError: [Errno 2] No such file or directory: '/tmp/t_g.pwg'\nsh: 1: gs: not found",
			wantCat:  "env_missing",
			wantSubs: []string{"替代命令", "另外：", "沙盒临时目录"},
		},
		{
			name:        "Windows stat message is a missing file",
			in:          "vision: stat image \"D:\\data\\x.png\": CreateFile D:\\data\\x.png: The system cannot find the file specified.",
			wantCat:     "env_missing",
			wantSubs:    []string{"核对路径"},
			notWantSubs: []string{"沙盒临时目录"},
		},
		{
			name:        "/tmpfoo is not the scratch dir",
			in:          "open /tmpfoo/x.png: no such file or directory",
			wantCat:     "env_missing",
			wantSubs:    []string{"核对路径"},
			notWantSubs: []string{"沙盒临时目录"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cat, hint := classifyToolError(c.in)
			if cat != c.wantCat {
				t.Fatalf("category = %q, want %q", cat, c.wantCat)
			}
			for _, sub := range c.wantSubs {
				if !strings.Contains(hint, sub) {
					t.Errorf("hint missing %q; got:\n%s", sub, hint)
				}
			}
			for _, sub := range c.notWantSubs {
				if strings.Contains(hint, sub) {
					t.Errorf("hint must not contain %q (wrong fix for this shape); got:\n%s", sub, hint)
				}
			}
		})
	}
}

// TestClassifyToolErrorNotFoundStaysExternal guards the shell-anchored
// missing-command pattern: "Not Found" in an HTTP status line is an upstream
// response, not an absent binary, and must keep the external category.
func TestClassifyToolErrorNotFoundStaysExternal(t *testing.T) {
	for _, in := range []string{
		"HTTP 404: Not Found",
		"web_fetch: HTTP 404 not found",
		"Error: key \"fluctio\": not found",
	} {
		cat, _ := classifyToolError(in)
		if cat == "env_missing" {
			t.Errorf("classifyToolError(%q) = env_missing; an HTTP/key \"not found\" is not a missing command", in)
		}
	}
	if cat, _ := classifyToolError("HTTP 404: Not Found"); cat != "external" {
		t.Errorf("404 status line category = %q, want external", cat)
	}
}

// TestEnvMissingHintNeverEmpty pins the contract classifyToolError relies on:
// whenever a missing-dependency signal is present the hint is non-empty, and
// with no signal at all the helper is never consulted with an empty result.
func TestEnvMissingHintNeverEmpty(t *testing.T) {
	for _, in := range []string{
		"foo: command not found",
		"open /x: no such file or directory",
		"stat /tmp/a: no such file or directory",
	} {
		if missingCommand(strings.ToLower(in)) || missingFile(strings.ToLower(in)) {
			if hint := envMissingHint(in); hint == "" {
				t.Errorf("envMissingHint(%q) is empty for a detected shape", in)
			}
		}
	}
}
