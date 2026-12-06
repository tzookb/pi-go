package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tzookb/pi-go/agent"
	"github.com/zendev-sh/goai/provider"
)

func call(t *testing.T, tool agent.Tool, args string) (string, agent.ToolResult, error) {
	t.Helper()
	raw := json.RawMessage(args)
	if tool.PrepareArguments != nil {
		raw = tool.PrepareArguments(raw)
	}
	if err := agent.ValidateArgs(tool.Parameters, raw); err != nil {
		t.Fatalf("validation: %v", err)
	}
	r, err := tool.Execute(context.Background(), "id", raw, func(agent.ToolResult) {})
	s := ""
	for _, p := range r.Content {
		if p.Type == provider.PartText {
			s += p.Text
		}
	}
	return s, r, err
}

func TestTruncateHeadTail(t *testing.T) {
	var lines []string
	for i := 1; i <= 3000; i++ {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	s := strings.Join(lines, "\n")
	out, tr := TruncateHead(s, DefaultMaxLines, DefaultMaxBytes)
	if !tr.Truncated || tr.TruncatedBy != "lines" || tr.OutputLines != 2000 || !strings.HasSuffix(out, "line 2000") {
		t.Fatalf("head: %+v", tr)
	}
	out, tr = TruncateTail(s, 10, DefaultMaxBytes)
	if !strings.HasPrefix(out, "line 2991") || !strings.HasSuffix(out, "line 3000") || tr.OutputLines != 10 {
		t.Fatalf("tail: %q %+v", out[:20], tr)
	}
	big := strings.Repeat("x", DefaultMaxBytes+10)
	out, tr = TruncateTail(big, 10, DefaultMaxBytes)
	if !tr.LastLinePartial || len(out) != DefaultMaxBytes {
		t.Fatalf("partial last line: %+v", tr)
	}
	_, tr = TruncateHead(big, 10, DefaultMaxBytes)
	if !tr.FirstLineTooBig {
		t.Fatal("first line too big not flagged")
	}
}

func TestRead(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 1; i <= 2500; i++ {
		fmt.Fprintf(&b, "row %d\n", i)
	}
	os.WriteFile(filepath.Join(dir, "big.txt"), []byte(b.String()), 0o644)
	tool := Read(dir)

	out, _, err := call(t, tool, `{"path":"big.txt"}`)
	if err != nil || !strings.Contains(out, "[Showing lines 1-2000 of 2501. Use offset=2001 to continue.]") {
		t.Fatalf("%v %q", err, out[len(out)-80:])
	}
	out, _, _ = call(t, tool, `{"path":"big.txt","offset":10,"limit":2}`)
	if out != "row 10\nrow 11\n\n[2490 more lines in file. Use offset=12 to continue.]" {
		t.Fatalf("%q", out)
	}
	_, _, err = call(t, tool, `{"path":"big.txt","offset":9999}`)
	if err == nil || !strings.Contains(err.Error(), "beyond end of file") {
		t.Fatalf("offset error: %v", err)
	}
	_, _, err = call(t, tool, `{"path":"@missing.txt"}`)
	if err == nil {
		t.Fatal("missing file should error")
	}
}

func TestEdit(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.go")
	write := func(s string) { os.WriteFile(p, []byte(s), 0o644) }
	read := func() string { b, _ := os.ReadFile(p); return string(b) }
	tool := EditTool(dir)

	write("func a() {\n\treturn 1\n}\n\nfunc b() {\n\treturn 2\n}\n")
	out, r, err := call(t, tool, `{"path":"a.go","edits":[{"oldText":"return 1","newText":"return 10"},{"oldText":"return 2","newText":"return 20"}]}`)
	if err != nil || out != "Successfully replaced 2 block(s) in a.go." || !strings.Contains(read(), "return 10") || !strings.Contains(read(), "return 20") {
		t.Fatalf("multi edit: %v %q %q", err, out, read())
	}
	if d := r.Details.(EditDetails); !strings.Contains(d.Diff, "-\treturn 1") || !strings.Contains(d.Diff, "+\treturn 10") || d.FirstChangedLine != 2 {
		t.Fatalf("diff: %+v", d)
	}

	// Legacy top-level oldText/newText shim.
	if _, _, err := call(t, tool, `{"path":"a.go","oldText":"return 10","newText":"return 11"}`); err != nil || !strings.Contains(read(), "return 11") {
		t.Fatalf("legacy shim: %v", err)
	}
	// edits as a JSON string.
	if _, _, err := call(t, tool, `{"path":"a.go","edits":"[{\"oldText\":\"return 11\",\"newText\":\"return 12\"}]"}`); err != nil {
		t.Fatalf("string edits: %v", err)
	}

	// Duplicates, not found, overlap, no-op.
	write("x\nx\n")
	if _, _, err := call(t, tool, `{"path":"a.go","edits":[{"oldText":"x","newText":"y"}]}`); err == nil || !strings.Contains(err.Error(), "Found 2 occurrences") {
		t.Fatalf("dup: %v", err)
	}
	if _, _, err := call(t, tool, `{"path":"a.go","edits":[{"oldText":"zzz","newText":"y"}]}`); err == nil || !strings.Contains(err.Error(), "Could not find the exact text") {
		t.Fatalf("not found: %v", err)
	}
	write("abcdef\n")
	if _, _, err := call(t, tool, `{"path":"a.go","edits":[{"oldText":"abcd","newText":"1"},{"oldText":"cdef","newText":"2"}]}`); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("overlap: %v", err)
	}
	if _, _, err := call(t, tool, `{"path":"a.go","edits":[{"oldText":"abc","newText":"abc"}]}`); err == nil || !strings.Contains(err.Error(), "No changes made") {
		t.Fatalf("noop: %v", err)
	}

	// Fuzzy: smart quotes and trailing whitespace in the file; untouched lines keep their bytes.
	write("keep  \nmsg := \u201Chello\u201D   \nkeep2\u2014x\n")
	if _, _, err := call(t, tool, `{"path":"a.go","edits":[{"oldText":"msg := \"hello\"","newText":"msg := \"bye\""}]}`); err != nil {
		t.Fatalf("fuzzy: %v", err)
	}
	if got := read(); got != "keep  \nmsg := \"bye\"\nkeep2\u2014x\n" {
		t.Fatalf("fuzzy result %q", got)
	}

	// CRLF and BOM preserved.
	write("\uFEFFone\r\ntwo\r\n")
	if _, _, err := call(t, tool, `{"path":"a.go","edits":[{"oldText":"one\ntwo","newText":"uno\ndos"}]}`); err != nil {
		t.Fatalf("crlf: %v", err)
	}
	if got := read(); got != "\uFEFFuno\r\ndos\r\n" {
		t.Fatalf("crlf result %q", got)
	}
}

