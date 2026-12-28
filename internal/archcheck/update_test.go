package archcheck_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// updateRepo builds the tiny module of reportModule inside a git repo. The h2 baseline is
// committed with a count lower than the real one, so an update has to raise it.
func updateRepo(t *testing.T) (self, root string) {
	t.Helper()
	self, root = reportModule(t, map[string]string{
		"proxy/a.go":                         "package proxy\n\nconst floor = 80000\n\nconst ceiling = 90000\n",
		"internal/archcheck/baseline/h2.txt": archcheck.Baseline{"proxy/a.go": 1}.Format("h2"),
	})
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	return self, root
}

// baselineBytes returns every file of the baseline directory, by name.
func baselineBytes(t *testing.T, root string) map[string]string {
	t.Helper()
	dir := filepath.Join(root, "internal", "archcheck", "baseline")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = string(raw)
	}
	return out
}

func sameFiles(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// TestUpdateRaiseRules runs the real update on a tiny module. The committed h2 baseline lists 1
// finding for proxy/a.go. The file has 2. So every update finds one raise.
func TestUpdateRaiseRules(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	self, root := updateRepo(t)
	before := baselineBytes(t, root)
	// The test binary also registers the "toy" check of archcheck_test.go. The vettool lacks it.
	var checks []archcheck.Check
	for _, c := range archcheck.Checks() {
		if c.ID != "toy" {
			checks = append(checks, c)
		}
	}
	failCommitted := func(string, string) (archcheck.Baseline, error) {
		return nil, errors.New("no HEAD")
	}

	t.Run("refused without permission, nothing is written", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := archcheck.UpdateForTest(root, self, checks, false, archcheck.CommittedBaselineForTest, &stdout, &stderr)
		if !errors.Is(err, archcheck.ErrBaselineRaise) {
			t.Fatalf("err = %v, want ErrBaselineRaise\n%s", err, stderr.String())
		}
		if !strings.Contains(stderr.String(), "h2 proxy/a.go 1 -> 2") {
			t.Errorf("stderr lacks the raised line:\n%s", stderr.String())
		}
		if after := baselineBytes(t, root); !sameFiles(before, after) {
			t.Fatalf("a refused update changed the baseline files:\nbefore %v\nafter  %v", before, after)
		}
		if stdout.Len() != 0 {
			t.Errorf("a refused update printed a result line:\n%s", stdout.String())
		}
	})

	t.Run("committed fails, no permission: fails closed and writes nothing", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := archcheck.UpdateForTest(root, self, checks, false, failCommitted, &stdout, &stderr)
		if err == nil || errors.Is(err, archcheck.ErrBaselineRaise) || !strings.Contains(err.Error(), "no HEAD") {
			t.Fatalf("err = %v, want the HEAD read error", err)
		}
		if after := baselineBytes(t, root); !sameFiles(before, after) {
			t.Fatalf("a failed-closed update changed the baseline files:\nbefore %v\nafter  %v", before, after)
		}
	})

	t.Run("committed fails, permission set: goes on and writes", func(t *testing.T) {
		defer restore(t, root)
		var stdout, stderr bytes.Buffer
		if err := archcheck.UpdateForTest(root, self, checks, true, failCommitted, &stdout, &stderr); err != nil {
			t.Fatalf("err = %v\n%s", err, stderr.String())
		}
		if !strings.Contains(stderr.String(), "no HEAD") {
			t.Errorf("stderr does not name the HEAD read error:\n%s", stderr.String())
		}
		if got := baselineBytes(t, root)["h2.txt"]; got != (archcheck.Baseline{"proxy/a.go": 2}).Format("h2") {
			t.Fatalf("h2.txt = %q, want the new count", got)
		}
	})

	t.Run("raise with permission: written", func(t *testing.T) {
		defer restore(t, root)
		var stdout, stderr bytes.Buffer
		if err := archcheck.UpdateForTest(root, self, checks, true, archcheck.CommittedBaselineForTest, &stdout, &stderr); err != nil {
			t.Fatalf("err = %v\n%s", err, stderr.String())
		}
		if !strings.Contains(stderr.String(), "h2 proxy/a.go 1 -> 2") {
			t.Errorf("stderr lacks the notice of the raise:\n%s", stderr.String())
		}
		after := baselineBytes(t, root)
		if got := after["h2.txt"]; got != (archcheck.Baseline{"proxy/a.go": 2}).Format("h2") {
			t.Fatalf("h2.txt = %q, want the new count", got)
		}
		if len(after) != len(checks) {
			t.Errorf("wrote %d baseline files, want one for each of %d checks", len(after), len(checks))
		}
	})
}

// restore puts the baseline directory back to HEAD, and drops the files that HEAD lacks.
func restore(t *testing.T, root string) {
	t.Helper()
	for _, args := range [][]string{{"checkout", "--", "."}, {"clean", "-fdq", "--", "internal"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}
