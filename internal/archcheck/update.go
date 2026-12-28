package archcheck

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// Update rewrites baseline/<id>.txt for every check from the current tree. It runs "go vet" with
// this binary as the vettool and a counts directory for each check, then merges the counts.
//
// A baseline only shrinks. Update compares the new counts with the baselines as committed at HEAD.
// A line that goes up, or a new line, is a raise. Without ALLOW_BASELINE_RAISE=1 in the
// environment, a raise ends the update with ErrBaselineRaise before any file is written.
//
// self is the path of the vettool binary. root is the module root.
func Update(root, self string) error {
	return update(root, self, Checks(), RaiseAllowed(os.Getenv(AllowRaiseEnv)), committedBaseline, os.Stdout, os.Stderr)
}

func update(root, self string, checks []Check, allow bool, committed func(root, id string) (Baseline, error), stdout, stderr io.Writer) error {
	tmp, err := os.MkdirTemp("", "archcheck-counts-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	args := []string{"vet", "-vettool=" + self}
	for _, c := range checks {
		args = append(args, fmt.Sprintf("-%s.counts=%s", c.ID, filepath.Join(tmp, c.ID)))
	}
	args = append(args, "./...")
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go vet: %w", err)
	}
	// Read every count and find every raise first. Nothing is written until the raises are judged.
	merged := make([]Baseline, len(checks))
	var raises []Raise
	for i, c := range checks {
		b, err := MergeCounts(filepath.Join(tmp, c.ID))
		if err != nil {
			return err
		}
		merged[i] = b
		old, err := committed(root, c.ID)
		if err != nil {
			if !allow {
				return fmt.Errorf("cannot read the baselines at HEAD to look for a raise (%w); set %s=1 to skip the look", err, AllowRaiseEnv)
			}
			fmt.Fprintf(stderr, "archcheck update: cannot read the baseline of %s at HEAD: %v\n", c.ID, err)
			continue
		}
		raises = append(raises, Raises(c.ID, old, b)...)
	}
	text, err := DecideRaises(raises, allow)
	fmt.Fprint(stderr, text)
	if err != nil {
		return err
	}
	for i, c := range checks {
		b := merged[i]
		path := filepath.Join(root, "internal", "archcheck", "baseline", c.ID+".txt")
		if err := os.WriteFile(path, []byte(b.Format(c.ID)), 0o644); err != nil {
			return err
		}
		total := 0
		for _, n := range b {
			total += n
		}
		fmt.Fprintf(stdout, "%s: %d files, %d findings\n", path, len(b), total)
	}
	return nil
}

// PrintReport prints every finding of every Report-mode check, over the whole tree. It ignores the
// baseline. It never fails on a finding: a Report-mode check only prints.
//
// "go vet" skips a package whose result it has in its cache, and then the tool prints nothing.
// The tool flags are part of what "go vet" hashes. The "-<id>.stamp" flag gets a new value on each
// run, so each run is a new cache entry and the tool always runs. The cost is one analysis pass
// of the whole tree and no rebuild. self is the path of the vettool binary. root is the module
// root.
func PrintReport(root, self string, out io.Writer) error {
	return printReport(root, self, out, Checks())
}

func printReport(root, self string, out io.Writer, checks []Check) error {
	token := strconv.FormatInt(time.Now().UnixNano(), 36)
	args := []string{"vet", "-vettool=" + self}
	n := 0
	for _, c := range checks {
		if c.Mode == Report {
			args = append(args, "-"+c.ID+".all", "-"+c.ID+".stamp="+token)
			n++
		}
	}
	if n == 0 {
		fmt.Fprintln(out, "archcheck report: no check is in report mode")
		return nil
	}
	args = append(args, "./...")
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			// go vet exits with 1 for 4 causes. The note below names the first 3.
			//  1. A block-mode check finds something above its baseline. A baseline line that is
			//     too high, or that names a file which is gone, counts too.
			//  2. An index is stale: m1 reports it in any mode, and h6index is a block-mode check.
			//  3. A package does not build.
			//  4. An //arch:ok marker is wrong (no id, an unknown id, or no reason). The marker
			//     analyzer always runs.
			// The report is done: the lines above say which.
			fmt.Fprintf(out, "archcheck report: go vet exited with status %d: a block-mode finding, a stale index or a build error (see above)\n", exit.ExitCode())
			return nil
		}
		return fmt.Errorf("go vet: %w", err)
	}
	return nil
}
