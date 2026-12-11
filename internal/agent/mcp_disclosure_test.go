package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/agent/tools"
	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/mcp"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

func TestMCPDisclosureModeBoundary(t *testing.T) {
	if got := mcpDisclosureMode(mcpToolInlineLimit); got != "inline" {
		t.Errorf("64 tools = %q, want inline", got)
	}
	if got := mcpDisclosureMode(mcpToolInlineLimit + 1); got != "deferred" {
		t.Errorf("65 tools = %q, want deferred", got)
	}
}

// TestBuildMCPCatalog: per-server counts, then name + truncated description
// per tool; the char cap keeps the runtime-context injection bounded.
func TestBuildMCPCatalog(t *testing.T) {
	servers := map[string]config.MCPServerConfig{
		"github":     {Type: "http", URL: "https://x"},
		"playwright": {Type: "http", URL: "https://y"},
	}
	defs := []mcp.ToolDef{
		{Name: "mcp_github_create_issue", Description: "Create an issue in a repository"},
		{Name: "mcp_github_list_issues", Description: "List issues for a repository"},
		{Name: "mcp_playwright_navigate", Description: strings.Repeat("Navigate to a URL. ", 30)},
	}
	catalog := buildMCPCatalog(defs, servers)
	if !strings.Contains(catalog, "github (2 tools)") || !strings.Contains(catalog, "playwright (1 tools)") {
		t.Errorf("server grouping missing: %s", catalog[:200])
	}
	if !strings.Contains(catalog, "mcp_github_create_issue") {
		t.Error("tool names missing from catalog")
	}
	// Long descriptions truncated to the 120-char cap.
	if strings.Count(catalog, "Navigate to a URL.") > 7 {
		t.Error("description not truncated")
	}
}

// TestBuildMCPCatalogCharCap: a huge catalog is cut with an "and N more" tail.
func TestBuildMCPCatalogCharCap(t *testing.T) {
	defs := make([]mcp.ToolDef, 0, 500)
	for i := 0; i < 500; i++ {
		defs = append(defs, mcp.ToolDef{
			Name:        "mcp_big_tool_" + strconv.Itoa(i),
			Description: strings.Repeat("x", 200),
		})
	}
	catalog := buildMCPCatalog(defs, map[string]config.MCPServerConfig{"big": {Type: "http", URL: "https://x"}})
	if len([]rune(catalog)) > mcpCatalogMaxRunes+200 {
		t.Errorf("catalog not capped: %d runes", len([]rune(catalog)))
	}
	if !strings.Contains(catalog, "以及另外") {
		t.Error("missing 'and N more' tail")
	}
}

// TestBuildMCPCatalogSorted: the catalog rides in the prompt-cache prefix, so
// the same tool set must render byte-identically no matter the input order —
// both the tools and the server grouping are sorted.
func TestBuildMCPCatalogSorted(t *testing.T) {
	servers := map[string]config.MCPServerConfig{
		"zeta":  {Type: "http", URL: "https://z"},
		"alpha": {Type: "http", URL: "https://a"},
	}
	inOrder := []mcp.ToolDef{
		{Name: "mcp_zeta_b", Description: "b"},
		{Name: "mcp_alpha_a", Description: "a"},
		{Name: "mcp_zeta_c", Description: "c"},
	}
	shuffled := []mcp.ToolDef{inOrder[2], inOrder[0], inOrder[1]}
	first := buildMCPCatalog(inOrder, servers)
	second := buildMCPCatalog(shuffled, servers)
	if first != second {
		t.Errorf("catalog depends on input order:\n%s\n---\n%s", first, second)
	}
	if strings.Index(first, "mcp_alpha_a") > strings.Index(first, "mcp_zeta_b") {
		t.Errorf("tools not sorted by name: %s", first)
	}
	if strings.Index(first, "alpha (1 tools)") > strings.Index(first, "zeta (2 tools)") {
		t.Errorf("servers not sorted: %s", first)
	}
}

// TestHideTrippedToolsKeepsMCPGateways: the deferred-disclosure gateway tools
// must never be hidden or recorded as tripped, even at the streak limit —
// hiding them orphans the whole deferred catalog, and recording them would
// tell the model they are unavailable while they still work.
func TestHideTrippedToolsKeepsMCPGateways(t *testing.T) {
	defs := []provider.Tool{
		{Function: provider.ToolFunction{Name: mcpInvokeToolName}},
		{Function: provider.ToolFunction{Name: mcpSearchToolName}},
		{Function: provider.ToolFunction{Name: "web_search"}},
	}
	streak := map[string]int{
		mcpInvokeToolName: 9,
		mcpSearchToolName: 9,
		"web_search":      9,
	}
	got, tripped := hideTrippedTools(defs, streak, 5, nil)
	if len(got) != 2 {
		t.Fatalf("gateway tools hidden: %+v", got)
	}
	for _, d := range got {
		if d.Function.Name == "web_search" {
			t.Fatalf("web_search should have been hidden: %+v", got)
		}
	}
	if len(tripped) != 1 || tripped[0] != "web_search" {
		t.Errorf("tripped = %v, want [web_search]", tripped)
	}
}

