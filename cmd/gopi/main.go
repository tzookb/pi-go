// Command gopi is a minimal Go port of the pi coding agent CLI.
//
//	gopi                      interactive REPL
//	gopi -p "fix the tests"   print mode: run once, print the final answer
//	gopi --mode json "..."    JSONL event stream (pi's json mode)
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/tzookb/pi-go/agent"
	"github.com/tzookb/pi-go/config"
	"github.com/tzookb/pi-go/prompt"
	"github.com/tzookb/pi-go/tools"
	"github.com/zendev-sh/goai/provider"
)

const (
	dim   = "\x1b[2m"
	red   = "\x1b[31m"
	cyan  = "\x1b[36m"
	bold  = "\x1b[1m"
	reset = "\x1b[0m"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, red+"error: "+reset+err.Error())
		os.Exit(1)
	}
}

func run() error {
	var (
		flagProvider  = flag.String("provider", "", "provider ("+strings.Join(config.Providers, ", ")+")")
		flagModel     = flag.String("model", "", "model id")
		flagBaseURL   = flag.String("base-url", "", "override provider base URL")
		flagThinking  = flag.String("thinking", "", "thinking level (key into config \"thinking\")")
		flagTools     = flag.String("tools", "", "comma-separated tools (read,bash,edit,write,grep,find,ls)")
		flagPrint     = flag.Bool("p", false, "print mode: run the prompt once and print the final answer")
		flagMode      = flag.String("mode", "text", "output mode for non-interactive runs: text | json")
		flagSystem    = flag.String("system-prompt", "", "replace the default system prompt")
		flagAppend    = flag.String("append-system-prompt", "", "append to the system prompt")
		flagNoContext = flag.Bool("no-context-files", false, "do not load AGENTS.md / CLAUDE.md")
		flagCwd       = flag.String("cwd", "", "working directory (default: current)")
	)
	flag.Parse()

	cwd := *flagCwd
	if cwd == "" {
		var err error
		if cwd, err = os.Getwd(); err != nil {
			return err
		}
	}
	cfg, _, err := config.Load(cwd)
	if err != nil {
		return err
	}
	cfg.Merge(config.Config{Provider: *flagProvider, Model: *flagModel, BaseURL: *flagBaseURL,
		ThinkingLevel: *flagThinking, SystemPrompt: *flagSystem, AppendSystemPrompt: *flagAppend})
	if *flagTools != "" {
		cfg.Tools = strings.Split(*flagTools, ",")
	}

	model, err := cfg.LanguageModel()
	if err != nil {
		return err
	}
	toolset, err := selectTools(cwd, cfg.Tools)
	if err != nil {
		return err
	}
	var contextFiles []prompt.ContextFile
	if !*flagNoContext {
		contextFiles = prompt.LoadContextFiles(cwd, config.AgentDir())
	}
	system := prompt.Build(prompt.Options{
		CustomPrompt: cfg.SystemPrompt,
		Append:       cfg.AppendSystemPrompt,
		Tools:        toolset,
		ContextFiles: contextFiles,
		Cwd:          cwd,
	})

	loop := agent.LoopConfig{
		ToolExecution: agent.ExecutionMode(cfg.ToolExecution),
		StreamOptions: agent.StreamOptions{
			MaxOutputTokens: cfg.MaxOutputTokens,
			Temperature:     cfg.Temperature,
			MaxRetries:      cfg.MaxRetries,
			ProviderOptions: cfg.ProviderOptions,
			PromptCaching:   promptCaching(cfg),
		},
	}
	if len(cfg.Thinking) > 0 {
		levels := cfg.Thinking
		loop.StreamOptions.ThinkingOptions = func(l agent.ThinkingLevel) map[string]any { return levels[string(l)] }
	}
	if cfg.ThinkingLevel != "" && cfg.ThinkingLevel != "off" {
		if _, ok := cfg.Thinking[cfg.ThinkingLevel]; !ok {
			return fmt.Errorf("thinking level %q has no entry in config \"thinking\"", cfg.ThinkingLevel)
		}
	}

	a := agent.New(agent.Options{
		Model:         model,
		SystemPrompt:  system,
		Tools:         toolset,
		ThinkingLevel: agent.ThinkingLevel(cfg.ThinkingLevel),
		SteeringMode:  agent.QueueMode(cfg.SteeringMode),
		FollowUpMode:  agent.QueueMode(cfg.FollowUpMode),
		Loop:          loop,
	})

	promptText := strings.Join(flag.Args(), " ")
	if *flagPrint || *flagMode == "json" {
		if promptText == "" {
			b, _ := readAllStdin()
			promptText = strings.TrimSpace(b)
		}
		if promptText == "" {
			return fmt.Errorf("no prompt given")
		}
		return runOnce(a, promptText, *flagMode == "json")
	}
	fmt.Printf("%sgopi%s %s%s/%s \u00B7 %s%s\n", bold, reset, dim, cfg.Provider, model.ModelID(), cwd, reset)
	fmt.Printf("%sEnter sends \u00B7 while running: Enter steers, '>> text' queues a follow-up \u00B7 Ctrl+C aborts \u00B7 /reset /quit%s\n", dim, reset)
	return interactive(a, promptText)
}

// promptCaching defaults on only where goai supports it.
func promptCaching(c config.Config) bool {
	if c.PromptCaching != nil {
		return *c.PromptCaching
	}
	return c.Provider == "anthropic" || c.Provider == "bedrock"
}

func selectTools(cwd string, names []string) ([]agent.Tool, error) {
	if len(names) == 0 {
		return tools.Coding(cwd), nil
	}
	all := map[string]agent.Tool{}
	for _, t := range tools.All(cwd) {
		all[t.Name] = t
	}
	var out []agent.Tool
	for _, n := range names {
		n = strings.TrimSpace(n)
		t, ok := all[n]
		if !ok {
			return nil, fmt.Errorf("unknown tool %q", n)
		}
		out = append(out, t)
	}
	return out, nil
}

