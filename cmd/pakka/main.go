// Command pakka runs the ledger, measures it, and tries to break it.
package main

import (
	"fmt"
	"os"
)

const usage = `pakka: a ledger that never pays twice and never forgets

  pakka serve [-log pakka.log] [-addr 127.0.0.1:8080]   run the HTTP API
  pakka check [-log pakka.log]                          replay a log and add up the books
  pakka bench [-n 200000] [-clients 256]                measure speed, one write each and batched
  pakka crash [-rounds 50] [-clients 32]                kill the server again and again, then count the money
`

func main() {
	cmds := map[string]func([]string) error{"serve": serve, "check": check, "bench": bench, "crash": crash}
	if len(os.Args) < 2 || cmds[os.Args[1]] == nil {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err := cmds[os.Args[1]](os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "pakka:", err)
		os.Exit(1)
	}
}
