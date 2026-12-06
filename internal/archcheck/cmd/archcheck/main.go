// Command archcheck is the vettool of the architecture checks. Use it with go vet:
//
//	go build -o bin/archcheck ./internal/archcheck/cmd/archcheck
//	go vet -vettool=$PWD/bin/archcheck ./...
//
// "archcheck update" rewrites every baseline file from the current tree. "archcheck report" prints
// every finding of the report-mode checks over the whole tree, ignoring the baselines and the
// vet cache.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/tools/go/analysis/unitchecker"

	"github.com/rossoctl/context-guru/internal/archcheck"
	_ "github.com/rossoctl/context-guru/internal/archcheck/checks"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "update" {
		self, err := os.Executable()
		if err == nil {
			self, err = filepath.EvalSymlinks(self)
		}
		root, err2 := moduleRoot()
		if err == nil {
			err = err2
		}
		if err == nil {
			err = archcheck.Update(root, self)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "archcheck update:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "report" {
		self, err := os.Executable()
		if err == nil {
			self, err = filepath.EvalSymlinks(self)
		}
		root, err2 := moduleRoot()
		if err == nil {
			err = err2
		}
		if err == nil {
			err = archcheck.PrintReport(root, self, os.Stderr)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "archcheck report:", err)
			os.Exit(1)
		}
		return
	}
	unitchecker.Main(archcheck.Analyzers()...)
}

// moduleRoot walks up from the working directory to the directory with go.mod.
func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no go.mod above the working directory")
		}
		dir = parent
	}
}
