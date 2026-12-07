package extension

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tzookb/pi-go/agent"
	"github.com/zendev-sh/goai/provider"
)

func load(t *testing.T, fs ...Factory) (*Runner, []ErrorEvent) {
	t.Helper()
	r := NewRunner()
	var srcs []Source
	for i, f := range fs {
		srcs = append(srcs, Source{Name: string(rune('a' + i)), Factory: f, Origin: "test"})
	}
	errs := r.Load(srcs)
	var events []ErrorEvent
	r.OnError(func(e ErrorEvent) { events = append(events, e) })
	for _, e := range errs {
		events = append(events, ErrorEvent{Event: "load", Err: e})
	}
	return r, events
}

func TestInputChainAndHandled(t *testing.T) {
	r, _ := load(t,
		func(pi *API) error {
			pi.OnInput(func(_ context.Context, e *InputEvent, _ *Context) (*InputResult, error) {
				return &InputResult{Action: InputTransform, Text: e.Text + " A"}, nil
			})
			return nil
		},
		func(pi *API) error {
			pi.OnInput(func(_ context.Context, e *InputEvent, _ *Context) (*InputResult, error) {
				if strings.HasPrefix(e.Text, "stop") {
					return &InputResult{Action: InputHandled}, nil
				}
				return &InputResult{Action: InputTransform, Text: e.Text + " B"}, nil
			})
			return nil
		},
	)
	if res := r.EmitInput(context.Background(), "hi", SourceInteractive, ""); res.Action != InputTransform || res.Text != "hi A B" {
		t.Fatalf("chain: %+v", res)
	}
	if res := r.EmitInput(context.Background(), "stop", SourceInteractive, ""); res.Action != InputHandled {
		t.Fatalf("handled: %+v", res)
	}
}

func TestToolCallGateSemantics(t *testing.T) {
	calls := 0
	r, errs := load(t,
		func(pi *API) error {
			pi.OnToolCall(func(_ context.Context, e *ToolCallEvent, _ *Context) (*ToolCallResult, error) {
				calls++
				e.Input = json.RawMessage(`{"command":"patched"}`)
				return nil, nil
			})
			return nil
		},
		func(pi *API) error {
			pi.OnToolCall(func(_ context.Context, e *ToolCallEvent, _ *Context) (*ToolCallResult, error) {
				calls++
				if string(e.Input) != `{"command":"patched"}` {
					return nil, errors.New("did not see mutation")
				}
				if e.ToolName == "danger" {
					return &ToolCallResult{Block: true, Reason: "nope"}, nil
				}
				if e.ToolName == "boom" {
					panic("kaboom")
				}
				return nil, nil
			})
			return nil
		},
		func(pi *API) error {
			pi.OnToolCall(func(context.Context, *ToolCallEvent, *Context) (*ToolCallResult, error) {
				calls++
				return nil, nil
			})
			return nil
		},
	)
	e := &ToolCallEvent{ToolName: "bash", Input: json.RawMessage(`{}`)}
	if r.EmitToolCall(context.Background(), e) != nil || string(e.Input) != `{"command":"patched"}` || calls != 3 {
		t.Fatalf("pass-through: calls=%d input=%s", calls, e.Input)
	}
	calls = 0
	if res := r.EmitToolCall(context.Background(), &ToolCallEvent{ToolName: "danger"}); res == nil || !res.Block || calls != 2 {
		t.Fatalf("first block wins and stops: %+v calls=%d", res, calls)
	}
	res := r.EmitToolCall(context.Background(), &ToolCallEvent{ToolName: "boom"})
	if res == nil || !res.Block || !strings.Contains(res.Reason, "blocking execution") {
		t.Fatalf("panic must fail closed: %+v", res)
	}
	if len(*(&errs)) != 0 {
		t.Fatalf("unexpected load errors: %v", errs)
	}
}

