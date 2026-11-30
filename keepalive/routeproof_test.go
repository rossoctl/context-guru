package keepalive

import (
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/internal/testutil/testdb"
	"github.com/rossoctl/context-guru/store"
)

// #1514: the proof of a 1-hour route survives a restart, expires, and ends when the route fails later.

func newRouteStore() store.Store { return store.NewMemory(store.Options{}) }

func keeperWithRouteStore(t *testing.T, rs store.Store) (*Keeper, *fakeDispatcher, *testClock) {
	t.Helper()
	k, fd, clock := testKeeperWith(t, func(o *Options) { o.RouteStore = rs })
	fd.setResp(func(DispatchRequest) (Usage, int, error) {
		return Usage{CacheRead: 49500, CacheWrite: 50, Output: 1}, http.StatusOK, nil // a free switch
	})
	return k, fd, clock
}

// savedProof is the value of the route's record, "" when none.
func savedProof(rs store.Store) string {
	b, _ := store.PeekValue(rs, store.RouteProofPrefix+oneHourKeyOf())
	return string(b)
}

// putProof writes a proof of the test route dated at.
func putProof(rs store.Store, at time.Time) {
	rs.Put(store.RouteProofPrefix+oneHourKeyOf(), []byte(strconv.FormatInt(at.UnixMilli(), 10)))
}

// provenAfterRestart is a keeper with a saved proof and one free 1-hour ping out, waiting for its return.
func provenAfterRestart(t *testing.T) (*Keeper, store.Store, time.Time) {
	t.Helper()
	rs := newRouteStore()
	k, _, clock := keeperWithRouteStore(t, rs)
	putProof(rs, clock.now().Add(-time.Hour))
	start := clock.now()
	recordWait(k, onWaitPolicy(), sess1, start, "end_turn", nil)
	k.Sweep(start.Add(240 * time.Second))
	waitPings(t, k, 1)
	return k, rs, start
}

func TestAProofIsSavedWhenTheRouteIsProven(t *testing.T) {
	rs := newRouteStore()
	k, _, clock := keeperWithRouteStore(t, rs)
	start := clock.now()
	recordWait(k, onWaitPolicy(), sess1, start, "end_turn", nil)
	k.Sweep(start.Add(240 * time.Second))
	waitPings(t, k, 1)
	if got := savedProof(rs); got != "" {
		t.Fatalf("a probe that is not resolved saved %q", got)
	}
	returnAt(k, sess1, start.Add(20*time.Minute), 49500)
	if st := routeState(k); !st.proven {
		t.Fatalf("state = %+v, want proven", st)
	}
	ms, err := strconv.ParseInt(savedProof(rs), 10, 64)
	if err != nil || ms != clock.now().UnixMilli() {
		t.Errorf("saved proof = %q, want the proof time %d", savedProof(rs), clock.now().UnixMilli())
	}
}

func TestASavedProofStartsTheRouteAsProven(t *testing.T) {
	rs := newRouteStore()
	k, _, clock := keeperWithRouteStore(t, rs)
	putProof(rs, clock.now().Add(-24*time.Hour))
	if !k.ReadSetsTTL(bschemas.Anthropic, "", "/v1/messages", "aws/claude-sonnet-5", false) {
		t.Error("a route with a saved proof is not priced as proven")
	}
	if ok, probe := k.oneHourClaim(oneHourKeyOf(), true); !ok || probe {
		t.Errorf("claim = %v, probe %v: a proven route sends the 1-hour ping with no probe", ok, probe)
	}
	if st := routeState(k); !st.proven {
		t.Errorf("state = %+v, want proven", st)
	}
}

func TestASavedProofExpires(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
		want bool
	}{
		{"inside the life", oneHourProofLife - time.Hour, true},
		{"past the life", oneHourProofLife + time.Hour, false},
		{"dated in the future", -time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs := newRouteStore()
			k, _, clock := keeperWithRouteStore(t, rs)
			putProof(rs, clock.now().Add(-tc.age))
			ok, probe := k.oneHourClaim(oneHourKeyOf(), true)
			if st := routeState(k); st.proven != tc.want || probe == tc.want || !ok {
				t.Errorf("state = %+v, probe = %v, want proven %v", st, probe, tc.want)
			}
		})
	}
}

