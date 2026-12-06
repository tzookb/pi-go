package agent

import (
	"context"
	"errors"
	"strings"

	"github.com/zendev-sh/goai"
	"github.com/zendev-sh/goai/provider"
)

// StreamEvent mirrors pi-ai's AssistantMessageEvent.
type StreamEvent struct {
	Type       string   `json:"type"` // start, text_delta, thinking_delta, toolcall_start, toolcall_delta, toolcall_end, done, error
	Delta      string   `json:"delta,omitempty"`
	ToolCallID string   `json:"toolCallId,omitempty"`
	ToolName   string   `json:"toolName,omitempty"`
	Partial    *Message `json:"-"`
}

// StreamOptions are passed through to the stream function.
type StreamOptions struct {
	MaxOutputTokens int
	Temperature     *float64
	MaxRetries      int
	// ProviderOptions are sent as-is (for example {"thinking": {...}} for Anthropic or
	// {"reasoning_effort": "high"} for OpenAI).
	ProviderOptions map[string]any
	// ThinkingOptions maps a thinking level to provider options merged over ProviderOptions.
	// Nil leaves thinking to ProviderOptions.
	ThinkingOptions func(ThinkingLevel) map[string]any
	PromptCaching   bool
}

// StreamRequest is one provider request.
type StreamRequest struct {
	SystemPrompt  string
	Messages      []provider.Message
	Tools         []Tool
	ThinkingLevel ThinkingLevel
	Options       StreamOptions
}

// StreamFn streams one assistant message. Contract (same as pi): it must not fail out of band.
// Failures are encoded in the returned message with StopReason error or aborted and
// ErrorMessage set. onEvent is called synchronously for every event.
type StreamFn func(ctx context.Context, model provider.LanguageModel, req StreamRequest, onEvent func(StreamEvent)) Message

// GoaiStream is the default StreamFn: a single-step goai.StreamText call with tools sent as
// definitions only, so the agent loop (not goai) owns tool execution.
func GoaiStream(ctx context.Context, model provider.LanguageModel, req StreamRequest, onEvent func(StreamEvent)) Message {
	msg := Message{Role: RoleAssistant, Model: model.ModelID(), Timestamp: now()}
	onEvent(StreamEvent{Type: "start", Partial: clonePtr(msg)})

	opts := []goai.Option{
		goai.WithMessages(req.Messages...),
		goai.WithMaxSteps(1),
	}
	if req.SystemPrompt != "" {
		opts = append(opts, goai.WithSystem(req.SystemPrompt))
	}
	if len(req.Tools) > 0 {
		defs := make([]goai.Tool, 0, len(req.Tools))
		for _, t := range req.Tools {
			defs = append(defs, goai.Tool{Name: t.Name, Description: t.Description, InputSchema: t.Parameters})
		}
		opts = append(opts, goai.WithTools(defs...))
	}
	o := req.Options
	if o.MaxOutputTokens > 0 {
		opts = append(opts, goai.WithMaxOutputTokens(o.MaxOutputTokens))
	}
	if o.Temperature != nil {
		opts = append(opts, goai.WithTemperature(*o.Temperature))
	}
	if o.MaxRetries > 0 {
		opts = append(opts, goai.WithMaxRetries(o.MaxRetries))
	}
	if o.PromptCaching {
		opts = append(opts, goai.WithPromptCaching(true))
	}
	po := map[string]any{}
	for k, v := range o.ProviderOptions {
		po[k] = v
	}
	if o.ThinkingOptions != nil && req.ThinkingLevel != "" && req.ThinkingLevel != ThinkingOff {
		for k, v := range o.ThinkingOptions(req.ThinkingLevel) {
			po[k] = v
		}
	}
	if len(po) > 0 {
		opts = append(opts, goai.WithProviderOptions(po))
	}

	ts, err := goai.StreamText(ctx, model, opts...)
	if err != nil {
		return finishWithError(ctx, msg, err, onEvent)
	}

	argBuf := map[string]*strings.Builder{}
	for chunk := range ts.Stream() {
		switch chunk.Type {
		case provider.ChunkText:
			appendText(&msg, provider.PartText, chunk.Text)
			onEvent(StreamEvent{Type: "text_delta", Delta: chunk.Text, Partial: clonePtr(msg)})
		case provider.ChunkReasoning:
			appendText(&msg, provider.PartReasoning, chunk.Text)
			onEvent(StreamEvent{Type: "thinking_delta", Delta: chunk.Text, Partial: clonePtr(msg)})
		case provider.ChunkToolCallStreamStart:
			if findToolPart(&msg, chunk.ToolCallID) == nil {
				msg.Content = append(msg.Content, provider.Part{Type: provider.PartToolCall, ToolCallID: chunk.ToolCallID, ToolName: chunk.ToolName})
			}
			argBuf[chunk.ToolCallID] = &strings.Builder{}
			onEvent(StreamEvent{Type: "toolcall_start", ToolCallID: chunk.ToolCallID, ToolName: chunk.ToolName, Partial: clonePtr(msg)})
		case provider.ChunkToolCallDelta:
			b := argBuf[chunk.ToolCallID]
			if b == nil {
				b = &strings.Builder{}
				argBuf[chunk.ToolCallID] = b
			}
			b.WriteString(chunk.ToolInput)
			onEvent(StreamEvent{Type: "toolcall_delta", ToolCallID: chunk.ToolCallID, ToolName: chunk.ToolName, Delta: chunk.ToolInput, Partial: clonePtr(msg)})
		case provider.ChunkToolCall:
			p := findToolPart(&msg, chunk.ToolCallID)
			if p == nil {
				msg.Content = append(msg.Content, provider.Part{Type: provider.PartToolCall, ToolCallID: chunk.ToolCallID, ToolName: chunk.ToolName})
				p = &msg.Content[len(msg.Content)-1]
			}
			p.ToolInput = []byte(chunk.ToolInput)
			onEvent(StreamEvent{Type: "toolcall_end", ToolCallID: chunk.ToolCallID, ToolName: chunk.ToolName, Partial: clonePtr(msg)})
		}
	}

	res := ts.Result()
	if err := ts.Err(); err != nil {
		return finishWithError(ctx, msg, err, onEvent)
	}
	if res != nil {
		// Prefer goai's replay-ready content (keeps reasoning signatures and tool metadata).
		if len(res.ResponseMessages) > 0 && len(res.ResponseMessages[0].Content) > 0 {
			msg.Content = res.ResponseMessages[0].Content
		}
		msg.Usage = res.TotalUsage
		if res.Response.Model != "" {
			msg.Model = res.Response.Model
		}
		msg.StopReason = mapFinish(res.FinishReason)
	}
	if len(msg.ToolCalls()) > 0 && msg.StopReason == StopStop {
		msg.StopReason = StopToolUse
	}
	if msg.StopReason == "" {
		msg.StopReason = StopStop
	}
	onEvent(StreamEvent{Type: "done", Partial: clonePtr(msg)})
	return msg
}

