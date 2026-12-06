package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"

	"github.com/tzookb/pi-go/agent"
	"github.com/tzookb/pi-go/extension"
	"github.com/tzookb/pi-go/runtime"
	"github.com/tzookb/pi-go/tools"
	"github.com/zendev-sh/goai/provider"
)

func interactive(s *runtime.Session, ui *termUI, out *output, initial string) error {
	r := &renderer{out: out, runner: s.Runner()}
	s.Subscribe(r.handle)

	quit := make(chan struct{})
	var quitOnce sync.Once
	registerBuiltinCommands(s, out, func() { quitOnce.Do(func() { close(quit) }) })

	ready := make(chan struct{}, 16)
	s.OnIdle(func() { ready <- struct{}{} })
	showPrompt := func() { out.printf("\n%s> %s", cyan, reset) }

	ctx := context.Background()
	s.Start(ctx)
	defer s.Close(ctx)

	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	defer signal.Stop(sigs)

	var wg sync.WaitGroup
	submit := func(text string, followUp bool) {
		if !strings.HasPrefix(text, "/") {
			r.mu.Lock()
			r.skipUser = s.IsIdle()
			r.mu.Unlock()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Submit(ctx, text, extension.SourceInteractive, followUp); err != nil {
				if errors.Is(err, runtime.ErrBusy) {
					out.println(dim + "busy" + reset)
				} else {
					out.println(red + err.Error() + reset)
				}
			}
			ready <- struct{}{}
		}()
	}

	if initial != "" {
		out.println(cyan + "> " + reset + initial)
		submit(initial, false)
	} else {
		showPrompt()
	}
	pendingCtrlC := false
	for {
		select {
		case <-quit:
			return nil
		case <-s.Done():
			out.println(dim + "shutdown requested by extension" + reset)
			return nil
		case <-ready:
			if s.IsIdle() && !s.HasPendingMessages() {
				showPrompt()
			}
		case <-sigs:
			if ch := ui.takePending(); ch != nil {
				ch <- ""
				continue
			}
			if !s.IsIdle() {
				out.println("\n" + dim + "aborting..." + reset)
				s.Abort()
				continue
			}
			if pendingCtrlC {
				out.println("")
				return nil
			}
			pendingCtrlC = true
			out.printf("\n%s(Ctrl+C again to quit)%s", dim, reset)
			showPrompt()
		case line, ok := <-lines:
			if !ok {
				wg.Wait()
				return nil
			}
			if ch := ui.takePending(); ch != nil {
				ch <- line
				continue
			}
			pendingCtrlC = false
			line = strings.TrimSpace(line)
			if line == "" {
				if s.IsIdle() {
					showPrompt()
				}
				continue
			}
			busy := !s.IsIdle()
			if rest, ok := strings.CutPrefix(line, ">>"); ok {
				submit(strings.TrimSpace(rest), true)
				if busy {
					out.println(dim + "queued follow-up" + reset)
				}
				continue
			}
			submit(line, false)
			if busy && !strings.HasPrefix(line, "/") {
				out.println(dim + "queued steering message" + reset)
			}
		}
	}
}

func registerBuiltinCommands(s *runtime.Session, out *output, quit func()) {
	s.RegisterCommand(runtime.Command{Name: "help", Description: "List commands", Run: func(context.Context, string) error {
		for _, c := range s.Commands() {
			src := ""
			if c.Source != "builtin" {
				src = dim + " (" + c.Source + ")" + reset
			}
			out.printf("  /%-14s %s%s\n", c.Name, c.Description, src)
		}
		return nil
	}})
	s.RegisterCommand(runtime.Command{Name: "quit", Description: "Exit", Run: func(context.Context, string) error { quit(); return nil }})
	s.RegisterCommand(runtime.Command{Name: "exit", Description: "Exit", Run: func(context.Context, string) error { quit(); return nil }})
	s.RegisterCommand(runtime.Command{Name: "reset", Description: "Clear the conversation", Run: func(ctx context.Context, _ string) error {
		if err := s.Reset(ctx); err != nil {
			return err
		}
		out.println(dim + "conversation cleared" + reset)
		return nil
	}})
	s.RegisterCommand(runtime.Command{Name: "tools", Description: "List tools, or set active ones: /tools read,bash,...", Run: func(_ context.Context, args string) error {
		if args != "" {
			var names []string
			for _, n := range strings.Split(args, ",") {
				if n = strings.TrimSpace(n); n != "" {
					names = append(names, n)
				}
			}
			if err := s.SetActiveTools(names); err != nil {
				return err
			}
		}
		for _, t := range s.AllTools() {
			mark := "  "
			if t.Active {
				mark = cyan + "* " + reset
			}
			out.printf("%s%-8s %s(%s)%s\n", mark, t.Name, dim, t.Source, reset)
		}
		return nil
	}})
	s.RegisterCommand(runtime.Command{Name: "extensions", Description: "List loaded extensions", Run: func(context.Context, string) error {
		exts := s.Runner().Extensions()
		if len(exts) == 0 {
			out.println(dim + "no extensions loaded" + reset)
		}
		for _, e := range exts {
			out.printf("  %-16s %s%s%s\n", e.Name, dim, e.Origin, reset)
		}
		return nil
	}})
}