func TestAnEndedOrBrokenRecordIsNoProof(t *testing.T) {
	for _, v := range []string{routeProofEnded, "", "x", "-5"} {
		rs := newRouteStore()
		k, _, _ := keeperWithRouteStore(t, rs)
		rs.Put(store.RouteProofPrefix+oneHourKeyOf(), []byte(v))
		if _, probe := k.oneHourClaim(oneHourKeyOf(), true); !probe {
			t.Errorf("value %q read as a proof", v)
		}
	}
}

func TestTheColdReturnAfterAProbeEndsTheSavedProof(t *testing.T) {
	rs := newRouteStore()
	k, _, clock := keeperWithRouteStore(t, rs)
	start := clock.now()
	recordWait(k, onWaitPolicy(), sess1, start, "end_turn", nil)
	k.Sweep(start.Add(240 * time.Second))
	waitPings(t, k, 1)
	putProof(rs, start) // a proof that stands from before; the probe path must end it too
	returnAt(k, sess1, start.Add(20*time.Minute), 0)
	if st := routeState(k); !st.off {
		t.Fatalf("state = %+v, want off", st)
	}
	if got := savedProof(rs); got != routeProofEnded {
		t.Errorf("saved proof = %q, want the ended marker", got)
	}
}

// The new check: a proven route is judged on the return after a free 1-hour ping.
func TestAColdReturnOnAProvenRouteSwitchesItOffAndEndsTheProof(t *testing.T) {
	k, rs, start := provenAfterRestart(t)
	returnWith(k, sess1, start.Add(20*time.Minute), kaBody, 0, 50000, false)
	if st := routeState(k); !st.off || st.proven {
		t.Fatalf("state = %+v, want off", st)
	}
	if got := savedProof(rs); got != routeProofEnded {
		t.Errorf("saved proof = %q, want the ended marker", got)
	}
}

func TestAWarmReturnOnAProvenRouteKeepsTheProof(t *testing.T) {
	k, rs, start := provenAfterRestart(t)
	before := savedProof(rs)
	returnWith(k, sess1, start.Add(20*time.Minute), kaBody, 49500, 50, false)
	if st := routeState(k); st.off || !st.proven {
		t.Fatalf("state = %+v, want proven", st)
	}
	if got := savedProof(rs); got != before {
		t.Errorf("saved proof changed from %q to %q", before, got)
	}
}

// Controls for the check above: each cold return proves nothing about the grant.
func TestAColdReturnThatProvesNothingKeepsAProvenRoute(t *testing.T) {
	other := strings.Replace(kaBody, "aws/claude-sonnet-5", "aws/claude-opus-5", 1)
	for _, tc := range []struct {
		name      string
		after     time.Duration
		body      string
		rewritten bool
	}{
		{"client rewrote the prefix", 20 * time.Minute, kaBody, true},
		{"another model", 20 * time.Minute, other, false},
		{"inside 5 minutes of the ping", 4 * time.Minute, kaBody, false},
		{"after an hour", 2 * time.Hour, kaBody, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, rs, start := provenAfterRestart(t)
			before := savedProof(rs)
			returnWith(k, sess1, start.Add(tc.after), tc.body, 0, 50000, tc.rewritten)
			if st := routeState(k); st.off || !st.proven {
				t.Fatalf("state = %+v: a return that proves nothing changed the route", st)
			}
			if got := savedProof(rs); got != before {
				t.Errorf("saved proof changed from %q to %q", before, got)
			}
		})
	}
}

func TestACostlySwitchEndsTheSavedProof(t *testing.T) {
	rs := newRouteStore()
	k, fd, clock := keeperWithRouteStore(t, rs)
	putProof(rs, clock.now().Add(-time.Hour))
	fd.setResp(func(DispatchRequest) (Usage, int, error) {
		return Usage{CacheRead: 0, CacheWrite: 49776, CacheWrite1h: 49776, Output: 1}, http.StatusOK, nil
	})
	start := clock.now()
	recordWait(k, onWaitPolicy(), sess1, start, "end_turn", nil)
	k.Sweep(start.Add(240 * time.Second))
	waitPings(t, k, 1)
	if st := routeState(k); !st.costly || st.proven {
		t.Fatalf("state = %+v, want costly", st)
	}
	if got := savedProof(rs); got != routeProofEnded {
		t.Errorf("saved proof = %q, want the ended marker", got)
	}
}

