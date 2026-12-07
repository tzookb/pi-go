// Package extension is pi-go's extension system, modeled on pi's ExtensionAPI.
//
// An extension is a Factory that receives an *API and registers event handlers, tools,
// commands, flags, providers and message renderers. Extensions come from two places:
//
//   - In-process Go extensions registered with Register (usually from an init func) and
//     compiled into a custom binary that calls cli.Main.
//   - Process extensions: any executable speaking the JSON-RPC protocol in PROTOCOL.md,
//     discovered from ~/.gopi/extensions, trusted project .gopi/extensions, config, or -e.
//
// Handlers run in extension load order, then registration order, with pi's composition rules:
// notifications ignore results, transforms chain (input, context, tool_result,
// before_provider_request), gates stop at the first block/handled (tool_call, input), and
// tool_call fails closed: a handler error blocks the call.
package extension

import (
	"context"
	"encoding/json"
	"time"

	"github.com/tzookb/pi-go/agent"
	"github.com/zendev-sh/goai/provider"
)

// Event names, shared with the process protocol.
const (
	EventSessionStart          = "session_start"
	EventSessionShutdown       = "session_shutdown"
	EventInput                 = "input"
	EventBeforeAgentStart      = "before_agent_start"
	EventAgentStart            = "agent_start"
	EventAgentEnd              = "agent_end"
	EventTurnStart             = "turn_start"
	EventTurnEnd               = "turn_end"
	EventMessageStart          = "message_start"
	EventMessageUpdate         = "message_update"
	EventMessageEnd            = "message_end"
	EventToolExecutionStart    = "tool_execution_start"
	EventToolExecutionUpdate   = "tool_execution_update"
	EventToolExecutionEnd      = "tool_execution_end"
	EventContext               = "context"
	EventBeforeProviderRequest = "before_provider_request"
	EventToolCall              = "tool_call"
	EventToolResult            = "tool_result"
	EventModelSelect           = "model_select"
	EventThinkingLevelSelect   = "thinking_level_select"
)

// SessionStartEvent fires once after all extensions are loaded.
type SessionStartEvent struct {
	Type   string `json:"type"`
	Reason string `json:"reason"` // "startup" | "reset"
}

// SessionShutdownEvent fires before the process exits. Release resources here.
type SessionShutdownEvent struct {
	Type string `json:"type"`
}

// InputSource says where a prompt came from.
type InputSource string

const (
	SourceInteractive InputSource = "interactive"
	SourcePrint       InputSource = "print"
	SourceExtension   InputSource = "extension"
)

// InputEvent fires for user input before commands and before the agent starts. Handlers may
// transform the text or handle it entirely.
type InputEvent struct {
	Type              string      `json:"type"`
	Text              string      `json:"text"`
	Source            InputSource `json:"source"`
	StreamingBehavior string      `json:"streamingBehavior,omitempty"` // "steer" | "followUp" while a run is active
}

// InputAction is the outcome of an input handler.
type InputAction string

const (
	InputContinue  InputAction = "continue"
	InputTransform InputAction = "transform"
	InputHandled   InputAction = "handled"
)

// InputResult: transform chains to later handlers; handled stops processing.
type InputResult struct {
	Action InputAction `json:"action"`
	Text   string      `json:"text,omitempty"`
}

// BeforeAgentStartEvent fires after input processing, before the run starts.
type BeforeAgentStartEvent struct {
	Type string `json:"type"`
	// Prompt is the user text (empty when a custom message triggered the run).
	Prompt string `json:"prompt"`
	// SystemPrompt is the prompt as currently proposed, including earlier handlers' overrides.
	SystemPrompt string `json:"systemPrompt"`
}

// BeforeAgentStartResult can inject one custom message and override the system prompt for
// this run.
type BeforeAgentStartResult struct {
	Message      *CustomMessage `json:"message,omitempty"`
	SystemPrompt *string        `json:"systemPrompt,omitempty"`
}

// CustomMessage is an extension-authored transcript entry. Its Content reaches the model as a
// user message; Display controls whether UIs show it.
type CustomMessage struct {
	CustomType string `json:"customType"`
	Content    string `json:"content"`
	Display    bool   `json:"display"`
	Details    any    `json:"details,omitempty"`
}

// ToMessage converts to an agent message.
func (m CustomMessage) ToMessage() agent.Message {
	msg := agent.Message{Role: agent.RoleCustom, CustomType: m.CustomType, Data: customData{Display: m.Display, Details: m.Details}}
	if m.Content != "" {
		msg.Content = []provider.Part{{Type: provider.PartText, Text: m.Content}}
	}
	msg.Timestamp = time.Now().UnixMilli()
	return msg
}

type customData struct {
	Display bool `json:"display"`
	Details any  `json:"details,omitempty"`
}

// IsDisplayed reports whether a custom message should be shown by UIs.
func IsDisplayed(m agent.Message) bool {
	switch d := m.Data.(type) {
	case customData:
		return d.Display
	case map[string]any:
		v, _ := d["display"].(bool)
		return v
	}
	return true
}

// AgentStartEvent and AgentEndEvent bracket one run.
type AgentStartEvent struct {
	Type string `json:"type"`
}

type AgentEndEvent struct {
	Type     string          `json:"type"`
	Messages []agent.Message `json:"messages"`
}

