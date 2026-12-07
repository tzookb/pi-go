package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/zendev-sh/goai/provider"
)

// RunLoop starts a run with new prompt messages (pi's runAgentLoop). The prompts are appended
// to the context and announced with message events. It returns the messages added by the run.
// ctx cancellation aborts the run; the aborted turn is still recorded.
func RunLoop(ctx context.Context, prompts []Message, c *Context, cfg LoopConfig, emit EventSink) []Message {
	emit = serialize(emit)
	newMessages := append([]Message(nil), prompts...)
	c.Messages = append(c.Messages, prompts...)

	emit(Event{Type: EventAgentStart})
	emit(Event{Type: EventTurnStart})
	for i := range prompts {
		m := prompts[i]
		emit(Event{Type: EventMessageStart, Message: &m})
		emit(Event{Type: EventMessageEnd, Message: &m})
	}
	runLoop(ctx, c, &newMessages, cfg, emit)
	return newMessages
}

// RunLoopContinue continues from the current context without a new message (pi's
// runAgentLoopContinue). The last message must not be an assistant message.
func RunLoopContinue(ctx context.Context, c *Context, cfg LoopConfig, emit EventSink) ([]Message, error) {
	if len(c.Messages) == 0 {
		return nil, errors.New("cannot continue: no messages in context")
	}
	if c.Messages[len(c.Messages)-1].Role == RoleAssistant {
		return nil, errors.New("cannot continue from message role: assistant")
	}
	emit = serialize(emit)
	var newMessages []Message
	emit(Event{Type: EventAgentStart})
	emit(Event{Type: EventTurnStart})
	runLoop(ctx, c, &newMessages, cfg, emit)
	return newMessages, nil
}

func serialize(emit EventSink) EventSink {
	var mu sync.Mutex
	return func(e Event) {
		mu.Lock()
		defer mu.Unlock()
		if emit != nil {
			emit(e)
		}
	}
}

func runLoop(ctx context.Context, c *Context, newMessages *[]Message, cfg LoopConfig, emit EventSink) {
	if cfg.Stream == nil {
		cfg.Stream = GoaiStream
	}
	if cfg.ConvertToLLM == nil {
		cfg.ConvertToLLM = DefaultConvertToLLM
	}
	steering := func() []Message {
		if cfg.GetSteeringMessages == nil {
			return nil
		}
		return cfg.GetSteeringMessages()
	}

	var lastTurn *TurnContext
	explicitContinuation := false
	// The user may have typed while the run was starting.
	pending := steering()

	for {
		hasMoreToolCalls := true

		for hasMoreToolCalls || len(pending) > 0 {
			var prepared []Message
			if lastTurn != nil {
				if cfg.PrepareNextTurn != nil {
					if u := cfg.PrepareNextTurn(*lastTurn); u != nil {
						if u.Context != nil {
							c = u.Context
						}
						prepared = u.Messages
						if u.Model != nil {
							cfg.Model = u.Model
						}
						if u.ThinkingLevel != "" {
							cfg.ThinkingLevel = u.ThinkingLevel
						}
					}
					// Preparation can be slow (compaction): pick up steering queued meanwhile, but only
					// poll again if the earlier poll returned nothing (one-at-a-time mode).
					if len(pending) == 0 {
						pending = steering()
					}
				}
				emit(Event{Type: EventTurnStart})
			}

			for _, m := range append(prepared, pending...) {
				m := m
				emit(Event{Type: EventMessageStart, Message: &m})
				emit(Event{Type: EventMessageEnd, Message: &m})
				c.Messages = append(c.Messages, m)
				*newMessages = append(*newMessages, m)
			}
			pending = nil

			msg := streamAssistant(ctx, c, cfg, emit)
			*newMessages = append(*newMessages, msg)

			if msg.StopReason == StopError || msg.StopReason == StopAborted {
				t := TurnContext{Message: msg, Context: c, NewMessages: *newMessages}
				if cfg.FinishTurn != nil {
					cfg.FinishTurn(ctx, t)
				}
				emit(Event{Type: EventTurnEnd, Message: &msg})
				emit(Event{Type: EventAgentEnd, Messages: *newMessages})
				return
			}

			calls := msg.ToolCalls()
			var results []Message
			hasMoreToolCalls = false
			if len(calls) > 0 {
				var terminate bool
				if msg.StopReason == StopLength {
					// Output hit the token limit: every call may carry truncated arguments.
					results = failTruncated(calls, emit)
				} else {
					results, terminate = executeToolCalls(ctx, c, msg, calls, cfg, emit)
				}
				hasMoreToolCalls = !terminate
				c.Messages = append(c.Messages, results...)
				*newMessages = append(*newMessages, results...)
			}

			lastTurn = &TurnContext{Message: msg, ToolResults: results, Context: c, NewMessages: *newMessages}
			decision := TurnDefault
			if cfg.FinishTurn != nil {
				decision = cfg.FinishTurn(ctx, *lastTurn)
			}
			emit(Event{Type: EventTurnEnd, Message: &msg, ToolResults: results})

			if decision == TurnEnd {
				emit(Event{Type: EventAgentEnd, Messages: *newMessages})
				return
			}
			explicitContinuation = decision == TurnContinue
			pending = steering()
			if hasMoreToolCalls || len(pending) > 0 {
				explicitContinuation = false
			}
		}

		// The agent would stop here. Follow-ups restart the inner loop.
		if cfg.GetFollowUpMessages != nil {
			if f := cfg.GetFollowUpMessages(); len(f) > 0 {
				explicitContinuation = false
				pending = f
				continue
			}
		}
		if explicitContinuation {
			explicitContinuation = false
			continue
		}
		break
	}
	emit(Event{Type: EventAgentEnd, Messages: *newMessages})
}

