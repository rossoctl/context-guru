package archcheck

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// Update rewrites baseline/<id>.txt for every check from the current tree. It runs "go vet" with
// this binary as the vettool and a counts directory for each check, then merges the counts.
// self is the path of the vettool binary. root is the module root.
func Update(root, self string) error {
	tmp, err := os.MkdirTemp("", "archcheck-counts-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	args := []string{"vet", "-vettool=" + self}
	for _, c := range Checks() {
		args = append(args, fmt.Sprintf("-%s.counts=%s", c.ID, filepath.Join(tmp, c.ID)))
	}
	args = append(args, "./...")
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go vet: %w", err)
	}
	for _, c := range Checks() {
		b, err := MergeCounts(filepath.Join(tmp, c.ID))
		if err != nil {
			return err
		}
		path := filepath.Join(root, "internal", "archcheck", "baseline", c.ID+".txt")
		if err := os.WriteFile(path, []byte(b.Format(c.ID)), 0o644); err != nil {
			return err
		}
		total := 0
		for _, n := range b {
			total += n
		}
		fmt.Printf("%s: %d files, %d findings\n", path, len(b), total)
	}
	return nil
}