func TestWriteAndLs(t *testing.T) {
	dir := t.TempDir()
	out, _, err := call(t, Write(dir), `{"path":"sub/dir/f.txt","content":"hello"}`)
	if err != nil || out != "Successfully wrote 5 bytes to sub/dir/f.txt" {
		t.Fatalf("%v %q", err, out)
	}
	os.WriteFile(filepath.Join(dir, ".hidden"), nil, 0o644)
	out, _, _ = call(t, Ls(dir), `{}`)
	if out != ".hidden\nsub/" {
		t.Fatalf("ls %q", out)
	}
	out, _, _ = call(t, Ls(dir), `{"path":"sub/dir"}`)
	if out != "f.txt" {
		t.Fatalf("ls sub %q", out)
	}
}

func TestBash(t *testing.T) {
	dir := t.TempDir()
	tool := Bash(dir, BashOptions{})
	out, r, err := call(t, tool, `{"command":"echo hi; echo err >&2"}`)
	if err != nil || out != "hi\nerr\n" || r.IsError {
		t.Fatalf("%v %q", err, out)
	}
	out, r, _ = call(t, tool, `{"command":"echo nope; exit 3"}`)
	if !r.IsError || out != "nope\n\n\nCommand exited with code 3" {
		t.Fatalf("exit code: %q", out)
	}
	start := time.Now()
	_, _, err = call(t, tool, `{"command":"echo before; sleep 10","timeout":0.3}`)
	if err == nil || !strings.Contains(err.Error(), "before") || !strings.Contains(err.Error(), "timed out after 0.3 seconds") || time.Since(start) > 3*time.Second {
		t.Fatalf("timeout: %v", err)
	}
	out, r, _ = call(t, tool, `{"command":"seq 1 5000"}`)
	d := r.Details.(BashDetails)
	if !strings.HasPrefix(out, "3001\n") || !strings.Contains(out, "[Showing lines 3001-5000 of 5000. Full output: ") || d.FullOutputPath == "" {
		t.Fatalf("truncation: %q", out[len(out)-120:])
	}
	if b, _ := os.ReadFile(d.FullOutputPath); !strings.HasPrefix(string(b), "1\n2\n") {
		t.Fatal("full output file missing head")
	}
	// Background child holding the pipe must not hang the call.
	start = time.Now()
	out, _, _ = call(t, tool, `{"command":"(sleep 5 &) ; echo bg"}`)
	if out != "bg\n" || time.Since(start) > 2*time.Second {
		t.Fatalf("background: %q after %v", out, time.Since(start))
	}
	// Abort kills the process group.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = tool.Execute(ctx, "id", json.RawMessage(`{"command":"sleep 10"}`), nil)
	if err == nil || !strings.Contains(err.Error(), "Command aborted") {
		t.Fatalf("abort: %v", err)
	}
}

