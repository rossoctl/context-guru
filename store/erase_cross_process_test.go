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

// Fixes the gap found in this fix's own #1801 review (both reviewers, independently): a single
// erase mark bumped only AFTER the delete misses a read whose entire bracket falls inside the
// delete itself — preMark and postMark would both read the SAME unchanged value, because the
// mark had not moved yet either time. deleteSession now bumps the mark once BEFORE the delete
// too, so a read entirely inside the delete sees that bump's odd value at both ends — not a
// change, but a value LoadSession's EraseChanged treats as "an erase is running" regardless.
func TestLoadSessionDuringTheDeleteItself(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")

	m1, d1 := newDiskStore(t, path, DiskOptions{}, stateOpts()) // "process A"
	defer d1.Close()
	m2, d2 := newDiskStore(t, path, DiskOptions{}, stateOpts()) // "process B"
	defer d2.Close()

	m1.Put(SumPrefix+"s1", []byte("ORIGINAL"))
	d1.Flush()

	ranInside := false
	// Fires right after A's start bump (gen now odd) and before any row is deleted: the rows are
	// still all there, so B's read captures them, and the delete has not reached its own finish
	// bump yet either — B's whole bracket completes while gen sits on that one odd value.
	d1.afterEraseStart = func() {
		d1.afterEraseStart = nil
		m2.LoadSession("s1")
		ranInside = true
	}
	if _, err := m1.EraseSession("s1"); err != nil {
		t.Fatal(err)
	}
	if !ranInside {
		t.Fatal("test setup: afterEraseStart hook did not run")
	}

	if got, ok := m2.Get(SumPrefix + "s1"); ok {
		t.Errorf("process B's read, entirely inside process A's delete, installed the row %q "+
			"anyway", got)
	}
	if v, ok := m2.Get(SumPrefix + "s1"); ok {
		m2.Put(SumPrefix+"s1", v)
	}
	d2.Flush()
	if keys := rowKeys(t, d1); keys[SumPrefix+"s1"] {
		t.Error("process B's flush wrote the row back after a read that overlapped the delete")
	}
}