// renderer prints session events as plain terminal output.
type renderer struct {
	out      *output
	runner   *extension.Runner
	mu       sync.Mutex
	inText   bool
	inThink  bool
	skipUser bool // the typed prompt is already on screen
}

func (r *renderer) handle(e agent.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch e.Type {
	case agent.EventMessageUpdate:
		ev := e.AssistantEvent
		switch ev.Type {
		case "text_delta":
			if r.inThink {
				r.out.printf("%s\n", reset)
				r.inThink = false
			}
			if !r.inText {
				r.out.println("")
				r.inText = true
			}
			r.out.printf("%s", ev.Delta)
		case "thinking_delta":
			if !r.inThink {
				r.out.printf("\n%s", dim)
				r.inThink = true
			}
			r.out.printf("%s", ev.Delta)
		}
	case agent.EventMessageEnd:
		if r.inThink {
			r.out.printf("%s", reset)
		}
		if r.inText || r.inThink {
			r.out.println("")
		}
		r.inText, r.inThink = false, false
		m := e.Message
		switch m.Role {
		case agent.RoleAssistant:
			if m.StopReason == agent.StopError || m.StopReason == agent.StopAborted {
				r.out.println(red + string(m.StopReason) + ": " + m.ErrorMessage + reset)
			}
		case agent.RoleUser:
			if r.skipUser {
				r.skipUser = false
			} else {
				r.out.println(cyan + "› " + reset + m.Text())
			}
		case agent.RoleCustom:
			if render, ok := r.runner.Renderer(m.CustomType); ok {
				if s := render(*m); s != "" {
					r.out.println(s)
				}
			} else if extension.IsDisplayed(*m) && m.Text() != "" {
				r.out.println(dim + "[" + m.CustomType + "] " + reset + m.Text())
			}
		}
	case agent.EventToolExecutionStart:
		r.out.printf("%s→ %s%s %s%s%s\n", cyan, e.ToolName, reset, dim, summarizeArgs(e.ToolName, e.Args), reset)
	case agent.EventToolExecutionEnd:
		color := dim
		if e.IsError {
			color = red
		}
		r.out.println(color + indent(head(resultText(e.Result), 8)) + reset)
		if e.Result != nil {
			if d, ok := e.Result.Details.(tools.EditDetails); ok && d.Diff != "" {
				r.out.println(colorDiff(head(d.Diff, 40)))
			}
		}
	case agent.EventAgentEnd:
		var u provider.Usage
		for _, m := range e.Messages {
			if m.Role == agent.RoleAssistant {
				u.InputTokens += m.Usage.InputTokens
				u.OutputTokens += m.Usage.OutputTokens
			}
		}
		r.out.printf("%s[%d in / %d out tokens]%s\n", dim, u.InputTokens, u.OutputTokens, reset)
	}
}

func summarizeArgs(tool string, raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return string(raw)
	}
	switch tool {
	case "bash":
		return fmt.Sprint(m["command"])
	case "read", "write", "edit", "ls":
		if p, ok := m["path"]; ok {
			return fmt.Sprint(p)
		}
	case "grep", "find":
		return fmt.Sprint(m["pattern"])
	}
	b, _ := json.Marshal(m)
	return head(string(b), 1)
}

func resultText(r *agent.ToolResult) string {
	if r == nil {
		return ""
	}
	var parts []string
	for _, p := range r.Content {
		if p.Type == provider.PartText {
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func head(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[:n], "\n") + fmt.Sprintf("\n... (%d more lines)", len(lines)-n)
}

func indent(s string) string { return "  " + strings.ReplaceAll(s, "\n", "\n  ") }

func colorDiff(d string) string {
	var b strings.Builder
	for _, l := range strings.Split(d, "\n") {
		switch {
		case strings.HasPrefix(l, "+"):
			b.WriteString("  \x1b[32m" + l + reset + "\n")
		case strings.HasPrefix(l, "-"):
			b.WriteString("  " + red + l + reset + "\n")
		default:
			b.WriteString("  " + dim + l + reset + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
