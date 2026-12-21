package store

import (
	"path/filepath"
	"testing"
)

// Fixes context-guru#1572 finding 1: eraseGen is a field on one *Memory, not something every
// process sharing one context-guru-state.db can see.
//
// m1 and m2 stand in for two separate proxy processes, each with its own *Memory and its own
// *Disk/*sql.DB handle on the SAME database file. m1 erases a session while m2's LoadSession for
// that session is already reading the disk rows. m2's own eraseGen never changes — only m1's
// does — but LoadSession now also brackets its read with Disk.eraseMark, the one signal every
// process sharing the file can see, so m2 notices m1's erase even though its own eraseGen missed
// it, and discards the stale row instead of installing it.
func TestEraseSessionNotSeenAcrossProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")

	m1, d1 := newDiskStore(t, path, DiskOptions{}, stateOpts()) // "process A"
	defer d1.Close()
	m2, d2 := newDiskStore(t, path, DiskOptions{}, stateOpts()) // "process B"
	defer d2.Close()

	m1.Put(SumPrefix+"s1", []byte("ORIGINAL"))
	d1.Flush()

	erased := false
	m2.afterLoadRead = func() {
		m2.afterLoadRead = nil
		// Process A erases the session while process B's read (started above, already past the
		// snapshot of B's own eraseGen) is still in flight.
		if _, err := m1.EraseSession("s1"); err != nil {
			t.Error(err)
		}
		erased = true
	}
	m2.LoadSession("s1")
	if !erased {
		t.Fatal("test setup: afterLoadRead hook did not run")
	}

	if got, ok := m2.Get(SumPrefix + "s1"); ok {
		t.Errorf("process B's own eraseGen missed process A's erase and installed the stale "+
			"row %q into memory", got)
	}

	// B's next write for the session depends on the stale value still sitting in B's memory: with
	// the bug, that value is there and this write re-saves it; with a fix, the Get above already
	// found nothing, so there is nothing to re-save and this Put never runs. Only the leaked
	// state can drive the row back to the shared disk.
	if v, ok := m2.Get(SumPrefix + "s1"); ok {
		m2.Put(SumPrefix+"s1", v)
	}
	d2.Flush()
	if keys := rowKeys(t, d1); keys[SumPrefix+"s1"] {
		t.Error("process B's flush wrote the erased row back to the shared disk file")
	}
}
