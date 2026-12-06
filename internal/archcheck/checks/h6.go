package checks

import (
	_ "embed"
	"go/ast"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/internal/archcheck"
	"github.com/rossoctl/context-guru/internal/archcheck/h6index"
)

// H6 finds a host package that imports an internal/ package which no public library package
// uses (CLAUDE.md, "Rules for a change in a host package", rule 4: a library type that only
// internal/ holds cannot reach Cortex). Cortex and the bifrost adapter import only public
// packages. Logic that a host takes from such an internal package is logic that Cortex cannot
// reuse.
//
// The rule reads import declarations in non-test host code (archcheck.HostDirs). A public library
// package is a package of the module that is not a host, not under internal/, not under cmd/ and
// not under examples/. An internal package counts as used when a public package imports it, or
// imports another package that does, at any depth.
//
// A host package cannot see who else imports an internal package. So the check reads an index,
// h6_index.txt, which is embedded in the binary: for each internal package, "public" or
// "host-only". "make archcheck-update" rewrites it. The index takes the union of the imports under
// the default build tags and under cg_skeleton and cg_record, because a public package may import
// an internal one only under a tag.
//
// A stale index fails the vet run through the second check, h6index. It runs in block mode, in
// every package, and reports an internal package that the index lacks, and an import of an
// internal package from a package that is public (or internal and "public" in the index), when the
// index says the target is "host-only". TestH6IndexIsFresh also compares the whole file. An index
// line for an internal package that no longer exists, or a "public" line that no public package
// supports any more, is seen by the test only.
//
// Internal packages that are host-only by design are in h6Exempt, each with its reason. The list
// follows CLAUDE.md, "Host code": transport, credentials, process wiring, and test helpers.
//
// The check cannot see
//   - an internal package that a public package imports only in a test file: tests do not count
//     as use, and the index ignores them;
//   - a public package that imports an internal one in name only (a blank import, or one whose
//     symbols the package never uses): it counts as use;
//   - a host that copies the logic of an internal package: that is H5 and the review.
//   - a host import behind a build tag: h6 itself reads only the files of the default tags, so an
//     import in a file with cg_record or cg_skeleton is not seen. (The index does use the union
//     of the tags.)
//   - a new internal package that has only _test.go files: the vet run gives no index finding for
//     it. Only TestH6IndexIsFresh catches it.
func init() {
	archcheck.Register(archcheck.Check{
		ID:    "h6",
		Doc:   `a host package imports an internal/ package that no public library package uses`,
		Mode:  archcheck.Report,
		Scope: archcheck.HostDirs,
		Run:   runH6,
	})
	archcheck.Register(archcheck.Check{
		ID:   "h6index",
		Doc:  `the h6 index of internal packages is stale: run "make archcheck-update"`,
		Mode: archcheck.Block,
		// No scope: the check runs on library and internal packages, for the freshness of the index.
		Run: runH6Index,
	})
}

//go:embed h6_index.txt
var h6IndexText string

var (
	h6Once sync.Once
	h6Dirs map[string]string // internal directory -> h6index.Public or h6index.HostOnly
)

func loadH6Index() {
	h6Once.Do(func() {
		var err error
		h6Dirs, err = h6index.Parse(h6IndexText)
		if err != nil {
			panic("archcheck h6: " + err.Error())
		}
	})
}

// h6Exempt lists the internal packages that a host may import although no public package does.
// Each entry says why the package is host-only by design. A package under an entry is covered too.
var h6Exempt = map[string]string{
	"internal/buildinfo":   "process wiring: the version that the build stamps with -ldflags",
	"internal/record":      "the recorder: it writes the wire files and sends OTLP spans from the proxy",
	"internal/boundary":    "a test-only guard on the source tree",
	"internal/timingguard": "a test-only guard on the source tree",
	"internal/datadep":     "the generator of docs/data-dependence.md; it is not part of any request path",
	"internal/testutil":    "test helpers",
	"internal/inbandtest":  "test helpers",

	"internal/modelinfo/modelinfotest": "test helpers",
	"internal/modelinfo/ratefilltest":  "test helpers",
}

func h6IsExempt(dir string) bool {
	for e := range h6Exempt {
		if dir == e || strings.HasPrefix(dir, e+"/") {
			return true
		}
	}
	return false
}

// runH6 reads the imports of one host file. It needs no type information.
func runH6(_ *analysis.Pass, file *ast.File) []archcheck.Finding {
	return h6Hits(file, true)
}

// h6Hits returns one finding for each import of a host-only internal package. With exempt false it
// also counts the packages of h6Exempt: the guard test uses that to prove that the scan works.
func h6Hits(file *ast.File, exempt bool) []archcheck.Finding {
	loadH6Index()
	var out []archcheck.Finding
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		dir := archcheck.RelDir(path)
		if !h6index.IsInternal(dir) || h6index.IsTool(dir) {
			continue
		}
		// A package that the index lacks is the business of h6index, not of this check.
		if h6Dirs[dir] != h6index.HostOnly || (exempt && h6IsExempt(dir)) {
			continue
		}
		out = append(out, archcheck.Finding{
			Pos: spec.Pos(),
			Msg: "host package imports " + dir + ", which no public library uses; Cortex cannot reach this logic. Move it to a public package, or say why it is host-only",
		})
	}
	return out
}

// runH6Index judges the freshness of the index from one package and one file.
func runH6Index(pass *analysis.Pass, file *ast.File) []archcheck.Finding {
	loadH6Index()
	dir := archcheck.RelDir(pass.Pkg.Path())
	if h6index.IsTool(dir) || (!h6index.IsPublic(dir) && !h6index.IsInternal(dir)) {
		return nil
	}
	var out []archcheck.Finding
	reached := h6index.IsPublic(dir)
	if h6index.IsInternal(dir) {
		state, ok := h6Dirs[dir]
		reached = state == h6index.Public
		// Report a missing line once for the package, on the first file by name.
		if !ok && file == h6FirstFile(pass) {
			out = append(out, archcheck.Finding{
				Pos: file.Package,
				Msg: dir + " is not in the h6 index: run \"make archcheck-update\"",
			})
		}
	}
	if !reached {
		return out
	}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		target := archcheck.RelDir(path)
		if !h6index.IsInternal(target) || h6index.IsTool(target) {
			continue
		}
		if h6Dirs[target] == h6index.HostOnly {
			out = append(out, archcheck.Finding{
				Pos: spec.Pos(),
				Msg: dir + " is reached by a public package and imports " + target + ", but the h6 index lists it as host-only: run \"make archcheck-update\"",
			})
		}
	}
	return out
}

// h6FirstFile returns the first non-test, non-generated file of the package by file name.
func h6FirstFile(pass *analysis.Pass) *ast.File {
	var files []*ast.File
	for _, f := range pass.Files {
		if !strings.HasSuffix(pass.Fset.Position(f.Pos()).Filename, "_test.go") && !ast.IsGenerated(f) {
			files = append(files, f)
		}
	}
	sort.Slice(files, func(i, j int) bool {
		return filepath.Base(pass.Fset.Position(files[i].Pos()).Filename) < filepath.Base(pass.Fset.Position(files[j].Pos()).Filename)
	})
	if len(files) == 0 {
		return nil
	}
	return files[0]
}
