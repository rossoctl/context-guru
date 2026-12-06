// Command h3index rewrites internal/archcheck/checks/h3_fields.txt from the library packages that
// parse provider bodies. "make archcheck-update" runs it before it builds the vettool. Run it in
// the module root.
package main

import (
	"fmt"
	"os"

	"github.com/rossoctl/context-guru/internal/archcheck/checks"
)

func main() {
	root, err := os.Getwd()
	if err == nil {
		err = checks.WriteH3Index(root)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "h3index:", err)
		os.Exit(1)
	}
}
