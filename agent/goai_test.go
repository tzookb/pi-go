package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/zendev-sh/goai/provider"
)

// chunkModel is a provider.LanguageModel that streams scripted chunks per call, so GoaiStream is
// exercised through goai's real StreamText path.
type chunkModel struct {
	calls  [][]provider.StreamChunk
	params []provider.GenerateParams
	err    error
}

func (m *chunkModel) ModelID() string { return "chunk-model" }
func (m *chunkModel) DoGenerate(context.Context, provider.GenerateParams) (*provider.GenerateResult, error) {
	return nil, errors.New("unused")
}
func (m *chunkModel) DoStream(ctx context.Context, p provider.GenerateParams) (*provider.StreamResult, error) {
	if m.err != nil {
		return nil, m.err
	}
	i := len(m.params)
	m.params = append(m.params, p)
	ch := make(chan provider.StreamChunk, len(m.calls[i]))
	for _, c := range m.calls[i] {
		ch <- c
	}
	close(ch)
	return &provider.StreamResult{Stream: ch}, nil
}

func TestGoaiStreamToolLoop(t *testing.T) {
	m := &chunkModel{calls: [][]provider.StreamChunk{
		{
			{Type: provider.ChunkText, Text: "Let me "},
			{Type: provider.ChunkText, Text: "check."},
			{Type: provider.ChunkToolCallStreamStart, ToolCallID: "t1", ToolName: "echo"},
			{Type: provider.ChunkToolCallDelta, ToolCallID: "t1", ToolName: "echo", ToolInput: `{"text":`},
			{Type: provider.ChunkToolCallDelta, ToolCallID: "t1", ToolName: "echo", ToolInput: `"yo"}`},
			{Type: provider.ChunkToolCall, ToolCallID: "t1", ToolName: "echo", ToolInput: `{"text":"yo"}`},
			{Type: provider.ChunkFinish, FinishReason: provider.FinishToolCalls, Usage: provider.Usage{InputTokens: 10, OutputTokens: 5}},
		},
		{
			{Type: provider.ChunkText, Text: "Done: yo"},
			{Type: provider.ChunkFinish, FinishReason: provider.FinishStop},
		},
	}}
	c := &Context{SystemPrompt: "sys", Tools: []Tool{echoTool}}
	evs, sink := collect()
	out := RunLoop(context.Background(), []Message{UserText("hi")}, c, LoopConfig{Model: m}, sink)

	if len(out) != 4 {
		t.Fatalf("want 4 messages, got %d: %+v", len(out), out)
	}
	a1 := out[1]
	if a1.StopReason != StopToolUse || a1.Text() != "Let me check." || len(a1.ToolCalls()) != 1 {
		t.Fatalf("bad first assistant: %+v", a1)
	}
	if string(a1.ToolCalls()[0].Arguments) != `{"text":"yo"}` || a1.Usage.InputTokens != 10 {
		t.Fatalf("bad tool call/usage: %s %+v", a1.ToolCalls()[0].Arguments, a1.Usage)
	}
	if out[2].Text() != "echo:yo" || out[3].Text() != "Done: yo" || out[3].StopReason != StopStop {
		t.Fatalf("bad tail: %+v %+v", out[2], out[3])
	}

	// Request shape: system prompt, tools as definitions, history replayed with tool result.
	p := m.params[1]
	if p.System != "sys" || len(p.Tools) != 1 || p.Tools[0].Name != "echo" {
		t.Fatalf("bad params: system=%q tools=%v", p.System, p.Tools)
	}
	roles := ""
	for _, msg := range p.Messages {
		roles += string(msg.Role) + " "
	}
	if roles != "user assistant tool " {
		t.Fatalf("bad replay roles: %q", roles)
	}

	var deltas int
	for _, e := range *evs {
		if e.Type == EventMessageUpdate && e.AssistantEvent.Type == "toolcall_delta" {
			deltas++
		}
	}
	if deltas != 2 {
		t.Fatalf("want 2 toolcall_delta updates, got %d", deltas)
	}
	var args map[string]any
	if err := json.Unmarshal(out[1].ToolCalls()[0].Arguments, &args); err != nil {
		t.Fatal(err)
	}
}

func TestGoaiStreamError(t *testing.T) {
	m := &chunkModel{err: errors.New("401 unauthorized")}
	out := RunLoop(context.Background(), []Message{UserText("hi")}, &Context{}, LoopConfig{Model: m}, nil)
	last := out[len(out)-1]
	if last.StopReason != StopError || last.ErrorMessage == "" {
		t.Fatalf("want error message, got %+v", last)
	}
}
