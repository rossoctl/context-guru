// Command m1index rewrites internal/archcheck/checks/m1_rows.txt from the row files in
// docs/data-dependence/components. "make archcheck-update" runs it before it builds the vettool.
// Run it in the module root.
package main

import (
	"fmt"
	"os"

	"github.com/rossoctl/context-guru/internal/archcheck/checks"
)

func main() {
	root, err := os.Getwd()
	if err == nil {
		err = checks.WriteM1Index(root)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "m1index:", err)
		os.Exit(1)
	}
}
