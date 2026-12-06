// Package config loads gopi settings. There is no default provider or model: they must come
// from a config file, environment variables, or flags.
//
// Precedence (later wins): ~/.gopi/config.json, <project>/.gopi/config.json, GOPI_* env vars,
// command-line flags.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zendev-sh/goai/provider"
	"github.com/zendev-sh/goai/provider/anthropic"
	"github.com/zendev-sh/goai/provider/bedrock"
	"github.com/zendev-sh/goai/provider/compat"
	"github.com/zendev-sh/goai/provider/deepseek"
	"github.com/zendev-sh/goai/provider/google"
	"github.com/zendev-sh/goai/provider/groq"
	"github.com/zendev-sh/goai/provider/mistral"
	"github.com/zendev-sh/goai/provider/ollama"
	"github.com/zendev-sh/goai/provider/openai"
	"github.com/zendev-sh/goai/provider/openrouter"
	"github.com/zendev-sh/goai/provider/xai"
)

// Config is the merged configuration.
type Config struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// APIKey is used as-is; APIKeyEnv names an env var to read it from. When both are empty the
	// provider's own env var applies (ANTHROPIC_API_KEY, OPENAI_API_KEY, ...).
	APIKey    string            `json:"apiKey,omitempty"`
	APIKeyEnv string            `json:"apiKeyEnv,omitempty"`
	BaseURL   string            `json:"baseUrl,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Region    string            `json:"region,omitempty"` // bedrock

	MaxOutputTokens int            `json:"maxOutputTokens,omitempty"`
	Temperature     *float64       `json:"temperature,omitempty"`
	MaxRetries      int            `json:"maxRetries,omitempty"`
	PromptCaching   *bool          `json:"promptCaching,omitempty"`
	ProviderOptions map[string]any `json:"providerOptions,omitempty"`
	// ThinkingLevel selects an entry from Thinking, whose value is merged into providerOptions.
	ThinkingLevel string                    `json:"thinkingLevel,omitempty"`
	Thinking      map[string]map[string]any `json:"thinking,omitempty"`

	Tools              []string `json:"tools,omitempty"` // default: read, bash, edit, write
	SystemPrompt       string   `json:"systemPrompt,omitempty"`
	AppendSystemPrompt string   `json:"appendSystemPrompt,omitempty"`
	ToolExecution      string   `json:"toolExecution,omitempty"` // parallel | sequential
	SteeringMode       string   `json:"steeringMode,omitempty"`  // one-at-a-time | all
	FollowUpMode       string   `json:"followUpMode,omitempty"`

	// Extensions are extra process extensions: a path (file or directory) or an object
	// {"name", "command", "args", "env"}. Project-level entries load only for trusted projects.
	Extensions []ExtensionEntry `json:"extensions,omitempty"`
	// DisabledExtensions names extensions (compiled-in or discovered) not to load.
	DisabledExtensions []string `json:"disabledExtensions,omitempty"`
	// TrustedProjects lists project roots whose .gopi/extensions and config extensions may run.
	// Only read from the global config.
	TrustedProjects []string `json:"trustedProjects,omitempty"`
}

// ExtensionEntry is a path or an explicit command.
type ExtensionEntry struct {
	Path    string            `json:"path,omitempty"`
	Name    string            `json:"name,omitempty"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// UnmarshalJSON accepts "path" or {...}.
func (e *ExtensionEntry) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		e.Path = s
		return nil
	}
	type plain ExtensionEntry
	return json.Unmarshal(b, (*plain)(e))
}

// Layers holds the config files separately so callers can apply trust rules.
type Layers struct {
	Global, Project         Config
	GlobalPath, ProjectPath string
	Loaded                  []string
}

// AgentDir is the global config directory (GOPI_DIR or ~/.gopi).
func AgentDir() string {
	if d := os.Getenv("GOPI_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".gopi"
	}
	return filepath.Join(home, ".gopi")
}

