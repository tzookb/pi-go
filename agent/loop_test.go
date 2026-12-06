package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zendev-sh/goai/provider"
)

// scripted returns a StreamFn that replays assistant messages in order and records requests.
type scripted struct {
	mu       sync.Mutex
	replies  []Message
	requests []StreamRequest
	onCall   func(n int)
}

func (s *scripted) fn(ctx context.Context, _ provider.LanguageModel, req StreamRequest, onEvent func(StreamEvent)) Message {
	s.mu.Lock()
	n := len(s.requests)
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	if s.onCall != nil {
		s.onCall(n)
	}
	if ctx.Err() != nil {
		return Message{Role: RoleAssistant, StopReason: StopAborted, ErrorMessage: "aborted"}
	}
	m := s.replies[n]
	m.Role = RoleAssistant
	onEvent(StreamEvent{Type: "start", Partial: &Message{Role: RoleAssistant}})
	if t := m.Text(); t != "" {
		onEvent(StreamEvent{Type: "text_delta", Delta: t, Partial: &m})
	}
	onEvent(StreamEvent{Type: "done", Partial: &m})
	return m
}

func toolCall(id, name, args string) provider.Part {
	return provider.Part{Type: provider.PartToolCall, ToolCallID: id, ToolName: name, ToolInput: json.RawMessage(args)}
}

func textPart(t string) provider.Part { return provider.Part{Type: provider.PartText, Text: t} }