func setupTree(t *testing.T) string {
	dir := t.TempDir()
	files := map[string]string{
		"src/main.go":       "package main\n// TODO one\nfunc main() {}\n",
		"src/util/util.go":  "package util\n// todo two\n",
		"README.md":         "TODO docs\n",
		"node_modules/x.js": "TODO ignored\n",
		".gitignore":        "build/\n",
		"build/out.go":      "TODO generated\n",
	}
	for p, c := range files {
		full := filepath.Join(dir, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(c), 0o644)
	}
	// rg only honors .gitignore inside a git repo.
	if _, err := exec.LookPath("git"); err == nil {
		exec.Command("git", "-C", dir, "init", "-q").Run()
	}
	os.WriteFile(filepath.Join(dir, ".ignore"), []byte("node_modules/\n"), 0o644)
	return dir
}

func TestGrepAndFind(t *testing.T) {
	dir := setupTree(t)
	for _, mode := range []string{"rg", "walk"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "walk" {
				t.Setenv("PATH", "/nonexistent")
			} else if _, err := exec.LookPath("rg"); err != nil {
				t.Skip("rg not installed")
			}
			out, _, err := call(t, Grep(dir), `{"pattern":"TODO","glob":"*.go"}`)
			if err != nil || !strings.Contains(out, "src/main.go:2: // TODO one") || strings.Contains(out, "util.go") {
				t.Fatalf("grep: %v %q", err, out)
			}
			out, _, _ = call(t, Grep(dir), `{"pattern":"todo","ignoreCase":true,"path":"src"}`)
			if !strings.Contains(out, "main.go:2:") || !strings.Contains(out, "util/util.go:2:") {
				t.Fatalf("grep -i: %q", out)
			}
			out, _, _ = call(t, Grep(dir), `{"pattern":"TODO one","context":1,"path":"src"}`)
			if !strings.Contains(out, "main.go-1- package main") || !strings.Contains(out, "main.go-3- func main() {}") {
				t.Fatalf("context: %q", out)
			}
			out, r, _ := call(t, Grep(dir), `{"pattern":"package","limit":1,"path":"src"}`)
			if !strings.Contains(out, "1 matches limit reached") || r.Details.(GrepDetails).MatchLimitReached != 1 {
				t.Fatalf("limit: %q", out)
			}
			out, _, _ = call(t, Grep(dir), `{"pattern":"nothing-here"}`)
			if out != "No matches found" {
				t.Fatalf("%q", out)
			}
			out, _, _ = call(t, Find(dir), `{"pattern":"*.go"}`)
			if !strings.Contains(out, "src/main.go") || !strings.Contains(out, "src/util/util.go") {
				t.Fatalf("find: %q", out)
			}
			out, _, _ = call(t, Find(dir), `{"pattern":"src/**/*.go"}`)
			if !strings.Contains(out, "src/util/util.go") || strings.Contains(out, "README") {
				t.Fatalf("find **: %q", out)
			}
		})
	}
}
