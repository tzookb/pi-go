// Package agent is a Go port of pi's agent runtime (packages/agent): a provider-agnostic
// loop that streams assistant turns, executes tool calls, and supports steering and
// follow-up queues. The LLM layer is goai; the loop only depends on the StreamFn contract.
package agent

import (
	"context"
	"encoding/json"
	"time"

	"github.com/zendev-sh/goai/provider"
)

// Role of a transcript message.
type Role string

const (
	RoleUser       Role = "user"
	RoleAssistant  Role = "assistant"
	RoleToolResult Role = "toolResult"
	// RoleCustom marks app-defined messages (notifications, artifacts, ...). ConvertToLLM decides
	// whether and how they reach the model; the default converter drops them.
	RoleCustom Role = "custom"
)

// StopReason of an assistant message.
type StopReason string

const (
	StopStop    StopReason = "stop"
	StopToolUse StopReason = "toolUse"
	StopLength  StopReason = "length"
	StopError   StopReason = "error"
	StopAborted StopReason = "aborted"
)

// ThinkingLevel mirrors pi's reasoning levels. The default stream function maps it to
// provider options when the provider supports it.
type ThinkingLevel string

const (
	ThinkingOff     ThinkingLevel = "off"
	ThinkingMinimal ThinkingLevel = "minimal"
	ThinkingLow     ThinkingLevel = "low"
	ThinkingMedium  ThinkingLevel = "medium"
	ThinkingHigh    ThinkingLevel = "high"
)

// Message is pi's AgentMessage. Content reuses goai parts so assistant messages replay
// provider-native metadata (reasoning signatures, thought signatures) unchanged.
type Message struct {
	Role    Role  `json:"role"`
	Content Parts `json:"content,omitempty"`

	// Assistant fields.
	StopReason   StopReason     `json:"stopReason,omitempty"`
	ErrorMessage string         `json:"errorMessage,omitempty"`
	Usage        provider.Usage `json:"usage,omitempty"`
	Model        string         `json:"model,omitempty"`

	// Tool result fields.
	ToolCallID string `json:"toolCallId,omitempty"`
	ToolName   string `json:"toolName,omitempty"`
	IsError    bool   `json:"isError,omitempty"`
	Details    any    `json:"details,omitempty"`
	DurationMs *int64 `json:"durationMs,omitempty"`

	// Custom message fields.
	CustomType string `json:"customType,omitempty"`
	Data       any    `json:"data,omitempty"`

	Timestamp int64 `json:"timestamp"`
}

// Text concatenates text parts.
func (m Message) Text() string {
	s := ""
	for _, p := range m.Content {
		if p.Type == provider.PartText {
			s += p.Text
		}
	}
	return s
}

// ToolCalls returns tool-call parts in source order.
func (m Message) ToolCalls() []ToolCall {
	var out []ToolCall
	for _, p := range m.Content {
		if p.Type == provider.PartToolCall {
			out = append(out, ToolCall{ID: p.ToolCallID, Name: p.ToolName, Arguments: p.ToolInput})
		}
	}
	return out
}

// UserText builds a user message.
func UserText(text string) Message {
	return Message{Role: RoleUser, Content: []provider.Part{{Type: provider.PartText, Text: text}}, Timestamp: now()}
}

// ToolCall is a single tool-call block from an assistant message.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// ToolResult is the final or partial result produced by a tool.
type ToolResult struct {
	// Content returned to the model. Text parts only are guaranteed to reach every provider.
	Content Parts `json:"content"`
	// Details for logs and UI rendering; never sent to the model.
	Details any `json:"details,omitempty"`
	// IsError reports a failure without returning an error, keeping Details for the UI.
	IsError bool `json:"isError,omitempty"`
	// Terminate hints that the agent should stop after the current tool batch. Early termination
	// only happens when every result in the batch sets it.
	Terminate bool `json:"terminate,omitempty"`
}

// TextResult is a convenience constructor.
func TextResult(text string, details any) ToolResult {
	return ToolResult{Content: []provider.Part{{Type: provider.PartText, Text: text}}, Details: details}
}

// ExecutionMode controls how tool calls of one assistant message run.
type ExecutionMode string

const (
	Parallel   ExecutionMode = "parallel"
	Sequential ExecutionMode = "sequential"
)

