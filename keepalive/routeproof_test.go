package keepalive

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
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
	if ok, probe := k.oneHourClaim(oneHourKeyOf()); !ok || probe {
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
			ok, probe := k.oneHourClaim(oneHourKeyOf())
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
		if _, probe := k.oneHourClaim(oneHourKeyOf()); !probe {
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
	k.oneHourClaim(oneHourKeyOf()) // loads the proof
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
	k, _, clock := testKeeper(t)
	if ok, probe := k.oneHourClaim(oneHourKeyOf()); !ok || !probe {
		t.Errorf("claim = %v, %v, want a probe", ok, probe)
	}
	_ = clock
}
