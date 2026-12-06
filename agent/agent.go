package agent

import (
	"context"
	"errors"
	"sync"

	"github.com/zendev-sh/goai/provider"
)

// QueueMode controls how many queued messages are injected at a drain point.
type QueueMode string

const (
	QueueAll        QueueMode = "all"
	QueueOneAtATime QueueMode = "one-at-a-time"
)

type queue struct {
	mode  QueueMode
	items []Message
}

func (q *queue) drain() []Message {
	if len(q.items) == 0 {
		return nil
	}
	if q.mode == QueueAll {
		out := q.items
		q.items = nil
		return out
	}
	out := q.items[:1:1]
	q.items = q.items[1:]
	return out
}

// Options configure an Agent. Model is required: there is no default provider.
type Options struct {
	Model         provider.LanguageModel
	SystemPrompt  string
	Tools         []Tool
	Messages      []Message
	ThinkingLevel ThinkingLevel
	SteeringMode  QueueMode // default one-at-a-time
	FollowUpMode  QueueMode // default one-at-a-time
	// Loop carries hooks and stream options. Model, ThinkingLevel and the queue callbacks are
	// set by the Agent.
	Loop LoopConfig
}

// Agent is pi's stateful Agent: it owns the transcript, runs one loop at a time, and exposes
// steering and follow-up queues so callers can add messages while a run is in flight.
type Agent struct {
	mu        sync.Mutex
	opts      Options
	ctx       Context
	steering  queue
	followUp  queue
	listeners []listener
	nextID    int
	cancel    context.CancelFunc
	done      chan struct{}
	streaming bool
	lastError string
}

type listener struct {
	id int
	fn func(Event)
}

// ErrBusy is returned by Prompt and Continue while a run is active.
var ErrBusy = errors.New("agent is already processing a prompt; use Steer() or FollowUp() to queue messages, or wait for completion")

// New creates an agent.
func New(o Options) *Agent {
	if o.SteeringMode == "" {
		o.SteeringMode = QueueOneAtATime
	}
	if o.FollowUpMode == "" {
		o.FollowUpMode = QueueOneAtATime
	}
	return &Agent{
		opts:     o,
		ctx:      Context{SystemPrompt: o.SystemPrompt, Tools: o.Tools, Messages: append([]Message(nil), o.Messages...)},
		steering: queue{mode: o.SteeringMode},
		followUp: queue{mode: o.FollowUpMode},
	}
}

// Subscribe registers a listener and returns an unsubscribe func. Listeners run synchronously
// on the loop goroutine; keep them fast.
func (a *Agent) Subscribe(fn func(Event)) func() {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := a.nextID
	a.nextID++
	a.listeners = append(a.listeners, listener{id, fn})
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		for i, l := range a.listeners {
			if l.id == id {
				a.listeners = append(a.listeners[:i:i], a.listeners[i+1:]...)
				return
			}
		}
	}
}

// Steer queues a message injected after the current assistant turn's tool calls finish.
func (a *Agent) Steer(m Message) {
	a.mu.Lock()
	a.steering.items = append(a.steering.items, m)
	a.mu.Unlock()
}

// FollowUp queues a message processed once the agent would otherwise stop.
func (a *Agent) FollowUp(m Message) {
	a.mu.Lock()
	a.followUp.items = append(a.followUp.items, m)
	a.mu.Unlock()
}

// ClearQueues drops queued steering and follow-up messages.
func (a *Agent) ClearQueues() {
	a.mu.Lock()
	a.steering.items, a.followUp.items = nil, nil
	a.mu.Unlock()
}

// HasQueuedMessages reports whether steering or follow-up messages are waiting.
func (a *Agent) HasQueuedMessages() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.steering.items) > 0 || len(a.followUp.items) > 0
}

// Abort cancels the active run, if any.
func (a *Agent) Abort() {
	a.mu.Lock()
	if a.cancel != nil {
		a.cancel()
	}
	a.mu.Unlock()
}

// WaitForIdle blocks until the active run, if any, finishes.
func (a *Agent) WaitForIdle() {
	a.mu.Lock()
	d := a.done
	a.mu.Unlock()
	if d != nil {
		<-d
	}
}

// IsStreaming reports whether a run is active.
func (a *Agent) IsStreaming() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.streaming
}

// Messages returns a copy of the transcript.
func (a *Agent) Messages() []Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Message(nil), a.ctx.Messages...)
}

// LastError is the error message of the most recent failed or aborted turn.
func (a *Agent) LastError() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastError
}

// SetModel changes the model for future turns.
func (a *Agent) SetModel(m provider.LanguageModel) { a.mu.Lock(); a.opts.Model = m; a.mu.Unlock() }

// SetTools replaces the executable tools for future turns.
func (a *Agent) SetTools(t []Tool) {
	a.mu.Lock()
	a.ctx.Tools = append([]Tool(nil), t...)
	a.mu.Unlock()
}

