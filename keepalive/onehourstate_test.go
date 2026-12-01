package keepalive

import (
	"net/http"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

// The 1-hour state of a main thread survives a restart (#1596): a second keeper on the same store plays the
// restarted proxy.

func storedRequest(k *Keeper, st store.Store, key Key, at time.Time, read, write int64) {
	k.Record(Record{Key: key, StartedAt: at, Body: []byte(kaBody), Provider: bschemas.Anthropic,
		Route: "/v1/messages", Status: http.StatusOK, UsageOK: true, Policy: onWaitPolicy(),
		Usage: Usage{CacheRead: read, CacheWrite: write, StopReason: "end_turn"}, Header: kaHeader(),
		Hold: fakeOf(k).hold(key), Store: st})
}

func firstWith(k *Keeper, st store.Store, key Key, mode OneHourMode) bool {
	return k.OneHourFirstStore(st, key.Tenant, key.Session, key.Thread, bschemas.Anthropic, "", "/v1/messages",
		"aws/claude-sonnet-5", true, mode)
}

// A restarted keeper sees the thread as in the mode, with no request first.
func TestRestartKeepsAThreadInTheMode(t *testing.T) {
	st := store.NewMemory(store.Options{})
	k1, _, clock := testKeeper(t)
	key := Key{Tenant: "t1", Session: "big"}
	storedRequest(k1, st, key, clock.now(), 49000, 776)
	clock.advance(10 * time.Minute)
	if !firstWith(k1, st, key, modeD) {
		t.Fatal("a cold return of a big prefix did not enter the mode")
	}
	clock.advance(time.Minute)
	k2, _, clock2 := testKeeper(t)
	clock2.at = clock.now()
	if !firstWith(k2, st, key, modeD) {
		t.Fatal("after a restart the thread was not in the mode")
	}
}

// A restarted keeper reads the last touch, so a cold return enters the mode with no second rebuild.
func TestRestartKeepsTheLastTouchForTheEntryRule(t *testing.T) {
	st := store.NewMemory(store.Options{})
	k1, _, clock := testKeeper(t)
	key := Key{Tenant: "t1", Session: "big"}
	storedRequest(k1, st, key, clock.now(), 49000, 776)
	k2, _, clock2 := testKeeper(t)
	clock2.at = clock.now().Add(13 * time.Minute) // restart, then a return after 13 minutes
	if !firstWith(k2, st, key, modeD) {
		t.Fatal("a known last touch did not feed the entry rule after a restart")
	}
	// A warm return does not enter.
	warm := Key{Tenant: "t1", Session: "warm"}
	storedRequest(k1, st, warm, clock.now(), 49000, 776)
	k3, _, clock3 := testKeeper(t)
	clock3.at = clock.now().Add(2 * time.Minute)
	if firstWith(k3, st, warm, modeD) {
		t.Error("a warm return entered the mode")
	}
	// A small prefix does not enter either.
	small := Key{Tenant: "t1", Session: "small"}
	storedRequest(k1, st, small, clock.now(), 4000, 776)
	if firstWith(k2, st, small, modeD) {
		t.Error("a small prefix entered the mode")
	}
}

// With storage off nothing is stored, and today's behavior stays: a restart forgets the thread.
func TestStorageOffKeepsOnlyMemory(t *testing.T) {
	st := store.Nop{}
	k1, _, clock := testKeeper(t)
	key := Key{Tenant: "t1", Session: "big"}
	storedRequest(k1, st, key, clock.now(), 49000, 776)
	clock.advance(10 * time.Minute)
	if !firstWith(k1, st, key, modeD) {
		t.Fatal("in memory the cold return must still enter the mode")
	}
	k2, _, clock2 := testKeeper(t)
	clock2.at = clock.now()
	if firstWith(k2, st, key, modeD) {
		t.Error("a restart kept the state with storage off")
	}
}

// Only a main thread is stored.
func TestOnlyMainThreadsAreStored(t *testing.T) {
	st := store.NewMemory(store.Options{})
	k, _, clock := testKeeper(t)
	sub := Key{Tenant: "t1", Session: "s", Thread: "a:x"}
	storedRequest(k, st, sub, clock.now(), 49000, 776)
	if _, ok := st.Get(store.OneHourStatePrefix + thread.Key("s", "a:x")); ok {
		t.Error("a subagent thread was stored")
	}
	if _, ok := st.Get(store.OneHourStatePrefix + "s"); ok {
		t.Error("a subagent wrote the main thread's record")
	}
}

// An old record is dropped at read time.
func TestAnOldRecordExpires(t *testing.T) {
	st := store.NewMemory(store.Options{})
	k1, _, clock := testKeeper(t)
	key := Key{Tenant: "t1", Session: "big"}
	storedRequest(k1, st, key, clock.now(), 49000, 776)
	k2, _, clock2 := testKeeper(t)
	clock2.at = clock.now().Add(OneHourStateExpiry + time.Minute)
	if firstWith(k2, st, key, modeD) {
		t.Error("a record past the expiry was used")
	}
	k3, _, clock3 := testKeeper(t)
	clock3.at = clock.now().Add(OneHourStateExpiry - time.Minute)
	if !firstWith(k3, st, key, modeD) {
		t.Error("a record inside the expiry was dropped")
	}
}

// A record that cannot be read falls back to memory, and a store that panics does not fail the request.
func TestAStoreErrorFallsBackToMemory(t *testing.T) {
	st := store.NewMemory(store.Options{})
	key := Key{Tenant: "t1", Session: "big"}
	for _, bad := range []string{"", "x", "1:2:3", "2:1:1:1", "1:a:1:1", "1:-5:1:1"} {
		st.Put(store.OneHourStatePrefix+"big", []byte(bad))
		k, _, clock := testKeeper(t)
		if firstWith(k, st, key, modeD) || firstWith(k, st, key, modeC) != true {
			t.Errorf("bad record %q: got a wrong answer", bad)
		}
		_ = clock
	}
	k, _, clock := testKeeper(t)
	pst := panicStore{}
	storedRequest(k, pst, key, clock.now(), 49000, 776) // must not panic
	clock.advance(10 * time.Minute)
	if !firstWith(k, pst, key, modeD) {
		t.Error("with a failing store the in-memory rule did not run")
	}
}

type panicStore struct{ store.Nop }

func (panicStore) Put(string, []byte)        { panic("put") }
func (panicStore) Get(string) ([]byte, bool) { panic("get") }

// 1-hour-always enters at the first request, with or without a stored record.
func TestAlwaysIsNotBrokenByStoredState(t *testing.T) {
	st := store.NewMemory(store.Options{})
	key := Key{Tenant: "t1", Session: "always"}
	k1, _, _ := testKeeper(t)
	if !firstWith(k1, st, key, modeC) {
		t.Fatal("always did not enter at the first request")
	}
	k2, _, _ := testKeeper(t)
	if !firstWith(k2, st, key, modeC) {
		t.Error("always did not enter after a restart")
	}
}

// With no 1-hour mode on, no record is written, and nothing reads one.
func TestNoRecordWhenNoModeIsOn(t *testing.T) {
	st := store.NewMemory(store.Options{})
	k, _, clock := testKeeper(t)
	key := Key{Tenant: "t1", Session: "plain"}
	k.Record(Record{Key: key, StartedAt: clock.now(), Body: []byte(kaBody), Provider: bschemas.Anthropic,
		Route: "/v1/messages", Status: http.StatusOK, UsageOK: true, Policy: kaPolicy(),
		Usage: Usage{CacheRead: 49000, CacheWrite: 776, StopReason: "end_turn"}, Header: kaHeader(),
		Hold: fakeOf(k).hold(key), Store: st})
	if _, ok := st.Get(store.OneHourStatePrefix + "plain"); ok {
		t.Error("a record was written with no 1-hour mode on")
	}
	storedRequest(k, st, Key{Tenant: "t1", Session: "on"}, clock.now(), 49000, 776) // onWaitPolicy
	if _, ok := st.Get(store.OneHourStatePrefix + "on"); !ok {
		t.Error("no record was written with 1-hour-on-wait on")
	}
}