func streamAssistant(ctx context.Context, c *Context, cfg LoopConfig, emit EventSink) Message {
	msgs := c.Messages
	if cfg.TransformContext != nil {
		msgs = cfg.TransformContext(ctx, msgs)
	}
	req := StreamRequest{
		SystemPrompt:  c.SystemPrompt,
		Messages:      cfg.ConvertToLLM(msgs),
		Tools:         c.Tools,
		ThinkingLevel: cfg.ThinkingLevel,
		Options:       cfg.StreamOptions,
	}

	started := false
	final := cfg.Stream(ctx, cfg.Model, req, func(ev StreamEvent) {
		switch ev.Type {
		case "start":
			started = true
			emit(Event{Type: EventMessageStart, Message: ev.Partial})
		case "done", "error":
			// Final message is emitted below.
		default:
			if started {
				e := ev
				emit(Event{Type: EventMessageUpdate, Message: ev.Partial, AssistantEvent: &e})
			}
		}
	})
	if final.Timestamp == 0 {
		final.Timestamp = now()
	}
	c.Messages = append(c.Messages, final)
	if !started {
		emit(Event{Type: EventMessageStart, Message: &final})
	}
	emit(Event{Type: EventMessageEnd, Message: &final})
	return final
}

func failTruncated(calls []ToolCall, emit EventSink) []Message {
	var out []Message
	for _, tc := range calls {
		emit(Event{Type: EventToolExecutionStart, ToolCallID: tc.ID, ToolName: tc.Name, Args: tc.Arguments})
		f := outcome{call: tc, result: errorResult(fmt.Sprintf(
			"Tool call %q was not executed: the response hit the output token limit, so its arguments may be truncated. Re-issue the tool call with complete arguments.", tc.Name)), isError: true}
		emitEnd(f, emit)
		m := resultMessage(f)
		emitResultMessage(m, emit)
		out = append(out, m)
	}
	return out
}

type outcome struct {
	call       ToolCall
	result     ToolResult
	isError    bool
	durationMs *int64
}

type prepared struct {
	call ToolCall
	tool Tool
	args json.RawMessage
}

func executeToolCalls(ctx context.Context, c *Context, msg Message, calls []ToolCall, cfg LoopConfig, emit EventSink) ([]Message, bool) {
	sequential := cfg.ToolExecution == Sequential
	for _, tc := range calls {
		if t, ok := findTool(c.Tools, tc.Name); ok && t.ExecutionMode == Sequential {
			sequential = true
		}
	}

	if sequential {
		var finals []outcome
		var msgs []Message
		for _, tc := range calls {
			emit(Event{Type: EventToolExecutionStart, ToolCallID: tc.ID, ToolName: tc.Name, Args: tc.Arguments})
			p, imm := prepareCall(ctx, c, msg, tc, cfg)
			var f outcome
			if imm != nil {
				f = *imm
			} else {
				f = finalize(ctx, c, msg, p, execute(ctx, p, emit), cfg)
			}
			emitEnd(f, emit)
			m := resultMessage(f)
			emitResultMessage(m, emit)
			finals = append(finals, f)
			msgs = append(msgs, m)
		}
		return msgs, shouldTerminate(finals)
	}

	// Parallel: prepare sequentially (hooks see calls in order), execute concurrently, emit
	// tool_execution_end in completion order and result messages in source order.
	finals := make([]outcome, len(calls))
	var wg sync.WaitGroup
	for i, tc := range calls {
		emit(Event{Type: EventToolExecutionStart, ToolCallID: tc.ID, ToolName: tc.Name, Args: tc.Arguments})
		p, imm := prepareCall(ctx, c, msg, tc, cfg)
		if imm != nil {
			emitEnd(*imm, emit)
			finals[i] = *imm
			continue
		}
		wg.Add(1)
		go func(i int, p prepared) {
			defer wg.Done()
			var f outcome
			if ctx.Err() != nil {
				f = outcome{call: p.call, result: errorResult("Operation aborted"), isError: true}
			} else {
				f = finalize(ctx, c, msg, p, execute(ctx, p, emit), cfg)
			}
			emitEnd(f, emit)
			finals[i] = f
		}(i, p)
	}
	wg.Wait()
	msgs := make([]Message, 0, len(finals))
	for _, f := range finals {
		m := resultMessage(f)
		emitResultMessage(m, emit)
		msgs = append(msgs, m)
	}
	return msgs, shouldTerminate(finals)
}

