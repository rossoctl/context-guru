package checks

import (
	"go/ast"
	"regexp"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// H5 finds a comment in a host package that says the code copies or follows other code:
// "mirrors X", "keep in sync", "kept in step", "same as X". A copy that must be kept in step
// by hand is a defect (CLAUDE.md, "Rules for a change in a host package", rule 5). The fix is to
// call X. Go comments only. The JavaScript in dash/ui is a later change.
func init() {
	archcheck.Register(archcheck.Check{
		ID:    "h5",
		Doc:   `a comment in a host package says the code mirrors, or is kept in sync with, other code`,
		Mode:  archcheck.Block,
		Scope: []string{"proxy", "proxyapp", "dash", "cmd/context-guru-proxy"},
		Run:   runH5,
	})
}

var plainPhrases = []string{"mirrors", "keep in sync", "kept in step"}

func runH5(_ *analysis.Pass, file *ast.File) []archcheck.Finding {
	var out []archcheck.Finding
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if phrase := h5Phrase(c.Text); phrase != "" {
				out = append(out, archcheck.Finding{
					Pos: c.Pos(),
					Msg: `comment uses "` + phrase + `": call the other code instead of copying it`,
				})
			}
		}
	}
	return out
}

// h5Phrase returns the first phrase of the check found in one comment, or "".
func h5Phrase(text string) string {
	lower := strings.ToLower(text)
	for _, p := range plainPhrases {
		if strings.Contains(lower, p) {
			return p
		}
	}
	// "same as" is common English. It counts only when the next word looks like code.
	const same = "same as"
	for from := 0; ; {
		i := strings.Index(lower[from:], same)
		if i < 0 {
			return ""
		}
		after := text[from+i+len(same):]
		// "is not the same as X" says two things differ. It is not a copy.
		before := strings.Fields(lower[:from+i])
		if len(before) > 3 {
			before = before[len(before)-3:]
		}
		negated := false
		for _, w := range before {
			if w == "not" || w == "isn't" || w == "never" {
				negated = true
			}
		}
		if !negated && codeLikeWord(firstWord(after)) {
			return same
		}
		from += i + len(same)
	}
}

var skipWords = map[string]bool{"in": true, "on": true, "the": true, "that": true, "as": true, "for": true, "by": true}

// firstWord returns the first word after "same as" that is not a filler word.
func firstWord(s string) string {
	for _, w := range strings.Fields(s) {
		if skipWords[strings.ToLower(w)] {
			continue
		}
		return w
	}
	return ""
}

var (
	dotted = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*\.[A-Za-z_][A-Za-z0-9_]+`)
	camel  = regexp.MustCompile(`[a-z][A-Z]`)
	path   = regexp.MustCompile(`[A-Za-z0-9_]+/[A-Za-z0-9_]+`)
)

// codeLikeWord says whether a word names code: a backtick, a call, pkg.Name, camelCase or a/b.
// A bare route such as "/api/sessions" is not code.
func codeLikeWord(w string) bool {
	if w == "" || strings.HasPrefix(w, "/") {
		return false
	}
	return strings.ContainsAny(w, "`(") || dotted.MatchString(w) || camel.MatchString(w) || path.MatchString(w)
}
