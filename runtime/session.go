// Package runtime is pi-go's AgentSession: it owns the agent, the tool registry, the system
// prompt and the extension runner, and wires extension hooks into the agent loop.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/tzookb/pi-go/agent"
	"github.com/tzookb/pi-go/extension"
	"github.com/tzookb/pi-go/prompt"
	"github.com/zendev-sh/goai/provider"
)

// ErrBusy is returned when an action needs an idle session.
var ErrBusy = errors.New("session is busy")

// Command is a session-level slash command (built-in or from an extension).
type Command struct {
	Name        string
	Description string
	Source      string
	Run         func(ctx context.Context, args string) error
}

// Options configure a Session.
type Options struct {
	Cwd   string
	Mode  string // interactive | print | json
	Model provider.LanguageModel
	// BuiltinTools are all built-in tools; DefaultActive names the ones active at start
	// (empty: all of them). Extension tools are always active at start.
	BuiltinTools  []agent.Tool
	DefaultActive []string
	ThinkingLevel agent.ThinkingLevel
	SteeringMode  agent.QueueMode
	FollowUpMode  agent.QueueMode
	Loop          agent.LoopConfig
	Prompt        prompt.Options // Tools and Cwd are filled in by the session
	Runner        *extension.Runner
	UI            extension.UI
}

type toolEntry struct {
	tool   agent.Tool
	source string
}

// Session is the runtime that front-ends (CLI, tests, embedders) talk to.
type Session struct {
	opts   Options
	agent  *agent.Agent
	runner *extension.Runner
	ui     extension.UI

	mu         sync.Mutex
	tools      map[string]toolEntry
	toolOrder  []string
	active     []string
	commands   map[string]Command
	nextTurn   []agent.Message
	afterRun   []agent.Message
	busy       bool
	turnIndex  int
	lastPrompt string

	listeners []func(agent.Event)
	idle      []func()
	done      chan struct{}
	doneOnce  sync.Once
	wg        sync.WaitGroup
}

// New builds a session. Extensions must already be loaded into opts.Runner.
func New(opts Options) (*Session, error) {
	if opts.Model == nil {
		return nil, errors.New("no model configured")
	}
	if opts.Runner == nil {
		opts.Runner = extension.NewRunner()
	}
	if opts.UI == nil {
		opts.UI = extension.NoUI{}
	}
	s := &Session{
		opts: opts, runner: opts.Runner, ui: opts.UI,
		tools: map[string]toolEntry{}, commands: map[string]Command{},
		done: make(chan struct{}),
	}
	for _, t := range opts.BuiltinTools {
		s.addTool(t, "builtin")
	}
	active := opts.DefaultActive
	if len(active) == 0 {
		for _, t := range opts.BuiltinTools {
			active = append(active, t.Name)
		}
	}
	for _, rt := range s.runner.Tools() {
		s.addTool(rt.Tool, rt.Extension)
		active = append(active, rt.Tool.Name)
	}
	for _, rc := range s.runner.Commands() {
		rc := rc
		s.commands[rc.Command.Name] = Command{Name: rc.Command.Name, Description: rc.Command.Description, Source: rc.Extension,
			Run: func(ctx context.Context, args string) error { return s.runner.RunCommand(ctx, rc, args) }}
	}

	loop := opts.Loop
	loop.BeforeToolCall = s.beforeToolCall(loop.BeforeToolCall)
	loop.AfterToolCall = s.afterToolCall(loop.AfterToolCall)
	loop.TransformContext = s.transformContext(loop.TransformContext)
	loop.FinishTurn = s.finishTurn(loop.FinishTurn)
	loop.Stream = s.stream(loop.Stream)
	if loop.ConvertToLLM == nil {
		loop.ConvertToLLM = ConvertToLLM
	}
	s.agent = agent.New(agent.Options{
		Model: opts.Model, ThinkingLevel: opts.ThinkingLevel,
		SteeringMode: opts.SteeringMode, FollowUpMode: opts.FollowUpMode, Loop: loop,
	})
	if err := s.SetActiveTools(dedupe(active)); err != nil {
		return nil, err
	}
	s.agent.Subscribe(s.onAgentEvent)
	s.runner.Bind(s, s.ui)
	return s, nil
}

