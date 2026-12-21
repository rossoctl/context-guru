package testdb

import (
	"os"
	"path/filepath"
	"testing"
)

// TestDSNEscapesURISpecialPathChars pins the fix for issue #1749: a '#', '?' or literal '%23' in
// path must not truncate the DSN (or decode back to '#') at SQLite's own URI parse.
func TestDSNEscapesURISpecialPathChars(t *testing.T) {
	for _, name := range []string{"state#1.db", "state?1.db", "state%231.db"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			db := Open(t, path)
			_ = db
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("database not created at the full path %q: %v", path, err)
			}
			if trunc := filepath.Join(dir, "state"); fileExistsAt(trunc) {
				t.Errorf("a stray database was created at the truncated path %q", trunc)
			}
		})
	}
}

func fileExistsAt(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
