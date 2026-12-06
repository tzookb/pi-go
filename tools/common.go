// Package tools ports pi's built-in coding tools (read, write, edit, bash, grep, find, ls)
// with the same contracts: identical schemas, truncation limits and model-facing messages.
package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/tzookb/pi-go/agent"
)

const (
	DefaultMaxLines    = 2000
	DefaultMaxBytes    = 50 * 1024
	GrepMaxLineLength  = 500
	maxBashTimeoutSecs = 24 * 60 * 60
)

// Truncation describes how output was cut.
type Truncation struct {
	Truncated       bool   `json:"truncated"`
	TruncatedBy     string `json:"truncatedBy,omitempty"` // "lines" | "bytes"
	TotalLines      int    `json:"totalLines"`
	TotalBytes      int    `json:"totalBytes"`
	OutputLines     int    `json:"outputLines"`
	OutputBytes     int    `json:"outputBytes"`
	LastLinePartial bool   `json:"lastLinePartial,omitempty"`
	FirstLineTooBig bool   `json:"firstLineExceedsLimit,omitempty"`
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if strings.HasSuffix(s, "\n") {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// TruncateHead keeps the first lines/bytes, never returning a partial line. Whichever limit is
// hit first wins.
func TruncateHead(content string, maxLines, maxBytes int) (string, Truncation) {
	lines := splitLines(content)
	t := Truncation{TotalLines: len(lines), TotalBytes: len(content)}
	if len(lines) <= maxLines && len(content) <= maxBytes {
		t.OutputLines, t.OutputBytes = len(lines), len(content)
		return content, t
	}
	t.Truncated = true
	if len(lines[0]) > maxBytes {
		t.TruncatedBy, t.FirstLineTooBig = "bytes", true
		return "", t
	}
	var b strings.Builder
	t.TruncatedBy = "lines"
	for i, l := range lines {
		if i >= maxLines {
			break
		}
		add := len(l)
		if i > 0 {
			add++
		}
		if b.Len()+add > maxBytes {
			t.TruncatedBy = "bytes"
			break
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(l)
		t.OutputLines++
	}
	t.OutputBytes = b.Len()
	return b.String(), t
}

// TruncateTail keeps the last lines/bytes (bash output). If the last line alone exceeds the
// byte limit, its tail is returned and LastLinePartial is set.
func TruncateTail(content string, maxLines, maxBytes int) (string, Truncation) {
	lines := splitLines(content)
	t := Truncation{TotalLines: len(lines), TotalBytes: len(content)}
	if len(lines) <= maxLines && len(content) <= maxBytes {
		t.OutputLines, t.OutputBytes = len(lines), len(content)
		return content, t
	}
	t.Truncated = true
	t.TruncatedBy = "lines"
	var kept []string
	size := 0
	for i := len(lines) - 1; i >= 0 && len(kept) < maxLines; i-- {
		add := len(lines[i])
		if len(kept) > 0 {
			add++
		}
		if size+add > maxBytes {
			t.TruncatedBy = "bytes"
			if len(kept) == 0 {
				tail := lines[i][len(lines[i])-maxBytes:]
				for !utf8.ValidString(tail) && len(tail) > 0 {
					tail = tail[1:]
				}
				kept = append(kept, tail)
				size = len(tail)
				t.LastLinePartial = true
			}
			break
		}
		kept = append(kept, lines[i])
		size += add
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	out := strings.Join(kept, "\n")
	t.OutputLines, t.OutputBytes = len(kept), len(out)
	return out, t
}

// TruncateLine shortens a single line to max chars.
func TruncateLine(line string, max int) (string, bool) {
	if utf8.RuneCountInString(line) <= max {
		return line, false
	}
	r := []rune(line)
	return string(r[:max]) + "... [truncated]", true
}

// FormatSize renders bytes like pi.
func FormatSize(b int) string {
	switch {
	case b < 1024:
		return fmt.Sprintf("%dB", b)
	case b < 1024*1024:
		return fmt.Sprintf("%.1fKB", float64(b)/1024)
	default:
		return fmt.Sprintf("%.1fMB", float64(b)/(1024*1024))
	}
}

// ResolvePath resolves a model-supplied path against cwd: strips a leading '@', expands '~',
// and normalizes unicode spaces the way pi does.
func ResolvePath(p, cwd string) string {
	p = strings.TrimPrefix(p, "@")
	p = strings.Map(func(r rune) rune {
		switch r {
		case '\u00A0', '\u2007', '\u202F', '\u2009', '\u200A':
			return ' '
		}
		return r
	}, p)
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	return filepath.Clean(p)
}

// resolveReadPath tries macOS screenshot variants when the plain path does not exist.
func resolveReadPath(p, cwd string) string {
	r := ResolvePath(p, cwd)
	if exists(r) {
		return r
	}
	for _, v := range []string{
		strings.NewReplacer(" AM.", "\u202FAM.", " PM.", "\u202FPM.").Replace(r),
		strings.ReplaceAll(r, "'", "\u2019"),
	} {
		if v != r && exists(v) {
			return v
		}
	}
	return r
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// File mutation queue: serialize writes/edits to the same file, keep different files parallel.
var (
	fileLocksMu sync.Mutex
	fileLocks   = map[string]*sync.Mutex{}
)

func withFileLock(path string, fn func() (agent.ToolResult, error)) (agent.ToolResult, error) {
	key := path
	if real, err := filepath.EvalSymlinks(path); err == nil {
		key = real
	}
	fileLocksMu.Lock()
	m, ok := fileLocks[key]
	if !ok {
		m = &sync.Mutex{}
		fileLocks[key] = m
	}
	fileLocksMu.Unlock()
	m.Lock()
	defer m.Unlock()
	return fn()
}

func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err
}

func text(s string, details any) agent.ToolResult { return agent.TextResult(s, details) }
