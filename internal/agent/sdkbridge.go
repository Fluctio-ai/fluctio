package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/codeany-ai/open-agent-sdk-go/costtracker"
	sdktools "github.com/codeany-ai/open-agent-sdk-go/tools"
	sdktypes "github.com/codeany-ai/open-agent-sdk-go/types"

	"github.com/fluctio-ai/fluctio/internal/agent/tools"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

// readOnlyTools lists tools that are safe to run concurrently.
var readOnlyTools = map[string]bool{
	"read_file":     true,
	"list_dir":      true,
	"web_fetch":     true,
	"web_search":    true,
	"memory_search": true,
	"load_skill":    true,
}

// toolAdapter wraps a Fluctio tool as an SDK Tool interface.
type toolAdapter struct {
	name        string
	description string
	params      interface{}
	fn          tools.ToolFunc
}

func (t *toolAdapter) Name() string        { return t.name }
func (t *toolAdapter) Description() string  { return t.description }

func (t *toolAdapter) InputSchema() sdktypes.ToolInputSchema {
	// Convert Fluctio params (interface{}) to SDK ToolInputSchema
	if t.params == nil {
		return sdktypes.ToolInputSchema{Type: "object"}
	}
	data, err := json.Marshal(t.params)
	if err != nil {
		return sdktypes.ToolInputSchema{Type: "object"}
	}
	var schema sdktypes.ToolInputSchema
	if err := json.Unmarshal(data, &schema); err != nil {
		return sdktypes.ToolInputSchema{Type: "object"}
	}
	return schema
}

func (t *toolAdapter) Call(ctx context.Context, input map[string]interface{}, tCtx *sdktypes.ToolUseContext) (*sdktypes.ToolResult, error) {
	// Convert input map to JSON for Fluctio's ToolFunc
	argsJSON, err := json.Marshal(input)
	if err != nil {
		return &sdktypes.ToolResult{IsError: true, Error: err.Error()}, nil
	}

	result, err := t.fn(ctx, json.RawMessage(argsJSON))
	if err != nil {
		errText := result
		if errText != "" {
			errText += "\n"
		}
		errText += err.Error()
		return &sdktypes.ToolResult{
			IsError: true,
			Error:   errText,
			Content: []sdktypes.ContentBlock{{
				Type: sdktypes.ContentBlockText,
				Text: errText,
			}},
		}, nil
	}

	return &sdktypes.ToolResult{
		Content: []sdktypes.ContentBlock{{
			Type: sdktypes.ContentBlockText,
			Text: result,
		}},
	}, nil
}

func (t *toolAdapter) IsConcurrencySafe(input map[string]interface{}) bool {
	return readOnlyTools[t.name]
}

func (t *toolAdapter) IsReadOnly(input map[string]interface{}) bool {
	return readOnlyTools[t.name]
}

// sdkEngine wraps SDK components for concurrent tool execution and cost tracking.
type sdkEngine struct {
	costTracker *costtracker.Tracker
}

// newSDKEngine creates a new SDK engine with cost tracking.
func newSDKEngine(sessionID string) *sdkEngine {
	return &sdkEngine{
		costTracker: costtracker.NewTracker(sessionID),
	}
}

// buildSDKRegistry converts Fluctio's tool registry into an SDK registry.
// builtinAllow mirrors Registry.DefinitionsForMode semantics (nil = all
// built-ins, empty = none, list = only those) so the EXECUTION layer cannot
// run a tool the definition layer excluded — otherwise a prompt-injected
// model could invoke a mode-excluded built-in (e.g. exec in chatbot mode)
// via a raw tool_call, since DefinitionsForMode only filters what the
// model sees.
func buildSDKRegistry(fcRegistry *tools.Registry, builtinAllow []string) *sdktools.Registry {
	sdkReg := sdktools.NewRegistry()
	for _, def := range fcRegistry.DefinitionsForMode(builtinAllow) {
		fn := fcRegistry.GetFunc(def.Function.Name)
		if fn == nil {
			continue
		}
		sdkReg.Register(&toolAdapter{
			name:        def.Function.Name,
			description: def.Function.Description,
			params:      def.Function.Parameters,
			fn:          fn,
		})
	}
	return sdkReg
}

// toolCallResult holds the result of a single tool call with metadata.
type toolCallResult struct {
	toolCallID string
	toolName   string
	result     string
	err        error
}

