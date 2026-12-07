package extension

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/tzookb/pi-go/agent"
	"github.com/zendev-sh/goai/provider"
)

// ProtocolVersion of the process extension protocol (see PROTOCOL.md).
const ProtocolVersion = 1

// ProcessSpec describes an out-of-process extension.
type ProcessSpec struct {
	Name    string            `json:"name,omitempty"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Dir     string            `json:"dir,omitempty"`
	// Origin is where the spec came from (file path or "config"), for messages.
	Origin string `json:"-"`
}

type processInit struct {
	Name  string `json:"name"`
	Tools []struct {
		Name             string          `json:"name"`
		Label            string          `json:"label"`
		Description      string          `json:"description"`
		Parameters       json.RawMessage `json:"parameters"`
		PromptSnippet    string          `json:"promptSnippet"`
		PromptGuidelines []string        `json:"promptGuidelines"`
		ExecutionMode    string          `json:"executionMode"`
	} `json:"tools"`
	Commands []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"commands"`
	Flags []struct {
		Name        string `json:"name"`
		Type        string `json:"type"`
		Default     any    `json:"default"`
		Description string `json:"description"`
	} `json:"flags"`
	Events []string `json:"events"`
}

type wireToolResult struct {
	Content   agent.Parts `json:"content"`
	Text      string      `json:"text"`
	Details   any         `json:"details"`
	IsError   bool        `json:"isError"`
	Terminate bool        `json:"terminate"`
}

func (w wireToolResult) toResult() agent.ToolResult {
	content := w.Content
	if content == nil && w.Text != "" {
		content = []provider.Part{{Type: provider.PartText, Text: w.Text}}
	}
	return agent.ToolResult{Content: content, Details: w.Details, IsError: w.IsError, Terminate: w.Terminate}
}

// ProcessSource returns a Source that starts the process and bridges it to the API.
// cwd is sent in initialize and used as the default working directory.
func ProcessSource(spec ProcessSpec, cwd string) Source {
	name := spec.Name
	if name == "" {
		name = spec.Command
	}
	origin := spec.Origin
	if origin == "" {
		origin = strings.Join(append([]string{spec.Command}, spec.Args...), " ")
	}
	return Source{Name: name, Origin: origin, Factory: func(api *API) error {
		return startProcess(api, spec, cwd)
	}}
}

type processExt struct {
	api     *API
	conn    *rpcConn
	cmd     *exec.Cmd
	mu      sync.Mutex
	updates map[string]func(agent.ToolResult)
}

func startProcess(api *API, spec ProcessSpec, cwd string) error {
	cmd := exec.Command(spec.Command, spec.Args...)
	cmd.Dir = spec.Dir
	if cmd.Dir == "" {
		cmd.Dir = cwd
	}
	cmd.Env = os.Environ()
	cmd.Env = append(cmd.Env, "GOPI_EXTENSION=1", fmt.Sprintf("GOPI_PROTOCOL_VERSION=%d", ProtocolVersion))
	for k, v := range spec.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	p := &processExt{api: api, cmd: cmd, conn: newRPCConn(stdin), updates: map[string]func(agent.ToolResult){}}
	go p.pipeStderr(stderr)
	p.registerHostMethods()
	p.conn.start(stdout)

	kill := func() {
		_ = stdin.Close()
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var init processInit
	err = p.conn.call(ctx, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"cwd":             cwd,
		"name":            api.Name(),
	}, &init)
	if err != nil {
		kill()
		return fmt.Errorf("initialize: %w", err)
	}
	if init.Name != "" {
		api.ext.Name = init.Name
	}

	for _, t := range init.Tools {
		t := t
		if len(t.Parameters) == 0 {
			t.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		api.RegisterTool(agent.Tool{
			Name: t.Name, Label: t.Label, Description: t.Description, Parameters: t.Parameters,
			PromptSnippet: t.PromptSnippet, PromptGuidelines: t.PromptGuidelines,
			ExecutionMode: agent.ExecutionMode(t.ExecutionMode),
			Execute:       p.executeTool(t.Name),
		})
	}
	for _, c := range init.Commands {
		c := c
		api.RegisterCommand(Command{Name: c.Name, Description: c.Description,
			Handler: func(ctx context.Context, args string, _ *Context) error {
				return p.conn.call(ctx, "command/execute", map[string]any{"name": c.Name, "args": args}, nil)
			}})
	}
	for _, f := range init.Flags {
		api.RegisterFlag(Flag{Name: f.Name, Type: f.Type, Default: f.Default, Description: f.Description})
	}
	for _, ev := range init.Events {
		if err := p.subscribe(ev); err != nil {
			kill()
			return err
		}
	}
	api.OnClose(func() {
		_ = p.conn.notify("shutdown", nil)
		kill()
	})
	return nil
}

func (p *processExt) pipeStderr(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		fmt.Fprintf(os.Stderr, "[%s] %s\n", p.api.Name(), sc.Text())
	}
}

