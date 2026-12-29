package agent

import (
	"context"
	"reflect"
	"testing"

	"github.com/fluctio-ai/fluctio/internal/bus"
	"github.com/fluctio-ai/fluctio/internal/channels"
	"github.com/fluctio-ai/fluctio/internal/config"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

func newSegmentTestAgent(t *testing.T, prov provider.Provider) *Agent {
	t.Helper()
	a := NewAgent(config.ResolvedAgent{
		ID: "seg-test", Home: t.TempDir(), Workspace: t.TempDir(), Model: "test/model",
		MaxTokens: 1024, MaxToolIterations: 8,
	}, prov, nil, t.TempDir())
	a.authGate = nil
	return a
}

func toolCallResponse(content, id, tool string) provider.Response {
	return provider.Response{
		Content: content,
		ToolCalls: []provider.ToolCall{{
			ID:       id,
			Type:     "function",
			Function: provider.FunctionCall{Name: tool, Arguments: `{"path":"missing.txt"}`},
		}},
	}
}

func TestHandleMessageEmitsCompletedSegmentsBeforeToolCalls(t *testing.T) {
	prov := &scriptedProvider{script: []provider.Response{
		toolCallResponse("先检查一下工作区。", "call_1", "read_file"),
		toolCallResponse("已经确认缺失，我来处理。", "call_2", "read_file"),
		{Content: "处理完成。"},
	}}
	a := newSegmentTestAgent(t, prov)

	var segments []string
	ctx := ContextWithSegmentEmitter(context.Background(), func(text string) {
		segments = append(segments, text)
	})
	reply := a.HandleMessage(ctx, bus.InboundMessage{Channel: "qq", ChatID: "seg-chat", Text: "hi"})

	wantSegments := []string{"先检查一下工作区。", "已经确认缺失，我来处理。"}
	if !reflect.DeepEqual(segments, wantSegments) {
		t.Fatalf("segments = %q, want %q", segments, wantSegments)
	}
	if reply != "处理完成。" {
		t.Fatalf("final reply = %q, want only the final segment", reply)
	}
}

func TestHandleMessageWithoutEmitterKeepsJoinedReply(t *testing.T) {
	prov := &scriptedProvider{script: []provider.Response{
		toolCallResponse("先检查一下工作区。", "call_1", "read_file"),
		{Content: "处理完成。"},
	}}
	a := newSegmentTestAgent(t, prov)
	reply := a.HandleMessage(context.Background(), bus.InboundMessage{Channel: "web", ChatID: "joined-chat", Text: "hi"})
	want := "先检查一下工作区。" + channels.SplitMessageMarker + "处理完成。"
	if reply != want {
		t.Fatalf("reply = %q, want joined segments %q", reply, want)
	}
}

func TestHandleMessageNoToolCallFinalSegmentStaysInReply(t *testing.T) {
	prov := &scriptedProvider{script: []provider.Response{
		{Content: "只有一段最终回答。"},
	}}
	a := newSegmentTestAgent(t, prov)
	var segments []string
	ctx := ContextWithSegmentEmitter(context.Background(), func(text string) {
		segments = append(segments, text)
	})
	reply := a.HandleMessage(ctx, bus.InboundMessage{Channel: "qq", ChatID: "final-chat", Text: "hi"})
	if len(segments) != 0 {
		t.Fatalf("final answer must not be emitted early: %q", segments)
	}
	if reply != "只有一段最终回答。" {
		t.Fatalf("reply = %q", reply)
	}
}