var echoTool = Tool{
	Name:       "echo",
	Parameters: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`),
	Execute: func(ctx context.Context, id string, args json.RawMessage, onUpdate func(ToolResult)) (ToolResult, error) {
		var a struct{ Text string }
		_ = json.Unmarshal(args, &a)
		onUpdate(TextResult("partial", nil))
		return TextResult("echo:"+a.Text, nil), nil
	},
}

func eventTypes(evs []Event) string {
	var t []string
	for _, e := range evs {
		t = append(t, e.Type)
	}
	return strings.Join(t, ",")
}

func collect() (*[]Event, EventSink) {
	var mu sync.Mutex
	evs := &[]Event{}
	return evs, func(e Event) { mu.Lock(); *evs = append(*evs, e); mu.Unlock() }
}

func TestToolRoundTrip(t *testing.T) {
	s := &scripted{replies: []Message{
		{Content: []provider.Part{textPart("calling"), toolCall("c1", "echo", `{"text":"hi"}`)}, StopReason: StopToolUse},
		{Content: []provider.Part{textPart("done")}, StopReason: StopStop},
	}}
	c := &Context{Tools: []Tool{echoTool}}
	evs, sink := collect()
	out := RunLoop(context.Background(), []Message{UserText("go")}, c, LoopConfig{Stream: s.fn}, sink)

	if len(out) != 4 {
		t.Fatalf("want 4 new messages (user, assistant, toolResult, assistant), got %d", len(out))
	}
	if out[2].Role != RoleToolResult || out[2].Text() != "echo:hi" || out[2].IsError {
		t.Fatalf("bad tool result: %+v", out[2])
	}
	want := "agent_start,turn_start,message_start,message_end," +
		"message_start,message_update,message_end," +
		"tool_execution_start,tool_execution_update,tool_execution_end,message_start,message_end,turn_end," +
		"turn_start,message_start,message_update,message_end,turn_end,agent_end"
	if got := eventTypes(*evs); got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
	// Second request must carry the tool result merged into a tool message.
	req := s.requests[1]
	last := req.Messages[len(req.Messages)-1]
	if last.Role != provider.RoleTool || last.Content[0].ToolOutput != "echo:hi" {
		t.Fatalf("tool result not sent to model: %+v", last)
	}
}

func TestValidationAndUnknownTool(t *testing.T) {
	s := &scripted{replies: []Message{
		{Content: []provider.Part{toolCall("a", "echo", `{"text":5}`), toolCall("b", "nope", `{}`)}, StopReason: StopToolUse},
		{Content: []provider.Part{textPart("ok")}, StopReason: StopStop},
	}}
	c := &Context{Tools: []Tool{echoTool}}
	out := RunLoop(context.Background(), []Message{UserText("go")}, c, LoopConfig{Stream: s.fn}, nil)
	if !out[2].IsError || !strings.Contains(out[2].Text(), "Validation failed") {
		t.Fatalf("expected validation error, got %+v", out[2])
	}
	if !out[3].IsError || out[3].Text() != "Tool nope not found" {
		t.Fatalf("expected not found, got %+v", out[3])
	}
}

func TestLengthStopFailsToolCalls(t *testing.T) {
	ran := false
	tool := echoTool
	tool.Execute = func(context.Context, string, json.RawMessage, func(ToolResult)) (ToolResult, error) {
		ran = true
		return ToolResult{}, nil
	}
	s := &scripted{replies: []Message{
		{Content: []provider.Part{toolCall("a", "echo", `{"text":"x"}`)}, StopReason: StopLength},
		{Content: []provider.Part{textPart("ok")}, StopReason: StopStop},
	}}
	out := RunLoop(context.Background(), []Message{UserText("go")}, &Context{Tools: []Tool{tool}}, LoopConfig{Stream: s.fn}, nil)
	if ran || !out[2].IsError || !strings.Contains(out[2].Text(), "output token limit") {
		t.Fatalf("truncated call should fail without running: ran=%v %+v", ran, out[2])
	}
}

func TestParallelOrderAndSequentialOverride(t *testing.T) {
	slow := Tool{Name: "slow", Parameters: json.RawMessage(`{"type":"object"}`),
		Execute: func(context.Context, string, json.RawMessage, func(ToolResult)) (ToolResult, error) {
			time.Sleep(50 * time.Millisecond)
			return TextResult("slow", nil), nil
		}}
	fast := Tool{Name: "fast", Parameters: json.RawMessage(`{"type":"object"}`),
		Execute: func(context.Context, string, json.RawMessage, func(ToolResult)) (ToolResult, error) {
			return TextResult("fast", nil), nil
		}}
	s := &scripted{replies: []Message{
		{Content: []provider.Part{toolCall("1", "slow", `{}`), toolCall("2", "fast", `{}`)}, StopReason: StopToolUse},
		{Content: []provider.Part{textPart("ok")}, StopReason: StopStop},
	}}
	evs, sink := collect()
	out := RunLoop(context.Background(), []Message{UserText("go")}, &Context{Tools: []Tool{slow, fast}}, LoopConfig{Stream: s.fn}, sink)
	if out[2].Text() != "slow" || out[3].Text() != "fast" {
		t.Fatalf("result messages must be in source order: %q %q", out[2].Text(), out[3].Text())
	}
	var ends []string
	for _, e := range *evs {
		if e.Type == EventToolExecutionEnd {
			ends = append(ends, e.ToolName)
		}
	}
	if strings.Join(ends, ",") != "fast,slow" {
		t.Fatalf("tool_execution_end should follow completion order, got %v", ends)
	}
}

func TestSteeringAndFollowUp(t *testing.T) {
	steer := []Message{UserText("steer")}
	follow := []Message{UserText("follow")}
	s := &scripted{replies: []Message{
		{Content: []provider.Part{toolCall("1", "echo", `{"text":"a"}`)}, StopReason: StopToolUse},
		{Content: []provider.Part{textPart("after steer")}, StopReason: StopStop},
		{Content: []provider.Part{textPart("after follow")}, StopReason: StopStop},
	}}
	polls := 0
	cfg := LoopConfig{
		Stream: s.fn,
		GetSteeringMessages: func() []Message {
			polls++
			if polls == 2 { // after the first turn's tool calls
				out := steer
				steer = nil
				return out
			}
			return nil
		},
		GetFollowUpMessages: func() []Message { out := follow; follow = nil; return out },
	}
	out := RunLoop(context.Background(), []Message{UserText("go")}, &Context{Tools: []Tool{echoTool}}, cfg, nil)
	var seq []string
	for _, m := range out {
		seq = append(seq, string(m.Role)+":"+m.Text())
	}
	want := "user:go,assistant:,toolResult:echo:a,user:steer,assistant:after steer,user:follow,assistant:after follow"
	if got := strings.Join(seq, ","); got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

func TestTerminateAndBlock(t *testing.T) {
	s := &scripted{replies: []Message{
		{Content: []provider.Part{toolCall("1", "echo", `{"text":"a"}`)}, StopReason: StopToolUse},
	}}
	cfg := LoopConfig{Stream: s.fn, BeforeToolCall: func(ctx context.Context, c ToolCallContext) *BeforeToolCallResult {
		return &BeforeToolCallResult{Block: true, Reason: "nope", Terminate: true}
	}}
	out := RunLoop(context.Background(), []Message{UserText("go")}, &Context{Tools: []Tool{echoTool}}, cfg, nil)
	if len(s.requests) != 1 || out[2].Text() != "nope" || !out[2].IsError {
		t.Fatalf("blocked+terminate should stop after batch: reqs=%d %+v", len(s.requests), out[2])
	}
}

func TestAgentAbortAndContinue(t *testing.T) {
	block := make(chan struct{})
	tool := Tool{Name: "wait", Parameters: json.RawMessage(`{"type":"object"}`),
		Execute: func(ctx context.Context, _ string, _ json.RawMessage, _ func(ToolResult)) (ToolResult, error) {
			close(block)
			<-ctx.Done()
			return ToolResult{}, ctx.Err()
		}}
	s := &scripted{replies: []Message{
		{Content: []provider.Part{toolCall("1", "wait", `{}`)}, StopReason: StopToolUse},
		{}, // aborted before streaming
		{Content: []provider.Part{textPart("resumed")}, StopReason: StopStop},
	}}
	a := New(Options{Model: fakeModel{}, Tools: []Tool{tool}, Loop: LoopConfig{Stream: s.fn}})
	done := make(chan error)
	go func() { done <- a.Prompt(context.Background(), UserText("go")) }()
	<-block
	if err := a.Prompt(context.Background(), UserText("again")); err != ErrBusy {
		t.Fatalf("want ErrBusy, got %v", err)
	}
	a.Abort()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	msgs := a.Messages()
	if last := msgs[len(msgs)-1]; last.StopReason != StopAborted {
		t.Fatalf("last message should be aborted assistant, got %+v", last)
	}
	a.FollowUp(UserText("continue please"))
	if err := a.Continue(context.Background()); err != nil {
		t.Fatal(err)
	}
	msgs = a.Messages()
	if got := msgs[len(msgs)-1].Text(); got != "resumed" {
		t.Fatalf("got %q", got)
	}
}

func TestValidateArgs(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"},"tags":{"type":"array","items":{"type":"string"}},"mode":{"enum":["a","b"]}},"required":["n"]}`)
	if err := ValidateArgs(schema, json.RawMessage(`{"n":3,"tags":["x"],"mode":"a"}`)); err != nil {
		t.Fatal(err)
	}
	err := ValidateArgs(schema, json.RawMessage(`{"n":1.5,"tags":[1],"mode":"c"}`))
	if err == nil || !strings.Contains(err.Error(), "/n") || !strings.Contains(err.Error(), "/tags/0") || !strings.Contains(err.Error(), "/mode") {
		t.Fatalf("expected three errors, got %v", err)
	}
	if err := ValidateArgs(schema, json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "required property 'n'") {
		t.Fatalf("missing required not caught: %v", err)
	}
}

type fakeModel struct{}

func (fakeModel) ModelID() string { return "fake" }
func (fakeModel) DoGenerate(context.Context, provider.GenerateParams) (*provider.GenerateResult, error) {
	return nil, nil
}
func (fakeModel) DoStream(context.Context, provider.GenerateParams) (*provider.StreamResult, error) {
	return nil, nil
}
