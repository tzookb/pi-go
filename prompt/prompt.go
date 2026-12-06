// Package prompt builds pi's structured system prompt and loads project context files.
package prompt

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tzookb/pi-go/agent"
)

// ContextFile is a loaded AGENTS.md / CLAUDE.md.
type ContextFile struct {
	Path    string
	Content string
}

// Options mirror pi's BuildSystemPromptOptions.
type Options struct {
	// CustomPrompt replaces the default preamble, tools, and rules sections.
	CustomPrompt string
	// Append is added after the rules (pi's appendSystemPrompt).
	Append       string
	Tools        []agent.Tool
	Guidelines   []string
	ContextFiles []ContextFile
	Cwd          string
	// Sections are extra XML-wrapped sections appended at the end, in order.
	Sections [][2]string
}

// Build renders the system prompt: an untagged preamble followed by <name>...</name> sections.
func Build(o Options) string {
	type section struct{ name, body string }
	var sections []section
	preamble := o.CustomPrompt
	if preamble == "" {
		preamble = "You are a coding assistant running inside gopi, a Go port of the pi coding agent harness. Help users inspect files, run commands, and modify code."
		var lines []string
		for _, t := range o.Tools {
			if t.PromptSnippet != "" {
				lines = append(lines, fmt.Sprintf("- %s: %s", t.Name, t.PromptSnippet))
			}
		}
		tools := "(none)"
		if len(lines) > 0 {
			tools = strings.Join(lines, "\n")
		}
		sections = append(sections, section{"tools", tools + "\n\nAdditional tools may be available."})
		sections = append(sections, section{"rules", rules(o.Tools, o.Guidelines)})
	}
	if o.Append != "" {
		sections = append(sections, section{"addendum", o.Append})
	}
	if len(o.ContextFiles) > 0 {
		parts := []string{"Project-specific instructions and guidelines:"}
		for _, f := range o.ContextFiles {
			parts = append(parts, fmt.Sprintf("<project_instructions path=%q>\n%s\n</project_instructions>", f.Path, f.Content))
		}
		sections = append(sections, section{"project_context", strings.Join(parts, "\n\n")})
	}
	sections = append(sections, section{"cwd", filepath.ToSlash(o.Cwd)})
	for _, s := range o.Sections {
		if s[1] != "" {
			sections = append(sections, section{s[0], s[1]})
		}
	}

	out := []string{preamble}
	for _, s := range sections {
		out = append(out, fmt.Sprintf("<%s>\n%s\n</%s>", s.name, s.body, s.name))
	}
	return strings.Join(out, "\n\n")
}

func rules(tools []agent.Tool, extra []string) string {
	has := map[string]bool{}
	for _, t := range tools {
		has[t.Name] = true
	}
	var out []string
	seen := map[string]bool{}
	add := func(r string) {
		r = strings.TrimSpace(r)
		if r == "" || seen[r] {
			return
		}
		seen[r] = true
		out = append(out, "- "+r)
	}
	if has["bash"] && !has["grep"] && !has["find"] && !has["ls"] {
		add("Use bash for file operations like ls, rg, find")
	}
	for _, t := range tools {
		for _, g := range t.PromptGuidelines {
			add(g)
		}
	}
	for _, g := range extra {
		add(g)
	}
	add("Be concise in your responses")
	add("Show file paths clearly when working with files")
	return strings.Join(out, "\n")
}

var contextCandidates = []string{"AGENTS.override.md", "AGENTS.md", "AGENTS.MD", "CLAUDE.md", "CLAUDE.MD"}

func loadFromDir(dir string) *ContextFile {
	for _, name := range contextCandidates {
		p := filepath.Join(dir, name)
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not read %s: %v\n", p, err)
			continue
		}
		return &ContextFile{Path: p, Content: strings.TrimPrefix(string(b), "\uFEFF")}
	}
	return nil
}

// LoadContextFiles returns the global context file from agentDir, then one file per ancestor of
// cwd ordered from the filesystem root down to cwd (pi's loadProjectContextFiles, without the
// git worktree de-duplication).
func LoadContextFiles(cwd, agentDir string) []ContextFile {
	var out []ContextFile
	seen := map[string]bool{}
	if agentDir != "" {
		if f := loadFromDir(agentDir); f != nil {
			out = append(out, *f)
			seen[f.Path] = true
		}
	}
	var ancestors []ContextFile
	dir, _ := filepath.Abs(cwd)
	for {
		if f := loadFromDir(dir); f != nil && !seen[f.Path] {
			ancestors = append([]ContextFile{*f}, ancestors...)
			seen[f.Path] = true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return append(out, ancestors...)
}