func readAllStdin() (string, error) {
	st, err := os.Stdin.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice != 0 {
		return "", err
	}
	var b strings.Builder
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		b.WriteString(sc.Text())
		b.WriteByte('\n')
	}
	return b.String(), sc.Err()
}

func runOnce(a *agent.Agent, text string, jsonMode bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if jsonMode {
		enc := json.NewEncoder(os.Stdout)
		a.Subscribe(func(e agent.Event) { _ = enc.Encode(e) })
	}
	if err := a.Prompt(ctx, agent.UserText(text)); err != nil {
		return err
	}
	msgs := a.Messages()
	last := msgs[len(msgs)-1]
	if last.Role == agent.RoleAssistant && (last.StopReason == agent.StopError || last.StopReason == agent.StopAborted) {
		return fmt.Errorf("%s", last.ErrorMessage)
	}
	if !jsonMode {
		fmt.Println(last.Text())
	}
	return nil
}

func interactive(a *agent.Agent, initial string) error {
	r := &renderer{}
	a.Subscribe(r.handle)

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

	var wg sync.WaitGroup
	idle := make(chan struct{}, 1)
	start := func(text string) {
		r.mu.Lock()
		r.skipUser = true
		r.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := a.Prompt(context.Background(), agent.UserText(text)); err != nil {
				fmt.Println(red + err.Error() + reset)
			}
			idle <- struct{}{}
		}()
	}
	showPrompt := func() { fmt.Print("\n" + cyan + "> " + reset) }

	if initial != "" {
		fmt.Println(cyan + "> " + reset + initial)
		start(initial)
	} else {
		showPrompt()
	}
	pendingCtrlC := false
	for {
		select {
		case <-idle:
			// A message queued after the loop's last poll would otherwise wait for the next prompt.
			if a.HasQueuedMessages() {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := a.Continue(context.Background()); err != nil {
						fmt.Println(red + err.Error() + reset)
					}
					idle <- struct{}{}
				}()
				continue
			}
			showPrompt()
		case <-sigs:
			if a.IsStreaming() {
				fmt.Println("\n" + dim + "aborting..." + reset)
				a.ClearQueues()
				a.Abort()
				continue
			}
			if pendingCtrlC {
				fmt.Println()
				return nil
			}
			pendingCtrlC = true
			fmt.Print("\n" + dim + "(Ctrl+C again to quit)" + reset)
			showPrompt()
		case line, ok := <-lines:
			if !ok {
				a.WaitForIdle()
				wg.Wait()
				return nil
			}
			pendingCtrlC = false
			line = strings.TrimSpace(line)
			if line == "" {
				if !a.IsStreaming() {
					showPrompt()
				}
				continue
			}
			switch line {
			case "/quit", "/exit":
				a.Abort()
				a.WaitForIdle()
				return nil
			case "/reset":
				if a.IsStreaming() {
					fmt.Println(dim + "busy; Ctrl+C first" + reset)
					continue
				}
				a.Reset()
				fmt.Println(dim + "conversation cleared" + reset)
				showPrompt()
				continue
			}
			if a.IsStreaming() {
				if rest, ok := strings.CutPrefix(line, ">>"); ok {
					a.FollowUp(agent.UserText(strings.TrimSpace(rest)))
					fmt.Println(dim + "queued follow-up" + reset)
				} else {
					a.Steer(agent.UserText(line))
					fmt.Println(dim + "queued steering message" + reset)
				}
				continue
			}
			start(strings.TrimPrefix(line, ">>"))
		}
	}
}

// renderer prints loop events as plain terminal output.
type renderer struct {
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
				fmt.Print(reset + "\n")
				r.inThink = false
			}
			if !r.inText {
				fmt.Println()
				r.inText = true
			}
			fmt.Print(ev.Delta)
		case "thinking_delta":
			if !r.inThink {
				fmt.Print("\n" + dim)
				r.inThink = true
			}
			fmt.Print(ev.Delta)
		}
	case agent.EventMessageEnd:
		if r.inThink {
			fmt.Print(reset)
		}
		if r.inText || r.inThink {
			fmt.Println()
		}
		r.inText, r.inThink = false, false
		m := e.Message
		if m.Role == agent.RoleAssistant && (m.StopReason == agent.StopError || m.StopReason == agent.StopAborted) {
			fmt.Println(red + string(m.StopReason) + ": " + m.ErrorMessage + reset)
		}
		if m.Role == agent.RoleUser {
			if r.skipUser {
				r.skipUser = false
			} else {
				fmt.Println(cyan + "\u203a " + reset + m.Text())
			}
		}
	case agent.EventToolExecutionStart:
		fmt.Printf("%s\u2192 %s%s %s%s\n", cyan, e.ToolName, reset, dim, summarizeArgs(e.ToolName, e.Args)+reset)
	case agent.EventToolExecutionEnd:
		out := resultText(e.Result)
		color := dim
		if e.IsError {
			color = red
		}
		fmt.Println(color + indent(head(out, 8)) + reset)
		if d, ok := e.Result.Details.(tools.EditDetails); ok && d.Diff != "" {
			fmt.Println(colorDiff(head(d.Diff, 40)))
		}
	case agent.EventAgentEnd:
		var u provider.Usage
		for _, m := range e.Messages {
			if m.Role == agent.RoleAssistant {
				u.InputTokens += m.Usage.InputTokens
				u.OutputTokens += m.Usage.OutputTokens
			}
		}
		fmt.Printf("%s[%d in / %d out tokens]%s\n", dim, u.InputTokens, u.OutputTokens, reset)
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