func shouldTerminate(fs []outcome) bool {
	if len(fs) == 0 {
		return false
	}
	for _, f := range fs {
		if !f.result.Terminate {
			return false
		}
	}
	return true
}

func findTool(tools []Tool, name string) (Tool, bool) {
	for _, t := range tools {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

func prepareCall(ctx context.Context, c *Context, msg Message, tc ToolCall, cfg LoopConfig) (prepared, *outcome) {
	imm := func(text string) *outcome {
		return &outcome{call: tc, result: errorResult(text), isError: true}
	}
	if ctx.Err() != nil {
		return prepared{}, imm("Operation aborted")
	}
	tool, ok := findTool(c.Tools, tc.Name)
	if !ok {
		return prepared{}, imm(fmt.Sprintf("Tool %s not found", tc.Name))
	}
	args := tc.Arguments
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if tool.PrepareArguments != nil {
		args = tool.PrepareArguments(args)
	}
	if err := ValidateArgs(tool.Parameters, args); err != nil {
		return prepared{}, imm(fmt.Sprintf("Validation failed for tool %q:\n%s\n\nReceived arguments:\n%s", tool.Name, err, string(args)))
	}
	if cfg.BeforeToolCall != nil {
		r := cfg.BeforeToolCall(ctx, ToolCallContext{AssistantMessage: msg, ToolCall: tc, Args: args, Context: c})
		if ctx.Err() != nil {
			return prepared{}, imm("Operation aborted")
		}
		if r != nil && r.Block {
			reason := r.Reason
			if reason == "" {
				reason = "Tool execution was blocked"
			}
			o := imm(reason)
			o.result.Terminate = r.Terminate
			return prepared{}, o
		}
		if r != nil && r.Args != nil {
			args = r.Args
		}
	}
	return prepared{call: tc, tool: tool, args: args}, nil
}

func execute(ctx context.Context, p prepared, emit EventSink) outcome {
	var mu sync.Mutex
	accepting := true
	onUpdate := func(r ToolResult) {
		mu.Lock()
		defer mu.Unlock()
		if !accepting {
			return
		}
		rr := r
		emit(Event{Type: EventToolExecutionUpd, ToolCallID: p.call.ID, ToolName: p.call.Name, Args: p.call.Arguments, PartialResult: &rr})
	}
	start := time.Now()
	res, err := safeExecute(ctx, p, onUpdate)
	d := time.Since(start).Milliseconds()
	mu.Lock()
	accepting = false
	mu.Unlock()
	if err != nil {
		return outcome{call: p.call, result: errorResult(err.Error()), isError: true, durationMs: &d}
	}
	return outcome{call: p.call, result: res, isError: res.IsError, durationMs: &d}
}

func safeExecute(ctx context.Context, p prepared, onUpdate func(ToolResult)) (res ToolResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("tool %s panicked: %v", p.tool.Name, r)
		}
	}()
	return p.tool.Execute(ctx, p.call.ID, p.args, onUpdate)
}

func finalize(ctx context.Context, c *Context, msg Message, p prepared, ex outcome, cfg LoopConfig) outcome {
	if cfg.AfterToolCall == nil {
		return ex
	}
	r := cfg.AfterToolCall(ctx, ToolCallContext{AssistantMessage: msg, ToolCall: p.call, Args: p.args, Context: c, Result: ex.result, IsError: ex.isError})
	if r == nil {
		return ex
	}
	if r.Content != nil {
		ex.result.Content = r.Content
	}
	if r.Details != nil {
		ex.result.Details = r.Details
	}
	if r.Terminate != nil {
		ex.result.Terminate = *r.Terminate
	}
	if r.IsError != nil {
		ex.isError = *r.IsError
	}
	return ex
}

func errorResult(text string) ToolResult {
	return ToolResult{Content: []provider.Part{{Type: provider.PartText, Text: text}}, IsError: true}
}

func emitEnd(f outcome, emit EventSink) {
	r := f.result
	emit(Event{Type: EventToolExecutionEnd, ToolCallID: f.call.ID, ToolName: f.call.Name, Result: &r, IsError: f.isError, DurationMs: f.durationMs})
}

func resultMessage(f outcome) Message {
	content := f.result.Content
	if content == nil {
		content = []provider.Part{}
	}
	return Message{
		Role:       RoleToolResult,
		ToolCallID: f.call.ID,
		ToolName:   f.call.Name,
		Content:    content,
		Details:    f.result.Details,
		IsError:    f.isError,
		DurationMs: f.durationMs,
		Timestamp:  now(),
	}
}

func emitResultMessage(m Message, emit EventSink) {
	emit(Event{Type: EventMessageStart, Message: &m})
	emit(Event{Type: EventMessageEnd, Message: &m})
}
