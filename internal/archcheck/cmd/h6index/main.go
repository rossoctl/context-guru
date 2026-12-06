// Command h6index rewrites internal/archcheck/checks/h6_index.txt from the current tree.
// "make archcheck-update" runs it before it rebuilds the vettool.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/rossoctl/context-guru/internal/archcheck/h6index"
)

func main() {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "h6index:", err)
		os.Exit(1)
	}
	root := strings.TrimSpace(string(out))
	text, err := h6index.Generate(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "h6index:", err)
		os.Exit(1)
	}
	path := filepath.Join(root, "internal", "archcheck", "checks", "h6_index.txt")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "h6index:", err)
		os.Exit(1)
	}
	fmt.Println("h6index: wrote", path)
}