func finishWithError(ctx context.Context, msg Message, err error, onEvent func(StreamEvent)) Message {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		msg.StopReason = StopAborted
		msg.ErrorMessage = "Request was aborted"
	} else {
		msg.StopReason = StopError
		msg.ErrorMessage = err.Error()
	}
	onEvent(StreamEvent{Type: "error", Partial: clonePtr(msg)})
	return msg
}

func mapFinish(r provider.FinishReason) StopReason {
	switch r {
	case provider.FinishToolCalls:
		return StopToolUse
	case provider.FinishLength:
		return StopLength
	case provider.FinishError:
		return StopError
	default:
		return StopStop
	}
}

func appendText(m *Message, t provider.PartType, text string) {
	if n := len(m.Content); n > 0 && m.Content[n-1].Type == t {
		m.Content[n-1].Text += text
		return
	}
	m.Content = append(m.Content, provider.Part{Type: t, Text: text})
}

func findToolPart(m *Message, id string) *provider.Part {
	for i := range m.Content {
		if m.Content[i].Type == provider.PartToolCall && m.Content[i].ToolCallID == id {
			return &m.Content[i]
		}
	}
	return nil
}

func clonePtr(m Message) *Message {
	c := m
	c.Content = append([]provider.Part(nil), m.Content...)
	return &c
}

// DefaultConvertToLLM keeps user, assistant and tool-result messages, drops custom messages,
// and merges consecutive tool results into one provider message.
func DefaultConvertToLLM(msgs []Message) []provider.Message {
	out := make([]provider.Message, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case RoleUser:
			out = append(out, provider.Message{Role: provider.RoleUser, Content: m.Content})
		case RoleAssistant:
			// Failed or aborted turns with no content would be rejected by most providers.
			content := m.Content
			if m.StopReason == StopError || m.StopReason == StopAborted {
				// Partial tool calls have no results and unsigned reasoning is rejected on replay:
				// keep only the text the user already saw.
				content = nil
				for _, p := range m.Content {
					if p.Type == provider.PartText && p.Text != "" {
						content = append(content, p)
					}
				}
			}
			if len(content) == 0 {
				continue
			}
			out = append(out, provider.Message{Role: provider.RoleAssistant, Content: content})
		case RoleToolResult:
			part := provider.Part{
				Type:       provider.PartToolResult,
				ToolCallID: m.ToolCallID,
				ToolName:   m.ToolName,
				ToolOutput: toolOutputText(m),
			}
			if n := len(out); n > 0 && out[n-1].Role == provider.RoleTool {
				out[n-1].Content = append(out[n-1].Content, part)
			} else {
				out = append(out, provider.Message{Role: provider.RoleTool, Content: []provider.Part{part}})
			}
		}
	}
	return out
}

func toolOutputText(m Message) string {
	var b strings.Builder
	for _, p := range m.Content {
		if p.Type == provider.PartText {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(p.Text)
		}
	}
	s := b.String()
	if m.IsError && !strings.HasPrefix(s, "error") {
		s = "error: " + s
	}
	return s
}