// TurnStartEvent fires before each assistant request.
type TurnStartEvent struct {
	Type      string `json:"type"`
	TurnIndex int    `json:"turnIndex"`
}

// TurnEndEvent fires after the assistant message and its tool results.
type TurnEndEvent struct {
	Type        string          `json:"type"`
	TurnIndex   int             `json:"turnIndex"`
	Message     agent.Message   `json:"message"`
	ToolResults []agent.Message `json:"toolResults"`
	// Continue is the decision proposed so far by earlier handlers.
	Continue bool `json:"continue"`
}

// TurnEndResult can add custom messages (injected before the next request) and ask for one
// more provider request. Guard Continue: an unconditional true loops forever.
type TurnEndResult struct {
	Messages []CustomMessage `json:"messages,omitempty"`
	Continue *bool           `json:"continue,omitempty"`
}

// MessageEvent covers message_start, message_update and message_end (notifications).
type MessageEvent struct {
	Type           string             `json:"type"`
	Message        agent.Message      `json:"message"`
	AssistantEvent *agent.StreamEvent `json:"assistantMessageEvent,omitempty"`
}

// ToolExecutionEvent covers tool_execution_start/update/end (notifications).
type ToolExecutionEvent struct {
	Type          string            `json:"type"`
	ToolCallID    string            `json:"toolCallId"`
	ToolName      string            `json:"toolName"`
	Args          json.RawMessage   `json:"args,omitempty"`
	PartialResult *agent.ToolResult `json:"partialResult,omitempty"`
	Result        *agent.ToolResult `json:"result,omitempty"`
	IsError       bool              `json:"isError,omitempty"`
}

// ContextEvent fires before each provider request with the transcript about to be converted.
// Return replacement messages (pruning, injection); later handlers see the result.
type ContextEvent struct {
	Type     string          `json:"type"`
	Messages []agent.Message `json:"messages"`
}

type ContextResult struct {
	Messages []agent.Message `json:"messages,omitempty"`
}

// BeforeProviderRequestEvent exposes the final request. Handlers may mutate Request in place;
// later handlers see the changes.
type BeforeProviderRequestEvent struct {
	Type    string               `json:"type"`
	Model   string               `json:"model"`
	Request *agent.StreamRequest `json:"-"`
}

// ToolCallEvent fires before a tool executes. Input is mutable: assign a new value to patch
// the arguments (not re-validated). Return Block to stop execution.
type ToolCallEvent struct {
	Type       string          `json:"type"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Input      json.RawMessage `json:"input"`
}

type ToolCallResult struct {
	Block     bool            `json:"block,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	Terminate bool            `json:"terminate,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"` // process extensions patch input here
}

// ToolResultEvent fires after a tool executes. Results chain: later handlers see earlier edits.
type ToolResultEvent struct {
	Type       string          `json:"type"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Input      json.RawMessage `json:"input"`
	Content    agent.Parts     `json:"content"`
	Details    any             `json:"details,omitempty"`
	IsError    bool            `json:"isError"`
}

type ToolResultResult struct {
	Content agent.Parts `json:"content,omitempty"`
	Details any         `json:"details,omitempty"`
	IsError *bool       `json:"isError,omitempty"`
}

// ModelSelectEvent fires after the model changes.
type ModelSelectEvent struct {
	Type     string `json:"type"`
	Model    string `json:"model"`
	Previous string `json:"previous,omitempty"`
	Source   string `json:"source"` // "extension" | "command"
}

// ThinkingLevelSelectEvent fires after the thinking level changes.
type ThinkingLevelSelectEvent struct {
	Type     string              `json:"type"`
	Level    agent.ThinkingLevel `json:"level"`
	Previous agent.ThinkingLevel `json:"previous"`
}

// Command is a slash command.
type Command struct {
	Name        string
	Description string
	// Handler receives the text after the command name.
	Handler func(ctx context.Context, args string, c *Context) error
}

// Flag is a CLI flag registered by an extension (--name).
type Flag struct {
	Name        string
	Description string
	Type        string // "bool" | "string"
	Default     any
}

// ProviderFactory builds a model for a provider name registered by an extension.
type ProviderFactory func(cfg ProviderConfig) (provider.LanguageModel, error)

// ProviderConfig is what a provider factory receives from the merged config.
type ProviderConfig struct {
	Model   string
	APIKey  string
	BaseURL string
	Headers map[string]string
	Options map[string]any
}

// MessageRenderer renders a custom message for the terminal. Return "" to hide it.
type MessageRenderer func(m agent.Message) string

// DeliverAs controls when a message sent by an extension reaches the agent.
type DeliverAs string

const (
	DeliverSteer    DeliverAs = "steer"
	DeliverFollowUp DeliverAs = "followUp"
	DeliverNextTurn DeliverAs = "nextTurn"
)

// SendOptions for API.SendMessage.
type SendOptions struct {
	DeliverAs   DeliverAs `json:"deliverAs,omitempty"`
	TriggerTurn bool      `json:"triggerTurn,omitempty"`
}

// ToolInfo describes a registered tool.
type ToolInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source"` // "builtin" or extension name
	Active      bool   `json:"active"`
}

// CommandInfo describes a registered command.
type CommandInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source"`
}

// ErrorEvent reports a failing extension handler.
type ErrorEvent struct {
	Extension string
	Event     string
	Err       error
}
