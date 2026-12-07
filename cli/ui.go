package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/tzookb/pi-go/extension"
)

// termUI implements extension.UI on a line-based terminal. Questions take over the next input
// line, which the REPL routes here instead of treating it as a prompt.
type termUI struct {
	out     *output
	mu      sync.Mutex
	pending chan string
	status  map[string]string
}

func newTermUI(out *output) *termUI { return &termUI{out: out, status: map[string]string{}} }

// takePending returns the channel waiting for an answer, if any.
func (u *termUI) takePending() chan string {
	u.mu.Lock()
	defer u.mu.Unlock()
	ch := u.pending
	u.pending = nil
	return ch
}

func (u *termUI) ask(ctx context.Context, question string) (string, error) {
	ch := make(chan string, 1)
	u.mu.Lock()
	if u.pending != nil {
		u.mu.Unlock()
		return "", fmt.Errorf("another question is already waiting for input")
	}
	u.pending = ch
	u.mu.Unlock()
	u.out.printf("\n%s?%s %s ", yellow, reset, question)
	select {
	case ans := <-ch:
		return strings.TrimSpace(ans), nil
	case <-ctx.Done():
		u.mu.Lock()
		if u.pending == ch {
			u.pending = nil
		}
		u.mu.Unlock()
		u.out.println("")
		return "", ctx.Err()
	}
}

func (u *termUI) Notify(msg string, level extension.NotifyLevel) {
	color := dim
	switch level {
	case extension.NotifyWarning:
		color = yellow
	case extension.NotifyError:
		color = red
	}
	u.out.println(color + msg + reset)
}

func (u *termUI) Confirm(ctx context.Context, title, message string) (bool, error) {
	q := title
	if message != "" {
		q += " " + dim + message + reset
	}
	ans, err := u.ask(ctx, q+" [y/N]")
	if err != nil {
		return false, err
	}
	ans = strings.ToLower(ans)
	return ans == "y" || ans == "yes", nil
}

func (u *termUI) Input(ctx context.Context, title, placeholder string) (string, error) {
	q := title
	if placeholder != "" {
		q += " " + dim + "(" + placeholder + ")" + reset
	}
	return u.ask(ctx, q)
}

func (u *termUI) Select(ctx context.Context, title string, options []string) (string, error) {
	if len(options) == 0 {
		return "", fmt.Errorf("select needs options")
	}
	var b strings.Builder
	b.WriteString(title)
	for i, o := range options {
		fmt.Fprintf(&b, "\n  %d) %s", i+1, o)
	}
	b.WriteString("\nchoose 1-" + strconv.Itoa(len(options)) + ":")
	for {
		ans, err := u.ask(ctx, b.String())
		if err != nil {
			return "", err
		}
		if n, err := strconv.Atoi(ans); err == nil && n >= 1 && n <= len(options) {
			return options[n-1], nil
		}
		for _, o := range options {
			if strings.EqualFold(o, ans) {
				return o, nil
			}
		}
		u.out.println(red + "invalid choice" + reset)
	}
}

func (u *termUI) SetStatus(key, text string) {
	u.mu.Lock()
	prev := u.status[key]
	if text == "" {
		delete(u.status, key)
	} else {
		u.status[key] = text
	}
	u.mu.Unlock()
	if text != "" && text != prev {
		u.out.println(dim + "[" + key + "] " + text + reset)
	}
}

// output serializes terminal writes from the renderer, UI and REPL.
type output struct{ mu sync.Mutex }

func (o *output) printf(format string, a ...any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	fmt.Printf(format, a...)
}

func (o *output) println(s string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	fmt.Println(s)
}
