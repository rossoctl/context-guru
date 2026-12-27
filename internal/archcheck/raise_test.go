package archcheck

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRaises(t *testing.T) {
	tests := []struct {
		name     string
		old, cur Baseline
		want     []Raise
	}{
		{"raise", Baseline{"a.go": 1}, Baseline{"a.go": 2}, []Raise{{"h7", "a.go", 1, 2}}},
		{"new line", Baseline{}, Baseline{"a.go": 3}, []Raise{{"h7", "a.go", 0, 3}}},
		{"new line, nil old", nil, Baseline{"a.go": 1}, []Raise{{"h7", "a.go", 0, 1}}},
		{"lower", Baseline{"a.go": 3}, Baseline{"a.go": 1}, nil},
		{"removed line", Baseline{"a.go": 3, "b.go": 1}, Baseline{"b.go": 1}, nil},
		{"equal", Baseline{"a.go": 2}, Baseline{"a.go": 2}, nil},
		{"both empty", Baseline{}, Baseline{}, nil},
		{
			"a raise next to a lower, sorted by file",
			Baseline{"z.go": 1, "b.go": 5, "a.go": 1},
			Baseline{"z.go": 2, "b.go": 4, "a.go": 1, "c.go": 1},
			[]Raise{{"h7", "c.go", 0, 1}, {"h7", "z.go", 1, 2}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Raises("h7", tc.old, tc.cur); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Raises = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRaiseString(t *testing.T) {
	r := Raise{ID: "h7", File: "proxy/proxy.go", Old: 1, New: 2}
	if got, want := r.String(), "h7 proxy/proxy.go 1 -> 2"; got != want {
		t.Fatalf("String = %q, want %q", got, want)
	}
}

func TestDecideRaises(t *testing.T) {
	raise := []Raise{{"h7", "proxy/proxy.go", 1, 2}, {"h1", "dash/x.go", 0, 2}}
	tests := []struct {
		name    string
		raises  []Raise
		allow   bool
		wantErr bool
		want    []string // substrings of the text
	}{
		{"no raise", nil, false, false, nil},
		{"no raise, allowed", nil, true, false, nil},
		{"raise, not allowed", raise, false, true, []string{
			"refused", "h7 proxy/proxy.go 1 -> 2", "h1 dash/x.go 0 -> 2",
			"ALLOW_BASELINE_RAISE=1 make archcheck-update", "Baseline raise: <id> <file>: <reason>",
		}},
		{"raise, allowed", raise, true, false, []string{
			"h7 proxy/proxy.go 1 -> 2", "h1 dash/x.go 0 -> 2", "Baseline raise: <id> <file>: <reason>",
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			text, err := DecideRaises(tc.raises, tc.allow)
			if tc.wantErr != errors.Is(err, ErrBaselineRaise) {
				t.Fatalf("err = %v, want an ErrBaselineRaise: %v", err, tc.wantErr)
			}
			if tc.want == nil && text != "" {
				t.Fatalf("text = %q, want none", text)
			}
			for _, w := range tc.want {
				if !strings.Contains(text, w) {
					t.Errorf("text lacks %q:\n%s", w, text)
				}
			}
			if !tc.wantErr && strings.Contains(text, "refused") {
				t.Errorf("an allowed update says refused:\n%s", text)
			}
		})
	}
}

func TestRaiseAllowedNeedsExactlyOne(t *testing.T) {
	for v, want := range map[string]bool{"1": true, "": false, "0": false, "true": false, "yes": false} {
		if got := RaiseAllowed(v); got != want {
			t.Errorf("RaiseAllowed(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestCommittedBaselineReadsHEAD(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	dir := filepath.Join(root, "internal", "archcheck", "baseline")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(id, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, id+".txt"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	write("h7", Baseline{"proxy/proxy.go": 1}.Format("h7"))
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	// A change in the working tree that HEAD does not have must not show.
	write("h7", Baseline{"proxy/proxy.go": 2}.Format("h7"))
	write("h9", Baseline{"x.go": 1}.Format("h9"))

	got, err := committedBaseline(root, "h7")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, Baseline{"proxy/proxy.go": 1}) {
		t.Fatalf("h7 at HEAD = %v", got)
	}
	got, err = committedBaseline(root, "h9")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("a file HEAD lacks must be empty, got %v", got)
	}
}

func TestCommittedBaselineFailsOutsideGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(t.TempDir()))
	if _, err := committedBaseline(t.TempDir(), "h7"); err == nil {
		t.Fatal("want an error outside a git repo")
	}
}
