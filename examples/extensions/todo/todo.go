// Package todo gives the model a todo list tool, a /todos command, and keeps the open items in
// the system prompt so they survive long conversations. It shows tools with state, commands,
// before_agent_start, custom messages and message renderers.
package todo

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/tzookb/pi-go/agent"
	"github.com/tzookb/pi-go/extension"
)

type item struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
	Done bool   `json:"done"`
}

type list struct {
	mu    sync.Mutex
	items []item
	next  int
}

func (l *list) render() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.items) == 0 {
		return "(no todos)"
	}
	var b strings.Builder
	for _, it := range l.items {
		mark := " "
		if it.Done {
			mark = "x"
		}
		fmt.Fprintf(&b, "[%s] %d. %s\n", mark, it.ID, it.Text)
	}
	return strings.TrimRight(b.String(), "\n")
}

func init() {
	extension.Register("todo", func(pi *extension.API) error {
		l := &list{next: 1}

		pi.RegisterTool(agent.Tool{
			Name:          "todo",
			Description:   "Manage a todo list for the current task. Actions: add (text), done (id), list, clear.",
			PromptSnippet: "Track multi-step work in a todo list",
			PromptGuidelines: []string{
				"For tasks with 3+ steps, add todos first and mark each done as you finish it.",
			},
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"action":{"enum":["add","done","list","clear"]},
				"text":{"type":"string","description":"Todo text (add)"},
				"id":{"type":"integer","description":"Todo id (done)"}},
				"required":["action"]}`),
			Execute: func(ctx context.Context, _ string, raw json.RawMessage, _ func(agent.ToolResult)) (agent.ToolResult, error) {
				var a struct {
					Action string `json:"action"`
					Text   string `json:"text"`
					ID     int    `json:"id"`
				}
				if err := json.Unmarshal(raw, &a); err != nil {
					return agent.ToolResult{}, err
				}
				l.mu.Lock()
				switch a.Action {
				case "add":
					if a.Text == "" {
						l.mu.Unlock()
						return agent.ToolResult{}, fmt.Errorf("text is required for add")
					}
					l.items = append(l.items, item{ID: l.next, Text: a.Text})
					l.next++
				case "done":
					found := false
					for i := range l.items {
						if l.items[i].ID == a.ID {
							l.items[i].Done, found = true, true
						}
					}
					if !found {
						l.mu.Unlock()
						return agent.ToolResult{}, fmt.Errorf("no todo with id %d", a.ID)
					}
				case "clear":
					l.items = nil
				}
				l.mu.Unlock()
				return agent.TextResult(l.render(), nil), nil
			},
		})

		pi.RegisterCommand(extension.Command{Name: "todos", Description: "Show the todo list", Handler: func(ctx context.Context, _ string, c *extension.Context) error {
			return pi.SendMessage(extension.CustomMessage{CustomType: "todo", Display: true}, extension.SendOptions{})
		}})

		// Keep open todos in the system prompt for every run.
		pi.OnBeforeAgentStart(func(ctx context.Context, e *extension.BeforeAgentStartEvent, c *extension.Context) (*extension.BeforeAgentStartResult, error) {
			l.mu.Lock()
			open := 0
			for _, it := range l.items {
				if !it.Done {
					open++
				}
			}
			l.mu.Unlock()
			if open == 0 {
				return nil, nil
			}
			sp := e.SystemPrompt + "\n\n<todos>\n" + l.render() + "\n</todos>"
			return &extension.BeforeAgentStartResult{SystemPrompt: &sp}, nil
		})

		// The /todos message carries no model-facing content; render the list instead.
		pi.RegisterMessageRenderer("todo", func(agent.Message) string { return "todos:\n" + l.render() })

		pi.OnSessionStart(func(ctx context.Context, e *extension.SessionStartEvent, c *extension.Context) error {
			if e.Reason == "reset" {
				l.mu.Lock()
				l.items, l.next = nil, 1
				l.mu.Unlock()
			}
			return nil
		})
		return nil
	})
}