func (p *processExt) executeTool(name string) func(context.Context, string, json.RawMessage, func(agent.ToolResult)) (agent.ToolResult, error) {
	return func(ctx context.Context, id string, args json.RawMessage, onUpdate func(agent.ToolResult)) (agent.ToolResult, error) {
		if onUpdate != nil {
			p.mu.Lock()
			p.updates[id] = onUpdate
			p.mu.Unlock()
			defer func() {
				p.mu.Lock()
				delete(p.updates, id)
				p.mu.Unlock()
			}()
		}
		var res wireToolResult
		if err := p.conn.call(ctx, "tool/execute", map[string]any{"toolCallId": id, "name": name, "args": args}, &res); err != nil {
			return agent.ToolResult{}, err
		}
		return res.toResult(), nil
	}
}

// subscribe bridges one event name to the process. Gates and transforms are requests whose
// result is decoded into the event's result type; notifications are fire-and-forget.
func (p *processExt) subscribe(event string) error {
	a := p.api
	switch event {
	case EventSessionStart:
		a.OnSessionStart(requestNotify[SessionStartEvent](p, event, 30*time.Second))
	case EventSessionShutdown:
		a.OnSessionShutdown(requestNotify[SessionShutdownEvent](p, event, 5*time.Second))
	case EventInput:
		a.OnInput(requestTransform[InputEvent, InputResult](p, event))
	case EventBeforeAgentStart:
		a.OnBeforeAgentStart(requestTransform[BeforeAgentStartEvent, BeforeAgentStartResult](p, event))
	case EventTurnEnd:
		a.OnTurnEnd(requestTransform[TurnEndEvent, TurnEndResult](p, event))
	case EventContext:
		a.OnContext(requestTransform[ContextEvent, ContextResult](p, event))
	case EventToolCall:
		a.OnToolCall(requestTransform[ToolCallEvent, ToolCallResult](p, event))
	case EventToolResult:
		a.OnToolResult(requestTransform[ToolResultEvent, ToolResultResult](p, event))
	case EventBeforeProviderRequest:
		a.OnBeforeProviderRequest(func(ctx context.Context, e *BeforeProviderRequestEvent, c *Context) error {
			var res struct {
				SystemPrompt *string `json:"systemPrompt"`
			}
			payload := map[string]any{"type": e.Type, "model": e.Model, "systemPrompt": e.Request.SystemPrompt,
				"messageCount": len(e.Request.Messages)}
			if err := p.conn.call(ctx, "event", payload, &res); err != nil {
				return err
			}
			if res.SystemPrompt != nil {
				e.Request.SystemPrompt = *res.SystemPrompt
			}
			return nil
		})
	case EventAgentStart:
		a.OnAgentStart(notifyOnly[AgentStartEvent](p))
	case EventAgentEnd:
		a.OnAgentEnd(notifyOnly[AgentEndEvent](p))
	case EventTurnStart:
		a.OnTurnStart(notifyOnly[TurnStartEvent](p))
	case EventMessageStart:
		a.OnMessageStart(notifyOnly[MessageEvent](p))
	case EventMessageUpdate:
		a.OnMessageUpdate(notifyOnly[MessageEvent](p))
	case EventMessageEnd:
		a.OnMessageEnd(notifyOnly[MessageEvent](p))
	case EventToolExecutionStart:
		a.OnToolExecutionStart(notifyOnly[ToolExecutionEvent](p))
	case EventToolExecutionUpdate:
		a.OnToolExecutionUpdate(notifyOnly[ToolExecutionEvent](p))
	case EventToolExecutionEnd:
		a.OnToolExecutionEnd(notifyOnly[ToolExecutionEvent](p))
	case EventModelSelect:
		a.OnModelSelect(notifyOnly[ModelSelectEvent](p))
	case EventThinkingLevelSelect:
		a.OnThinkingLevelSelect(notifyOnly[ThinkingLevelSelectEvent](p))
	default:
		return fmt.Errorf("unknown event %q", event)
	}
	return nil
}

