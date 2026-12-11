package agent

// Progressive MCP tool disclosure, ported in shape from MiniMax Code's
// mcp-disclosure layer (github.com/MiniMax-AI/minimax-code, MIT): a large
// MCP catalog (more than mcpToolInlineLimit tools) would bloat every
// request's tool array and its prompt-cache prefix, so the individual
// schemas are deferred — the model gets a name+description catalog in the
// runtime context, searches it with `tool_search` (which returns matches
// WITH their full input schema), and calls them through the single
// `mcp_invoke` gateway. The function-tool set stays fixed for the whole
// session either way, so the prefix cache is unaffected by what the model
// discovers mid-conversation.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/fluctio-ai/fluctio/internal/agent/tools"
	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/mcp"
)

// mcpInvokeToolName / mcpSearchToolName are the two fixed gateway tools of
// deferred disclosure. Shared with loop.go's hideTrippedTools, which must
// never hide them.
const (
	mcpInvokeToolName = "mcp_invoke"
	mcpSearchToolName = "tool_search"
)

// mcpToolInlineLimit is the tool count above which MCP disclosure goes
// deferred (MiniMax ships 64 for the same reason: past it the schemas cost
// more prompt-cache real estate than they return).
const mcpToolInlineLimit = 64

// mcpSearchMaxResultBytes caps one tool_search response; a schema larger
// than this is reported oversized rather than returned.
const mcpSearchMaxResultBytes = 32 * 1024

// mcpCatalogMaxRunes bounds the catalog injected into the runtime context.
// CJK is ~1 token per rune, so this is also the token budget — the text
// rides in the system prompt's cache prefix and is paid on every request.
// Tools beyond the cap are summarized by count only.
const mcpCatalogMaxRunes = 4000

// mcpCatalogDescRunes caps one catalog description line.
const mcpCatalogDescRunes = 100

// mcpSearchTopK caps how many tools one tool_search returns.
const mcpSearchTopK = 10

// mcpInvokeArgsMaxBytes caps the forwarded arguments payload.
const mcpInvokeArgsMaxBytes = 256 * 1024

// mcpCatalogEntry is one tool as tool_search returns it: name, description,
// and — deliberately — the full input schema, so a hit is immediately
// callable via mcp_invoke without a second fetch round.
type mcpCatalogEntry struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema interface{} `json:"input_schema,omitempty"`
}

// mcpDisclosureMode reports how a catalog of n tools should be disclosed.
func mcpDisclosureMode(n int) string {
	if n > mcpToolInlineLimit {
		return "deferred"
	}
	return "inline"
}

// buildMCPCatalog renders the deferred-mode catalog for the runtime context:
// per-server tool counts, then name + short description per tool, capped to
// mcpCatalogMaxRunes with a "... and N more" tail. Server attribution uses
// the same prefix reverse-lookup the inline path uses. Tools and servers are
// rendered in sorted order so the catalog (which rides in the prompt-cache
// prefix) is byte-identical between turns for the same tool set.
func buildMCPCatalog(defs []mcp.ToolDef, servers map[string]config.MCPServerConfig) string {
	sorted := make([]mcp.ToolDef, len(defs))
	copy(sorted, defs)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	var b strings.Builder
	counts := map[string]int{}
	var order []string
	for _, def := range sorted {
		server, _ := lookupMCPServer(def.Name, servers)
		if server == "" {
			server = "other" // disconnected or renamed server
		}
		if _, seen := counts[server]; !seen {
			order = append(order, server)
		}
		counts[server]++
	}
	sort.Strings(order)
	for i, server := range order {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s (%d tools)", server, counts[server])
	}
	head := fmt.Sprintf(
		"%d 个 MCP 工具超过内联上限，schema 已收敛为按需披露：先 tool_search(query=关键词) 检索（结果自带完整 input_schema），再用 mcp_invoke(tool=名称, arguments={...}) 调用。工具目录：\n", len(sorted))
	b.WriteString(head)
	catalog := b.String()
	usedRunes := len([]rune(catalog))
	listed := 0
	for _, def := range sorted {
		line := fmt.Sprintf("- %s: %s\n", def.Name, firstRunes(oneLine(def.Description), mcpCatalogDescRunes))
		lineRunes := len([]rune(line))
		if usedRunes+lineRunes > mcpCatalogMaxRunes {
			remaining := len(sorted) - listed
			if remaining > 0 {
				catalog += fmt.Sprintf("… 以及另外 %d 个工具（用 tool_search 检索）\n", remaining)
			}
			return catalog
		}
		catalog += line
		usedRunes += lineRunes
		listed++
	}
	return catalog
}

