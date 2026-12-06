package archcheck

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// Baseline is the count of known findings per file, keyed by module-relative path.
//
// It only shrinks, as in internal/timingguard. A count above the baseline fails. A count below the
// baseline also fails, until the baseline is lowered with "make archcheck-update". So the file
// ratchets down and never drifts up.
//
// File format, one line for each file with at least one finding:
//
//	<module-relative path> <count>
//
// A line that starts with "#" is a comment.
type Baseline map[string]int

// ParseBaseline reads the file format.
func ParseBaseline(s string) (Baseline, error) {
	b := Baseline{}
	for i, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			return nil, fmt.Errorf("line %d: want \"<path> <count>\"", i+1)
		}
		n, err := strconv.Atoi(f[1])
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("line %d: bad count %q", i+1, f[1])
		}
		if _, dup := b[f[0]]; dup {
			return nil, fmt.Errorf("line %d: duplicate path %s", i+1, f[0])
		}
		b[f[0]] = n
	}
	return b, nil
}

// Format writes a baseline in the file format, sorted by path, under a header for check id.
func (b Baseline) Format(id string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# archcheck baseline for the %q check: known findings per file. See internal/archcheck.\n", id)
	sb.WriteString("# This file only shrinks. Regenerate: make archcheck-update\n")
	keys := make([]string, 0, len(b))
	for k := range b {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&sb, "%s %d\n", k, b[k])
	}
	return sb.String()
}

// fileCount is one line of a counts file.
type fileCount struct {
	key string
	n   int
}

// writeCounts records the per-file counts of one package. The update command merges the files of
// all packages.
func writeCounts(dir string, pass *analysis.Pass, counts []fileCount) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var sb strings.Builder
	for _, c := range counts {
		fmt.Fprintf(&sb, "%s %d\n", c.key, c.n)
	}
	name := strings.NewReplacer("/", "_", " ", "_", "[", "", "]", "").Replace(pass.Pkg.Path()) + ".txt"
	return os.WriteFile(filepath.Join(dir, name), []byte(sb.String()), 0o644)
}

// MergeCounts reads every counts file in dir. A file seen in two package variants keeps the
// larger count. A file with a zero count is left out.
func MergeCounts(dir string) (Baseline, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return Baseline{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := Baseline{}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(raw), "\n") {
			f := strings.Fields(line)
			if len(f) != 2 {
				continue
			}
			n, _ := strconv.Atoi(f[1])
			if n > out[f[0]] {
				out[f[0]] = n
			}
		}
	}
	for k, n := range out {
		if n == 0 {
			delete(out, k)
		}
	}
	return out, nil
}
