// Package cli is the gopi command-line front-end. Custom binaries with compiled-in extensions
// call Main after importing their extension packages:
//
//	package main
//
//	import (
//		"github.com/tzookb/pi-go/cli"
//		_ "example.com/my/extension" // calls extension.Register in init
//	)
//
//	func main() { cli.Main() }
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/tzookb/pi-go/agent"
	"github.com/tzookb/pi-go/config"
	"github.com/tzookb/pi-go/extension"
	"github.com/tzookb/pi-go/prompt"
	"github.com/tzookb/pi-go/runtime"
	"github.com/tzookb/pi-go/tools"
	"github.com/zendev-sh/goai/provider"
)

const (
	dim    = "\x1b[2m"
	red    = "\x1b[31m"
	cyan   = "\x1b[36m"
	yellow = "\x1b[33m"
	bold   = "\x1b[1m"
	reset  = "\x1b[0m"
)

// Main runs the CLI and exits.
func Main() {
	if err := Run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, red+"error: "+reset+err.Error())
		os.Exit(1)
	}
}

// preArgs are flags needed before extensions load (they decide which extensions load).
type preArgs struct {
	cwd          string
	extensions   []string
	noExtensions bool
	trustProject bool
}

func scanPreArgs(args []string) preArgs {
	var p preArgs
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") {
			continue
		}
		next := func() string {
			if hasVal {
				return val
			}
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch name {
		case "cwd":
			p.cwd = next()
		case "e", "extension":
			p.extensions = append(p.extensions, next())
		case "no-extensions":
			p.noExtensions = !hasVal || val == "true"
		case "trust-project":
			p.trustProject = !hasVal || val == "true"
		}
	}
	return p
}

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// Run executes the CLI with args (without the program name).
func Run(args []string) error {
	pre := scanPreArgs(args)
	cwd := pre.cwd
	if cwd == "" {
		var err error
		if cwd, err = os.Getwd(); err != nil {
			return err
		}
	}
	cwd, _ = filepath.Abs(cwd)

	layers, err := config.LoadLayers(cwd)
	if err != nil {
		return err
	}
	trusted := pre.trustProject || os.Getenv("GOPI_TRUST_PROJECT") == "1" || layers.IsTrusted(cwd)
	cfg, _, err := config.Load(cwd, trusted)
	if err != nil {
		return err
	}

	// Load extensions before parsing flags so they can register their own.
	runner := extension.NewRunner()
	sources, warnings := collectSources(cwd, cfg, pre, trusted)
	for _, err := range runner.Load(sources) {
		warnings = append(warnings, err.Error())
	}

	fs := flag.NewFlagSet("gopi", flag.ContinueOnError)
	var (
		flagProvider  = fs.String("provider", "", "provider ("+strings.Join(config.Providers, ", ")+", or one registered by an extension)")
		flagModel     = fs.String("model", "", "model id")
		flagBaseURL   = fs.String("base-url", "", "override provider base URL")
		flagThinking  = fs.String("thinking", "", "thinking level (key into config \"thinking\")")
		flagTools     = fs.String("tools", "", "comma-separated built-in tools (read,bash,edit,write,grep,find,ls)")
		flagPrint     = fs.Bool("p", false, "print mode: run the prompt once and print the final answer")
		flagMode      = fs.String("mode", "text", "output mode for non-interactive runs: text | json")
		flagSystem    = fs.String("system-prompt", "", "replace the default system prompt")
		flagAppend    = fs.String("append-system-prompt", "", "append to the system prompt")
		flagNoContext = fs.Bool("no-context-files", false, "do not load AGENTS.md / CLAUDE.md")
		exts          stringList
	)
	fs.String("cwd", "", "working directory (default: current)")
	fs.Var(&exts, "e", "load an extension (file, directory); repeatable")
	fs.Var(&exts, "extension", "same as -e")
	fs.Bool("no-extensions", false, "skip discovered and configured extensions (-e still loads)")
	fs.Bool("trust-project", false, "allow this project's .gopi/extensions and config extensions")

	extFlags := map[string]any{}
	for _, f := range runner.Flags() {
		if fs.Lookup(f.Name) != nil {
			warnings = append(warnings, fmt.Sprintf("extension flag --%s conflicts with an existing flag; ignored", f.Name))
			continue
		}
		switch f.Type {
		case "string":
			def, _ := f.Default.(string)
			extFlags[f.Name] = fs.String(f.Name, def, f.Description)
		default:
			def, _ := f.Default.(bool)
			extFlags[f.Name] = fs.Bool(f.Name, def, f.Description)
		}
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	values := map[string]any{}
	fs.Visit(func(f *flag.Flag) {
		if p, ok := extFlags[f.Name]; ok {
			switch v := p.(type) {
			case *string:
				values[f.Name] = *v
			case *bool:
				values[f.Name] = *v
			}
		}
	})
	runner.SetFlagValues(values)

	cfg.Merge(config.Config{Provider: *flagProvider, Model: *flagModel, BaseURL: *flagBaseURL,
		ThinkingLevel: *flagThinking, SystemPrompt: *flagSystem, AppendSystemPrompt: *flagAppend})
	if *flagTools != "" {
		cfg.Tools = strings.Split(*flagTools, ",")
	}

	model, err := resolveModel(cfg, runner)
	if err != nil {
		return err
	}

	mode := "interactive"
	switch {
	case *flagMode == "json":
		mode = "json"
	case *flagPrint:
		mode = "print"
	}
	out := &output{}
	var ui extension.UI = extension.NoUI{Log: func(s string) { fmt.Fprintln(os.Stderr, s) }}
	var tui *termUI
	if mode == "interactive" {
		tui = newTermUI(out)
		ui = tui
	}
	if mode == "json" {
		runner.OnError(func(e extension.ErrorEvent) {
			fmt.Fprintf(os.Stderr, "extension %s: %s: %v\n", e.Extension, e.Event, e.Err)
		})
	} else {
		runner.OnError(func(e extension.ErrorEvent) {
			out.println(fmt.Sprintf("%sextension %s: %s handler failed: %v%s", red, e.Extension, e.Event, e.Err, reset))
		})
	}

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

	var contextFiles []prompt.ContextFile
	if !*flagNoContext {
		contextFiles = prompt.LoadContextFiles(cwd, config.AgentDir())
	}
	builtins := tools.All(cwd)
	defaults := cfg.Tools
	if len(defaults) == 0 {
		defaults = []string{"read", "bash", "edit", "write"}
	}
	sess, err := runtime.New(runtime.Options{
		Cwd: cwd, Mode: mode, Model: model,
		BuiltinTools: builtins, DefaultActive: defaults,
		ThinkingLevel: agent.ThinkingLevel(cfg.ThinkingLevel),
		SteeringMode:  agent.QueueMode(cfg.SteeringMode),
		FollowUpMode:  agent.QueueMode(cfg.FollowUpMode),
		Loop:          loop,
		Prompt: prompt.Options{
			CustomPrompt: cfg.SystemPrompt,
			Append:       cfg.AppendSystemPrompt,
			ContextFiles: contextFiles,
		},
		Runner: runner,
		UI:     ui,
	})
	if err != nil {
		return err
	}

	promptText := strings.Join(fs.Args(), " ")
	if mode != "interactive" {
		for _, w := range warnings {
			fmt.Fprintln(os.Stderr, "warning: "+w)
		}
		if promptText == "" {
			b, _ := readAllStdin()
			promptText = strings.TrimSpace(b)
		}
		if promptText == "" {
			return fmt.Errorf("no prompt given")
		}
		return runOnce(sess, promptText, mode == "json")
	}

	out.printf("%sgopi%s %s%s/%s · %s%s\n", bold, reset, dim, cfg.Provider, model.ModelID(), cwd, reset)
	if n := len(runner.Extensions()); n > 0 {
		var names []string
		for _, e := range runner.Extensions() {
			names = append(names, e.Name)
		}
		out.printf("%sextensions: %s%s\n", dim, strings.Join(names, ", "), reset)
	}
	for _, w := range warnings {
		out.println(yellow + "warning: " + w + reset)
	}
	out.printf("%sEnter sends · while running: Enter steers, '>> text' queues a follow-up · Ctrl+C aborts · /help%s\n", dim, reset)
	return interactive(sess, tui, out, promptText)
}

func resolveModel(cfg config.Config, runner *extension.Runner) (provider.LanguageModel, error) {
	if f, ok := runner.Provider(cfg.Provider); ok {
		if cfg.Model == "" {
			return nil, fmt.Errorf("provider %q needs a model", cfg.Provider)
		}
		key := cfg.APIKey
		if key == "" && cfg.APIKeyEnv != "" {
			key = os.Getenv(cfg.APIKeyEnv)
		}
		return f(extension.ProviderConfig{Model: cfg.Model, APIKey: key, BaseURL: cfg.BaseURL, Headers: cfg.Headers, Options: cfg.ProviderOptions})
	}
	return cfg.LanguageModel()
}

// collectSources gathers compiled-in, discovered, configured and -e extensions, in that order.
func collectSources(cwd string, cfg config.Config, pre preArgs, trusted bool) ([]extension.Source, []string) {
	disabled := map[string]bool{}
	for _, n := range cfg.DisabledExtensions {
		disabled[n] = true
	}
	var sources []extension.Source
	var warnings []string
	seen := map[string]bool{}
	add := func(s extension.Source) {
		if disabled[s.Name] || seen[s.Origin] {
			return
		}
		seen[s.Origin] = true
		sources = append(sources, s)
	}
	addSpec := func(spec extension.ProcessSpec) { add(extension.ProcessSource(spec, cwd)) }

	for _, s := range extension.Registered() {
		add(s)
	}
	if !pre.noExtensions {
		specs, errs := extension.Discover(filepath.Join(config.AgentDir(), "extensions"))
		for _, e := range errs {
			warnings = append(warnings, e.Error())
		}
		for _, s := range specs {
			addSpec(s)
		}
		projDir := filepath.Join(cwd, ".gopi", "extensions")
		if trusted {
			specs, errs := extension.Discover(projDir)
			for _, e := range errs {
				warnings = append(warnings, e.Error())
			}
			for _, s := range specs {
				addSpec(s)
			}
		} else if entries, err := os.ReadDir(projDir); err == nil && len(entries) > 0 {
			warnings = append(warnings, fmt.Sprintf("project extensions in %s were not loaded: project is not trusted (use --trust-project or add it to trustedProjects in %s)", projDir, filepath.Join(config.AgentDir(), "config.json")))
		}
		for _, e := range cfg.Extensions {
			if e.Path != "" {
				spec, err := extension.SpecForPath(expandPath(e.Path, cwd))
				if err != nil {
					warnings = append(warnings, err.Error())
					continue
				}
				if e.Name != "" {
					spec.Name = e.Name
				}
				addSpec(spec)
				continue
			}
			if e.Command == "" {
				warnings = append(warnings, "config extension entry needs path or command")
				continue
			}
			addSpec(extension.ProcessSpec{Name: e.Name, Command: e.Command, Args: e.Args, Env: e.Env, Origin: "config:" + e.Command})
		}
	}
	for _, p := range pre.extensions {
		spec, err := extension.SpecForPath(expandPath(p, cwd))
		if err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		addSpec(spec)
	}
	return sources, warnings
}

func expandPath(p, cwd string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(h, strings.TrimPrefix(p, "~"))
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	return p
}

func promptCaching(c config.Config) bool {
	if c.PromptCaching != nil {
		return *c.PromptCaching
	}
	return c.Provider == "anthropic" || c.Provider == "bedrock"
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

func runOnce(s *runtime.Session, text string, jsonMode bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer s.Close(context.Background())
	if jsonMode {
		enc := json.NewEncoder(os.Stdout)
		s.Subscribe(func(e agent.Event) { _ = enc.Encode(e) })
	}
	s.Start(ctx)
	if err := s.Submit(ctx, text, extension.SourcePrint, false); err != nil {
		return err
	}
	msgs := s.Messages()
	if len(msgs) == 0 {
		return nil
	}
	last := msgs[len(msgs)-1]
	if last.Role == agent.RoleAssistant && (last.StopReason == agent.StopError || last.StopReason == agent.StopAborted) {
		return fmt.Errorf("%s", last.ErrorMessage)
	}
	if !jsonMode && last.Role == agent.RoleAssistant {
		fmt.Println(last.Text())
	}
	return nil
}
