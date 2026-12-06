package archcheck

import (
	"go/ast"
	"go/token"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// The exception marker is a line comment on the same line as a finding, or on the line above:
//
//	//arch:ok <check-id> <reason>
//
// gofmt moves a directive line such as this one to the end of a doc comment. So a marker in the
// same comment block as a finding also covers it.
//
// The marker must start its own "//" comment: "//arch:ok" is the first text of the comment. A
// marker inside the text of another comment is not a marker. It is "//arch:ok", then white space. The id must name a registered check. The reason
// must not be empty. "//arch:okay" is not the marker. A marker with a wrong id or an empty reason
// is itself a finding of the marker analyzer, and it exempts nothing.
const okMarker = "//arch:ok"

const markerAnalyzerName = "marker"

type marker struct {
	line   int
	first  int // first and last line of the comment block that holds the marker
	last   int
	id     string
	reason string
	pos    token.Pos
}

type markerSet []marker

// covers reports whether a valid marker for id sits on line or on the line above.
func (m markerSet) covers(id string, line int) bool {
	for _, k := range m {
		if k.id == id && k.reason != "" && (k.line == line || k.line == line-1 || (k.first <= line && line <= k.last)) {
			return true
		}
	}
	return false
}

func parseMarkers(fset *token.FileSet, f *ast.File) markerSet {
	var out markerSet
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			if !strings.HasPrefix(c.Text, okMarker) {
				continue
			}
			rest := strings.TrimPrefix(c.Text, okMarker)
			if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
				continue
			}
			fields := strings.Fields(rest)
			m := marker{
				line:  fset.Position(c.Pos()).Line,
				first: fset.Position(cg.Pos()).Line,
				last:  fset.Position(cg.End()).Line,
				pos:   c.Pos(),
			}
			if len(fields) > 0 {
				m.id = fields[0]
				m.reason = strings.Join(fields[1:], " ")
			}
			out = append(out, m)
		}
	}
	return out
}

// MarkerAnalyzer reports each //arch:ok marker with no id, an unknown id or an empty reason. It
// always blocks and has no baseline: a bad marker is never a known finding.
func MarkerAnalyzer() *analysis.Analyzer {
	return &analysis.Analyzer{
		Name: markerAnalyzerName,
		Doc:  "an //arch:ok marker needs a registered check id and a reason",
		Run: func(pass *analysis.Pass) (any, error) {
			for _, f := range pass.Files {
				for _, m := range parseMarkers(pass.Fset, f) {
					switch {
					case m.id == "":
						pass.Reportf(m.pos, "[arch:marker] //arch:ok needs a check id and a reason")
					case !knownID(m.id):
						pass.Reportf(m.pos, "[arch:marker] //arch:ok names the unknown check %q", m.id)
					case m.reason == "":
						pass.Reportf(m.pos, "[arch:marker] //arch:ok %s needs a reason", m.id)
					}
				}
			}
			return nil, nil
		},
	}
}
