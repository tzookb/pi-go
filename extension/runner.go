package extension

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime/debug"
	"sync"

	"github.com/tzookb/pi-go/agent"
)

// Runner owns loaded extensions and dispatches events to them.
type Runner struct {
	exts []*Extension
	host Host
	ui   UI

	mu         sync.RWMutex
	flagValues map[string]any
	onError    []func(ErrorEvent)
	closed     bool
}

// NewRunner creates an empty runner. Load extensions, then Bind the host.
func NewRunner() *Runner {
	return &Runner{ui: NoUI{}, flagValues: map[string]any{}}
}

// Load runs each factory. A failing factory is reported and skipped; the rest still load.
func (r *Runner) Load(sources []Source) []error {
	var errs []error
	for _, s := range sources {
		ext := &Extension{
			Name: s.Name, Origin: s.Origin,
			handlers:  map[string][]any{},
			providers: map[string]ProviderFactory{},
			renderers: map[string]MessageRenderer{},
		}
		api := &API{ext: ext, runner: r}
		err := func() (err error) {
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("panic: %v", p)
				}
			}()
			return s.Factory(api)
		}()
		if err != nil {
			errs = append(errs, fmt.Errorf("extension %s (%s) failed to load: %w", s.Name, s.Origin, err))
			for _, c := range ext.closers {
				c()
			}
			continue
		}
		r.exts = append(r.exts, ext)
	}
	return errs
}

// Bind attaches the host and UI. Call once the session exists.
func (r *Runner) Bind(h Host, ui UI) {
	r.host = h
	if ui != nil {
		r.ui = ui
	}
}

// SetUI replaces the UI (e.g. when the CLI switches modes).
func (r *Runner) SetUI(ui UI) { r.ui = ui }

// Extensions returns loaded extensions in load order.
func (r *Runner) Extensions() []*Extension { return r.exts }

// OnError registers a listener for handler failures. With no listener, errors go to stderr.
func (r *Runner) OnError(f func(ErrorEvent)) {
	r.mu.Lock()
	r.onError = append(r.onError, f)
	r.mu.Unlock()
}

func (r *Runner) reportError(ext, event string, err error) {
	r.mu.RLock()
	ls := r.onError
	r.mu.RUnlock()
	e := ErrorEvent{Extension: ext, Event: event, Err: err}
	if len(ls) == 0 {
		fmt.Fprintf(os.Stderr, "extension %s: %s handler failed: %v\n", ext, event, err)
	}
	for _, l := range ls {
		l(e)
	}
}

// SetFlagValues stores parsed values of extension flags.
func (r *Runner) SetFlagValues(v map[string]any) {
	r.mu.Lock()
	for k, x := range v {
		r.flagValues[k] = x
	}
	r.mu.Unlock()
}

func (r *Runner) flagValue(name string) any {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if v, ok := r.flagValues[name]; ok {
		return v
	}
	for _, e := range r.exts {
		for _, f := range e.flags {
			if f.Name == name {
				return f.Default
			}
		}
	}
	return nil
}

func (r *Runner) context(ext string) *Context {
	return &Context{host: r.host, ui: r.ui, Extension: ext}
}

// RegisteredTool pairs a tool with the extension that registered it.
type RegisteredTool struct {
	Tool      agent.Tool
	Extension string
}

// Tools returns every extension tool in load order.
func (r *Runner) Tools() []RegisteredTool {
	var out []RegisteredTool
	for _, e := range r.exts {
		for _, t := range e.tools {
			out = append(out, RegisteredTool{Tool: r.wrapTool(e.Name, t), Extension: e.Name})
		}
	}
	return out
}

// wrapTool recovers panics so a broken extension tool cannot crash the agent.
func (r *Runner) wrapTool(ext string, t agent.Tool) agent.Tool {
	exec := t.Execute
	t.Execute = func(ctx context.Context, id string, args json.RawMessage, onUpdate func(agent.ToolResult)) (res agent.ToolResult, err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("extension %s tool %s panicked: %v", ext, t.Name, p)
			}
		}()
		return exec(ctx, id, args, onUpdate)
	}
	return t
}

