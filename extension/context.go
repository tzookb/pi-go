package extension

import (
	"context"
	"errors"

	"github.com/tzookb/pi-go/agent"
	"github.com/zendev-sh/goai/provider"
)

// Host is what the runtime exposes to extensions. runtime.Session implements it.
type Host interface {
	Cwd() string
	Mode() string // "interactive" | "print" | "json"
	Model() provider.LanguageModel
	SetModel(m provider.LanguageModel) error
	ThinkingLevel() agent.ThinkingLevel
	SetThinkingLevel(l agent.ThinkingLevel)
	IsIdle() bool
	Abort()
	HasPendingMessages() bool
	SystemPrompt() string
	Messages() []agent.Message
	SendMessage(m CustomMessage, opts SendOptions) error
	SendUserMessage(text string, deliverAs DeliverAs) error
	ActiveTools() []string
	SetActiveTools(names []string) error
	AllTools() []ToolInfo
	Commands() []CommandInfo
	Shutdown()
}

// NotifyLevel for UI.Notify.
type NotifyLevel string

const (
	NotifyInfo    NotifyLevel = "info"
	NotifyWarning NotifyLevel = "warning"
	NotifyError   NotifyLevel = "error"
)

// ErrNoUI is returned by interactive UI calls when no UI is attached (print/json mode).
var ErrNoUI = errors.New("no interactive UI")

// UI is the user-interaction surface. In non-interactive modes it is NoUI.
type UI interface {
	Notify(msg string, level NotifyLevel)
	Confirm(ctx context.Context, title, message string) (bool, error)
	Input(ctx context.Context, title, placeholder string) (string, error)
	Select(ctx context.Context, title string, options []string) (string, error)
	// SetStatus shows (or clears, with "") a persistent status line keyed by key.
	SetStatus(key, text string)
}

// NoUI answers every question with ErrNoUI and drops notifications to stderr via the logger.
type NoUI struct{ Log func(string) }

func (n NoUI) Notify(msg string, level NotifyLevel) {
	if n.Log != nil {
		n.Log(string(level) + ": " + msg)
	}
}
func (NoUI) Confirm(context.Context, string, string) (bool, error)    { return false, ErrNoUI }
func (NoUI) Input(context.Context, string, string) (string, error)    { return "", ErrNoUI }
func (NoUI) Select(context.Context, string, []string) (string, error) { return "", ErrNoUI }
func (NoUI) SetStatus(string, string)                                 {}

// Context is passed to every handler, tool and command. It is a thin view over the Host.
type Context struct {
	host Host
	ui   UI
	// Extension is the name of the extension the handler belongs to.
	Extension string
}

func (c *Context) Cwd() string                        { return c.host.Cwd() }
func (c *Context) Mode() string                       { return c.host.Mode() }
func (c *Context) HasUI() bool                        { _, none := c.ui.(NoUI); return !none }
func (c *Context) UI() UI                             { return c.ui }
func (c *Context) Model() provider.LanguageModel      { return c.host.Model() }
func (c *Context) ThinkingLevel() agent.ThinkingLevel { return c.host.ThinkingLevel() }
func (c *Context) IsIdle() bool                       { return c.host.IsIdle() }
func (c *Context) Abort()                             { c.host.Abort() }
func (c *Context) HasPendingMessages() bool           { return c.host.HasPendingMessages() }
func (c *Context) SystemPrompt() string               { return c.host.SystemPrompt() }
func (c *Context) Messages() []agent.Message          { return c.host.Messages() }
func (c *Context) Shutdown()                          { c.host.Shutdown() }
func (c *Context) Host() Host                         { return c.host }
