package checks

import (
	"go/ast"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// H8 finds a library package that imports a host package, or that imports a library package that
// reaches a host package (CLAUDE.md, "Hard boundaries": a library package never imports proxy).
// The host packages are archcheck.HostDirs and everything under them.
//
// The rule reads import declarations, so it is exact. It also finds the indirect case: each
// library package exports the fact "reaches a host" with the shortest chain. A vet run passes the
// fact along the imports, so the message names the full chain.
//
// A marker on an import covers that import. A covered import does not pass the fact on, so one
// exception does not make a new hit in every package above it.
//
// Not library packages, and not checked: the host packages, cmd/, examples/ and internal/archcheck.
// Test files are not read.
//
// The check cannot see a chain through an exempt package. A library package that imports
// cmd/tool, which imports a host, gets no finding: cmd/tool exports no fact. The same holds for
// examples/ and internal/archcheck. Go forbids an import of a main package, and no library package
// imports one of the other exempt directories today.
func init() {
	archcheck.Register(archcheck.Check{
		ID:        "h8",
		Doc:       `a library package imports a host package, directly or through another library package`,
		Mode:      archcheck.Block,
		Run:       runH8,
		Skip:      skipH8,
		FactTypes: []analysis.Fact{new(reachesHost)},
		Export:    exportH8,
	})
}

// reachesHost is the package fact. Chain lists the packages after this one, down to a host
// package, as module-relative directories.
type reachesHost struct{ Chain []string }

func (*reachesHost) AFact() {}

func (f *reachesHost) String() string { return strings.Join(f.Chain, " -> ") }

func underDir(dir string, prefixes []string) bool {
	for _, p := range prefixes {
		if dir == p || strings.HasPrefix(dir, p+"/") {
			return true
		}
	}
	return false
}

func isHostDir(dir string) bool { return underDir(dir, archcheck.HostDirs) }

// exemptDirs are not library packages and not hosts, and the check leaves them out.
var exemptDirs = []string{"cmd", "examples", "internal/archcheck"}

// skipH8 leaves out the packages that are not library packages: a package of the standard
// library or of another module, a host package, and the exempt directories.
func skipH8(pass *analysis.Pass) bool {
	dir := archcheck.RelDir(pass.Pkg.Path())
	if first, _, _ := strings.Cut(dir, "/"); strings.Contains(first, ".") {
		return true // another module: the first element of its path has a dot
	}
	if isHostDir(dir) || underDir(dir, exemptDirs) {
		return true
	}
	return inGoroot(pass)
}

// inGoroot says that the files of the package are in the standard library. The standard library
// has no dot in its paths, as the testdata packages have none, so the path cannot tell them apart.
func inGoroot(pass *analysis.Pass) bool {
	if len(pass.Files) == 0 {
		return false
	}
	root := filepath.Join(runtime.GOROOT(), "src") + string(filepath.Separator)
	return strings.HasPrefix(pass.Fset.Position(pass.Files[0].Pos()).Filename, root)
}

func runH8(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	self := archcheck.RelDir(pass.Pkg.Path())
	var out []archcheck.Finding
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		dir := archcheck.RelDir(path)
		if isHostDir(dir) {
			out = append(out, archcheck.Finding{
				Pos:  spec.Pos(),
				Msg:  "a library package imports host package " + dir + " (" + self + " -> " + dir + ")",
				Data: []string{dir},
			})
			continue
		}
		var fact reachesHost
		found := false
		for _, imp := range pass.Pkg.Imports() {
			if archcheck.RelDir(imp.Path()) == dir && pass.ImportPackageFact(imp, &fact) {
				found = true
				break
			}
		}
		if !found || len(fact.Chain) == 0 {
			continue
		}
		chain := append([]string{dir}, fact.Chain...)
		host := chain[len(chain)-1]
		out = append(out, archcheck.Finding{
			Pos:  spec.Pos(),
			Msg:  "a library package reaches host package " + host + " through " + self + " -> " + strings.Join(chain, " -> "),
			Data: chain,
		})
	}
	return out
}

// exportH8 exports the fact of the package: the shortest chain of the imports that no marker
// covers. A tie goes to the chain that sorts first, so the fact does not depend on file order.
func exportH8(pass *analysis.Pass, kept []archcheck.Finding) {
	var chains [][]string
	for _, f := range kept {
		if c, ok := f.Data.([]string); ok && len(c) > 0 {
			chains = append(chains, c)
		}
	}
	if len(chains) == 0 {
		return
	}
	sort.Slice(chains, func(i, j int) bool {
		if len(chains[i]) != len(chains[j]) {
			return len(chains[i]) < len(chains[j])
		}
		return strings.Join(chains[i], " ") < strings.Join(chains[j], " ")
	})
	pass.ExportPackageFact(&reachesHost{Chain: chains[0]})
}