// executeToolsConcurrently runs tool calls using the SDK's concurrent executor.
// builtinAllow mirrors Registry.DefinitionsForMode (see buildSDKRegistry):
// calls naming a tool outside the mode allowlist are refused outright with
// an explicit denial result instead of being executed.
func (e *sdkEngine) executeToolsConcurrently(ctx context.Context, fcRegistry *tools.Registry, toolCalls []provider.ToolCall, workspace string, builtinAllow []string) []toolCallResult {
	allowed := make(map[string]bool)
	for _, def := range fcRegistry.DefinitionsForMode(builtinAllow) {
		allowed[def.Function.Name] = true
	}

	// Partition: mode-allowed calls go to the executor; the rest get a
	// deterministic denial result so every tool_use id still receives a
	// paired tool_result. results is indexed by position in toolCalls
	// (the caller pairs result[i] with toolCalls[i]), so the runnable
	// subset must remember where each call came from — indexing results
	// by runnable position instead overwrote the denial slots and left
	// the tail as empty results whenever any call was refused.
	var runnable []provider.ToolCall
	origIdx := make([]int, 0, len(toolCalls)) // runnable[k] is toolCalls[origIdx[k]]
	results := make([]toolCallResult, len(toolCalls))
	for i, tc := range toolCalls {
		if allowed[tc.Function.Name] {
			runnable = append(runnable, tc)
			origIdx = append(origIdx, i)
			continue
		}
		results[i] = toolCallResult{
			toolCallID: tc.ID,
			toolName:   tc.Function.Name,
			result: fmt.Sprintf("tool %q is not available in the current prompt mode — the call was NOT executed. "+
				"Use one of the tools available in this mode instead.", tc.Function.Name),
			err: fmt.Errorf("tool %q excluded by mode allowlist", tc.Function.Name),
		}
	}

	sdkReg := buildSDKRegistry(fcRegistry, builtinAllow)
	executor := sdktools.NewExecutor(sdkReg, nil, &sdktypes.ToolUseContext{
		WorkingDir: workspace,
		AbortCtx:   ctx,
	})

	// Convert Fluctio tool calls to SDK format
	calls := make([]sdktools.ToolCallRequest, len(runnable))
	for i, tc := range runnable {
		var input map[string]interface{}
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &input); err != nil {
			input = map[string]interface{}{"_raw": tc.Function.Arguments}
		}
		calls[i] = sdktools.ToolCallRequest{
			ToolUseID: tc.ID,
			ToolName:  tc.Function.Name,
			Input:     input,
		}
	}

	start := time.Now()
	responses := executor.RunTools(ctx, calls)
	e.costTracker.AddToolDuration(time.Since(start))

	// Anthropic (and OpenAI) require a tool_result for every tool_use the
	// model just emitted — orphaned tool_use IDs make the next API call
	// return 400 invalid_request_error. The SDK can short-circuit and
	// return fewer responses than requested (context cancel, executor
	// poisoned by a sandbox-creation failure, etc.), so build the result
	// slice keyed on toolCalls and look up by ToolUseID instead of zipping
	// position-by-position. Missing entries become explicit failure
	// tool_results so the conversation history stays well-formed.
	byID := make(map[string]sdktools.ToolCallResponse, len(responses))
	for _, resp := range responses {
		byID[resp.ToolUseID] = resp
	}
	for k, tc := range runnable {
		i := origIdx[k]
		resp, ok := byID[tc.ID]
		if !ok {
			results[i] = toolCallResult{
				toolCallID: tc.ID,
				toolName:   tc.Function.Name,
				result:     "tool execution did not return a result (sandbox or executor failure — check gateway logs)",
				err:        fmt.Errorf("no response from executor for tool_use %s", tc.ID),
			}
			continue
		}
		var resultText string
		if resp.Result != nil {
			if resp.Result.IsError {
				resultText = resp.Result.Error
				if resultText == "" && len(resp.Result.Content) > 0 {
					resultText = resp.Result.Content[0].Text
				}
				results[i] = toolCallResult{
					toolCallID: resp.ToolUseID,
					toolName:   tc.Function.Name,
					result:     resultText + "\n[Analyze the error above and try a different approach.]",
					err:        fmt.Errorf("%s", resultText),
				}
				continue
			}
			// Extract text from content blocks
			var parts []string
			for _, cb := range resp.Result.Content {
				if cb.Text != "" {
					parts = append(parts, cb.Text)
				}
			}
			resultText = strings.Join(parts, "\n")
		}
		if resp.Error != nil {
			results[i] = toolCallResult{
				toolCallID: resp.ToolUseID,
				toolName:   tc.Function.Name,
				result:     resultText,
				err:        resp.Error,
			}
		} else {
			results[i] = toolCallResult{
				toolCallID: resp.ToolUseID,
				toolName:   tc.Function.Name,
				result:     resultText,
			}
		}
	}
	return results
}
