package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tzookb/pi-go/agent"
)

// BashDetails is attached to bash results.
type BashDetails struct {
	Truncation     *Truncation `json:"truncation,omitempty"`
	FullOutputPath string      `json:"fullOutputPath,omitempty"`
	ExitCode       int         `json:"exitCode"`
}

const bashUpdateThrottle = 100 * time.Millisecond

// BashOptions customize the bash tool.
type BashOptions struct {
	// CommandPrefix is prepended (on its own line) to every command, e.g. shell setup.
	CommandPrefix string
	// Env is added to the inherited environment.
	Env []string
}

// Bash ports pi's bash tool: combined stdout/stderr, tail truncation with the full output saved
// to a temp file, throttled streaming updates, process-group kill on timeout and abort.
func Bash(cwd string, opts BashOptions) agent.Tool {
	return agent.Tool{
		Name:  "bash",
		Label: "bash",
		Description: fmt.Sprintf("Execute a bash command in the current working directory. Returns stdout and stderr. Output is truncated to last %d lines or %dKB (whichever is hit first). If truncated, full output is saved to a temp file. Optionally provide a timeout in seconds.",
			DefaultMaxLines, DefaultMaxBytes/1024),
		PromptSnippet: "Execute bash commands (ls, grep, find, etc.)",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"command":{"type":"string","description":"Shell command to execute"},
			"timeout":{"type":"number","description":"Timeout in seconds (optional, no default timeout)"}},
			"required":["command"]}`),
		Execute: func(ctx context.Context, id string, raw json.RawMessage, onUpdate func(agent.ToolResult)) (agent.ToolResult, error) {
			a, err := decode[struct {
				Command string   `json:"command"`
				Timeout *float64 `json:"timeout"`
			}](raw)
			if err != nil {
				return agent.ToolResult{}, err
			}
			var timeout time.Duration
			if a.Timeout != nil {
				if *a.Timeout <= 0 {
					return agent.ToolResult{}, errors.New("Invalid timeout: must be a finite number of seconds")
				}
				if *a.Timeout > maxBashTimeoutSecs {
					return agent.ToolResult{}, fmt.Errorf("Invalid timeout: maximum is %d seconds", maxBashTimeoutSecs)
				}
				timeout = time.Duration(*a.Timeout * float64(time.Second))
			}
			command := a.Command
			if opts.CommandPrefix != "" {
				command = opts.CommandPrefix + "\n" + command
			}
			return runBash(ctx, cwd, command, timeout, a.Timeout, opts.Env, onUpdate)
		},
	}
}

type outputBuffer struct {
	mu      sync.Mutex
	buf     []byte // rolling tail, at most 2x DefaultMaxBytes
	total   int
	file    *os.File
	dropped bool
}

func (o *outputBuffer) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.total += len(p)
	o.buf = append(o.buf, p...)
	if len(o.buf) > 2*DefaultMaxBytes {
		// Spill everything to a temp file the first time output outgrows the window.
		if o.file == nil {
			if f, err := os.CreateTemp("", "gopi-bash-*.log"); err == nil {
				o.file = f
				_, _ = f.Write(o.buf[:len(o.buf)-len(p)])
			}
		}
		o.buf = append([]byte(nil), o.buf[len(o.buf)-2*DefaultMaxBytes:]...)
		o.dropped = true
	}
	if o.file != nil {
		_, _ = o.file.Write(p)
	}
	return len(p), nil
}

// snapshot returns tail-truncated text. When the tail is truncated and no file exists yet, the
// visible output is persisted so the model can read the rest.
func (o *outputBuffer) snapshot(persist bool) (string, Truncation, string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := strings.ToValidUTF8(string(o.buf), "\uFFFD")
	out, t := TruncateTail(s, DefaultMaxLines, DefaultMaxBytes)
	if o.dropped {
		t.Truncated = true
		t.TotalBytes = o.total
	}
	path := ""
	if t.Truncated {
		if o.file == nil && persist {
			if f, err := os.CreateTemp("", "gopi-bash-*.log"); err == nil {
				_, _ = f.Write(o.buf)
				o.file = f
			}
		}
		if o.file != nil {
			path = o.file.Name()
		}
	}
	return out, t, path
}

func runBash(ctx context.Context, cwd, command string, timeout time.Duration, timeoutArg *float64, env []string, onUpdate func(agent.ToolResult)) (agent.ToolResult, error) {
	shell := "bash"
	if _, err := exec.LookPath("bash"); err != nil {
		shell = "sh"
	}
	cmd := exec.Command(shell, "-c", command)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out := &outputBuffer{}
	// An OS pipe (not io.Pipe) so Wait returns when the shell exits even if background children
	// still hold the write end.
	pr, pw, err := os.Pipe()
	if err != nil {
		return agent.ToolResult{}, err
	}
	defer pr.Close()
	cmd.Stdout, cmd.Stderr = pw, pw
	cmd.Stdin = nil

	if err := cmd.Start(); err != nil {
		pw.Close()
		return agent.ToolResult{}, err
	}
	pw.Close() // the child has its copy

	// Copy output and emit throttled updates.
	copyDone := make(chan struct{})
	go func() {
		defer close(copyDone)
		buf := make([]byte, 32*1024)
		var last time.Time
		for {
			n, err := pr.Read(buf)
			if n > 0 {
				_, _ = out.Write(buf[:n])
				if onUpdate != nil && time.Since(last) >= bashUpdateThrottle {
					last = time.Now()
					s, t, p := out.snapshot(false)
					var tr *Truncation
					if t.Truncated {
						tr = &t
					}
					onUpdate(text(s, BashDetails{Truncation: tr, FullOutputPath: p}))
				}
			}
			if err != nil {
				return
			}
		}
	}()

	kill := func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	var timer <-chan time.Time
	if timeout > 0 {
		timer = time.After(timeout)
	}
	var waitErr error
	status := ""
	select {
	case waitErr = <-waitDone:
	case <-ctx.Done():
		kill()
		<-waitDone
		status = "Command aborted"
	case <-timer:
		kill()
		<-waitDone
		status = fmt.Sprintf("Command timed out after %v seconds", *timeoutArg)
	}
	// Background children may keep the pipe open after the shell exits: give them a moment to
	// flush, then stop reading without killing them.
	select {
	case <-copyDone:
	case <-time.After(200 * time.Millisecond):
		_ = pr.SetReadDeadline(time.Now())
		<-copyDone
	}
	if out.file != nil {
		defer out.file.Close()
	}

	s, t, path := out.snapshot(true)
	body := s
	if body == "" && status == "" {
		body = "(no output)"
	}
	var tr *Truncation
	if t.Truncated {
		tr = &t
		full := "Full output: " + path
		if path == "" {
			full = "Could not save the full output"
		}
		startLine := t.TotalLines - t.OutputLines + 1
		switch {
		case t.LastLinePartial:
			body += fmt.Sprintf("\n\n[Showing last %s of line %d. %s]", FormatSize(t.OutputBytes), startLine, full)
		case t.TruncatedBy == "lines":
			body += fmt.Sprintf("\n\n[Showing lines %d-%d of %d. %s]", startLine, t.TotalLines, t.TotalLines, full)
		default:
			body += fmt.Sprintf("\n\n[Showing lines %d-%d of %d (%s limit). %s]", startLine, t.TotalLines, t.TotalLines, FormatSize(DefaultMaxBytes), full)
		}
	}
	appendStatus := func(b, st string) string {
		if b == "" {
			return st
		}
		return b + "\n\n" + st
	}
	if status != "" {
		return agent.ToolResult{}, errors.New(appendStatus(body, status))
	}

	exitCode := 0
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			exitCode = ee.ExitCode()
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				exitCode = 128 + int(ws.Signal())
			}
		} else {
			return agent.ToolResult{}, waitErr
		}
	}
	details := BashDetails{Truncation: tr, FullOutputPath: path, ExitCode: exitCode}
	if exitCode != 0 {
		r := text(appendStatus(body, fmt.Sprintf("Command exited with code %d", exitCode)), details)
		r.IsError = true
		return r, nil
	}
	return text(body, details), nil
}
