package archcheck

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Markers that fence the generated table in CONTRIBUTING.md.
const (
	DocTableBegin = "<!-- archcheck-table:begin -->"
	DocTableEnd   = "<!-- archcheck-table:end -->"
)

// DocTable builds the markdown table of the registered checks. root is the module root. The
// baseline counts and the file names come from the tree at root, so the table follows
// "make archcheck-update". The caller must import the checks package, so the registry is full.
func DocTable(root string) (string, error) {
	var sb strings.Builder
	sb.WriteString("| Id | Mode | What it finds | Check file | Baseline (files / hits) | Index file |\n")
	sb.WriteString("| --- | --- | --- | --- | --- | --- |\n")
	for _, c := range Checks() {
		file, err := checkFile(root, c.ID)
		if err != nil {
			return "", err
		}
		files, hits, err := baselineTotals(root, c.ID)
		if err != nil {
			return "", err
		}
		idx, err := indexFile(root, c.ID)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&sb, "| `%s` | %s | %s | %s | %d / %d | %s |\n",
			c.ID, c.Mode, escapeCell(c.Doc), file, files, hits, idx)
	}
	return sb.String(), nil
}

func escapeCell(s string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), "|", `\|`)
}

// checkFile finds the file of internal/archcheck/checks that registers the id.
func checkFile(root, id string) (string, error) {
	dir := filepath.Join(root, "internal", "archcheck", "checks")
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return "", err
	}
	re := regexp.MustCompile(`(?m)^\s*ID:\s+"` + regexp.QuoteMeta(id) + `",`)
	sort.Strings(files)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		if re.Match(raw) {
			return "`internal/archcheck/checks/" + filepath.Base(f) + "`", nil
		}
	}
	return "", fmt.Errorf("archcheck: no file in checks/ registers the id %q", id)
}

func baselineTotals(root, id string) (files, hits int, err error) {
	raw, err := os.ReadFile(filepath.Join(root, "internal", "archcheck", "baseline", id+".txt"))
	if os.IsNotExist(err) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	b, err := ParseBaseline(string(raw))
	if err != nil {
		return 0, 0, fmt.Errorf("baseline/%s.txt: %w", id, err)
	}
	for _, n := range b {
		hits += n
	}
	return len(b), hits, nil
}

// indexFile returns the index file of a check (checks/<id>_*.txt), or "none".
func indexFile(root, id string) (string, error) {
	m, err := filepath.Glob(filepath.Join(root, "internal", "archcheck", "checks", id+"_*.txt"))
	if err != nil {
		return "", err
	}
	if len(m) == 0 {
		return "none", nil
	}
	sort.Strings(m)
	return "`internal/archcheck/checks/" + filepath.Base(m[0]) + "`", nil
}

// ReplaceDocTable puts table between the two markers of doc. It fails when a marker is missing.
func ReplaceDocTable(doc, table string) (string, error) {
	i := strings.Index(doc, DocTableBegin)
	j := strings.Index(doc, DocTableEnd)
	if i < 0 || j < i {
		return "", fmt.Errorf("archcheck: CONTRIBUTING.md needs %s and then %s", DocTableBegin, DocTableEnd)
	}
	return doc[:i+len(DocTableBegin)] + "\n\n" + table + "\n" + doc[j:], nil
}