func dedupe(names []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

func (s *Session) addTool(t agent.Tool, source string) {
	if _, ok := s.tools[t.Name]; !ok {
		s.toolOrder = append(s.toolOrder, t.Name)
	}
	s.tools[t.Name] = toolEntry{tool: t, source: source}
}

// Start emits session_start. Call once after construction (and after the UI is attached).
func (s *Session) Start(ctx context.Context) { s.runner.EmitSessionStart(ctx, "startup") }

// Agent exposes the underlying agent.
func (s *Session) Agent() *agent.Agent { return s.agent }

// Runner exposes the extension runner.
func (s *Session) Runner() *extension.Runner { return s.runner }

// Subscribe receives every agent event after extensions saw it.
func (s *Session) Subscribe(f func(agent.Event)) {
	s.mu.Lock()
	s.listeners = append(s.listeners, f)
	s.mu.Unlock()
}

// OnIdle is called whenever a run (including queued follow-ups) finishes.
func (s *Session) OnIdle(f func()) {
	s.mu.Lock()
	s.idle = append(s.idle, f)
	s.mu.Unlock()
}

// Done is closed when an extension or the front-end requests shutdown.
func (s *Session) Done() <-chan struct{} { return s.done }

// Close emits session_shutdown, stops extensions and waits for background runs.
func (s *Session) Close(ctx context.Context) {
	s.agent.Abort()
	s.wg.Wait()
	s.runner.Shutdown(ctx)
}

// RegisterCommand adds a built-in session command (front-ends use this for /help, /reset...).
// Extension commands with the same name take precedence.
func (s *Session) RegisterCommand(c Command) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.commands[c.Name]; exists {
		return
	}
	if c.Source == "" {
		c.Source = "builtin"
	}
	s.commands[c.Name] = c
}

func (s *Session) onAgentEvent(e agent.Event) {
	if e.Type == agent.EventAgentStart {
		s.mu.Lock()
		s.turnIndex = 0
		s.mu.Unlock()
	}
	s.mu.Lock()
	turn := s.turnIndex
	if e.Type == agent.EventTurnEnd {
		s.turnIndex++
	}
	ls := append([]func(agent.Event){}, s.listeners...)
	s.mu.Unlock()
	s.runner.EmitAgentEvent(context.Background(), e, turn)
	for _, l := range ls {
		l(e)
	}
}

// --- loop hooks -------------------------------------------------------------------------

func (s *Session) beforeToolCall(next func(context.Context, agent.ToolCallContext) *agent.BeforeToolCallResult) func(context.Context, agent.ToolCallContext) *agent.BeforeToolCallResult {
	return func(ctx context.Context, c agent.ToolCallContext) *agent.BeforeToolCallResult {
		e := &extension.ToolCallEvent{ToolCallID: c.ToolCall.ID, ToolName: c.ToolCall.Name, Input: c.Args}
		r := s.runner.EmitToolCall(ctx, e)
		if r != nil && r.Block {
			return &agent.BeforeToolCallResult{Block: true, Reason: r.Reason, Terminate: r.Terminate}
		}
		var out *agent.BeforeToolCallResult
		if string(e.Input) != string(c.Args) {
			out = &agent.BeforeToolCallResult{Args: e.Input}
			c.Args = e.Input
		}
		if next != nil {
			if r := next(ctx, c); r != nil {
				if r.Args == nil && out != nil {
					r.Args = out.Args
				}
				return r
			}
		}
		return out
	}
}

