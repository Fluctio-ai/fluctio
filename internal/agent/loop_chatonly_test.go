package agent

import (
	"slices"
	"sort"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/agent/tools"
	"github.com/fluctio-ai/fluctio/internal/kb"
	"github.com/fluctio-ai/fluctio/internal/session"
)

// TestChatOnlyKeepsOnlyRecallTools verifies pure-conversation turns keep
// the read-only memory/KB search tools and drop every other built-in and
// plugin tool, while normal turns keep the full prompt-mode set.
func TestChatOnlyKeepsOnlyRecallTools(t *testing.T) {
	reg := tools.NewRegistry(t.TempDir(), t.TempDir())
	tools.RegisterMemorySearch(reg, t.TempDir())
	tools.RegisterMemoryFetch(reg)
	kb.RegisterKBTools(reg, nil, "agt_test", nil, nil, nil, "", 0)
	reg.RegisterFrom("plugin_extra", "plugin tool", map[string]interface{}{"type": "object"}, nil, tools.SourcePlugin)

	a := &Agent{registry: reg}
	sess := session.NewManager(t.TempDir()).Get("web", "", "chat-chatonly-test", "")

	// Spelled out rather than copied from chatOnlyRecallTools: the literal
	// is the contract, so a renamed or dropped entry fails this test.
	want := []string{
		"fetch_messages",
		"knowledgebase_search",
		"knowledgebase_search_raw",
		"memory_fetch",
		"memory_search",
	}
	defs, chatOnly := a.chatOnlyTools(sess, true)
	if !chatOnly {
		t.Fatal("expected chat-only turn")
	}
	got := toolNames(defs)
	sort.Strings(got)
	if !slices.Equal(got, want) {
		t.Fatalf("chat-only tools = %v, want %v", got, want)
	}

	full, chatOnly := a.chatOnlyTools(sess, false)
	if chatOnly {
		t.Fatal("normal turn reported chat-only")
	}
	for _, def := range full {
		if def.Function.Name == "exec" {
			return // the full set still exposes action tools
		}
	}
	t.Fatalf("normal turn missing action tools: %v", toolNames(full))
}
