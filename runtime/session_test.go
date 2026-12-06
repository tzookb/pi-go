package runtime

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tzookb/pi-go/agent"
	"github.com/tzookb/pi-go/extension"
	"github.com/tzookb/pi-go/tools"
	"github.com/zendev-sh/goai/provider"
)

type fakeModel struct{}

func (fakeModel) ModelID() string { return "fake" }
func (fakeModel) DoGenerate(context.Context, provider.GenerateParams) (*provider.GenerateResult, error) {
	return nil, nil
}
func (fakeModel) DoStream(context.Context, provider.GenerateParams) (*provider.StreamResult, error) {
	return nil, nil
}

// script returns canned assistant messages and records each request.
type script struct {
	mu       sync.Mutex
	replies  []agent.Message
	requests []agent.StreamRequest
}

func (s *script) stream(ctx context.Context, _ provider.LanguageModel, req agent.StreamRequest, onEvent func(agent.StreamEvent)) agent.Message {
	s.mu.Lock()
	n := len(s.requests)
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	if n >= len(s.replies) {
		return agent.Message{Role: agent.RoleAssistant, StopReason: agent.StopError, ErrorMessage: "script exhausted"}
	}
	m := s.replies[n]
	m.Role = agent.RoleAssistant
	if m.StopReason == "" {
		m.StopReason = agent.StopStop
		if len(m.ToolCalls()) > 0 {
			m.StopReason = agent.StopToolUse
		}
	}
	onEvent(agent.StreamEvent{Type: "start", Partial: &agent.Message{Role: agent.RoleAssistant}})
	return m
}

func (s *script) req(i int) agent.StreamRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[i]
}

func text(t string) agent.Message {
	return agent.Message{Content: []provider.Part{{Type: provider.PartText, Text: t}}}
}

func call(id, name, args string) agent.Message {
	return agent.Message{Content: []provider.Part{{Type: provider.PartToolCall, ToolCallID: id, ToolName: name, ToolInput: json.RawMessage(args)}}}
}

func newSession(t *testing.T, sc *script, fs ...extension.Factory) *Session {
	t.Helper()
	r := extension.NewRunner()
	var srcs []extension.Source
	for i, f := range fs {
		srcs = append(srcs, extension.Source{Name: "ext" + string(rune('A'+i)), Factory: f, Origin: "test"})
	}
	if errs := r.Load(srcs); len(errs) > 0 {
		t.Fatal(errs)
	}
	r.OnError(func(e extension.ErrorEvent) { t.Logf("extension error: %s %s %v", e.Extension, e.Event, e.Err) })
	cwd := t.TempDir()
	s, err := New(Options{Cwd: cwd, Mode: "print", Model: fakeModel{}, BuiltinTools: tools.All(cwd),
		DefaultActive: []string{"read", "bash"}, Loop: agent.LoopConfig{Stream: sc.stream}, Runner: r})
	if err != nil {
		t.Fatal(err)
	}
	s.Start(context.Background())
	return s
}

func toolNames(ts []agent.Tool) string {
	var n []string
	for _, t := range ts {
		n = append(n, t.Name)
	}
	return strings.Join(n, ",")
}

