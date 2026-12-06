// Package h6index builds the index that the h6 check reads. For each internal package of the
// module, it says whether a public library package reaches it. The vettool sees only the package
// it analyzes and the packages that one imports, so a host package cannot tell which public
// packages use an internal package. "make archcheck-update" writes the index.
package h6index

import (
	"fmt"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// The two states of an internal package in the index.
const (
	Public   = "public"    // a public library package imports it, directly or through other packages
	HostOnly = "host-only" // no public library package reaches it
)

// IsInternal says whether a module-relative directory is an internal package of the module. A
// package of another module has a dot in its first path element, so it is never internal.
func IsInternal(dir string) bool {
	return strings.HasPrefix(dir, "internal/") && !archcheck.InTestdata(dir)
}

// IsTool says whether an internal package is the archcheck tool itself. It is neither indexed nor
// judged.
func IsTool(dir string) bool {
	return dir == "internal/archcheck" || strings.HasPrefix(dir, "internal/archcheck/")
}

// IsPublic says whether a module-relative directory is a public library package: not a host, not
// under internal/, not under cmd/ and not under examples/. The module root package is public.
func IsPublic(dir string) bool {
	if archcheck.IsHostDir(dir) {
		return false
	}
	for _, p := range []string{"internal", "cmd", "examples"} {
		if dir == p || strings.HasPrefix(dir, p+"/") {
			return false
		}
	}
	return !archcheck.InTestdata(dir)
}

// Generate loads the module at root and returns the index text: one line for each internal
// package, sorted. A line is
//
//	<module-relative dir> TAB public|host-only
//
// It loads the packages once for each tag set (none, cg_skeleton, cg_record, both) and takes the
// union of the import edges. So a file with cg_skeleton && !cg_record counts too.
func Generate(root string) (string, error) {
	// A package may import another one only under a build tag (cg_skeleton, cg_record). The vet run
	// sees one tag set. The index must say "public" when any tag set gives a public use, so it
	// takes the union of the edges of all four sets.
	byDir := map[string]*packages.Package{}
	edges := map[string]map[string]bool{}
	for _, flags := range [][]string{nil, {"-tags=cg_skeleton"}, {"-tags=cg_record"}, {"-tags=cg_skeleton,cg_record"}} {
		cfg := &packages.Config{Mode: packages.NeedName | packages.NeedImports, Dir: root, BuildFlags: flags}
		pkgs, err := packages.Load(cfg, "./...")
		if err != nil {
			return "", err
		}
		for _, p := range pkgs {
			if len(p.Errors) > 0 {
				return "", fmt.Errorf("package %s: %v", p.PkgPath, p.Errors[0])
			}
			dir := archcheck.RelDir(p.PkgPath)
			byDir[dir] = p
			if edges[dir] == nil {
				edges[dir] = map[string]bool{}
			}
			for _, imp := range p.Imports {
				edges[dir][archcheck.RelDir(imp.PkgPath)] = true
			}
		}
	}
	// Walk the imports from every public package. Only packages of the module have an entry in
	// byDir, so the walk never leaves the module.
	reached := map[string]bool{}
	var walk func(dir string)
	walk = func(dir string) {
		for d := range edges[dir] {
			if byDir[d] == nil || reached[d] {
				continue
			}
			reached[d] = true
			walk(d)
		}
	}
	for dir := range byDir {
		if IsPublic(dir) {
			walk(dir)
		}
	}
	var lines []string
	for dir := range byDir {
		if !IsInternal(dir) || IsTool(dir) {
			continue
		}
		state := HostOnly
		if reached[dir] {
			state = Public
		}
		lines = append(lines, dir+"\t"+state)
	}
	sort.Strings(lines)
	return "# archcheck index of internal packages for the h6 check. Generated.\n# Regenerate: make archcheck-update\n" + strings.Join(lines, "\n") + "\n", nil
}

// Parse reads the index text into a map from directory to state.
func Parse(text string) (map[string]string, error) {
	out := map[string]string{}
	for _, ln := range strings.Split(text, "\n") {
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		dir, state, ok := strings.Cut(ln, "\t")
		if !ok || (state != Public && state != HostOnly) {
			return nil, fmt.Errorf("bad index line %q", ln)
		}
		out[dir] = state
	}
	return out, nil
}