func TestTheOneHourFirstDowngradeEndsTheSavedProof(t *testing.T) {
	rs := newRouteStore()
	k, _, clock := keeperWithRouteStore(t, rs)
	putProof(rs, clock.now().Add(-time.Hour))
	k.oneHourClaim(oneHourKeyOf(), true) // loads the proof
	key := Key{Tenant: "t1", Session: "sess-2"}
	if !firstFor(k, key, true, modeC) {
		t.Fatal("not in the mode")
	}
	recordFirst(k, key, clock.advance(time.Minute), Usage{CacheRead: 40000, CacheWrite: 9000, CacheWrite1h: 0, StopReason: "end_turn"})
	if st := routeState(k); !st.off {
		t.Fatalf("state = %+v, want off", st)
	}
	if got := savedProof(rs); got != routeProofEnded {
		t.Errorf("saved proof = %q, want the ended marker", got)
	}
}

// A store that fails leaves the in-memory behaviour.
type failingStore struct{ store.Store }

func (failingStore) Put(string, []byte)              { panic("put failed") }
func (failingStore) Get(string) ([]byte, bool)       { panic("get failed") }
func (failingStore) PeekValue(string) ([]byte, bool) { panic("peek failed") }

func TestAFailingRouteStoreLeavesTheInMemoryBehaviour(t *testing.T) {
	k, _, clock := keeperWithRouteStore(t, failingStore{newRouteStore()})
	start := clock.now()
	recordWait(k, onWaitPolicy(), sess1, start, "end_turn", nil)
	k.Sweep(start.Add(240 * time.Second))
	waitPings(t, k, 1)
	returnAt(k, sess1, start.Add(20*time.Minute), 49500)
	if st := routeState(k); !st.proven {
		t.Fatalf("state = %+v, want proven in memory", st)
	}
	k.oneHourSwitchOff(oneHourKeyOf(), bschemas.Anthropic, "/v1/messages", "", "aws/claude-sonnet-5", "test")
	if st := routeState(k); !st.off {
		t.Fatalf("state = %+v, want off in memory", st)
	}
}

func TestNoRouteStoreKeepsTheMemoryOnlyBehaviour(t *testing.T) {
	k, _, _ := testKeeper(t)
	if ok, probe := k.oneHourClaim(oneHourKeyOf(), true); !ok || !probe {
		t.Errorf("claim = %v, %v, want a probe", ok, probe)
	}
}

// diskStore is a process store with the disk copy on, over the file at path.
func diskStore(t *testing.T, path string) (*store.Memory, *store.Disk) {
	t.Helper()
	d, err := store.OpenDisk(testdb.Open(t, path), store.DiskOptions{LoadTimeout: time.Minute})
	if err != nil {
		t.Fatalf("OpenDisk: %v", err)
	}
	m := store.NewMemory(store.Options{StateTTLSeconds: int(store.DefaultStateTTL / time.Second)})
	m.AttachDisk(d)
	return m, d
}

// The restart: a proof saved through one process store is read back from the disk copy by a new one.
func TestASavedProofSurvivesARestartThroughTheDiskCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	m1, d1 := diskStore(t, path)
	k1, _, clock := keeperWithRouteStore(t, m1)
	start := clock.now()
	recordWait(k1, onWaitPolicy(), sess1, start, "end_turn", nil)
	k1.Sweep(start.Add(240 * time.Second))
	waitPings(t, k1, 1)
	returnAt(k1, sess1, start.Add(20*time.Minute), 49500)
	if st := routeState(k1); !st.proven {
		t.Fatalf("state = %+v, want proven", st)
	}
	d1.Close() // flushes

	m2, d2 := diskStore(t, path)
	defer d2.Close()
	k2, _, _ := keeperWithRouteStore(t, m2)
	if !k2.ReadSetsTTL(bschemas.Anthropic, "", "/v1/messages", "aws/claude-sonnet-5", false) {
		t.Error("after a restart the saved proof was not read from the disk copy")
	}
	if st := routeState(k2); !st.proven {
		t.Errorf("state = %+v, want proven", st)
	}
}

