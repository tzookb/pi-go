package extension

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/tzookb/pi-go/agent"
	"github.com/zendev-sh/goai/provider"
)

// Factory initializes an extension. It runs once at startup; register everything here.
// Long-lived resources should be released in a session_shutdown handler.
type Factory func(api *API) error

var (
	registryMu sync.Mutex
	registry   = map[string]Factory{}
)

// Register adds a compiled-in extension. Call it from an init func:
//
//	func init() { extension.Register("my-ext", func(pi *extension.API) error { ... }) }
func Register(name string, f Factory) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, dup := registry[name]; dup {
		panic("extension: duplicate registration of " + name)
	}
	registry[name] = f
}

// Registered returns compiled-in extensions sorted by name.
func Registered() []Source {
	registryMu.Lock()
	defer registryMu.Unlock()
	out := make([]Source, 0, len(registry))
	for name, f := range registry {
		out = append(out, Source{Name: name, Factory: f, Origin: "builtin:" + name})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Source is an extension to load.
type Source struct {
	Name    string
	Factory Factory
	// Origin is "builtin:<name>", a file path, or a config entry, for error messages.
	Origin string
}

// Extension is a loaded extension and everything it registered.
type Extension struct {
	Name      string
	Origin    string
	handlers  map[string][]any
	tools     []agent.Tool
	commands  []Command
	flags     []Flag
	providers map[string]ProviderFactory
	renderers map[string]MessageRenderer
	closers   []func()
}

// API is the object handed to a Factory (pi's ExtensionAPI). Registration methods may only be
// called during the factory; action methods (SendMessage, SetActiveTools, ...) work any time
// after startup.
type API struct {
	ext    *Extension
	runner *Runner
}

// Name of the extension.
func (a *API) Name() string { return a.ext.Name }

func (a *API) on(event string, h any) {
	a.ext.handlers[event] = append(a.ext.handlers[event], h)
}

// Typed handler signatures. Returning a nil result means "no change".
type (
	Notify[E any]           func(ctx context.Context, e *E, c *Context) error
	Transform[E any, R any] func(ctx context.Context, e *E, c *Context) (*R, error)
)

func (a *API) OnSessionStart(h Notify[SessionStartEvent])       { a.on(EventSessionStart, h) }
func (a *API) OnSessionShutdown(h Notify[SessionShutdownEvent]) { a.on(EventSessionShutdown, h) }
func (a *API) OnInput(h Transform[InputEvent, InputResult])     { a.on(EventInput, h) }
func (a *API) OnBeforeAgentStart(h Transform[BeforeAgentStartEvent, BeforeAgentStartResult]) {
	a.on(EventBeforeAgentStart, h)
}
func (a *API) OnAgentStart(h Notify[AgentStartEvent])             { a.on(EventAgentStart, h) }
func (a *API) OnAgentEnd(h Notify[AgentEndEvent])                 { a.on(EventAgentEnd, h) }
func (a *API) OnTurnStart(h Notify[TurnStartEvent])               { a.on(EventTurnStart, h) }
func (a *API) OnTurnEnd(h Transform[TurnEndEvent, TurnEndResult]) { a.on(EventTurnEnd, h) }
func (a *API) OnMessageStart(h Notify[MessageEvent])              { a.on(EventMessageStart, h) }
func (a *API) OnMessageUpdate(h Notify[MessageEvent])             { a.on(EventMessageUpdate, h) }
func (a *API) OnMessageEnd(h Notify[MessageEvent])                { a.on(EventMessageEnd, h) }
func (a *API) OnToolExecutionStart(h Notify[ToolExecutionEvent])  { a.on(EventToolExecutionStart, h) }
func (a *API) OnToolExecutionUpdate(h Notify[ToolExecutionEvent]) { a.on(EventToolExecutionUpdate, h) }
func (a *API) OnToolExecutionEnd(h Notify[ToolExecutionEvent])    { a.on(EventToolExecutionEnd, h) }
func (a *API) OnContext(h Transform[ContextEvent, ContextResult]) { a.on(EventContext, h) }
func (a *API) OnBeforeProviderRequest(h Notify[BeforeProviderRequestEvent]) {
	a.on(EventBeforeProviderRequest, h)
}
func (a *API) OnToolCall(h Transform[ToolCallEvent, ToolCallResult])       { a.on(EventToolCall, h) }
func (a *API) OnToolResult(h Transform[ToolResultEvent, ToolResultResult]) { a.on(EventToolResult, h) }
func (a *API) OnModelSelect(h Notify[ModelSelectEvent])                    { a.on(EventModelSelect, h) }
func (a *API) OnThinkingLevelSelect(h Notify[ThinkingLevelSelectEvent]) {
	a.on(EventThinkingLevelSelect, h)
}

// RegisterTool adds a tool the model can call. A tool with a built-in's name replaces it.
// Registered tools are active by default.
func (a *API) RegisterTool(t agent.Tool) {
	if t.Label == "" {
		t.Label = t.Name
	}
	a.ext.tools = append(a.ext.tools, t)
}

// RegisterCommand adds a slash command (/name args).
func (a *API) RegisterCommand(c Command) { a.ext.commands = append(a.ext.commands, c) }

// RegisterFlag adds a CLI flag (--name). Read it with GetFlag after startup.
func (a *API) RegisterFlag(f Flag) {
	if f.Type == "" {
		f.Type = "bool"
	}
	a.ext.flags = append(a.ext.flags, f)
}

// GetFlag returns a flag value (bool or string), or nil if unknown.
func (a *API) GetFlag(name string) any { return a.runner.flagValue(name) }

// RegisterProvider adds a provider usable as "provider": name in config.
func (a *API) RegisterProvider(name string, f ProviderFactory) { a.ext.providers[name] = f }

// RegisterMessageRenderer controls how custom messages of customType print in the terminal.
func (a *API) RegisterMessageRenderer(customType string, r MessageRenderer) {
	a.ext.renderers[customType] = r
}

// OnClose registers cleanup run at shutdown after session_shutdown handlers.
func (a *API) OnClose(f func()) { a.ext.closers = append(a.ext.closers, f) }

// SendMessage delivers a custom message. While idle without TriggerTurn it is only appended;
// with TriggerTurn it starts a run. While streaming it is steered or queued per DeliverAs.
// DeliverNextTurn holds it until the next user prompt.
func (a *API) SendMessage(m CustomMessage, opts SendOptions) error {
	h, err := a.runner.hostOrErr()
	if err != nil {
		return err
	}
	return h.SendMessage(m, opts)
}

// SendUserMessage sends text as if the user typed it. While streaming, deliverAs is required.
func (a *API) SendUserMessage(text string, deliverAs DeliverAs) error {
	h, err := a.runner.hostOrErr()
	if err != nil {
		return err
	}
	return h.SendUserMessage(text, deliverAs)
}

// ActiveTools returns the names of tools sent to the model.
func (a *API) ActiveTools() []string { return a.runner.host.ActiveTools() }

// SetActiveTools selects which registered tools are sent to the model.
func (a *API) SetActiveTools(names []string) error { return a.runner.host.SetActiveTools(names) }

// AllTools lists every registered tool.
func (a *API) AllTools() []ToolInfo { return a.runner.host.AllTools() }

// Commands lists every registered command.
func (a *API) Commands() []CommandInfo { return a.runner.host.Commands() }

// SetModel switches the model for future turns and emits model_select.
func (a *API) SetModel(m provider.LanguageModel) error { return a.runner.host.SetModel(m) }

// SetThinkingLevel changes the thinking level and emits thinking_level_select.
func (a *API) SetThinkingLevel(l agent.ThinkingLevel) { a.runner.host.SetThinkingLevel(l) }

// Context returns a handler context for use outside handlers (e.g. from a goroutine).
func (a *API) Context() *Context { return a.runner.context(a.ext.Name) }

func (r *Runner) hostOrErr() (Host, error) {
	if r.host == nil {
		return nil, fmt.Errorf("extension API action used before the session started")
	}
	return r.host, nil
}
