package tooldefer

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestOpenFileEscapesURISpecialPathChars pins the fix for the SQLite "file:" URI path bug: a '#' or
// '?' in the path must not truncate it. Without store.SQLiteURI escaping, SQLite reads the '#' as
// a URI fragment and the '?' as the query start, so it opens a different file at the truncated
// path with the umask's mode, outside the 0700 directory. The real-path file is then never created.
func TestOpenFileEscapesURISpecialPathChars(t *testing.T) {
	for _, name := range []string{"state#1.db", "state?1.db"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			f, err := OpenFile(path, time.Hour)
			if err != nil {
				t.Fatalf("OpenFile(%q): %v", path, err)
			}
			defer f.Close()
			// The database must live at exactly path. Without the fix SQLite truncates at the
			// special character, so this exact file never exists.
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("database not created at the full path %q: %v", path, err)
			}
			// And nothing is created at the truncated path (the bug's stray file).
			if trunc := filepath.Join(dir, "state"); fileExists(trunc) {
				t.Errorf("a stray database was created at the truncated path %q", trunc)
			}
		})
	}
}

// TestOpenForPurgeEscapesURISpecialPathChars pins the same fix for the purge-only open path. The
// file is created directly at the exact path (not through OpenFile), so this test isolates the
// OpenForPurge open: mode=rw never creates, so without the escape it truncates at the special
// character to a path that does not exist and fails to open.
func TestOpenForPurgeEscapesURISpecialPathChars(t *testing.T) {
	for _, name := range []string{"state#1.db", "state?1.db"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			// Create an empty file (a valid empty SQLite database) at exactly path.
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatalf("WriteFile(%q): %v", path, err)
			}
			db, err := OpenForPurge(path)
			if err != nil {
				t.Fatalf("OpenForPurge(%q): %v", path, err)
			}
			if _, err := db.Exec(`CREATE TABLE purge_probe (x)`); err != nil {
				t.Fatalf("write through OpenForPurge: %v", err)
			}
			if err := db.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			// The write must have landed in the file at exactly path. Without the escape, SQLite
			// truncates at the special character and writes to a different file, so this one stays
			// empty.
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatalf("Stat(%q): %v", path, err)
			}
			if fi.Size() == 0 {
				t.Fatalf("OpenForPurge wrote to a truncated path, not %q (file still 0 bytes)", path)
			}
		})
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
