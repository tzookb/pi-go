package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/tzookb/pi-go/agent"
)

// Edit is one targeted replacement.
type Edit struct {
	OldText string `json:"oldText"`
	NewText string `json:"newText"`
}

// EditDetails carries the diff for UIs.
type EditDetails struct {
	Diff             string `json:"diff"`
	FirstChangedLine int    `json:"firstChangedLine,omitempty"`
}

var fuzzyReplacer = strings.NewReplacer(
	"\u2018", "'", "\u2019", "'", "\u201A", "'", "\u201B", "'",
	"\u201C", `"`, "\u201D", `"`, "\u201E", `"`, "\u201F", `"`,
	"\u2010", "-", "\u2011", "-", "\u2012", "-", "\u2013", "-", "\u2014", "-", "\u2015", "-", "\u2212", "-",
	"\u00A0", " ", "\u2002", " ", "\u2003", " ", "\u2004", " ", "\u2005", " ", "\u2006", " ",
	"\u2007", " ", "\u2008", " ", "\u2009", " ", "\u200A", " ", "\u202F", " ", "\u205F", " ", "\u3000", " ",
)

// normalizeForFuzzyMatch is pi's normalizer minus NFKC: trailing whitespace per line, smart
// quotes, unicode dashes and spaces. It never changes the number of lines.
func normalizeForFuzzyMatch(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = fuzzyReplacer.Replace(strings.TrimRight(l, " \t\r\f\v"))
	}
	return strings.Join(lines, "\n")
}

type match struct {
	edit          int
	index, length int
	newText       string
}

// ApplyEdits applies edits to LF-normalized content with pi's semantics: each oldText must match
// exactly once in the original (exact first, then fuzzy), edits must not overlap, and the result
// must differ from the input.
func ApplyEdits(content string, edits []Edit, path string) (string, error) {
	n := len(edits)
	for i := range edits {
		edits[i].OldText = strings.ReplaceAll(edits[i].OldText, "\r\n", "\n")
		edits[i].NewText = strings.ReplaceAll(edits[i].NewText, "\r\n", "\n")
		if edits[i].OldText == "" {
			if n == 1 {
				return "", fmt.Errorf("oldText must not be empty in %s.", path)
			}
			return "", fmt.Errorf("edits[%d].oldText must not be empty in %s.", i, path)
		}
	}

	fuzzy := false
	for _, e := range edits {
		if !strings.Contains(content, e.OldText) {
			fuzzy = true
			break
		}
	}
	base := content
	if fuzzy {
		base = normalizeForFuzzyMatch(content)
	}
	fuzzyBase := normalizeForFuzzyMatch(content)

	var ms []match
	for i, e := range edits {
		old := e.OldText
		idx := strings.Index(base, old)
		if idx < 0 && fuzzy {
			old = normalizeForFuzzyMatch(old)
			idx = strings.Index(base, old)
		}
		if idx < 0 {
			if n == 1 {
				return "", fmt.Errorf("Could not find the exact text in %s. The old text must match exactly including all whitespace and newlines.", path)
			}
			return "", fmt.Errorf("Could not find edits[%d] in %s. The oldText must match exactly including all whitespace and newlines.", i, path)
		}
		if c := strings.Count(fuzzyBase, normalizeForFuzzyMatch(e.OldText)); c > 1 {
			if n == 1 {
				return "", fmt.Errorf("Found %d occurrences of the text in %s. The text must be unique. Please provide more context to make it unique.", c, path)
			}
			return "", fmt.Errorf("Found %d occurrences of edits[%d] in %s. Each oldText must be unique. Please provide more context to make it unique.", c, i, path)
		}
		ms = append(ms, match{edit: i, index: idx, length: len(old), newText: e.NewText})
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].index < ms[j].index })
	for i := 1; i < len(ms); i++ {
		if ms[i-1].index+ms[i-1].length > ms[i].index {
			return "", fmt.Errorf("edits[%d] and edits[%d] overlap in %s. Merge them into one edit or target disjoint regions.", ms[i-1].edit, ms[i].edit, path)
		}
	}

	var out string
	if !fuzzy {
		out = applyMatches(content, ms)
	} else {
		out = applyFuzzy(content, base, ms)
	}
	if out == content {
		if n == 1 {
			return "", fmt.Errorf("No changes made to %s. The replacement produced identical content. This might indicate an issue with special characters or the text not existing as expected.", path)
		}
		return "", fmt.Errorf("No changes made to %s. The replacements produced identical content.", path)
	}
	return out, nil
}

func applyMatches(s string, ms []match) string {
	var b strings.Builder
	last := 0
	for _, m := range ms {
		b.WriteString(s[last:m.index])
		b.WriteString(m.newText)
		last = m.index + m.length
	}
	b.WriteString(s[last:])
	return b.String()
}

