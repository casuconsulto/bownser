// bownser in go: faithful port of the python irc bouncer daemon,
// then messenger, then other chat interfaces. see go/SPEC.md.
package main

import (
	"fmt"
	"os"
)

// version is stamped at build time via -ldflags -X main.version=...
var version = "dev"

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		args = []string{"run"}
	}
	switch args[0] {
	case "version", "--version", "-version":
		fmt.Println("bownser", version)
	case "run":
		// f2+ land here slice by slice; config parity (f1) is in
		// internal/config. until the irc core exists, running the
		// go binary is a loud no-op, never a silent half-daemon.
		fmt.Fprintln(os.Stderr, "bownser: go daemon not yet implemented (spec step 1 scaffold; see go/SPEC.md)")
		os.Exit(1)
	default:
		fmt.Fprintf(os.Stderr, "bownser: unknown subcommand %q (want run|version)\n", args[0])
		os.Exit(2)
	}
}
