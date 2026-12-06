// Command c1index rewrites internal/archcheck/checks/c1_signals.txt from agent/<client>/.
// "make archcheck-update" runs it before it builds the vettool. Run it in the module root.
package main

import (
	"fmt"
	"os"

	"github.com/rossoctl/context-guru/internal/archcheck/checks"
)

func main() {
	root, err := os.Getwd()
	if err == nil {
		err = checks.WriteC1Index(root)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "c1index:", err)
		os.Exit(1)
	}
}