func (s *Session) afterToolCall(next func(context.Context, agent.ToolCallContext) *agent.AfterToolCallResult) func(context.Context, agent.ToolCallContext) *agent.AfterToolCallResult {
	return func(ctx context.Context, c agent.ToolCallContext) *agent.AfterToolCallResult {
		var out *agent.AfterToolCallResult
		if next != nil {
			out = next(ctx, c)
		}
		res := c.Result
		isErr := c.IsError
		if out != nil {
			if out.Content != nil {
				res.Content = out.Content
			}
			if out.Details != nil {
				res.Details = out.Details
			}
			if out.IsError != nil {
				isErr = *out.IsError
			}
		}
		r := s.runner.EmitToolResult(ctx, extension.ToolResultEvent{
			ToolCallID: c.ToolCall.ID, ToolName: c.ToolCall.Name, Input: c.Args,
			Content: res.Content, Details: res.Details, IsError: isErr,
		})
		if r == nil {
			return out
		}
		if out == nil {
			out = &agent.AfterToolCallResult{}
		}
		if r.Content != nil {
			out.Content = r.Content
		}
		if r.Details != nil {
			out.Details = r.Details
		}
		if r.IsError != nil {
			out.IsError = r.IsError
		}
		return out
	}
}

func (s *Session) transformContext(next func(context.Context, []agent.Message) []agent.Message) func(context.Context, []agent.Message) []agent.Message {
	return func(ctx context.Context, msgs []agent.Message) []agent.Message {
		if next != nil {
			msgs = next(ctx, msgs)
		}
		if !s.runner.HasHandlers(extension.EventContext) {
			return msgs
		}
		return s.runner.EmitContext(ctx, msgs)
	}
}

func (s *Session) finishTurn(next func(context.Context, agent.TurnContext) agent.TurnDecision) func(context.Context, agent.TurnContext) agent.TurnDecision {
	return func(ctx context.Context, t agent.TurnContext) agent.TurnDecision {
		decision := agent.TurnDefault
		if next != nil {
			decision = next(ctx, t)
		}
		if !s.runner.HasHandlers(extension.EventTurnEnd) {
			return decision
		}
		s.mu.Lock()
		idx := s.turnIndex
		s.mu.Unlock()
		msgs, cont := s.runner.EmitTurnEnd(ctx, extension.TurnEndEvent{
			TurnIndex: idx, Message: t.Message, ToolResults: t.ToolResults, Continue: decision == agent.TurnContinue,
		})
		// Error and aborted responses stay hard exits (pi semantics).
		if t.Message.StopReason == agent.StopError || t.Message.StopReason == agent.StopAborted {
			return decision
		}
		for _, m := range msgs {
			s.agent.Steer(m.ToMessage())
		}
		if cont && decision != agent.TurnEnd {
			return agent.TurnContinue
		}
		return decision
	}
}

func (s *Session) stream(next agent.StreamFn) agent.StreamFn {
	if next == nil {
		next = agent.GoaiStream
	}
	return func(ctx context.Context, model provider.LanguageModel, req agent.StreamRequest, onEvent func(agent.StreamEvent)) agent.Message {
		if s.runner.HasHandlers(extension.EventBeforeProviderRequest) {
			s.runner.EmitBeforeProviderRequest(ctx, model.ModelID(), &req)
		}
		return next(ctx, model, req, onEvent)
	}
}

// ConvertToLLM is the session converter: custom messages with content reach the model as user
// messages; everything else follows agent.DefaultConvertToLLM.
func ConvertToLLM(msgs []agent.Message) []provider.Message {
	conv := make([]agent.Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == agent.RoleCustom {
			if len(m.Content) == 0 {
				continue
			}
			m = agent.Message{Role: agent.RoleUser, Content: m.Content, Timestamp: m.Timestamp}
		}
		conv = append(conv, m)
	}
	return agent.DefaultConvertToLLM(conv)
}

// --- input & runs -------------------------------------------------------------------------