// searchMCPCatalog scores the catalog against a keyword query and returns
// the top hits with schemas. Scoring: token overlap, with name matches
// weighted triple — a name hit is what the model usually wants. The trim
// loop measures the FINAL MarshalIndent serialization (the wire format) so
// the byte budget matches what actually ships.
func searchMCPCatalog(defs []mcp.ToolDef, query string, topK int) []mcpCatalogEntry {
	qTokens := tokenizeForSearch(query)
	type scored struct {
		def   mcp.ToolDef
		score int
	}
	hits := make([]scored, 0, len(defs))
	for _, def := range defs {
		lowerName := strings.ToLower(def.Name)
		lowerDesc := strings.ToLower(oneLine(def.Description))
		score := 0
		for _, tok := range qTokens {
			if strings.Contains(lowerName, tok) {
				score += 3
			}
			if strings.Contains(lowerDesc, tok) {
				score++
			}
		}
		hits = append(hits, scored{def, score})
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	out := make([]mcpCatalogEntry, 0, topK)
	for _, h := range hits {
		if len(out) >= topK || h.score == 0 {
			break
		}
		out = append(out, mcpCatalogEntry{
			Name:        h.def.Name,
			Description: oneLine(h.def.Description),
			InputSchema: h.def.InputSchema,
		})
	}
	// Trim the JSON to the response budget: drop tail hits until the final
	// serialization fits. A single oversized schema may empty the list —
	// the caller distinguishes that from a genuine no-match.
	for len(out) > 0 {
		data, err := json.MarshalIndent(out, "", " ")
		if err == nil && len(data) <= mcpSearchMaxResultBytes {
			return out
		}
		out = out[:len(out)-1]
	}
	return nil
}

// tokenizeForSearch lowercases and splits a query into keyword tokens; CJK
// runs are kept as whole tokens (bigrams would over-match tool names).
func tokenizeForSearch(s string) []string {
	var toks []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			toks = append(toks, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			cur.WriteRune(r)
		default:
			flush()
		}
	}
	flush()
	return toks
}

// oneLine collapses a description to a single line (catalog/search rendering).
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// firstRunes caps s to n runes.
func firstRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// strictestMCPEffect computes the strongest declared side effect across a
// deferred catalog. mcp_invoke is a single gateway, so its declared effect
// must cover the tools behind it. Note this drives the reachability/
// visibility annotation (SideEffectOf consumers), NOT the authorization
// gate — authgate classifies by tool name, and the gateway lands in the
// same bucket as the individual MCP tools do inline, so deferred mode is
// no weaker than inline mode; the strictest-level choice just keeps the
// annotation honest.
func strictestMCPEffect(defs []mcp.ToolDef, servers map[string]config.MCPServerConfig) tools.SideEffect {
	strictest := tools.SidePure
	for _, def := range defs {
		server, cfg := lookupMCPServer(def.Name, servers)
		if e := mcpDefaultEffect(server, def.Name, cfg); e > strictest {
			strictest = e
		}
	}
	return strictest
}

// registerDeferredMCPTools swaps the individual MCP tool registrations for
// the two fixed disclosure tools. toolName closure capture mirrors the
// inline path in bindSession.
func registerDeferredMCPTools(a *Agent, defs []mcp.ToolDef, servers map[string]config.MCPServerConfig) {
	effect := strictestMCPEffect(defs, servers)
	a.registry.RegisterFromWithEffect(mcpInvokeToolName,
		"Call one MCP tool by its full prefixed name. Use tool_search first to find tool names and their input schemas; the arguments object must match that schema.",
		map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"tool": map[string]interface{}{
					"type":        "string",
					"description": "The MCP tool's full prefixed name (mcp_<server>_<tool>) as returned by tool_search.",
				},
				"arguments": map[string]interface{}{
					"type":        "object",
					"description": "Arguments object matching the tool's input_schema.",
				},
			},
			"required": []string{"tool"},
		},
		makeMCPInvokeFunc(func(ctx context.Context, name string, args json.RawMessage) (string, error) {
			return a.mcpMgr.CallTool(ctx, name, args)
		}),
		tools.SourceMCP, effect)

	a.registry.RegisterFromWithEffect(mcpSearchToolName,
		"Search the deferred MCP tool catalog by keywords. Returns the top matches WITH their full input schemas; call a match via mcp_invoke. Tool names and descriptions are also listed in the runtime context catalog.",
		map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"query": map[string]interface{}{
					"type":        "string",
					"description": "Keywords to match against tool names and descriptions.",
				},
			},
			"required": []string{"query"},
		},
		makeMCPSearchFunc(defs, func(query string) []mcpCatalogEntry {
			return searchMCPCatalog(defs, query, mcpSearchTopK)
		}),
		tools.SourceMCP, tools.SidePure)
}

