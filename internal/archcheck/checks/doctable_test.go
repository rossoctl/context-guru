package checks

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// TestContributingTableIsCurrent fails when the table in CONTRIBUTING.md differs from the registry.
func TestContributingTableIsCurrent(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	table, err := archcheck.DocTable(root)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(filepath.Join(root, "CONTRIBUTING.md"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := archcheck.ReplaceDocTable(string(doc), table)
	if err != nil {
		t.Fatal(err)
	}
	if want != string(doc) {
		t.Fatal("the check table in CONTRIBUTING.md is out of date: run make archcheck-docs")
	}
}