// Submit processes user input: slash commands, the input event, then a run. While a run is
// active, plain input is steered (or queued as a follow-up when followUp is true). It blocks
// until the run, including queued follow-ups, finishes.
func (s *Session) Submit(ctx context.Context, text string, source extension.InputSource, followUp bool) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if name, args, ok := parseCommand(text); ok {
		s.mu.Lock()
		cmd, found := s.commands[name]
		s.mu.Unlock()
		if found {
			return cmd.Run(ctx, args)
		}
	}
	s.mu.Lock()
	busy := s.busy
	s.mu.Unlock()
	streaming := ""
	if busy {
		streaming = "steer"
		if followUp {
			streaming = "followUp"
		}
	}
	res := s.runner.EmitInput(ctx, text, source, streaming)
	switch res.Action {
	case extension.InputHandled:
		return nil
	case extension.InputTransform:
		text = res.Text
	}
	if busy {
		if followUp {
			s.agent.FollowUp(agent.UserText(text))
		} else {
			s.agent.Steer(agent.UserText(text))
		}
		return nil
	}
	return s.run(ctx, text, []agent.Message{agent.UserText(text)})
}

func parseCommand(text string) (string, string, bool) {
	if !strings.HasPrefix(text, "/") || strings.HasPrefix(text, "//") {
		return "", "", false
	}
	name, args, _ := strings.Cut(text[1:], " ")
	return name, strings.TrimSpace(args), name != ""
}

func (s *Session) run(ctx context.Context, promptText string, msgs []agent.Message) error {
	s.mu.Lock()
	if s.busy {
		s.mu.Unlock()
		return ErrBusy
	}
	s.busy = true
	pending := s.nextTurn
	s.nextTurn = nil
	s.mu.Unlock()
	defer s.finishRun()

	base := s.buildSystemPrompt()
	custom, system := s.runner.EmitBeforeAgentStart(ctx, promptText, base)
	s.agent.SetSystemPrompt(system)
	s.mu.Lock()
	s.lastPrompt = system
	s.mu.Unlock()
	all := append(append([]agent.Message{}, pending...), msgs...)
	for _, m := range custom {
		all = append(all, m.ToMessage())
	}
	if err := s.agent.Prompt(ctx, all...); err != nil {
		return err
	}
	// Messages queued after the loop's last poll would otherwise wait for the next prompt.
	for s.agent.HasQueuedMessages() {
		if err := s.agent.Continue(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) finishRun() {
	s.mu.Lock()
	s.busy = false
	after := s.afterRun
	s.afterRun = nil
	idle := append([]func(){}, s.idle...)
	s.mu.Unlock()
	if len(after) > 0 && s.agent.AppendMessages(after...) == nil {
		for i := range after {
			m := after[i]
			s.onAgentEvent(agent.Event{Type: agent.EventMessageStart, Message: &m})
			s.onAgentEvent(agent.Event{Type: agent.EventMessageEnd, Message: &m})
		}
	}
	for _, f := range idle {
		f()
	}
}

// runAsync starts a run in the background (extension-triggered).
func (s *Session) runAsync(promptText string, msgs []agent.Message) error {
	s.mu.Lock()
	if s.busy {
		s.mu.Unlock()
		return ErrBusy
	}
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := s.run(context.Background(), promptText, msgs); err != nil && !errors.Is(err, ErrBusy) {
			s.ui.Notify("extension-triggered run failed: "+err.Error(), extension.NotifyError)
		}
	}()
	return nil
}

func (s *Session) buildSystemPrompt() string {
	o := s.opts.Prompt
	o.Tools = s.agent.Tools()
	o.Cwd = s.opts.Cwd
	return prompt.Build(o)
}

// Reset clears the conversation and emits session_start with reason "reset".
func (s *Session) Reset(ctx context.Context) error {
	s.mu.Lock()
	if s.busy {
		s.mu.Unlock()
		return ErrBusy
	}
	s.nextTurn, s.afterRun = nil, nil
	s.mu.Unlock()
	s.agent.Reset()
	s.runner.EmitSessionStart(ctx, "reset")
	return nil
}

// --- extension.Host ---------------------------------------------------------------------

func (s *Session) Cwd() string                        { return s.opts.Cwd }
func (s *Session) Mode() string                       { return s.opts.Mode }
func (s *Session) Model() provider.LanguageModel      { return s.agent.Model() }
func (s *Session) ThinkingLevel() agent.ThinkingLevel { return s.agent.ThinkingLevel() }
func (s *Session) Abort()                             { s.agent.ClearQueues(); s.agent.Abort() }
func (s *Session) HasPendingMessages() bool           { return s.agent.HasQueuedMessages() }
func (s *Session) Messages() []agent.Message          { return s.agent.Messages() }
func (s *Session) Shutdown()                          { s.doneOnce.Do(func() { close(s.done) }) }

func (s *Session) IsIdle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.busy
}

