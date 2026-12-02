// Command vibemon is the menu bar app, the CLI and the server: every subcommand is run by the
// core package, which holds the accounts and their credentials.
package main

import "github.com/mxcd/vibemon/internal/core"

func main() {
	core.Main()
}
