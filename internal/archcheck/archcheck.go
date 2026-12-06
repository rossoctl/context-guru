// Package archcheck is a suite of architecture checks for this repo. Each check is a Go analyzer.
// The suite runs as a "go vet -vettool" binary (internal/archcheck/cmd/archcheck), so Go's vet
// cache is reused: a package that did not change is not analyzed again.
//
// A check is one file in internal/archcheck/checks. The file calls Register in init. It needs no
// edit in shared code. Each check also has a baseline file, baseline/<id>.txt, and tests.
//
// Every check has:
//
//   - a Mode. Report prints findings and never fails. Block fails on a finding above the baseline.
//   - a baseline: the count of known findings per file. It only shrinks (see baseline.go).
//   - an exception marker, "//arch:ok <id> <reason>" (see marker.go).
//
// Add a check: see the "Architecture checks" section of CONTRIBUTING.md.
package archcheck

import (
	"embed"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"
)

// Mode says what a finding does.
type Mode int

const (
	// Report prints each finding to stderr and never fails the run.
	Report Mode = iota
	// Block reports each finding above the baseline as a vet error.
	Block
)

func (m Mode) String() string {
	if m == Block {
		return "block"
	}
	return "report"
}

// modulePath is the module path of this repo. It turns a package path into a directory.
const modulePath = "github.com/rossoctl/context-guru"

// HostDirs are the module-relative directories of the host packages (CLAUDE.md, "What goes in the
// proxy"). A check that works on host code uses them as its Scope.
var HostDirs = []string{"proxy", "proxyapp", "dash", "cmd/context-guru-proxy"}

// IsHostDir reports whether a module-relative directory is a host directory or lies under one.
// "proxyish" is not under "proxy".
func IsHostDir(dir string) bool {
	for _, h := range HostDirs {
		if dir == h || strings.HasPrefix(dir, h+"/") {
			return true
		}
	}
	return false
}

// Finding is one raw hit of a check, before markers and the baseline apply.
type Finding struct {
	Pos token.Pos
	Msg string
	// Data is an opaque payload for the check's own Export hook. The base never reads it.
	Data any
}

// Check is the registration of one check.
type Check struct {
	// ID is the short name: "h5". It names the analyzer, the baseline file and the marker.
	ID string
	// Doc is one line that says what the check finds.
	Doc string
	// Mode is Report or Block.
	Mode Mode
	// Scope lists module-relative directory prefixes. The check runs only in these
	// directories and below. An empty Scope means every package.
	Scope []string
	// Tests makes the check read *_test.go files too. The default is non-test files only.
	Tests bool
	// Run returns the raw findings of one file.
	Run func(pass *analysis.Pass, file *ast.File) []Finding
	// Skip, if set, says that a package is out of the check. It runs before Scope, so a check with
	// no Scope can leave out the packages outside the module. Skip must not report or export.
	Skip func(pass *analysis.Pass) bool
	// FactTypes lists the fact types of the check. A check that sets Export needs it. Go's vet
	// then also runs the check on the dependencies of a package, to compute their facts.
	FactTypes []analysis.Fact
	// Export, if set, runs once for each package that is not skipped or out of scope, after Run
	// has run on every file. It gets the findings that no marker covers (the baseline is not
	// applied). It may call pass.ExportPackageFact. It also runs in the counts mode of the
	// update command, so a baseline always sees the same facts as a check run.
	Export func(pass *analysis.Pass, kept []Finding)
}

//go:embed baseline/*.txt
var baselineFS embed.FS

var (
	mu       sync.Mutex
	registry []Check
)

// Register adds a check. A check file calls it from init. A duplicate id or a missing id
// panics at start-up, so a broken registration never goes unseen.
func Register(c Check) {
	mu.Lock()
	defer mu.Unlock()
	if c.ID == "" || c.Run == nil {
		panic("archcheck: a check needs an ID and a Run function")
	}
	if c.Export != nil && len(c.FactTypes) == 0 {
		// Without FactTypes, vet drops the facts: ImportPackageFact then always fails, and a chain
		// stops without a message.
		panic("archcheck: check " + c.ID + " sets Export and needs FactTypes")
	}
	if c.ID == markerAnalyzerName {
		panic("archcheck: the id " + markerAnalyzerName + " is reserved")
	}
	for _, r := range registry {
		if r.ID == c.ID {
			panic("archcheck: duplicate check id " + c.ID)
		}
	}
	registry = append(registry, c)
}

