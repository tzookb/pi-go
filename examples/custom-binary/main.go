// Command custom-binary shows how to ship gopi with compiled-in Go extensions: blank-import
// the extension packages (each calls extension.Register in init) and call cli.Main.
//
//	go run ./examples/custom-binary --provider anthropic --model <id>
package main

import (
	"github.com/tzookb/pi-go/cli"

	_ "github.com/tzookb/pi-go/examples/extensions/permissiongate"
	_ "github.com/tzookb/pi-go/examples/extensions/todo"
)

func main() { cli.Main() }
