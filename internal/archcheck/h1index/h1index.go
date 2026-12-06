// Package h1index builds the index of exported library constants that the h1 check reads.
// The vettool cannot see a library package that a host package does not import, so the index
// lists every exported constant of every library package. "make archcheck-update" writes it.
package h1index

import (
	"fmt"
	"go/constant"
	"go/types"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// IsHost says whether a module-relative directory is a host package (or below one).
func IsHost(dir string, hosts []string) bool {
	for _, h := range hosts {
		if dir == h || strings.HasPrefix(dir, h+"/") {
			return true
		}
	}
	return false
}

// Generate loads the module at root and returns the index text: one line for each exported
// constant of a library package, sorted. A line is
//
//	<module-relative dir> TAB <Name> TAB <kind> TAB <type> TAB <value>
//
// The value is the exact text of the constant. It is last, because a string value may hold spaces.
func Generate(root string, hosts []string) (string, error) {
	cfg := &packages.Config{Mode: packages.NeedName | packages.NeedTypes, Dir: root}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		return "", err
	}
	var lines []string
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			return "", fmt.Errorf("package %s: %v", p.PkgPath, p.Errors[0])
		}
		if p.Types == nil {
			continue
		}
		dir := archcheck.RelDir(p.PkgPath)
		// The module root package is not indexed. h1Fresh skips it too.
		if dir == "" {
			continue
		}
		if IsHost(dir, hosts) || IsHost(dir, []string{"internal/archcheck"}) || strings.Contains(dir, "testdata") {
			continue
		}
		scope := p.Types.Scope()
		for _, name := range scope.Names() {
			c, ok := scope.Lookup(name).(*types.Const)
			if !ok || !c.Exported() {
				continue
			}
			lines = append(lines, Line(dir, name, c))
		}
	}
	sort.Strings(lines)
	return "# archcheck index of exported library constants for the h1 check. Generated.\n# Regenerate: make archcheck-update\n" + strings.Join(lines, "\n") + "\n", nil
}

// Line formats one index line.
func Line(dir, name string, c *types.Const) string {
	return fmt.Sprintf("%s\t%s\t%d\t%s\t%s", dir, name, int(c.Val().Kind()), types.TypeString(c.Type(), nil), Value(c.Val()))
}

// Value is the text of a constant value. A float is written as a float64, because the exact form
// differs between source and export data: the same 0.1 is "1/10" in one and a hex float in the
// other.
func Value(v constant.Value) string {
	if v.Kind() == constant.Float {
		f, _ := constant.Float64Val(v)
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return v.ExactString()
}

// Entry is one parsed index line.
type Entry struct {
	Dir, Name string
	Kind      constant.Kind
	Type      string
	Value     string
}

// Parse reads the index text.
func Parse(text string) ([]Entry, error) {
	var out []Entry
	for _, ln := range strings.Split(text, "\n") {
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		f := strings.SplitN(ln, "\t", 5)
		if len(f) < 5 {
			return nil, fmt.Errorf("bad index line %q", ln)
		}
		var k int
		if _, err := fmt.Sscan(f[2], &k); err != nil {
			return nil, fmt.Errorf("bad index line %q: %w", ln, err)
		}
		out = append(out, Entry{f[0], f[1], constant.Kind(k), f[3], f[4]})
	}
	return out, nil
}
