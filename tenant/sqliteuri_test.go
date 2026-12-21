package tenant

import (
	"os"
	"path/filepath"
	"testing"
)

// TestOpenEscapesURISpecialPathChars pins the fix for issue #1749: a '#', '?' or literal '%23' in
// the control database path must not truncate it (or decode). SQLite parses the "file:" URI
// itself, so without escaping it reads '#' as a fragment start, '?' as the query start, and
// decodes '%23' back to '#' before doing the same, opening a different file at the truncated path
// instead of the one the caller asked for.
func TestOpenEscapesURISpecialPathChars(t *testing.T) {
	for _, name := range []string{"tenant#1.db", "tenant?1.db", "tenant%231.db"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			r, err := Open(path, Options{})
			if err != nil {
				t.Fatalf("Open(%q): %v", path, err)
			}
			defer r.Close()
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("database not created at the full path %q: %v", path, err)
			}
			if trunc := filepath.Join(dir, "tenant"); fileExistsAt(trunc) {
				t.Errorf("a stray database was created at the truncated path %q", trunc)
			}
		})
	}
}

func fileExistsAt(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