// Checks returns the registered checks, sorted by id.
func Checks() []Check {
	mu.Lock()
	defer mu.Unlock()
	out := append([]Check(nil), registry...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func knownID(id string) bool {
	for _, c := range Checks() {
		if c.ID == id {
			return true
		}
	}
	return false
}

// Analyzers returns one analyzer for each registered check, plus the marker analyzer. The vettool
// binary passes them to unitchecker.Main.
func Analyzers() []*analysis.Analyzer {
	var out []*analysis.Analyzer
	for _, c := range Checks() {
		b, err := LoadBaseline(c.ID)
		if err != nil {
			panic("archcheck: " + err.Error())
		}
		out = append(out, NewAnalyzer(c, b))
	}
	return append(out, MarkerAnalyzer())
}

// LoadBaseline reads the embedded baseline file of one check. A missing file is an empty baseline.
func LoadBaseline(id string) (Baseline, error) {
	raw, err := baselineFS.ReadFile("baseline/" + id + ".txt")
	if err != nil {
		// A new check has no baseline file yet. It counts as empty, so "make archcheck-update"
		// can create the file.
		return Baseline{}, nil
	}
	b, err := ParseBaseline(string(raw))
	if err != nil {
		return nil, fmt.Errorf("baseline/%s.txt: %w", id, err)
	}
	return b, nil
}

// RelDir turns a package path into a module-relative directory. A package outside the module
// (analysistest uses "proxy" for testdata) is taken as it is. A test variant suffix is dropped.
func RelDir(pkgPath string) string {
	p := pkgPath
	if i := strings.Index(p, " ["); i >= 0 {
		p = p[:i]
	}
	p = strings.TrimSuffix(p, "_test")
	p = strings.TrimPrefix(p, modulePath)
	return strings.TrimPrefix(p, "/")
}

// InTestdata says whether a module-relative directory has a path element named testdata. The Go
// tool skips such a directory. A name that only contains the word, such as internal/mytestdatabase,
// does not match.
func InTestdata(dir string) bool {
	for _, el := range strings.Split(dir, "/") {
		if el == "testdata" {
			return true
		}
	}
	return false
}

func inScope(c Check, dir string) bool {
	if len(c.Scope) == 0 {
		return true
	}
	for _, s := range c.Scope {
		if dir == s || strings.HasPrefix(dir, s+"/") {
			return true
		}
	}
	return false
}

// fileKey is the module-relative path of a file. It is the key of a baseline line.
func fileKey(dir, filename string) string {
	if dir == "" {
		return filepath.Base(filename)
	}
	return dir + "/" + filepath.Base(filename)
}

// NewAnalyzer builds the analyzer of one check against a given baseline. Tests use it to inject
// a baseline.
func NewAnalyzer(c Check, base Baseline) *analysis.Analyzer {
	a := &analysis.Analyzer{
		Name:      c.ID,
		Doc:       c.Doc,
		FactTypes: c.FactTypes,
	}
	countsDir := a.Flags.String("counts", "", "write the per-file counts to this directory and report nothing (used by the update command)")
	printAll := a.Flags.Bool("all", false, "print every finding to stderr, with no baseline and no failure (used by the report command)")
	// stamp does nothing. The report command gives it a new value on each run. "go vet" hashes the
	// flags of the tool, so a new value is a new cache entry and the tool runs again.
	a.Flags.String("stamp", "", "an unused value that makes \"go vet\" skip its cache (used by the report command)")
	a.Run = func(pass *analysis.Pass) (any, error) {
		if c.Skip != nil && c.Skip(pass) {
			return nil, nil
		}
		dir := RelDir(pass.Pkg.Path())
		if !inScope(c, dir) {
			return nil, nil
		}
		type fileResult struct {
			file     *ast.File
			key      string
			findings []Finding
		}
		var results []fileResult
		seen := map[string]bool{}
		for _, f := range pass.Files {
			name := pass.Fset.Position(f.Pos()).Filename
			if strings.HasSuffix(name, "_test.go") && !c.Tests {
				continue
			}
			if ast.IsGenerated(f) {
				continue
			}
			key := fileKey(dir, name)
			seen[key] = true
			markers := parseMarkers(pass.Fset, f)
			var kept []Finding
			for _, fd := range c.Run(pass, f) {
				line := pass.Fset.Position(fd.Pos).Line
				if markers.covers(c.ID, line) {
					continue
				}
				kept = append(kept, fd)
			}
			results = append(results, fileResult{f, key, kept})
		}
		if c.Export != nil {
			var all []Finding
			for _, r := range results {
				all = append(all, r.findings...)
			}
			c.Export(pass, all)
		}
		if *countsDir != "" {
			var counts []fileCount
			for _, r := range results {
				counts = append(counts, fileCount{r.key, len(r.findings)})
			}
			return nil, writeCounts(*countsDir, pass, counts)
		}
		if *printAll {
			// Every finding, after the markers. The baseline and the mode do not apply.
			for _, r := range results {
				for _, fd := range r.findings {
					fmt.Fprintf(os.Stderr, "%s: [arch:%s] %s\n", pass.Fset.Position(fd.Pos), c.ID, fd.Msg)
				}
			}
			return nil, nil
		}
		for _, r := range results {
			n, want := len(r.findings), base[r.key]
			switch {
			case n > want:
				for _, fd := range r.findings {
					emit(pass, c, fd.Pos, fmt.Sprintf("[arch:%s] %s (this file has %d, the baseline allows %d; fix it, or add //arch:ok %s <reason>)", c.ID, fd.Msg, n, want, c.ID))
				}
			case n < want:
				emit(pass, c, r.file.Package, fmt.Sprintf("[arch:%s] the baseline for %s lists %d, and the file has %d now: lower the baseline with \"make archcheck-update\"", c.ID, r.key, want, n))
			}
		}
		// A baseline line for a file of this package that no longer exists is stale. The external
		// test package of a directory holds only test files, so it cannot judge this.
		var stale []string
		for key, want := range base {
			if strings.HasSuffix(pass.Pkg.Path(), "_test") {
				break
			}
			// A baseline line for a _test.go file is not judged here. The test files of a
			// directory are split between its two packages (p and p_test), so one package cannot say
			// that such a file is gone. A check with Tests: true must add its own guard before it
			// ships a baseline line for a test file.
			if strings.HasSuffix(key, "_test.go") {
				continue
			}
			if want > 0 && filepath.ToSlash(filepath.Dir(key)) == dirOrDot(dir) && !seen[key] && !fileExistsInPass(pass, key) {
				stale = append(stale, key)
			}
		}
		sort.Strings(stale)
		if len(pass.Files) > 0 {
			for _, key := range stale {
				emit(pass, c, pass.Files[0].Package, fmt.Sprintf("[arch:%s] the baseline lists %s, which has no such file: remove the line with \"make archcheck-update\"", c.ID, key))
			}
		}
		return nil, nil
	}
	return a
}

func dirOrDot(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}

// fileExistsInPass reports whether a file of the package, test files included, has this key.
// A test file never counts as stale when the check skips test files.
func fileExistsInPass(pass *analysis.Pass, key string) bool {
	for _, f := range pass.Files {
		if filepath.Base(key) == filepath.Base(pass.Fset.Position(f.Pos()).Filename) {
			return true
		}
	}
	return false
}

func emit(pass *analysis.Pass, c Check, pos token.Pos, msg string) {
	if c.Mode == Block {
		pass.Report(analysis.Diagnostic{Pos: pos, Message: msg})
		return
	}
	fmt.Fprintf(os.Stderr, "%s: %s\n", pass.Fset.Position(pos), msg)
}