func TestToolResultAndContextChain(t *testing.T) {
	txt := func(s string) []provider.Part { return []provider.Part{{Type: provider.PartText, Text: s}} }
	r, _ := load(t,
		func(pi *API) error {
			pi.OnToolResult(func(_ context.Context, e *ToolResultEvent, _ *Context) (*ToolResultResult, error) {
				return &ToolResultResult{Content: txt(e.Content[0].Text + "+1")}, nil
			})
			pi.OnContext(func(_ context.Context, e *ContextEvent, _ *Context) (*ContextResult, error) {
				return &ContextResult{Messages: e.Messages[1:]}, nil // drop oldest
			})
			return nil
		},
		func(pi *API) error {
			pi.OnToolResult(func(_ context.Context, e *ToolResultEvent, _ *Context) (*ToolResultResult, error) {
				yes := true
				return &ToolResultResult{Content: txt(e.Content[0].Text + "+2"), IsError: &yes}, nil
			})
			pi.OnContext(func(_ context.Context, e *ContextEvent, _ *Context) (*ContextResult, error) {
				return &ContextResult{Messages: append(e.Messages, agent.UserText("injected"))}, nil
			})
			return nil
		},
	)
	res := r.EmitToolResult(context.Background(), ToolResultEvent{Content: txt("x")})
	if res == nil || res.Content[0].Text != "x+1+2" || !*res.IsError {
		t.Fatalf("tool_result chain: %+v", res)
	}
	out := r.EmitContext(context.Background(), []agent.Message{agent.UserText("1"), agent.UserText("2")})
	if len(out) != 2 || out[0].Text() != "2" || out[1].Text() != "injected" {
		t.Fatalf("context chain: %+v", out)
	}
}

func TestBeforeAgentStartAndTurnEnd(t *testing.T) {
	r, _ := load(t,
		func(pi *API) error {
			pi.OnBeforeAgentStart(func(_ context.Context, e *BeforeAgentStartEvent, _ *Context) (*BeforeAgentStartResult, error) {
				sp := e.SystemPrompt + " +a"
				return &BeforeAgentStartResult{SystemPrompt: &sp, Message: &CustomMessage{CustomType: "note", Content: "n1"}}, nil
			})
			pi.OnTurnEnd(func(_ context.Context, e *TurnEndEvent, _ *Context) (*TurnEndResult, error) {
				yes := true
				return &TurnEndResult{Continue: &yes}, nil
			})
			return nil
		},
		func(pi *API) error {
			pi.OnBeforeAgentStart(func(_ context.Context, e *BeforeAgentStartEvent, _ *Context) (*BeforeAgentStartResult, error) {
				sp := e.SystemPrompt + " +b"
				return &BeforeAgentStartResult{SystemPrompt: &sp}, nil
			})
			pi.OnTurnEnd(func(_ context.Context, e *TurnEndEvent, _ *Context) (*TurnEndResult, error) {
				if !e.Continue {
					return nil, errors.New("should see earlier proposal")
				}
				return &TurnEndResult{Messages: []CustomMessage{{CustomType: "x", Content: "again"}}}, nil
			})
			return nil
		},
	)
	msgs, sp := r.EmitBeforeAgentStart(context.Background(), "hi", "base")
	if sp != "base +a +b" || len(msgs) != 1 || msgs[0].Content != "n1" {
		t.Fatalf("before_agent_start: %q %+v", sp, msgs)
	}
	m, cont := r.EmitTurnEnd(context.Background(), TurnEndEvent{})
	if !cont || len(m) != 1 {
		t.Fatalf("turn_end: %v %+v", cont, m)
	}
}

func TestFactoryFailureIsolated(t *testing.T) {
	r, errs := load(t,
		func(pi *API) error { return errors.New("bad config") },
		func(pi *API) error { panic("oops") },
		func(pi *API) error {
			pi.RegisterTool(agent.Tool{Name: "ok", Execute: func(context.Context, string, json.RawMessage, func(agent.ToolResult)) (agent.ToolResult, error) {
				panic("tool panic")
			}})
			return nil
		},
	)
	if len(r.Extensions()) != 1 || len(errs) != 2 {
		t.Fatalf("want 1 loaded, 2 errors; got %d, %v", len(r.Extensions()), errs)
	}
	_, err := r.Tools()[0].Tool.Execute(context.Background(), "1", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("tool panic must become an error: %v", err)
	}
}

func TestSpecForPathAndDiscover(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.py"), []byte("print()"), 0o644)
	os.WriteFile(filepath.Join(dir, "b"), []byte("#!/bin/sh"), 0o755)
	os.WriteFile(filepath.Join(dir, "README.md"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, "off.py.disabled"), nil, 0o644)
	os.MkdirAll(filepath.Join(dir, "c"), 0o755)
	os.WriteFile(filepath.Join(dir, "c", "extension.json"), []byte(`{"command":"node","args":["main.js"]}`), 0o644)
	os.MkdirAll(filepath.Join(dir, "d"), 0o755)
	os.WriteFile(filepath.Join(dir, "d", "index.js"), nil, 0o644)

	specs, errs := Discover(dir)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	got := map[string]ProcessSpec{}
	for _, s := range specs {
		got[s.Name] = s
	}
	if len(got) != 4 || got["a"].Command != "python3" || got["b"].Command != filepath.Join(dir, "b") ||
		got["c"].Command != "node" || got["c"].Dir != filepath.Join(dir, "c") || got["d"].Command != "node" {
		t.Fatalf("specs: %+v", specs)
	}
}