// Tool is pi's AgentTool.
type Tool struct {
	Name        string
	Label       string
	Description string
	// Parameters is a JSON Schema object. Arguments are validated against it before Execute.
	Parameters json.RawMessage
	// PrepareArguments is an optional compatibility shim applied to raw arguments before validation.
	PrepareArguments func(json.RawMessage) json.RawMessage
	// ExecutionMode overrides the loop's mode for this tool. Empty uses the loop default.
	ExecutionMode ExecutionMode
	// PromptSnippet is the one-line description listed in the system prompt.
	PromptSnippet string
	// PromptGuidelines are rule bullets added to the system prompt when the tool is active.
	PromptGuidelines []string
	// Execute runs the call. Return an error or a result with IsError; do not only describe the
	// failure in Content. onUpdate streams partial results and is ignored after Execute returns.
	Execute func(ctx context.Context, toolCallID string, args json.RawMessage, onUpdate func(ToolResult)) (ToolResult, error)
}

// BeforeToolCallResult blocks a call when Block is set. A non-nil Args replaces the call's
// arguments for execution (not re-validated, as in pi).
type BeforeToolCallResult struct {
	Block     bool
	Reason    string
	Terminate bool
	Args      json.RawMessage
}

// AfterToolCallResult overrides fields of an executed result; nil fields keep the original.
type AfterToolCallResult struct {
	Content   Parts
	Details   any
	IsError   *bool
	Terminate *bool
}

// ToolCallContext is passed to the tool hooks.
type ToolCallContext struct {
	AssistantMessage Message
	ToolCall         ToolCall
	Args             json.RawMessage
	Context          *Context
	// Result and IsError are set for AfterToolCall only.
	Result  ToolResult
	IsError bool
}

// TurnContext is passed to FinishTurn and PrepareNextTurn.
type TurnContext struct {
	Message     Message
	ToolResults []Message
	Context     *Context
	NewMessages []Message
}

// TurnDecision is returned by FinishTurn.
type TurnDecision string

const (
	TurnDefault  TurnDecision = ""
	TurnContinue TurnDecision = "continue"
	TurnEnd      TurnDecision = "end"
)

// TurnUpdate replaces runtime state before the next turn.
type TurnUpdate struct {
	Context       *Context
	Messages      []Message
	Model         provider.LanguageModel
	ThinkingLevel ThinkingLevel
}

// Context is the snapshot the loop works on.
type Context struct {
	SystemPrompt string
	Messages     []Message
	Tools        []Tool
}

// LoopConfig is pi's AgentLoopConfig.
type LoopConfig struct {
	Model         provider.LanguageModel
	ThinkingLevel ThinkingLevel
	// Stream calls the model. Defaults to GoaiStream.
	Stream StreamFn
	// StreamOptions are passed through to the stream function (max tokens, provider options, ...).
	StreamOptions StreamOptions

	// ConvertToLLM converts transcript messages to provider messages before each call.
	// Defaults to DefaultConvertToLLM.
	ConvertToLLM func([]Message) []provider.Message
	// TransformContext runs before ConvertToLLM (pruning, compaction, injection).
	TransformContext func(ctx context.Context, msgs []Message) []Message

	GetSteeringMessages func() []Message
	GetFollowUpMessages func() []Message

	ToolExecution  ExecutionMode
	BeforeToolCall func(ctx context.Context, c ToolCallContext) *BeforeToolCallResult
	AfterToolCall  func(ctx context.Context, c ToolCallContext) *AfterToolCallResult

	FinishTurn      func(ctx context.Context, t TurnContext) TurnDecision
	PrepareNextTurn func(t TurnContext) *TurnUpdate
}

// Event is emitted by the loop. Type is one of the Event* constants.
type Event struct {
	Type string `json:"type"`

	Message     *Message  `json:"message,omitempty"`
	Messages    []Message `json:"messages,omitempty"`
	ToolResults []Message `json:"toolResults,omitempty"`

	// message_update
	AssistantEvent *StreamEvent `json:"assistantMessageEvent,omitempty"`

	// tool_execution_*
	ToolCallID    string          `json:"toolCallId,omitempty"`
	ToolName      string          `json:"toolName,omitempty"`
	Args          json.RawMessage `json:"args,omitempty"`
	PartialResult *ToolResult     `json:"partialResult,omitempty"`
	Result        *ToolResult     `json:"result,omitempty"`
	IsError       bool            `json:"isError,omitempty"`
	DurationMs    *int64          `json:"durationMs,omitempty"`
}

const (
	EventAgentStart         = "agent_start"
	EventAgentEnd           = "agent_end"
	EventTurnStart          = "turn_start"
	EventTurnEnd            = "turn_end"
	EventMessageStart       = "message_start"
	EventMessageUpdate      = "message_update"
	EventMessageEnd         = "message_end"
	EventToolExecutionStart = "tool_execution_start"
	EventToolExecutionUpd   = "tool_execution_update"
	EventToolExecutionEnd   = "tool_execution_end"
)

// EventSink receives loop events. It runs on the loop goroutine (or a tool goroutine for
// tool_execution_update/end in parallel mode) and must be safe for that.
type EventSink func(Event)

func now() int64 { return time.Now().UnixMilli() }
