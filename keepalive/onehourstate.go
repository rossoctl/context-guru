package keepalive

import (
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

// THE 1-HOUR STATE OF A MAIN THREAD SURVIVES A RESTART (#1596).
//
// The keeper holds two maps for fallback D: oneHourFirst (the thread is in the mode) and lastTouch (the entry
// rule's input). A restart cleared them, so every main thread went back to the 5-minute cache and had to go
// cold once more. Now the keeper writes both to the tenant's store, one record per MAIN thread, and reads the
// record back the first time it sees the thread after a start. The store is the same one the other per-thread
// state uses (store.RatioThreadPrefix is the model), so the disk copy, the erase of a session and the purge of a
// tenant already cover it.
//
// The record is metadata: "<in mode 0|1>:<last touch ms>:<lifetime ms>:<prefix tokens>". With storage off the
// store keeps nothing (store.Keeps is false), the keeper writes and reads nothing, and the state stays in memory.
// A record that cannot be read is skipped with a debug line: the keeper falls back to memory.

// OneHourStateExpiry is how long a stored record counts after the thread's last touch: the longest cache
// lifetime (1 hour) plus a margin of 10 minutes for the clock and the disk flush. An older record is dropped
// at read time.
const OneHourStateExpiry = time.Hour + 10*time.Minute

// touchWrite is one record to store, made under the keeper lock and written after it.
type touchWrite struct {
	st     store.Store
	key    Key
	rec    touchRec
	inMode bool
}

func threadStateKey(session string) string {
	return store.OneHourStatePrefix + thread.Key(session, thread.Primary)
}

// put stores the record. It does nothing for a thread that is not a main thread, with no store, or with a
// store that keeps nothing. It never fails the request: a panic of the store is logged and dropped.
func (w touchWrite) put() {
	if w.st == nil || w.key.Thread != "" || w.key.Session == "" || w.rec.at.IsZero() || !store.Keeps(w.st) {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Debug("context-guru: keepalive: the 1-hour state was not stored", "panic", r)
		}
	}()
	mode := "0"
	if w.inMode {
		mode = "1"
	}
	w.st.Put(threadStateKey(w.key.Session), []byte(mode+":"+strconv.FormatInt(w.rec.at.UnixMilli(), 10)+":"+
		strconv.FormatInt(w.rec.ttl.Milliseconds(), 10)+":"+strconv.FormatInt(w.rec.prefix, 10)))
}

// storedThread is what a record held.
type storedThread struct {
	rec    touchRec
	inMode bool
}

// loadThreadState reads a main thread's record. ok is false when there is none, it is older than
// OneHourStateExpiry, or it cannot be read.
func loadThreadState(st store.Store, session string, now time.Time) (out storedThread, ok bool) {
	if st == nil || session == "" || !store.Keeps(st) {
		return out, false
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Debug("context-guru: keepalive: the stored 1-hour state was not read", "panic", r)
			out, ok = storedThread{}, false
		}
	}()
	// PeekValue, not Get: a read must not slide the record's lifetime. apply loads the session from the disk copy
	// before the keeper is asked, so the record is in memory by now.
	b, found := store.PeekValue(st, threadStateKey(session))
	if !found {
		return out, false
	}
	f := strings.Split(string(b), ":")
	if len(f) != 4 || (f[0] != "0" && f[0] != "1") {
		slog.Debug("context-guru: keepalive: a stored 1-hour state is not readable; skipped")
		return out, false
	}
	var n [3]int64
	for i := range n {
		v, err := strconv.ParseInt(f[i+1], 10, 64)
		if err != nil || v < 0 {
			slog.Debug("context-guru: keepalive: a stored 1-hour state is not readable; skipped")
			return out, false
		}
		n[i] = v
	}
	at := time.UnixMilli(n[0])
	if n[0] == 0 || now.Sub(at) > OneHourStateExpiry {
		return out, false
	}
	return storedThread{rec: touchRec{at: at, ttl: time.Duration(n[1]) * time.Millisecond, prefix: n[2]}, inMode: f[0] == "1"}, true
}
