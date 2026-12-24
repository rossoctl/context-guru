package store

import (
	"path/filepath"
	"testing"
	"time"
)

// twoOnOneDB is a config reload in a host: an old Memory (a) and a new one (b), each with its own
// Disk on one shared *sql.DB.
func twoOnOneDB(t *testing.T) (a *Memory, da *Disk, b *Memory, db *Disk) {
	t.Helper()
	h := hostDB(t, filepath.Join(t.TempDir(), "state.db"))
	open := func() (*Memory, *Disk) {
		// No ticker flush: each test chooses when a row reaches the file.
		d, err := OpenDisk(h, DiskOptions{LoadTimeout: testLoadTimeout, FlushEvery: time.Hour})
		if err != nil {
			t.Fatalf("OpenDisk: %v", err)
		}
		t.Cleanup(func() { _ = d.Close() })
		m := NewMemory(stateOpts())
		m.AttachDisk(d)
		return m, d
	}
	a, da = open()
	b, db = open()
	return a, da, b, db
}

func wantGet(t *testing.T, m *Memory, key, want string) {
	t.Helper()
	v, ok := m.Get(key)
	if !ok || string(v) != want {
		t.Fatalf("Get(%q) = %q, %v; want %q", key, v, ok, want)
	}
}

// The reviewer's case (cortex#2109): a write the old Memory still held when the new one loaded
// the session reaches the new one after the old Disk closes.
func TestReloadPendingWriteReachesNewMemory(t *testing.T) {
	a, da, b, _ := twoOnOneDB(t)
	a.Put(SumPrefix+"s1", []byte("SUMMARY"))
	b.LoadSession("s1")
	if _, ok := b.Get(SumPrefix + "s1"); ok {
		t.Fatal("the write was not flushed yet; the first load must not see it")
	}
	if err := da.Close(); err != nil {
		t.Fatal(err)
	}
	b.LoadSession("s1")
	wantGet(t, b, SumPrefix+"s1", "SUMMARY")
}

// A value the new Memory read from disk is replaced by the newer one the old Memory wrote.
func TestReloadReplacesValueReadFromDisk(t *testing.T) {
	a, da, b, _ := twoOnOneDB(t)
	a.Put(BilledPrefix+"s1", []byte("100"))
	da.Flush()
	b.LoadSession("s1")
	wantGet(t, b, BilledPrefix+"s1", "100")
	a.Put(BilledPrefix+"s1", []byte("200"))
	if err := da.Close(); err != nil {
		t.Fatal(err)
	}
	b.LoadSession("s1")
	wantGet(t, b, BilledPrefix+"s1", "200")
}

// A value the new Memory wrote itself is newer than the disk, and stays.
func TestReloadKeepsOwnWrite(t *testing.T) {
	a, da, b, _ := twoOnOneDB(t)
	b.LoadSession("s1")
	b.Put(BilledPrefix+"s1", []byte("300"))
	a.Put(BilledPrefix+"s1", []byte("200"))
	if err := da.Close(); err != nil {
		t.Fatal(err)
	}
	b.LoadSession("s1")
	wantGet(t, b, BilledPrefix+"s1", "300")
}

// A draining request writes after its host closed the Disk. The write reaches the file, and the
// new Memory loads it.
func TestReloadWriteAfterCloseReachesNewMemory(t *testing.T) {
	a, da, b, _ := twoOnOneDB(t)
	b.LoadSession("s1")
	if err := da.Close(); err != nil {
		t.Fatal(err)
	}
	b.LoadSession("s1")
	a.Put(BilledPrefix+"s1", []byte("400"))
	b.LoadSession("s1")
	wantGet(t, b, BilledPrefix+"s1", "400")
}

// The old Disk was the only one and closed. A Disk opened after that has a new sharedDB, and a
// late write from the old Memory still reaches the new Memory.
func TestReloadWriteAfterLastCloseReachesLaterMemory(t *testing.T) {
	h := hostDB(t, filepath.Join(t.TempDir(), "state.db"))
	o := DiskOptions{LoadTimeout: testLoadTimeout, FlushEvery: time.Hour}
	da, err := OpenDisk(h, o)
	if err != nil {
		t.Fatal(err)
	}
	a := NewMemory(stateOpts())
	a.AttachDisk(da)
	if err := da.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDisk(h, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	b := NewMemory(stateOpts())
	b.AttachDisk(db)
	b.LoadSession("s1")
	a.Put(BilledPrefix+"s1", []byte("500"))
	b.LoadSession("s1")
	wantGet(t, b, BilledPrefix+"s1", "500")
}

// The shared state of a database goes when its last Disk closes.
func TestSharedDBReleasedOnLastClose(t *testing.T) {
	h := hostDB(t, filepath.Join(t.TempDir(), "state.db"))
	d1, err := OpenDisk(h, DiskOptions{LoadTimeout: testLoadTimeout})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := OpenDisk(h, DiskOptions{LoadTimeout: testLoadTimeout})
	if err != nil {
		t.Fatal(err)
	}
	if d1.shared != d2.shared {
		t.Fatal("two Disks on one database must share one sharedDB")
	}
	_ = d1.Close()
	_ = d1.Close() // a second Close must not release twice
	sharedMu.Lock()
	_, live := sharedDBs[h]
	sharedMu.Unlock()
	if !live {
		t.Fatal("the database still has an open Disk; its shared state must stay")
	}
	_ = d2.Close()
	sharedMu.Lock()
	_, live = sharedDBs[h]
	sharedMu.Unlock()
	if live {
		t.Fatal("the last Disk closed; the shared state must go")
	}
}
