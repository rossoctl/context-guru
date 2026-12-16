// Command archdocs rewrites the table of checks in CONTRIBUTING.md from the check registry.
// "make archcheck-docs" runs it.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/rossoctl/context-guru/internal/archcheck"
	_ "github.com/rossoctl/context-guru/internal/archcheck/checks"
)

func main() {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "archdocs:", err)
		os.Exit(1)
	}
	root := strings.TrimSpace(string(out))
	table, err := archcheck.DocTable(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "archdocs:", err)
		os.Exit(1)
	}
	path := filepath.Join(root, "CONTRIBUTING.md")
	doc, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "archdocs:", err)
		os.Exit(1)
	}
	next, err := archcheck.ReplaceDocTable(string(doc), table)
	if err != nil {
		fmt.Fprintln(os.Stderr, "archdocs:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(path, []byte(next), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "archdocs:", err)
		os.Exit(1)
	}
	fmt.Println("archdocs: wrote", path)
}