// makeMCPInvokeFunc builds the mcp_invoke ToolFunc around a call function
// (seam for tests). Arguments must be a JSON object (absent or null means an
// empty object) and are re-serialized (normalized) before forwarding; size is
// capped so a runaway payload cannot ride into the JSON-RPC call.
func makeMCPInvokeFunc(call func(ctx context.Context, name string, args json.RawMessage) (string, error)) tools.ToolFunc {
	return func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
		var args struct {
			Tool      string          `json:"tool"`
			Arguments json.RawMessage `json:"arguments,omitempty"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", fmt.Errorf("parse args: %w", err)
		}
		if strings.TrimSpace(args.Tool) == "" {
			return "", fmt.Errorf("tool name is required — run tool_search first to find one")
		}
		callArgs := json.RawMessage("{}")
		// A model may send "arguments": null (or omit the field entirely);
		// both mean "no arguments", and forwarding a literal null would
		// reach the MCP server as JSON null instead of an empty object.
		if argsJSON := strings.TrimSpace(string(args.Arguments)); argsJSON != "" && argsJSON != "null" {
			var obj map[string]any
			if err := json.Unmarshal(args.Arguments, &obj); err != nil {
				return "", fmt.Errorf("arguments must be a JSON object matching the tool's input_schema: %w", err)
			}
			normalized, err := json.Marshal(obj)
			if err != nil {
				return "", fmt.Errorf("re-encode arguments: %w", err)
			}
			if len(normalized) > mcpInvokeArgsMaxBytes {
				return "", fmt.Errorf("arguments exceed the %d-byte invoke budget; narrow them and retry", mcpInvokeArgsMaxBytes)
			}
			callArgs = normalized
		}
		return call(ctx, args.Tool, callArgs)
	}
}

// makeMCPSearchFunc builds the tool_search ToolFunc around a search seam.
// An empty result distinguishes "matched nothing" (the search was fine) from
// "matched but the schemas blew the response budget" — different advice for
// the model.
func makeMCPSearchFunc(defs []mcp.ToolDef, search func(query string) []mcpCatalogEntry) tools.ToolFunc {
	return func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
		var args struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", fmt.Errorf("parse args: %w", err)
		}
		hits := search(args.Query)
		if len(hits) == 0 {
			// Distinguish: did anything score at all?
			if bestScored(defs, args.Query) {
				return fmt.Sprintf("The matching tool's schema exceeds the %d-byte search response budget, so it cannot be returned here. Ask the user to inspect the MCP server config, or call the tool with a minimal arguments object if you already know its input shape.", mcpSearchMaxResultBytes), nil
			}
			return fmt.Sprintf("No MCP tool matches %q. Try broader keywords — the full catalog is in the runtime context.", args.Query), nil
		}
		data, err := json.MarshalIndent(hits, "", " ")
		if err != nil {
			return "", fmt.Errorf("marshal search results: %w", err)
		}
		return string(data), nil
	}
}

// bestScored reports whether any catalog entry scores > 0 for the query —
// cheap second pass, only taken on the empty-result path.
func bestScored(defs []mcp.ToolDef, query string) bool {
	for _, tok := range tokenizeForSearch(query) {
		for _, def := range defs {
			if strings.Contains(strings.ToLower(def.Name), tok) ||
				strings.Contains(strings.ToLower(oneLine(def.Description)), tok) {
				return true
			}
		}
	}
	return false
}