// RegisteredCommand pairs a command with its extension.
type RegisteredCommand struct {
	Command   Command
	Extension string
}

// Commands returns every extension command; later registrations of a name win.
func (r *Runner) Commands() []RegisteredCommand {
	var out []RegisteredCommand
	for _, e := range r.exts {
		for _, c := range e.commands {
			out = append(out, RegisteredCommand{Command: c, Extension: e.Name})
		}
	}
	return out
}

// RunCommand executes a command by name with panic isolation.
func (r *Runner) RunCommand(ctx context.Context, rc RegisteredCommand, args string) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("command /%s panicked: %v", rc.Command.Name, p)
		}
	}()
	return rc.Command.Handler(ctx, args, r.context(rc.Extension))
}

// Flags returns every registered flag.
func (r *Runner) Flags() []Flag {
	var out []Flag
	for _, e := range r.exts {
		out = append(out, e.flags...)
	}
	return out
}

// Provider returns a provider factory by name (last registration wins).
func (r *Runner) Provider(name string) (ProviderFactory, bool) {
	var f ProviderFactory
	for _, e := range r.exts {
		if p, ok := e.providers[name]; ok {
			f = p
		}
	}
	return f, f != nil
}

// Renderer returns a message renderer for a custom type.
func (r *Runner) Renderer(customType string) (MessageRenderer, bool) {
	var f MessageRenderer
	for _, e := range r.exts {
		if p, ok := e.renderers[customType]; ok {
			f = p
		}
	}
	return f, f != nil
}

// HasHandlers reports whether any extension listens to event.
func (r *Runner) HasHandlers(event string) bool {
	for _, e := range r.exts {
		if len(e.handlers[event]) > 0 {
			return true
		}
	}
	return false
}

type handlerRef struct {
	ext string
	h   any
}

func (r *Runner) handlers(event string) []handlerRef {
	var out []handlerRef
	for _, e := range r.exts {
		for _, h := range e.handlers[event] {
			out = append(out, handlerRef{e.Name, h})
		}
	}
	return out
}

func protect(err *error, event string) {
	if p := recover(); p != nil {
		*err = fmt.Errorf("panic in %s handler: %v\n%s", event, p, debug.Stack())
	}
}

func callNotify[E any](ctx context.Context, h any, e *E, c *Context, event string) (err error) {
	defer protect(&err, event)
	return h.(Notify[E])(ctx, e, c)
}

func callTransform[E, R any](ctx context.Context, h any, e *E, c *Context, event string) (res *R, err error) {
	defer protect(&err, event)
	return h.(Transform[E, R])(ctx, e, c)
}

func emitNotify[E any](ctx context.Context, r *Runner, event string, e *E) {
	for _, hr := range r.handlers(event) {
		if err := callNotify(ctx, hr.h, e, r.context(hr.ext), event); err != nil {
			r.reportError(hr.ext, event, err)
		}
	}
}

// EmitSessionStart notifies extensions that the session is ready.
func (r *Runner) EmitSessionStart(ctx context.Context, reason string) {
	emitNotify(ctx, r, EventSessionStart, &SessionStartEvent{Type: EventSessionStart, Reason: reason})
}

// Shutdown emits session_shutdown once and runs closers.
func (r *Runner) Shutdown(ctx context.Context) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.mu.Unlock()
	emitNotify(ctx, r, EventSessionShutdown, &SessionShutdownEvent{Type: EventSessionShutdown})
	for i := len(r.exts) - 1; i >= 0; i-- {
		for _, c := range r.exts[i].closers {
			func() {
				defer func() { _ = recover() }()
				c()
			}()
		}
	}
}