func TestSessionExtensionTool(t *testing.T) {
	sc := &script{replies: []agent.Message{call("1", "shout", `{"text":"hi"}`), text("done")}}
	s := newSession(t, sc, func(pi *extension.API) error {
		pi.RegisterTool(agent.Tool{Name: "shout", PromptSnippet: "Shout text",
			Parameters: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`),
			Execute: func(_ context.Context, _ string, raw json.RawMessage, _ func(agent.ToolResult)) (agent.ToolResult, error) {
				var a struct{ Text string }
				_ = json.Unmarshal(raw, &a)
				return agent.TextResult(strings.ToUpper(a.Text), nil), nil
			}})
		return nil
	})
	if err := s.Submit(context.Background(), "go", extension.SourcePrint, false); err != nil {
		t.Fatal(err)
	}
	if got := toolNames(sc.req(0).Tools); got != "read,bash,shout" {
		t.Fatalf("active tools: %s", got)
	}
	if !strings.Contains(sc.req(0).SystemPrompt, "- shout: Shout text") {
		t.Fatal("extension tool missing from system prompt")
	}
	msgs := s.Messages()
	if msgs[2].Text() != "HI" {
		t.Fatalf("tool result: %+v", msgs[2])
	}
}

func TestSessionGatesAndTransforms(t *testing.T) {
	sc := &script{replies: []agent.Message{call("1", "bash", `{"command":"rm -rf /"}`), text("ok")}}
	var seenTurnEnd, seenToolEnd bool
	s := newSession(t, sc, func(pi *extension.API) error {
		pi.OnInput(func(_ context.Context, e *extension.InputEvent, _ *extension.Context) (*extension.InputResult, error) {
			return &extension.InputResult{Action: extension.InputTransform, Text: e.Text + "!"}, nil
		})
		pi.OnBeforeAgentStart(func(_ context.Context, e *extension.BeforeAgentStartEvent, _ *extension.Context) (*extension.BeforeAgentStartResult, error) {
			sp := "CUSTOM"
			return &extension.BeforeAgentStartResult{SystemPrompt: &sp, Message: &extension.CustomMessage{CustomType: "ctx", Content: "extra context"}}, nil
		})
		pi.OnToolCall(func(_ context.Context, e *extension.ToolCallEvent, c *extension.Context) (*extension.ToolCallResult, error) {
			if strings.Contains(string(e.Input), "rm -rf") {
				return &extension.ToolCallResult{Block: true, Reason: "blocked " + c.Mode()}, nil
			}
			return nil, nil
		})
		pi.OnTurnEnd(func(context.Context, *extension.TurnEndEvent, *extension.Context) (*extension.TurnEndResult, error) {
			seenTurnEnd = true
			return nil, nil
		})
		pi.OnToolExecutionEnd(func(context.Context, *extension.ToolExecutionEvent, *extension.Context) error {
			seenToolEnd = true
			return nil
		})
		pi.OnBeforeProviderRequest(func(_ context.Context, e *extension.BeforeProviderRequestEvent, _ *extension.Context) error {
			e.Request.Options.MaxOutputTokens = 123
			return nil
		})
		return nil
	})
	if err := s.Submit(context.Background(), "hello", extension.SourcePrint, false); err != nil {
		t.Fatal(err)
	}
	r0 := sc.req(0)
	if r0.SystemPrompt != "CUSTOM" || r0.Options.MaxOutputTokens != 123 {
		t.Fatalf("system prompt / provider request hooks: %q %d", r0.SystemPrompt, r0.Options.MaxOutputTokens)
	}
	// user "hello!" then the custom message as a user message.
	if len(r0.Messages) != 2 || r0.Messages[0].Content[0].Text != "hello!" || r0.Messages[1].Role != provider.RoleUser || r0.Messages[1].Content[0].Text != "extra context" {
		t.Fatalf("messages: %+v", r0.Messages)
	}
	res := s.Messages()[3]
	if res.Role != agent.RoleToolResult || !res.IsError || res.Text() != "blocked print" {
		t.Fatalf("tool_call block: %+v", res)
	}
	if !seenTurnEnd || !seenToolEnd {
		t.Fatal("observational events not delivered")
	}
}

func TestSessionCommandsAndMessages(t *testing.T) {
	sc := &script{replies: []agent.Message{text("first"), text("triggered"), text("second")}}
	var api *extension.API
	ran := ""
	s := newSession(t, sc, func(pi *extension.API) error {
		api = pi
		pi.RegisterCommand(extension.Command{Name: "note", Description: "d", Handler: func(_ context.Context, args string, c *extension.Context) error {
			ran = args
			return pi.SendMessage(extension.CustomMessage{CustomType: "note", Content: "remember " + args}, extension.SendOptions{DeliverAs: extension.DeliverNextTurn})
		}})
		return nil
	})
	ctx := context.Background()
	if err := s.Submit(ctx, "/note blue", extension.SourcePrint, false); err != nil || ran != "blue" {
		t.Fatalf("command: %v %q", err, ran)
	}
	if len(sc.requests) != 0 {
		t.Fatal("command must not start a run")
	}
	if err := s.Submit(ctx, "hi", extension.SourcePrint, false); err != nil {
		t.Fatal(err)
	}
	if got := sc.req(0).Messages[0].Content[0].Text; got != "remember blue" {
		t.Fatalf("nextTurn message should precede prompt, got %q", got)
	}

	// triggerTurn while idle starts a background run.
	idle := make(chan struct{}, 4)
	s.OnIdle(func() { idle <- struct{}{} })
	if err := api.SendMessage(extension.CustomMessage{CustomType: "ping", Content: "wake up"}, extension.SendOptions{TriggerTurn: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-idle:
	case <-time.After(5 * time.Second):
		t.Fatal("triggered run did not finish")
	}
	msgs := s.Messages()
	if last := msgs[len(msgs)-1]; last.Text() != "triggered" {
		t.Fatalf("got %+v", last)
	}

	// SetActiveTools via the API.
	if err := api.SetActiveTools([]string{"read"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Submit(ctx, "again", extension.SourcePrint, false); err != nil {
		t.Fatal(err)
	}
	if got := toolNames(sc.req(2).Tools); got != "read" {
		t.Fatalf("tools after SetActiveTools: %s", got)
	}
	if err := api.SetActiveTools([]string{"nope"}); err == nil {
		t.Fatal("unknown tool must error")
	}
}

func TestTurnEndContinue(t *testing.T) {
	sc := &script{replies: []agent.Message{text("draft"), text("final")}}
	s := newSession(t, sc, func(pi *extension.API) error {
		pi.OnTurnEnd(func(_ context.Context, e *extension.TurnEndEvent, _ *extension.Context) (*extension.TurnEndResult, error) {
			if e.Message.Text() != "draft" {
				return nil, nil
			}
			yes := true
			return &extension.TurnEndResult{Continue: &yes, Messages: []extension.CustomMessage{{CustomType: "review", Content: "Improve it."}}}, nil
		})
		return nil
	})
	if err := s.Submit(context.Background(), "write", extension.SourcePrint, false); err != nil {
		t.Fatal(err)
	}
	if len(sc.requests) != 2 {
		t.Fatalf("want 2 requests, got %d", len(sc.requests))
	}
	last := sc.req(1).Messages
	if last[len(last)-1].Content[0].Text != "Improve it." {
		t.Fatalf("injected message missing: %+v", last[len(last)-1])
	}
}

func TestProcessExtension(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	_, file, _, _ := goruntime.Caller(0)
	guard := filepath.Join(filepath.Dir(file), "..", "examples", "process", "guard.py")
	spec, err := extension.SpecForPath(guard)
	if err != nil {
		t.Fatal(err)
	}
	sc := &script{replies: []agent.Message{
		call("1", "count_words", `{"path":"words.txt"}`),
		call("2", "bash", `{"command":"git push origin main"}`),
		text("done"),
	}}
	r := extension.NewRunner()
	cwd := t.TempDir()
	if errs := r.Load([]extension.Source{extension.ProcessSource(spec, cwd)}); len(errs) > 0 {
		t.Fatal(errs)
	}
	var extErrs []string
	r.OnError(func(e extension.ErrorEvent) { extErrs = append(extErrs, e.Event+": "+e.Err.Error()) })
	if err := writeFile(filepath.Join(cwd, "words.txt"), "one two three\nfour five\n"); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{Cwd: cwd, Mode: "print", Model: fakeModel{}, BuiltinTools: tools.All(cwd),
		DefaultActive: []string{"bash"}, Loop: agent.LoopConfig{Stream: sc.stream}, Runner: r})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s.Start(ctx)
	defer s.Close(ctx)

	if got := toolNames(s.Agent().Tools()); got != "bash,count_words" {
		t.Fatalf("tools: %s", got)
	}
	if err := s.Submit(ctx, "?? count", extension.SourcePrint, false); err != nil {
		t.Fatal(err)
	}
	if got := sc.req(0).Messages[0].Content[0].Text; got != "count\n\nAnswer in one sentence." {
		t.Fatalf("input transform: %q", got)
	}
	msgs := s.Messages()
	if msgs[2].Text() != "words.txt: 5 words" {
		t.Fatalf("process tool: %+v", msgs[2])
	}
	// No UI in print mode: confirm returns false, so git push is blocked.
	if msgs[4].Role != agent.RoleToolResult || !msgs[4].IsError || msgs[4].Text() != "User declined git push" {
		t.Fatalf("process gate: %+v", msgs[4])
	}
	if err := s.Submit(ctx, "/guard", extension.SourcePrint, false); err != nil {
		t.Fatal(err)
	}
	if len(extErrs) > 0 {
		t.Fatalf("extension errors: %v", extErrs)
	}
}

func writeFile(p, s string) error { return os.WriteFile(p, []byte(s), 0o644) }
