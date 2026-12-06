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

// plainPhrase finds the fixed phrases. "mirror" alone is a noun in "a mirror image", so it counts
// only after a word that makes it a verb ("to mirror", "must mirror"). The other forms count
// always. "keep in step" is not a phrase of the check: its uses describe how to avoid a copy.
var plainPhrase = regexp.MustCompile(`(?i)\b(mirrors|mirrored|mirroring|(?:to|must|should|will|can|also|just) mirror|keeps? in sync|kept in sync|in sync with|kept in step)\b`)

// mirrorWord finds a bare "mirror". It counts as a verb when the next word names code, as in
// "A and B mirror pkg.Name".
var mirrorWord = regexp.MustCompile(`(?i)\bmirror\s+(\S+)`)

var sameAs = regexp.MustCompile(`(?i)\bsame as\b`)

// h5Phrase returns the first phrase of the check found in one comment, or "". All indexes are
// byte offsets in text itself, never in a lower-cased copy: a rune such as U+0130 changes its
// length when it is lower-cased.
func h5Phrase(text string) string {
	if m := plainPhrase.FindString(text); m != "" {
		return strings.ToLower(m)
	}
	for _, m := range mirrorWord.FindAllStringSubmatch(text, -1) {
		if codeLikeWord(m[1]) {
			return "mirror"
		}
	}
	// "same as" is common English. It counts only when the next word looks like code.
	for _, loc := range sameAs.FindAllStringIndex(text, -1) {
		// "is not the same as X" says two things differ. It is not a copy.
		before := strings.Fields(strings.ToLower(text[:loc[0]]))
		if len(before) > 3 {
			before = before[len(before)-3:]
		}
		negated := false
		for _, w := range before {
			if w == "not" || w == "isn't" || w == "never" {
				negated = true
			}
		}
		if !negated && codeLikeWord(firstWord(text[loc[1]:])) {
			return "same as"
		}
	}
	return ""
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
)

// codeLikeWord says whether a word names code: a backtick, pkg.Name or camelCase. "and/or",
// "24/7", "input/output" and a bare route such as "/api/sessions" are not code.
func codeLikeWord(w string) bool {
	if w == "" {
		return false
	}
	return strings.Contains(w, "`") || dotted.MatchString(w) || camel.MatchString(w)
}
