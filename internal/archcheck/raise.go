package archcheck

import (
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
)

// AllowRaiseEnv is the environment variable that lets "make archcheck-update" raise a baseline.
// The value must be "1".
const AllowRaiseEnv = "ALLOW_BASELINE_RAISE"

// ErrBaselineRaise is the error of an update that would raise a baseline and has no permission.
var ErrBaselineRaise = errors.New("a baseline would go up; nothing was written")

// Raise is one baseline line whose count goes up. A line that is new has Old 0.
type Raise struct {
	ID   string // check id
	File string // module-relative path, the key of the line
	Old  int
	New  int
}

// String is the report form: "<id> <file> <old> -> <new>".
func (r Raise) String() string {
	return fmt.Sprintf("%s %s %d -> %d", r.ID, r.File, r.Old, r.New)
}

// Raises lists the lines of cur that are above the same line of old, sorted by check id, then file. A new line
// counts as a raise from 0. A line that is lower, equal or gone is never a raise.
func Raises(id string, old, cur Baseline) []Raise {
	var out []Raise
	for file, n := range cur {
		if n > old[file] {
			out = append(out, Raise{ID: id, File: file, Old: old[file], New: n})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File < out[j].File })
	return out
}

// RaiseAllowed reports whether the value of AllowRaiseEnv gives permission to raise.
func RaiseAllowed(value string) bool { return value == "1" }

// DecideRaises says what an update does with the raises it found. It returns the text for the
// user, and ErrBaselineRaise when the update must stop. No raise: no text, no error. A raise
// with permission: a notice, no error.
func DecideRaises(raises []Raise, allow bool) (string, error) {
	if len(raises) == 0 {
		return "", nil
	}
	var sb strings.Builder
	if allow {
		fmt.Fprintf(&sb, "archcheck update: %s=1, so these baseline lines go up:\n", AllowRaiseEnv)
		for _, r := range raises {
			fmt.Fprintf(&sb, "  %s\n", r)
		}
		sb.WriteString("The PR body must say why, with one line for each: \"Baseline raise: <id> <file>: <reason>\".\n")
		return sb.String(), nil
	}
	sb.WriteString("archcheck update: refused. These baseline lines would go up (<id> <file> <old> -> <new>):\n")
	for _, r := range raises {
		fmt.Fprintf(&sb, "  %s\n", r)
	}
	sb.WriteString("Nothing was written. Fix the findings, or add //arch:ok <id> <reason> where the case is deliberate.\n")
	fmt.Fprintf(&sb, "To allow the raise, run: %s=1 make archcheck-update\n", AllowRaiseEnv)
	sb.WriteString("Then the PR body must say why, with one line for each: \"Baseline raise: <id> <file>: <reason>\".\n")
	return sb.String(), ErrBaselineRaise
}

// committedBaseline reads baseline/<id>.txt as committed at HEAD. A file that HEAD does not have
// is an empty baseline.
func committedBaseline(root, id string) (Baseline, error) {
	path := "internal/archcheck/baseline/" + id + ".txt"
	cmd := exec.Command("git", "ls-tree", "--name-only", "HEAD", "--", path)
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-tree HEAD %s: %w", path, err)
	}
	if strings.TrimSpace(string(out)) == "" {
		return Baseline{}, nil
	}
	cmd = exec.Command("git", "show", "HEAD:"+path)
	cmd.Dir = root
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git show HEAD:%s: %w", path, err)
	}
	b, err := ParseBaseline(string(raw))
	if err != nil {
		return nil, fmt.Errorf("HEAD:%s: %w", path, err)
	}
	return b, nil
}