// applyFuzzy applies matches found in the normalized text, but only the lines they touch take
// the normalized form; every other line keeps its original bytes (pi's widenReplacementsToLines).
func applyFuzzy(orig, norm string, ms []match) string {
	origLines := strings.Split(orig, "\n")
	normLines := strings.Split(norm, "\n")
	lineStart := make([]int, len(normLines)+1)
	for i, l := range normLines {
		lineStart[i+1] = lineStart[i] + len(l) + 1
	}
	lineOf := func(off int) int {
		return sort.Search(len(normLines), func(i int) bool { return lineStart[i+1] > off })
	}
	var b strings.Builder
	cur := 0 // next original line to copy
	for i := 0; i < len(ms); {
		first := lineOf(ms[i].index)
		lastLine := lineOf(ms[i].index + max(ms[i].length-1, 0))
		group := []match{ms[i]}
		j := i + 1
		for ; j < len(ms) && lineOf(ms[j].index) <= lastLine; j++ {
			group = append(group, ms[j])
			lastLine = max(lastLine, lineOf(ms[j].index+max(ms[j].length-1, 0)))
		}
		for ; cur < first; cur++ {
			b.WriteString(origLines[cur])
			b.WriteByte('\n')
		}
		spanStart := lineStart[first]
		spanEnd := lineStart[lastLine+1] - 1 // exclude trailing newline
		span := norm[spanStart:spanEnd]
		rel := make([]match, len(group))
		for k, g := range group {
			rel[k] = g
			rel[k].index -= spanStart
		}
		b.WriteString(applyMatches(span, rel))
		cur = lastLine + 1
		if cur < len(origLines) {
			b.WriteByte('\n')
		}
		i = j
	}
	for ; cur < len(origLines); cur++ {
		b.WriteString(origLines[cur])
		if cur < len(origLines)-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// EditTool ports pi's edit tool, including its legacy argument shims.
func EditTool(cwd string) agent.Tool {
	return agent.Tool{
		Name:          "edit",
		Label:         "edit",
		Description:   "Edit a single file using exact text replacement. Every edits[].oldText must match a unique, non-overlapping region of the original file. If two changes affect the same block or nearby lines, merge them into one edit instead of emitting overlapping edits. Do not include large unchanged regions just to connect distant changes.",
		PromptSnippet: "Make precise file edits with exact text replacement, including multiple disjoint edits in one call",
		PromptGuidelines: []string{
			"Use edit for targeted changes. Batch changes to one file in a single call.",
			"Each edits[].oldText must exactly and uniquely match the original file. Keep matches short and non-overlapping; merge nearby changes without including large unchanged regions.",
		},
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"path":{"type":"string","description":"Path to the file to edit (relative or absolute)"},
			"edits":{"type":"array","description":"One or more targeted replacements. Each edit is matched against the original file, not incrementally. Do not include overlapping or nested edits. If two changes touch the same block or nearby lines, merge them into one edit instead.",
				"items":{"type":"object","properties":{
					"oldText":{"type":"string","description":"Exact text for one targeted replacement. It must be unique in the original file and must not overlap with any other edits[].oldText in the same call."},
					"newText":{"type":"string","description":"Replacement text for this targeted edit."}},
					"required":["oldText","newText"]}}},
			"required":["path","edits"]}`),
		PrepareArguments: prepareEditArguments,
		Execute: func(ctx context.Context, _ string, raw json.RawMessage, _ func(agent.ToolResult)) (agent.ToolResult, error) {
			a, err := decode[struct {
				Path  string `json:"path"`
				Edits []Edit `json:"edits"`
			}](raw)
			if err != nil {
				return agent.ToolResult{}, err
			}
			if len(a.Edits) == 0 {
				return agent.ToolResult{}, errors.New("Edit tool input is invalid. edits must contain at least one replacement.")
			}
			abs := ResolvePath(a.Path, cwd)
			return withFileLock(abs, func() (agent.ToolResult, error) {
				if ctx.Err() != nil {
					return agent.ToolResult{}, errors.New("Operation aborted")
				}
				data, err := os.ReadFile(abs)
				if err != nil {
					return agent.ToolResult{}, fmt.Errorf("Could not edit file: %s. %v.", a.Path, err)
				}
				raw := string(data)
				bom := ""
				if strings.HasPrefix(raw, "\ufeff") {
					bom, raw = "\ufeff", raw[len("\ufeff"):]
				}
				crlf := strings.Count(raw, "\r\n")
				lf := strings.Count(raw, "\n")
				content := strings.ReplaceAll(raw, "\r\n", "\n")
				updated, err := ApplyEdits(content, a.Edits, a.Path)
				if err != nil {
					return agent.ToolResult{}, err
				}
				diff, first := UnifiedDiff(content, updated, 4)
				final := updated
				if crlf > 0 && crlf*2 >= lf {
					final = strings.ReplaceAll(updated, "\n", "\r\n")
				}
				if ctx.Err() != nil {
					return agent.ToolResult{}, errors.New("Operation aborted")
				}
				if err := os.WriteFile(abs, []byte(bom+final), 0o644); err != nil {
					return agent.ToolResult{}, err
				}
				return text(fmt.Sprintf("Successfully replaced %d block(s) in %s.", len(a.Edits), a.Path),
					EditDetails{Diff: diff, FirstChangedLine: first}), nil
			})
		},
	}
}

// prepareEditArguments accepts the shapes models commonly emit: edits as a JSON string, a single
// edit object, or legacy top-level oldText/newText.
func prepareEditArguments(raw json.RawMessage) json.RawMessage {
	var args map[string]any
	if json.Unmarshal(raw, &args) != nil {
		return raw
	}
	isEdit := func(v any) bool {
		m, ok := v.(map[string]any)
		if !ok {
			return false
		}
		_, a := m["oldText"].(string)
		_, b := m["newText"].(string)
		return a && b
	}
	switch e := args["edits"].(type) {
	case string:
		var parsed any
		if json.Unmarshal([]byte(e), &parsed) == nil {
			if arr, ok := parsed.([]any); ok {
				args["edits"] = arr
			} else if isEdit(parsed) {
				args["edits"] = []any{parsed}
			}
		}
	case map[string]any:
		if isEdit(e) {
			args["edits"] = []any{e}
		}
	}
	if isEdit(args) {
		edits, _ := args["edits"].([]any)
		args["edits"] = append(edits, map[string]any{"oldText": args["oldText"], "newText": args["newText"]})
		delete(args, "oldText")
		delete(args, "newText")
	}
	out, err := json.Marshal(args)
	if err != nil {
		return raw
	}
	return out
}