func TestSearchMCPCatalog(t *testing.T) {
	defs := []mcp.ToolDef{
		{Name: "mcp_github_create_issue", Description: "Create an issue in a repository", InputSchema: map[string]any{"type": "object"}},
		{Name: "mcp_github_list_issues", Description: "List repository issues"},
		{Name: "mcp_playwright_navigate", Description: "Navigate to a URL"},
	}
	// Name match ranks first and wins over description-only matches.
	hits := searchMCPCatalog(defs, "create issue", 5)
	if len(hits) == 0 || hits[0].Name != "mcp_github_create_issue" {
		t.Fatalf("top hit = %+v, want mcp_github_create_issue", hits)
	}
	// Hits carry the full input schema — a hit is immediately callable.
	if hits[0].InputSchema == nil {
		t.Error("input_schema missing from hit")
	}
	// No match → empty, not an error.
	if hits := searchMCPCatalog(defs, "zzz-nothing", 5); len(hits) != 0 {
		t.Errorf("no-match query returned hits: %+v", hits)
	}
	// TopK respected.
	defs = make([]mcp.ToolDef, 30)
	for i := range defs {
		defs[i] = mcp.ToolDef{Name: "mcp_x_tool_" + strconv.Itoa(i), Description: "issues everywhere"}
	}
	if hits := searchMCPCatalog(defs, "issues", 10); len(hits) != mcpSearchTopK {
		t.Errorf("hits = %d, want topK %d", len(hits), mcpSearchTopK)
	}
}

func TestStrictestMCPEffect(t *testing.T) {
	servers := map[string]config.MCPServerConfig{
		"github": {Type: "http", URL: "https://x", Effect: "writes_file"},
		"docs":   {Type: "http", URL: "https://y", Effect: "pure"},
	}
	defs := []mcp.ToolDef{
		{Name: "mcp_docs_read", Description: "read"},
		{Name: "mcp_github_create_issue", Description: "write"},
	}
	if got := strictestMCPEffect(defs, servers); got != tools.SideWritesFile {
		t.Errorf("strictest = %v, want SideWritesFile", got)
	}
	allPure := map[string]config.MCPServerConfig{
		"github": {Type: "http", URL: "https://x", Effect: "pure"},
		"docs":   {Type: "http", URL: "https://y", Effect: "pure"},
	}
	if got := strictestMCPEffect(defs, allPure); got != tools.SidePure {
		t.Errorf("pure catalog = %v, want SidePure", got)
	}
}

// TestMakeMCPInvokeFunc: argument parsing, missing-name refusal, and the
// verbatim pass-through of arguments to the call seam.
func TestMakeMCPInvokeFunc(t *testing.T) {
	var gotName string
	var gotArgs json.RawMessage
	call := func(_ context.Context, name string, args json.RawMessage) (string, error) {
		gotName, gotArgs = name, args
		return "ok", nil
	}
	fn := makeMCPInvokeFunc(call)

	if _, err := fn(context.Background(), json.RawMessage(`{"tool":"mcp_github_create_issue","arguments":{"title":"x"}}`)); err != nil {
		t.Fatal(err)
	}
	if gotName != "mcp_github_create_issue" || !strings.Contains(string(gotArgs), "title") {
		t.Errorf("passthrough wrong: %s %s", gotName, gotArgs)
	}

	// Missing tool name → clear error pointing at tool_search.
	if _, err := fn(context.Background(), json.RawMessage(`{"arguments":{}}`)); err == nil || !strings.Contains(err.Error(), "tool_search") {
		t.Errorf("missing tool name: %v", err)
	}

	// No arguments → empty object shipped.
	if _, err := fn(context.Background(), json.RawMessage(`{"tool":"mcp_docs_read"}`)); err != nil {
		t.Fatal(err)
	}
	if string(gotArgs) != "{}" {
		t.Errorf("default args = %s, want {}", gotArgs)
	}

	// "arguments": null means no arguments too — an empty object, never a
	// literal null forwarded to the MCP server.
	if _, err := fn(context.Background(), json.RawMessage(`{"tool":"mcp_docs_read","arguments":null}`)); err != nil {
		t.Fatal(err)
	}
	if string(gotArgs) != "{}" {
		t.Errorf("null args = %s, want {}", gotArgs)
	}

	// Unknown tool: the call seam's error flows back (the manager owns it).
	failFn := makeMCPInvokeFunc(func(context.Context, string, json.RawMessage) (string, error) {
		return "", errors.New("unknown MCP tool: mcp_x")
	})
	if _, err := failFn(context.Background(), json.RawMessage(`{"tool":"mcp_x"}`)); err == nil {
		t.Error("call error swallowed")
	}
}

func TestMakeMCPSearchFunc(t *testing.T) {
	defs := []mcp.ToolDef{{Name: "mcp_github_create_issue", Description: "Create an issue", InputSchema: map[string]any{"type": "object"}}}
	fn := makeMCPSearchFunc(defs, func(query string) []mcpCatalogEntry {
		return searchMCPCatalog(defs, query, mcpSearchTopK)
	})
	out, err := fn(context.Background(), json.RawMessage(`{"query":"create issue"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"mcp_github_create_issue"`) || !strings.Contains(out, "input_schema") {
		t.Errorf("search result shape wrong: %s", out)
	}
	empty, err := fn(context.Background(), json.RawMessage(`{"query":"zzz"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(empty, "No MCP tool matches") {
		t.Errorf("no-match message wrong: %s", empty)
	}
}