func TestAnEndedProofReadFromTheDiskCopyStartsUnknown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	m1, d1 := diskStore(t, path)
	k1, _, clock := keeperWithRouteStore(t, m1)
	putProof(m1, clock.now().Add(-time.Hour))
	k1.oneHourSwitchOff(oneHourKeyOf(), bschemas.Anthropic, "/v1/messages", "", "aws/claude-sonnet-5", "test")
	d1.Close()

	m2, d2 := diskStore(t, path)
	defer d2.Close()
	k2, _, _ := keeperWithRouteStore(t, m2)
	if k2.ReadSetsTTL(bschemas.Anthropic, "", "/v1/messages", "aws/claude-sonnet-5", false) {
		t.Error("an ended proof read as proven")
	}
	if _, probe := k2.oneHourClaim(oneHourKeyOf(), true); !probe {
		t.Error("an ended proof did not leave the route unknown")
	}
}

// getCounter counts the reads of the store.
type getCounter struct {
	store.Store
	gets atomic.Int64
}

func (c *getCounter) Get(key string) ([]byte, bool) {
	c.gets.Add(1)
	return c.Store.Get(key)
}

// Traffic that only asks about routes must not fill the route map, or a reset loses the off and costly states.
func TestManyRoutesInTrafficKeepTheOffAndCostlyStates(t *testing.T) {
	rc := &getCounter{Store: newRouteStore()}
	k, _, _ := keeperWithRouteStore(t, rc)
	k.oneHourSwitchOff(oneHourKeyOf(), bschemas.Anthropic, "/v1/messages", "", "aws/claude-sonnet-5", "test")
	costly := oneHourRoute(bschemas.Anthropic, "", "/v1/messages", "model-costly")
	k.mu.Lock()
	k.oneHourRoutes[costly] = &oneHourRouteState{costly: true}
	k.mu.Unlock()
	for i := 0; i < 3*oneHourRoutesMax; i++ {
		m := "model-" + strconv.Itoa(i)
		k.ReadSetsTTL(bschemas.Anthropic, "", "/v1/messages", m, false)
		k.ReadSetsTTL(bschemas.Anthropic, "", "/v1/messages", m, false) // the second call reads no store
	}
	k.mu.Lock()
	n := len(k.oneHourRoutes)
	k.mu.Unlock()
	if n != 2 {
		t.Errorf("%d states after traffic over many routes, want only the off and the costly one", n)
	}
	if st := routeState(k); !st.off {
		t.Errorf("the off route lost its state: %+v", st)
	}
	if !k.oneHourBlocked(bschemas.Anthropic, "", "/v1/messages", "model-costly") {
		t.Error("the costly route lost its state")
	}
	if got := rc.gets.Load(); got > int64(3*oneHourRoutesMax)+2 {
		t.Errorf("%d store reads for %d routes: a route is read more than once", got, 3*oneHourRoutesMax)
	}
}

// #1550 and #1514 together: on a proven route a background or teammate wait keeps the 1-hour ping. The
// return after that ping is judged like any other: a cold return 16 minutes later switches the route off and
// ends the saved proof. The wait cause does not matter for this check.
func TestAColdReturnAfterABackgroundOrTeammateWaitOnAProvenRouteSwitchesItOff(t *testing.T) {
	for _, wc := range waitCases {
		t.Run(wc.name, func(t *testing.T) {
			rs := newRouteStore()
			k, fd, clock := testKeeperWith(t, func(o *Options) {
				o.RouteStore = rs
				o.OpenTasks = func(string, string, string) (int, int) { return wc.bg, wc.tm }
			})
			fd.setResp(func(DispatchRequest) (Usage, int, error) {
				return Usage{CacheRead: 49500, CacheWrite: 50, Output: 1}, http.StatusOK, nil
			})
			putProof(rs, clock.now().Add(-time.Hour))
			start := clock.now()
			recordWait(k, onWaitPolicy(), sess1, start, "end_turn", nil)
			k.Sweep(start.Add(240 * time.Second))
			waitPings(t, k, 1)
			if !apply.AllBreakpointsAskExtendedTTL(fd.sent[0].Body) {
				t.Fatalf("a %s wait on a proven route did not get the 1-hour ping", wc.name)
			}
			returnWith(k, sess1, start.Add(16*time.Minute), kaBody, 0, 50000, false)
			if st := routeState(k); !st.off || st.proven {
				t.Fatalf("state = %+v, want off", st)
			}
			if got := savedProof(rs); got != routeProofEnded {
				t.Errorf("saved proof = %q, want the ended marker", got)
			}
		})
	}
}