// EmitInput runs input handlers: transforms chain, handled short-circuits.
func (r *Runner) EmitInput(ctx context.Context, text string, source InputSource, streaming string) InputResult {
	cur := text
	for _, hr := range r.handlers(EventInput) {
		e := &InputEvent{Type: EventInput, Text: cur, Source: source, StreamingBehavior: streaming}
		res, err := callTransform[InputEvent, InputResult](ctx, hr.h, e, r.context(hr.ext), EventInput)
		if err != nil {
			r.reportError(hr.ext, EventInput, err)
			continue
		}
		if res == nil {
			continue
		}
		switch res.Action {
		case InputHandled:
			return *res
		case InputTransform:
			cur = res.Text
		}
	}
	if cur != text {
		return InputResult{Action: InputTransform, Text: cur}
	}
	return InputResult{Action: InputContinue}
}

// EmitBeforeAgentStart collects injected messages and the final system prompt.
func (r *Runner) EmitBeforeAgentStart(ctx context.Context, prompt, systemPrompt string) ([]CustomMessage, string) {
	var msgs []CustomMessage
	cur := systemPrompt
	for _, hr := range r.handlers(EventBeforeAgentStart) {
		e := &BeforeAgentStartEvent{Type: EventBeforeAgentStart, Prompt: prompt, SystemPrompt: cur}
		res, err := callTransform[BeforeAgentStartEvent, BeforeAgentStartResult](ctx, hr.h, e, r.context(hr.ext), EventBeforeAgentStart)
		if err != nil {
			r.reportError(hr.ext, EventBeforeAgentStart, err)
			continue
		}
		if res == nil {
			continue
		}
		if res.Message != nil {
			msgs = append(msgs, *res.Message)
		}
		if res.SystemPrompt != nil {
			cur = *res.SystemPrompt
		}
	}
	return msgs, cur
}

// EmitTurnEnd runs boundary handlers. Each sees the continuation proposed so far.
func (r *Runner) EmitTurnEnd(ctx context.Context, e TurnEndEvent) ([]CustomMessage, bool) {
	var msgs []CustomMessage
	e.Type = EventTurnEnd
	for _, hr := range r.handlers(EventTurnEnd) {
		ev := e
		res, err := callTransform[TurnEndEvent, TurnEndResult](ctx, hr.h, &ev, r.context(hr.ext), EventTurnEnd)
		if err != nil {
			r.reportError(hr.ext, EventTurnEnd, err)
			continue
		}
		if res == nil {
			continue
		}
		msgs = append(msgs, res.Messages...)
		if res.Continue != nil {
			e.Continue = *res.Continue
		}
	}
	return msgs, e.Continue
}

// EmitContext chains context handlers over a copy of the transcript.
func (r *Runner) EmitContext(ctx context.Context, msgs []agent.Message) []agent.Message {
	cur := append([]agent.Message(nil), msgs...)
	for _, hr := range r.handlers(EventContext) {
		e := &ContextEvent{Type: EventContext, Messages: append([]agent.Message(nil), cur...)}
		res, err := callTransform[ContextEvent, ContextResult](ctx, hr.h, e, r.context(hr.ext), EventContext)
		if err != nil {
			r.reportError(hr.ext, EventContext, err)
			continue
		}
		if res != nil && res.Messages != nil {
			cur = res.Messages
		}
	}
	return cur
}

// EmitBeforeProviderRequest lets handlers mutate the request in place.
func (r *Runner) EmitBeforeProviderRequest(ctx context.Context, model string, req *agent.StreamRequest) {
	emitNotify(ctx, r, EventBeforeProviderRequest, &BeforeProviderRequestEvent{Type: EventBeforeProviderRequest, Model: model, Request: req})
}

