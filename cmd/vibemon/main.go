// Command vibemon is the menu bar app, the CLI and the server. Every subcommand but serve and state is
// run by the core package, which holds the accounts and their credentials; serve is bootstrapped here,
// in the order of LAY-002 (serve.go), and so is state import, which needs the database (import.go).
package main

import (
	"fmt"
	"os"

	"github.com/mxcd/vibemon/internal/core"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		if err := runServe(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "state" {
		if err := runState(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	core.Main()
}