func notifyOnly[E any](p *processExt) Notify[E] {
	return func(_ context.Context, e *E, _ *Context) error { return p.conn.notify("event", e) }
}

func requestNotify[E any](p *processExt, event string, timeout time.Duration) Notify[E] {
	return func(ctx context.Context, e *E, _ *Context) error {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return p.conn.call(ctx, "event", e, nil)
	}
}

func requestTransform[E, R any](p *processExt, event string) Transform[E, R] {
	return func(ctx context.Context, e *E, _ *Context) (*R, error) {
		var raw json.RawMessage
		if err := p.conn.call(ctx, "event", e, &raw); err != nil {
			return nil, err
		}
		if len(raw) == 0 || string(raw) == "null" {
			return nil, nil
		}
		var r R
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, fmt.Errorf("bad %s result: %w", event, err)
		}
		return &r, nil
	}
}

// registerHostMethods exposes the API to the process.
func (p *processExt) registerHostMethods() {
	c := p.conn
	r := p.api.runner
	decode := func(raw json.RawMessage, v any) error {
		if len(raw) == 0 {
			return nil
		}
		return json.Unmarshal(raw, v)
	}
	ctxFor := func() *Context { return r.context(p.api.Name()) }
	host := func() (Host, error) { return r.hostOrErr() }

	c.notifications["tool/update"] = func(raw json.RawMessage) {
		var u struct {
			ToolCallID string `json:"toolCallId"`
			wireToolResult
		}
		if json.Unmarshal(raw, &u) != nil {
			return
		}
		p.mu.Lock()
		f := p.updates[u.ToolCallID]
		p.mu.Unlock()
		if f != nil {
			f(u.toResult())
		}
	}
	c.notifications["log"] = func(raw json.RawMessage) {
		var l struct{ Level, Message string }
		if json.Unmarshal(raw, &l) == nil {
			fmt.Fprintf(os.Stderr, "[%s] %s: %s\n", p.api.Name(), l.Level, l.Message)
		}
	}

	c.handlers["ui/notify"] = func(_ context.Context, raw json.RawMessage) (any, error) {
		var a struct{ Message, Level string }
		if err := decode(raw, &a); err != nil {
			return nil, err
		}
		if a.Level == "" {
			a.Level = string(NotifyInfo)
		}
		ctxFor().UI().Notify(a.Message, NotifyLevel(a.Level))
		return nil, nil
	}
	c.handlers["ui/confirm"] = func(ctx context.Context, raw json.RawMessage) (any, error) {
		var a struct{ Title, Message string }
		if err := decode(raw, &a); err != nil {
			return nil, err
		}
		ok, err := ctxFor().UI().Confirm(ctx, a.Title, a.Message)
		return map[string]any{"confirmed": ok}, err
	}
	c.handlers["ui/input"] = func(ctx context.Context, raw json.RawMessage) (any, error) {
		var a struct{ Title, Placeholder string }
		if err := decode(raw, &a); err != nil {
			return nil, err
		}
		v, err := ctxFor().UI().Input(ctx, a.Title, a.Placeholder)
		return map[string]any{"value": v}, err
	}
	c.handlers["ui/select"] = func(ctx context.Context, raw json.RawMessage) (any, error) {
		var a struct {
			Title   string   `json:"title"`
			Options []string `json:"options"`
		}
		if err := decode(raw, &a); err != nil {
			return nil, err
		}
		v, err := ctxFor().UI().Select(ctx, a.Title, a.Options)
		return map[string]any{"value": v}, err
	}
	c.handlers["ui/setStatus"] = func(_ context.Context, raw json.RawMessage) (any, error) {
		var a struct{ Key, Text string }
		if err := decode(raw, &a); err != nil {
			return nil, err
		}
		ctxFor().UI().SetStatus(a.Key, a.Text)
		return nil, nil
	}
	c.handlers["session/sendMessage"] = func(_ context.Context, raw json.RawMessage) (any, error) {
		var a struct {
			CustomMessage
			SendOptions
		}
		if err := decode(raw, &a); err != nil {
			return nil, err
		}
		h, err := host()
		if err != nil {
			return nil, err
		}
		return nil, h.SendMessage(a.CustomMessage, a.SendOptions)
	}
	c.handlers["session/sendUserMessage"] = func(_ context.Context, raw json.RawMessage) (any, error) {
		var a struct {
			Text      string    `json:"text"`
			DeliverAs DeliverAs `json:"deliverAs"`
		}
		if err := decode(raw, &a); err != nil {
			return nil, err
		}
		h, err := host()
		if err != nil {
			return nil, err
		}
		return nil, h.SendUserMessage(a.Text, a.DeliverAs)
	}
	simple := map[string]func(Host) any{
		"session/getActiveTools":  func(h Host) any { return map[string]any{"tools": h.ActiveTools()} },
		"session/getAllTools":     func(h Host) any { return map[string]any{"tools": h.AllTools()} },
		"session/getCommands":     func(h Host) any { return map[string]any{"commands": h.Commands()} },
		"session/getMessages":     func(h Host) any { return map[string]any{"messages": h.Messages()} },
		"session/getSystemPrompt": func(h Host) any { return map[string]any{"systemPrompt": h.SystemPrompt()} },
		"session/isIdle":          func(h Host) any { return map[string]any{"idle": h.IsIdle()} },
		"session/getModel": func(h Host) any {
			return map[string]any{"model": h.Model().ModelID(), "thinkingLevel": h.ThinkingLevel()}
		},
		"session/abort":    func(h Host) any { h.Abort(); return nil },
		"session/shutdown": func(h Host) any { h.Shutdown(); return nil },
	}
	for name, f := range simple {
		f := f
		c.handlers[name] = func(context.Context, json.RawMessage) (any, error) {
			h, err := host()
			if err != nil {
				return nil, err
			}
			return f(h), nil
		}
	}
	c.handlers["session/setActiveTools"] = func(_ context.Context, raw json.RawMessage) (any, error) {
		var a struct {
			Tools []string `json:"tools"`
		}
		if err := decode(raw, &a); err != nil {
			return nil, err
		}
		h, err := host()
		if err != nil {
			return nil, err
		}
		return nil, h.SetActiveTools(a.Tools)
	}
	c.handlers["session/setThinkingLevel"] = func(_ context.Context, raw json.RawMessage) (any, error) {
		var a struct {
			Level agent.ThinkingLevel `json:"level"`
		}
		if err := decode(raw, &a); err != nil {
			return nil, err
		}
		h, err := host()
		if err != nil {
			return nil, err
		}
		h.SetThinkingLevel(a.Level)
		return nil, nil
	}
	c.handlers["session/getFlag"] = func(_ context.Context, raw json.RawMessage) (any, error) {
		var a struct{ Name string }
		if err := decode(raw, &a); err != nil {
			return nil, err
		}
		return map[string]any{"value": r.flagValue(a.Name)}, nil
	}
}