// EmitToolCall runs tool_call gates. Input mutations chain; the first block wins; a handler
// error blocks the call (fail closed).
func (r *Runner) EmitToolCall(ctx context.Context, e *ToolCallEvent) *ToolCallResult {
	e.Type = EventToolCall
	for _, hr := range r.handlers(EventToolCall) {
		res, err := callTransform[ToolCallEvent, ToolCallResult](ctx, hr.h, e, r.context(hr.ext), EventToolCall)
		if err != nil {
			r.reportError(hr.ext, EventToolCall, err)
			return &ToolCallResult{Block: true, Reason: fmt.Sprintf("Extension %s failed, blocking execution: %v", hr.ext, err)}
		}
		if res == nil {
			continue
		}
		if res.Input != nil {
			e.Input = res.Input
		}
		if res.Block {
			return res
		}
	}
	return nil
}

// EmitToolResult chains tool_result handlers. It returns nil when nothing changed.
func (r *Runner) EmitToolResult(ctx context.Context, e ToolResultEvent) *ToolResultResult {
	e.Type = EventToolResult
	modified := false
	for _, hr := range r.handlers(EventToolResult) {
		ev := e
		res, err := callTransform[ToolResultEvent, ToolResultResult](ctx, hr.h, &ev, r.context(hr.ext), EventToolResult)
		if err != nil {
			r.reportError(hr.ext, EventToolResult, err)
			continue
		}
		if res == nil {
			continue
		}
		if res.Content != nil {
			e.Content, modified = res.Content, true
		}
		if res.Details != nil {
			e.Details, modified = res.Details, true
		}
		if res.IsError != nil {
			e.IsError, modified = *res.IsError, true
		}
	}
	if !modified {
		return nil
	}
	isErr := e.IsError
	return &ToolResultResult{Content: e.Content, Details: e.Details, IsError: &isErr}
}

// EmitModelSelect notifies about a model change.
func (r *Runner) EmitModelSelect(ctx context.Context, model, previous, source string) {
	emitNotify(ctx, r, EventModelSelect, &ModelSelectEvent{Type: EventModelSelect, Model: model, Previous: previous, Source: source})
}

// EmitThinkingLevelSelect notifies about a thinking level change.
func (r *Runner) EmitThinkingLevelSelect(ctx context.Context, level, previous agent.ThinkingLevel) {
	emitNotify(ctx, r, EventThinkingLevelSelect, &ThinkingLevelSelectEvent{Type: EventThinkingLevelSelect, Level: level, Previous: previous})
}

// EmitAgentEvent maps a low-level agent event to the matching notification. turnIndex is
// supplied by the session, which counts turns per run.
func (r *Runner) EmitAgentEvent(ctx context.Context, ev agent.Event, turnIndex int) {
	switch ev.Type {
	case agent.EventAgentStart:
		emitNotify(ctx, r, EventAgentStart, &AgentStartEvent{Type: EventAgentStart})
	case agent.EventAgentEnd:
		emitNotify(ctx, r, EventAgentEnd, &AgentEndEvent{Type: EventAgentEnd, Messages: ev.Messages})
	case agent.EventTurnStart:
		emitNotify(ctx, r, EventTurnStart, &TurnStartEvent{Type: EventTurnStart, TurnIndex: turnIndex})
	case agent.EventMessageStart, agent.EventMessageUpdate, agent.EventMessageEnd:
		if !r.HasHandlers(ev.Type) || ev.Message == nil {
			return
		}
		emitNotify(ctx, r, ev.Type, &MessageEvent{Type: ev.Type, Message: *ev.Message, AssistantEvent: ev.AssistantEvent})
	case agent.EventToolExecutionStart, agent.EventToolExecutionUpd, agent.EventToolExecutionEnd:
		if !r.HasHandlers(ev.Type) {
			return
		}
		emitNotify(ctx, r, ev.Type, &ToolExecutionEvent{Type: ev.Type, ToolCallID: ev.ToolCallID, ToolName: ev.ToolName,
			Args: ev.Args, PartialResult: ev.PartialResult, Result: ev.Result, IsError: ev.IsError})
	}
}
