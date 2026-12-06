// Command gopi is the pi-go CLI with no compiled-in extensions. Process extensions are still
// discovered at runtime. To compile in Go extensions, copy this file and add blank imports.
//
//	gopi                      interactive REPL
//	gopi -p "fix the tests"   print mode: run once, print the final answer
//	gopi --mode json "..."    JSONL event stream (pi's json mode)
package main

import "github.com/tzookb/pi-go/cli"

func main() { cli.Main() }
