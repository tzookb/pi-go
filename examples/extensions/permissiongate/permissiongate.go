// Package permissiongate asks before risky bash commands and file writes outside the project.
// Without a UI (print/json mode) it blocks them, failing closed. --yolo disables the gate.
//
// Port of pi's permission-gate example. Enable by importing it in a custom binary:
//
//	import _ "github.com/tzookb/pi-go/examples/extensions/permissiongate"
package permissiongate

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/tzookb/pi-go/extension"
)

var dangerous = regexp.MustCompile(`\brm\s+-[a-zA-Z]*[rf]|\bsudo\b|\bgit\s+push\b.*--force|\bmkfs\b|\bdd\s+if=|>\s*/dev/sd|\bchmod\s+-R\s+777\b|\bcurl\b.*\|\s*(sh|bash)\b`)

func init() {
	extension.Register("permission-gate", func(pi *extension.API) error {
		pi.RegisterFlag(extension.Flag{Name: "yolo", Type: "bool", Description: "skip permission-gate confirmations"})

		pi.OnToolCall(func(ctx context.Context, e *extension.ToolCallEvent, c *extension.Context) (*extension.ToolCallResult, error) {
			if v, _ := pi.GetFlag("yolo").(bool); v {
				return nil, nil
			}
			reason := risk(e, c.Cwd())
			if reason == "" {
				return nil, nil
			}
			if !c.HasUI() {
				return &extension.ToolCallResult{Block: true, Reason: "Blocked by permission-gate (no UI to confirm): " + reason}, nil
			}
			ok, err := c.UI().Confirm(ctx, "Allow "+e.ToolName+"?", reason)
			if err != nil || !ok {
				return &extension.ToolCallResult{Block: true, Reason: "User denied: " + reason}, nil
			}
			return nil, nil
		})
		return nil
	})
}

func risk(e *extension.ToolCallEvent, cwd string) string {
	var args map[string]any
	_ = json.Unmarshal(e.Input, &args)
	switch e.ToolName {
	case "bash":
		cmd, _ := args["command"].(string)
		if dangerous.MatchString(cmd) {
			return "dangerous command: " + cmd
		}
	case "write", "edit":
		p, _ := args["path"].(string)
		abs := p
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(cwd, p)
		}
		abs = filepath.Clean(abs)
		if abs != cwd && !strings.HasPrefix(abs, cwd+string(filepath.Separator)) {
			return "writes outside the project: " + abs
		}
	}
	return ""
}