// LoadLayers reads the global and project config files without merging.
func LoadLayers(cwd string) (Layers, error) {
	l := Layers{GlobalPath: filepath.Join(AgentDir(), "config.json"), ProjectPath: filepath.Join(cwd, ".gopi", "config.json")}
	for i, p := range []string{l.GlobalPath, l.ProjectPath} {
		b, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return l, err
		}
		var layer Config
		if err := json.Unmarshal(b, &layer); err != nil {
			return l, fmt.Errorf("%s: %w", p, err)
		}
		if i == 0 {
			l.Global = layer
		} else {
			layer.TrustedProjects = nil // a project cannot trust itself
			l.Project = layer
		}
		l.Loaded = append(l.Loaded, p)
	}
	return l, nil
}

// IsTrusted reports whether cwd is inside a project listed in the global trustedProjects.
func (l Layers) IsTrusted(cwd string) bool {
	abs, _ := filepath.Abs(cwd)
	for _, t := range l.Global.TrustedProjects {
		t, _ = filepath.Abs(expandHome(t))
		if abs == t || strings.HasPrefix(abs, t+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// Load merges the global and project config files with environment overrides. Project-level
// extensions are kept only when trusted is true.
func Load(cwd string, trusted bool) (Config, Layers, error) {
	l, err := LoadLayers(cwd)
	if err != nil {
		return Config{}, l, err
	}
	var c Config
	c.Merge(l.Global)
	proj := l.Project
	if !trusted {
		proj.Extensions = nil
	}
	c.Merge(proj)
	env := Config{
		Provider:      os.Getenv("GOPI_PROVIDER"),
		Model:         os.Getenv("GOPI_MODEL"),
		BaseURL:       os.Getenv("GOPI_BASE_URL"),
		ThinkingLevel: os.Getenv("GOPI_THINKING"),
	}
	c.Merge(env)
	c.TrustedProjects = l.Global.TrustedProjects
	return c, l, nil
}

// Merge overlays non-zero fields of o onto c. Maps are merged key by key.
func (c *Config) Merge(o Config) {
	set := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	set(&c.Provider, o.Provider)
	set(&c.Model, o.Model)
	set(&c.APIKey, o.APIKey)
	set(&c.APIKeyEnv, o.APIKeyEnv)
	set(&c.BaseURL, o.BaseURL)
	set(&c.Region, o.Region)
	set(&c.ThinkingLevel, o.ThinkingLevel)
	set(&c.SystemPrompt, o.SystemPrompt)
	set(&c.AppendSystemPrompt, o.AppendSystemPrompt)
	set(&c.ToolExecution, o.ToolExecution)
	set(&c.SteeringMode, o.SteeringMode)
	set(&c.FollowUpMode, o.FollowUpMode)
	if o.MaxOutputTokens != 0 {
		c.MaxOutputTokens = o.MaxOutputTokens
	}
	if o.MaxRetries != 0 {
		c.MaxRetries = o.MaxRetries
	}
	if o.Temperature != nil {
		c.Temperature = o.Temperature
	}
	if o.PromptCaching != nil {
		c.PromptCaching = o.PromptCaching
	}
	if o.Tools != nil {
		c.Tools = o.Tools
	}
	c.Extensions = append(c.Extensions, o.Extensions...)
	c.DisabledExtensions = append(c.DisabledExtensions, o.DisabledExtensions...)
	for k, v := range o.Headers {
		if c.Headers == nil {
			c.Headers = map[string]string{}
		}
		c.Headers[k] = v
	}
	for k, v := range o.ProviderOptions {
		if c.ProviderOptions == nil {
			c.ProviderOptions = map[string]any{}
		}
		c.ProviderOptions[k] = v
	}
	for k, v := range o.Thinking {
		if c.Thinking == nil {
			c.Thinking = map[string]map[string]any{}
		}
		c.Thinking[k] = v
	}
}

// Providers lists the supported provider names.
var Providers = []string{"anthropic", "openai", "google", "bedrock", "ollama", "openrouter", "groq", "xai", "deepseek", "mistral", "compat"}

// ErrNotConfigured is returned when provider or model is missing.
var ErrNotConfigured = errors.New("no provider/model configured")

// LanguageModel builds the goai language model.
func (c Config) LanguageModel() (provider.LanguageModel, error) {
	if c.Provider == "" || c.Model == "" {
		return nil, fmt.Errorf(`%w. Set them in %s:
  {"provider": "anthropic", "model": "<model-id>"}
or with GOPI_PROVIDER/GOPI_MODEL, or --provider/--model.
Providers: %s`, ErrNotConfigured, filepath.Join(AgentDir(), "config.json"), strings.Join(Providers, ", "))
	}
	key := c.APIKey
	if key == "" && c.APIKeyEnv != "" {
		key = os.Getenv(c.APIKeyEnv)
		if key == "" {
			return nil, fmt.Errorf("apiKeyEnv %s is not set", c.APIKeyEnv)
		}
	}
	id := c.Model
	switch c.Provider {
	case "anthropic":
		return build(anthropic.Chat, id, key, c, anthropic.WithAPIKey, anthropic.WithBaseURL, anthropic.WithHeaders), nil
	case "openai":
		return build(openai.Chat, id, key, c, openai.WithAPIKey, openai.WithBaseURL, openai.WithHeaders), nil
	case "google":
		return build(google.Chat, id, key, c, google.WithAPIKey, google.WithBaseURL, google.WithHeaders), nil
	case "openrouter":
		return build(openrouter.Chat, id, key, c, openrouter.WithAPIKey, openrouter.WithBaseURL, openrouter.WithHeaders), nil
	case "groq":
		return build(groq.Chat, id, key, c, groq.WithAPIKey, groq.WithBaseURL, groq.WithHeaders), nil
	case "xai":
		return build(xai.Chat, id, key, c, xai.WithAPIKey, xai.WithBaseURL, xai.WithHeaders), nil
	case "deepseek":
		return build(deepseek.Chat, id, key, c, deepseek.WithAPIKey, deepseek.WithBaseURL, deepseek.WithHeaders), nil
	case "mistral":
		return build(mistral.Chat, id, key, c, mistral.WithAPIKey, mistral.WithBaseURL, mistral.WithHeaders), nil
	case "compat":
		if c.BaseURL == "" {
			return nil, errors.New(`provider "compat" needs baseUrl (any OpenAI-compatible endpoint)`)
		}
		return build(compat.Chat, id, key, c, compat.WithAPIKey, compat.WithBaseURL, compat.WithHeaders), nil
	case "bedrock":
		var opts []bedrock.Option
		if c.Region != "" {
			opts = append(opts, bedrock.WithRegion(c.Region))
		}
		if key != "" {
			opts = append(opts, bedrock.WithBearerToken(key))
		}
		if c.BaseURL != "" {
			opts = append(opts, bedrock.WithBaseURL(c.BaseURL))
		}
		if len(c.Headers) > 0 {
			opts = append(opts, bedrock.WithHeaders(c.Headers))
		}
		return bedrock.Chat(id, opts...), nil
	case "ollama":
		var opts []ollama.Option
		if c.BaseURL != "" {
			opts = append(opts, ollama.WithBaseURL(c.BaseURL))
		}
		if len(c.Headers) > 0 {
			opts = append(opts, ollama.WithHeaders(c.Headers))
		}
		return ollama.Chat(id, opts...), nil
	}
	return nil, fmt.Errorf("unknown provider %q (supported: %s)", c.Provider, strings.Join(Providers, ", "))
}

func build[O any](chat func(string, ...O) provider.LanguageModel, id, key string, c Config,
	withKey func(string) O, withBase func(string) O, withHeaders func(map[string]string) O) provider.LanguageModel {
	var opts []O
	if key != "" {
		opts = append(opts, withKey(key))
	}
	if c.BaseURL != "" {
		opts = append(opts, withBase(c.BaseURL))
	}
	if len(c.Headers) > 0 {
		opts = append(opts, withHeaders(c.Headers))
	}
	return chat(id, opts...)
}