// SetSystemPrompt replaces the system prompt for future turns.
func (a *Agent) SetSystemPrompt(s string) { a.mu.Lock(); a.ctx.SystemPrompt = s; a.mu.Unlock() }

// AppendMessages adds messages to the transcript without starting a run. It fails while a run
// is active; use Steer or FollowUp then.
func (a *Agent) AppendMessages(msgs ...Message) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.streaming {
		return ErrBusy
	}
	a.ctx.Messages = append(a.ctx.Messages, msgs...)
	return nil
}

// SetThinkingLevel changes the thinking level for future runs.
func (a *Agent) SetThinkingLevel(l ThinkingLevel) {
	a.mu.Lock()
	a.opts.ThinkingLevel = l
	a.mu.Unlock()
}

// ThinkingLevel returns the current thinking level.
func (a *Agent) ThinkingLevel() ThinkingLevel {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.opts.ThinkingLevel
}

// Model returns the current model.
func (a *Agent) Model() provider.LanguageModel { a.mu.Lock(); defer a.mu.Unlock(); return a.opts.Model }

// SystemPrompt returns the current system prompt.
func (a *Agent) SystemPrompt() string { a.mu.Lock(); defer a.mu.Unlock(); return a.ctx.SystemPrompt }

// Tools returns the current executable tools.
func (a *Agent) Tools() []Tool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Tool(nil), a.ctx.Tools...)
}

// Reset clears the transcript, queues and error state.
func (a *Agent) Reset() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ctx.Messages = nil
	a.steering.items, a.followUp.items = nil, nil
	a.lastError = ""
}

// Prompt starts a run with the given messages and blocks until it ends. Use a goroutine plus
// Steer/FollowUp/Abort for interactive use.
func (a *Agent) Prompt(ctx context.Context, msgs ...Message) error {
	return a.run(ctx, func(runCtx context.Context, c *Context, cfg LoopConfig, emit EventSink) {
		RunLoop(runCtx, msgs, c, cfg, emit)
	}, false)
}

// Continue resumes from the current transcript (after an error, or to drain queued messages).
func (a *Agent) Continue(ctx context.Context) error {
	return a.run(ctx, nil, true)
}

func (a *Agent) run(ctx context.Context, start func(context.Context, *Context, LoopConfig, EventSink), cont bool) error {
	a.mu.Lock()
	if a.streaming {
		a.mu.Unlock()
		return ErrBusy
	}
	if a.opts.Model == nil {
		a.mu.Unlock()
		return errors.New("no model configured")
	}
	runCtx, cancel := context.WithCancel(ctx)
	a.cancel = cancel
	a.done = make(chan struct{})
	a.streaming = true
	a.lastError = ""
	// The loop works on a private copy; the transcript is committed from message_end events so
	// readers never observe a half-built context.
	c := Context{SystemPrompt: a.ctx.SystemPrompt, Tools: a.ctx.Tools, Messages: append([]Message(nil), a.ctx.Messages...)}
	cfg := a.opts.Loop
	cfg.Model = a.opts.Model
	cfg.ThinkingLevel = a.opts.ThinkingLevel
	cfg.GetSteeringMessages = func() []Message { a.mu.Lock(); defer a.mu.Unlock(); return a.steering.drain() }
	cfg.GetFollowUpMessages = func() []Message { a.mu.Lock(); defer a.mu.Unlock(); return a.followUp.drain() }
	var queued []Message
	if cont {
		// pi's continue(): when the last message is an assistant message, queued steering (then
		// follow-up) messages become the new prompt instead of failing.
		if n := len(c.Messages); n > 0 && c.Messages[n-1].Role == RoleAssistant {
			if queued = a.steering.drain(); len(queued) == 0 {
				queued = a.followUp.drain()
			}
		}
	}
	a.mu.Unlock()

	defer func() {
		cancel()
		a.mu.Lock()
		a.streaming = false
		a.cancel = nil
		close(a.done)
		a.done = nil
		a.mu.Unlock()
	}()

	emit := func(e Event) {
		if e.Type == EventMessageEnd && e.Message != nil {
			a.mu.Lock()
			a.ctx.Messages = append(a.ctx.Messages, *e.Message)
			if e.Message.Role == RoleAssistant && (e.Message.StopReason == StopError || e.Message.StopReason == StopAborted) {
				a.lastError = e.Message.ErrorMessage
			}
			a.mu.Unlock()
		}
		a.mu.Lock()
		ls := make([]func(Event), 0, len(a.listeners))
		for _, l := range a.listeners {
			ls = append(ls, l.fn)
		}
		a.mu.Unlock()
		for _, l := range ls {
			l(e)
		}
	}

	switch {
	case start != nil:
		start(runCtx, &c, cfg, emit)
	case len(queued) > 0:
		RunLoop(runCtx, queued, &c, cfg, emit)
	default:
		if _, err := RunLoopContinue(runCtx, &c, cfg, emit); err != nil {
			return err
		}
	}
	return nil
}