// SystemPrompt is the prompt of the current or last run, or the base prompt before any run.
func (s *Session) SystemPrompt() string {
	s.mu.Lock()
	p := s.lastPrompt
	s.mu.Unlock()
	if p == "" {
		return s.buildSystemPrompt()
	}
	return p
}

func (s *Session) SetModel(m provider.LanguageModel) error {
	if m == nil {
		return errors.New("nil model")
	}
	prev := s.agent.Model()
	s.agent.SetModel(m)
	s.runner.EmitModelSelect(context.Background(), m.ModelID(), prev.ModelID(), "extension")
	return nil
}

func (s *Session) SetThinkingLevel(l agent.ThinkingLevel) {
	prev := s.agent.ThinkingLevel()
	s.agent.SetThinkingLevel(l)
	s.runner.EmitThinkingLevelSelect(context.Background(), l, prev)
}

func (s *Session) SendMessage(m extension.CustomMessage, opts extension.SendOptions) error {
	msg := m.ToMessage()
	s.mu.Lock()
	busy := s.busy
	if opts.DeliverAs == extension.DeliverNextTurn {
		s.nextTurn = append(s.nextTurn, msg)
		s.mu.Unlock()
		return nil
	}
	if busy && !opts.TriggerTurn && opts.DeliverAs == "" {
		s.afterRun = append(s.afterRun, msg)
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	if busy {
		if opts.DeliverAs == extension.DeliverFollowUp {
			s.agent.FollowUp(msg)
		} else {
			s.agent.Steer(msg)
		}
		return nil
	}
	if opts.TriggerTurn {
		return s.runAsync("", []agent.Message{msg})
	}
	if err := s.agent.AppendMessages(msg); err != nil {
		return err
	}
	// Announce it like the loop would, so front-ends and extensions see it.
	s.onAgentEvent(agent.Event{Type: agent.EventMessageStart, Message: &msg})
	s.onAgentEvent(agent.Event{Type: agent.EventMessageEnd, Message: &msg})
	return nil
}

func (s *Session) SendUserMessage(text string, deliverAs extension.DeliverAs) error {
	s.mu.Lock()
	busy := s.busy
	s.mu.Unlock()
	if busy {
		switch deliverAs {
		case extension.DeliverSteer:
			s.agent.Steer(agent.UserText(text))
		case extension.DeliverFollowUp:
			s.agent.FollowUp(agent.UserText(text))
		default:
			return errors.New("sendUserMessage while streaming requires deliverAs steer or followUp")
		}
		return nil
	}
	return s.runAsync(text, []agent.Message{agent.UserText(text)})
}

func (s *Session) ActiveTools() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.active...)
}

func (s *Session) SetActiveTools(names []string) error {
	s.mu.Lock()
	var tools []agent.Tool
	for _, n := range names {
		e, ok := s.tools[n]
		if !ok {
			s.mu.Unlock()
			return fmt.Errorf("unknown tool %q", n)
		}
		tools = append(tools, e.tool)
	}
	s.active = append([]string(nil), names...)
	s.mu.Unlock()
	s.agent.SetTools(tools)
	return nil
}

func (s *Session) AllTools() []extension.ToolInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	act := map[string]bool{}
	for _, n := range s.active {
		act[n] = true
	}
	var out []extension.ToolInfo
	for _, n := range s.toolOrder {
		e := s.tools[n]
		out = append(out, extension.ToolInfo{Name: n, Description: e.tool.Description, Source: e.source, Active: act[n]})
	}
	return out
}

func (s *Session) Commands() []extension.CommandInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []extension.CommandInfo
	for _, c := range s.commands {
		out = append(out, extension.CommandInfo{Name: c.Name, Description: c.Description, Source: c.Source})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

var _ extension.Host = (*Session)(nil)
