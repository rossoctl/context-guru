package keepalive

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/components"
)

// refusalSink records pings and refusals apart, as the events stream does (components.KeepAliveRefusalEmitter).
type refusalSink struct {
	reportSink
	mu      sync.Mutex
	refused []components.KeepAliveReport
}

func (s *refusalSink) KeepAliveRefused(r components.KeepAliveReport) {
	s.mu.Lock()
	s.refused = append(s.refused, r)
	s.mu.Unlock()
}

func (s *refusalSink) refusals() []components.KeepAliveReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]components.KeepAliveReport(nil), s.refused...)
}

// A due ping on a tripped route is refused: the sink that asks for refusals gets one report with the reason
// route_breaker and the ping's index; no ping report goes out for it (#1844 Phase 2b).
func TestSweepReportsARefusedPingOnATrippedRoute(t *testing.T) {
	start := time.Now()
	now := start
	fd := newFake(func(DispatchRequest) (Usage, int, error) { return Usage{}, http.StatusOK, nil }) // all-zero: failure
	k := New(Options{Dispatcher: fd, Now: func() time.Time { return now }, Go: func(f func()) { f() }})
	target := Key{Tenant: "t", Session: "target"}
	sink := &refusalSink{}
	r := trackedRecord(fd, target, now)
	r.Policy.Idle = 40 * time.Minute
	r.Emitter = sink
	k.Record(r)
	k.Record(r) // a thread is held from its second turn
	if _, ok := k.Entry(target); !ok {
		t.Fatal("target must be tracked before the route trips")
	}
	failRoute(t, k, fd, "t", 3, &now)
	now = start.Add(40*time.Minute + time.Second)
	k.Sweep(now)
	got := sink.refusals()
	if len(got) != 1 {
		t.Fatalf("refusals = %+v, want one", got)
	}
	if got[0].RefuseReason != RefuseRouteBreaker || got[0].Session != "target" || got[0].Pings != 1 || got[0].Tenant != "t" {
		t.Errorf("refusal = %+v", got[0])
	}
	for _, p := range sink.all() {
		if p.Session == "target" {
			t.Errorf("a refused ping went out as a ping report: %+v", p)
		}
	}
}

// A sink with no refusal capability gets nothing for a refused ping.
func TestARefusalNeedsTheCapability(t *testing.T) {
	sink := &reportSink{}
	reportRefused(sink, components.KeepAliveReport{RefuseReason: RefuseOther})
	if len(sink.all()) != 0 {
		t.Error("a refusal reached KeepAlivePing")
	}
}
