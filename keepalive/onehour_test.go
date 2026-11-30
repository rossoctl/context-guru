package keepalive

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/store"
	"github.com/tidwall/gjson"
)

// 1-hour-on-wait is fallback D (2026-11-30): auto until the first cold rebuild of a big prefix, which is
// written at 1 hour, and no pings after it. There is no probe and no 1-hour read ping. C is 1-hour-always.

func onWaitPolicy() Policy {
	return Policy{KeepAlive: true, Idle: 240 * time.Second, MaxPings: 2, MaxUSDPerPing: 0.25,
		MinPrefixTokens: 20000, WaitPlan: true, OneHourOnWait: true,
		Idle1h: 3540 * time.Second, MaxPings1h: 1}
}

func oneHourKeyOf() string {
	return oneHourRoute(bschemas.Anthropic, "", "/v1/messages", "aws/claude-sonnet-5")
}

func routeState(k *Keeper) oneHourRouteState {
	k.mu.Lock()
	defer k.mu.Unlock()
	if st := k.oneHourRoutes[oneHourKeyOf()]; st != nil {
		return *st
	}
	return oneHourRouteState{}
}

// recordWait records two turns on key: one that called a tool (so the thread is pinged at all, #858),
// then one that ends with stop and names. The second turn sets the wait the ping serves.
func recordWait(k *Keeper, pol Policy, key Key, at time.Time, stop string, names []string) {
	u := Usage{CacheRead: 48576, CacheWrite: 1200, StopReason: "tool_use"}
	k.Record(Record{Key: key, StartedAt: at.Add(-time.Second), Body: []byte(kaBody), Provider: bschemas.Anthropic,
		Route: "/v1/messages", Status: http.StatusOK, Usage: u, UsageOK: true, Policy: pol,
		ToolUseNames: []string{"Bash"}, Header: kaHeader(), Hold: fakeOf(k).hold(key), Store: storeOf(k)})
	u.StopReason = stop
	k.Record(Record{Key: key, StartedAt: at, Body: []byte(kaBody), Provider: bschemas.Anthropic,
		Route: "/v1/messages", Status: http.StatusOK, Usage: u, UsageOK: true, Policy: pol,
		ToolUseNames: names, Header: kaHeader(), Hold: fakeOf(k).hold(key), Store: storeOf(k)})
}

// A short wait (a tool) behaves exactly as auto: the plain body, and the planned count.
func TestShortWaitIsPlainAuto(t *testing.T) {
	k, fd, clock := testKeeper(t)
	start := clock.now()
	recordWait(k, onWaitPolicy(), sess1, start, "tool_use", []string{"Bash"})
	if n := k.Sweep(start.Add(240 * time.Second)); n != 1 {
		t.Fatalf("no ping (%d)", n)
	}
	waitPings(t, k, 1)
	if gjson.GetBytes(fd.sent[0].Body, "system.0.cache_control.ttl").Exists() {
		t.Errorf("a tool-wait ping was relabelled: %s", fd.sent[0].Body)
	}
	if n := k.Sweep(start.Add(480 * time.Second)); n != 1 {
		t.Fatalf("a tool wait gets auto's second ping, got %d", n)
	}
}

// MAIN AGENT ONLY: a subagent thread on a long wait (here background work, then a person) gets auto's
// normal 5-minute pings, and its count is auto's.
func TestSubagentLongWaitsAreAutoNotOneHour(t *testing.T) {
	for _, tc := range []struct {
		name, stop string
		names      []string
	}{{"a person", "end_turn", nil}, {"background work", "tool_use", []string{"BashOutput", "TaskOutput"}}} {
		t.Run(tc.name, func(t *testing.T) {
			k, fd, clock := testKeeper(t)
			sub := Key{Tenant: "t1", Session: "sess-1", Thread: "a:x"}
			start := clock.now()
			recordWait(k, onWaitPolicy(), sub, start, tc.stop, tc.names)
			if n := k.Sweep(start.Add(240 * time.Second)); n != 1 {
				t.Fatalf("no ping (%d)", n)
			}
			waitPings(t, k, 1)
			if gjson.GetBytes(fd.sent[0].Body, "system.0.cache_control.ttl").Exists() {
				t.Errorf("a subagent's ping was relabelled: %s", fd.sent[0].Body)
			}
			if n := k.Sweep(start.Add(480 * time.Second)); n != 1 {
				t.Errorf("a subagent does not get auto's second 5-minute ping (%d)", n)
			}
		})
	}
}

// The strategy off: no change at all.
func TestOneHourOffByDefault(t *testing.T) {
	k, fd, clock := testKeeper(t)
	pol := onWaitPolicy()
	pol.OneHourOnWait = false
	start := clock.now()
	recordWait(k, pol, sess1, start, "end_turn", nil)
	k.Sweep(start.Add(240 * time.Second))
	waitPings(t, k, 1)
	if gjson.GetBytes(fd.sent[0].Body, "system.0.cache_control.ttl").Exists() {
		t.Error("the plain policy relabelled a ping")
	}
}

// logBuf captures what slog writes while a test runs. It restores the old logger in the cleanup.
type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureLog(t *testing.T) *logBuf {
	t.Helper()
	buf := &logBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

var (
	modeD = OneHourMode{RebuildTokens: 40000} // the test requests have a 49,776-token prefix
	modeC = OneHourMode{Always: true}
)

func firstFor(k *Keeper, key Key, tools bool, mode OneHourMode) bool {
	return k.OneHourFirst(key.Tenant, key.Session, key.Thread, bschemas.Anthropic, "", "/v1/messages", "aws/claude-sonnet-5", tools, mode)
}

// realRequest records a main-thread request that left the thread's entry at the given moment: a real turn
// with a prefix of CacheRead+CacheWrite.
func realRequest(k *Keeper, key Key, at time.Time, read, write int64) {
	k.Record(Record{Key: key, StartedAt: at, Body: []byte(kaBody), Provider: bschemas.Anthropic,
		Route: "/v1/messages", Status: http.StatusOK, UsageOK: true, Policy: onWaitPolicy(),
		Usage: Usage{CacheRead: read, CacheWrite: write, StopReason: "end_turn"}, Header: kaHeader(), Hold: fakeOf(k).hold(key)})
}

// C: every new main thread from its first request, on any route, with no probe at all.
func TestCWritesAtOneHourFromTheFirstRequestOnAnyRoute(t *testing.T) {
	k, _, _ := testKeeper(t)
	fresh := Key{Tenant: "t1", Session: "fresh"}
	if !firstFor(k, fresh, true, modeC) || !firstFor(k, fresh, true, modeC) {
		t.Error("a new main thread is not at 1 hour from its first request, and keeps it")
	}
	if firstFor(k, Key{Tenant: "t1", Session: "fresh", Thread: "a:agent1"}, true, modeC) {
		t.Error("a subagent was relabelled")
	}
	if firstFor(k, Key{Tenant: "t1", Session: "aux"}, false, modeC) {
		t.Error("a request with no tools declared was relabelled")
	}
	if firstFor(k, Key{Tenant: "t1", Session: "p", Thread: "prefix1"}, true, modeC) {
		t.Error("a non-primary thread was relabelled")
	}
	var nilK *Keeper
	if nilK.OneHourFirst("t", "s", "", bschemas.Anthropic, "", "/v1/messages", "m", true, modeC) {
		t.Error("a nil keeper relabelled")
	}
	// D alone (no Always) never starts 1 hour from the first request: it waits for a cold rebuild.
	if firstFor(k, Key{Tenant: "t1", Session: "new"}, true, modeD) {
		t.Error("D started 1 hour from the first request")
	}
}

// No pings on a main thread in the mode, on any wait cause, and no 59-minute ping. A thread in C stands for
// both modes: the keeper does not care how a thread entered.
func TestNoPingsOnAMainThreadInTheMode(t *testing.T) {
	for _, tc := range []struct {
		name, stop string
		names      []string
	}{{"a person", "end_turn", nil}, {"a tool", "tool_use", []string{"Bash"}}, {"background", "tool_use", []string{"BashOutput", "TaskOutput"}}} {
		t.Run(tc.name, func(t *testing.T) {
			k, fd, clock := testKeeper(t)
			other := Key{Tenant: "t1", Session: "sess-2"}
			if !firstFor(k, other, true, modeC) {
				t.Fatal("a new main thread is not in the mode")
			}
			start := clock.now()
			pol := onWaitPolicy()
			pol.OneHourAlways = true
			recordWait(k, pol, other, start, tc.stop, tc.names)
			for _, at := range []time.Duration{240, 480, 720, 3540, 3600} {
				if n := k.Sweep(start.Add(at * time.Second)); n != 0 {
					t.Fatalf("a ping fired at %ds on a 1-hour main thread (%d)", at, n)
				}
			}
			if fd.n() != 0 {
				t.Errorf("%d pings were sent", fd.n())
			}
		})
	}
}

// A subagent keeps auto's pings when C is on.
func TestSubagentKeepsItsPingsUnderC(t *testing.T) {
	k, fd, clock := testKeeper(t)
	_ = fd
	sub := Key{Tenant: "t1", Session: "sess-1", Thread: "a:x"}
	pol := onWaitPolicy()
	pol.OneHourAlways = true
	start := clock.now()
	recordWait(k, pol, sub, start, "end_turn", nil)
	if n := k.Sweep(start.Add(240 * time.Second)); n != 1 {
		t.Fatalf("a subagent got no ping (%d)", n)
	}
}

// recordFirst records a main-thread request that went out with every marker at 1 hour (the body is the 1-hour
// body), with the given usage.
func recordFirst(k *Keeper, key Key, at time.Time, u Usage) {
	body := strings.ReplaceAll(kaBody, `"cache_control":{"type":"ephemeral"}`, `"cache_control":{"type":"ephemeral","ttl":"1h"}`)
	k.Record(Record{Key: key, StartedAt: at, Body: []byte(body), Provider: bschemas.Anthropic,
		Route: "/v1/messages", Status: http.StatusOK, UsageOK: true, Policy: onWaitPolicy(), Usage: u,
		Header: kaHeader(), Hold: fakeOf(k).hold(key)})
}

// A request with 1-hour markers that WROTE tokens and was billed at 5 minutes was downgraded: the mode stops
// for the route, for C and D alike, and the threads go back to auto. A request that wrote nothing proves
// nothing.
func TestADowngradedWriteStopsTheMode(t *testing.T) {
	logs := captureLog(t)
	k, _, clock := testKeeper(t)
	key := Key{Tenant: "t1", Session: "sess-2"}
	if !firstFor(k, key, true, modeC) {
		t.Fatal("not in the mode")
	}
	recordFirst(k, key, clock.advance(time.Minute), Usage{CacheRead: 49000, StopReason: "end_turn"}) // wrote nothing
	if st := routeState(k); st.off {
		t.Fatalf("a request that wrote nothing changed the state: %+v", st)
	}
	recordFirst(k, key, clock.advance(time.Minute), Usage{CacheRead: 40000, CacheWrite: 9000, CacheWrite1h: 9000, StopReason: "end_turn"})
	if st := routeState(k); st.off {
		t.Fatalf("a write billed at 1 hour changed the state: %+v", st)
	}
	recordFirst(k, key, clock.advance(time.Minute), Usage{CacheRead: 40000, CacheWrite: 9000, CacheWrite1h: 0, StopReason: "end_turn"})
	if st := routeState(k); !st.off {
		t.Fatalf("a downgraded write did not stop the mode: %+v", st)
	}
	if firstFor(k, key, true, modeC) || firstFor(k, Key{Tenant: "t1", Session: "new"}, true, modeC) {
		t.Error("the mode still relabels after the downgrade")
	}
	if got := logs.String(); !strings.Contains(got, "a silent downgrade") {
		t.Errorf("no WARN for the downgrade:\n%s", got)
	}
}

// D must not call a warm entry gone. A committed substitute (a sweep question in place of the ping) READS the
// entry and renews it for 5 minutes. The thread returns inside that window: a 1-hour request would be a full
// rewrite on a costly route, so D must not switch. After the window it does (#1262).
func TestDDoesNotSwitchWhileASubstituteKeepsTheEntryWarm(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(3))
	recordOne(t, k, kaPolicy(), kaToolBody, clock.now()) // a 49,776-token prefix
	if n := k.Sweep(clock.advance(281 * time.Second)); n != 1 {
		t.Fatalf("the due ping did not fire (%d)", n)
	}
	waitSweepOutcome(t, k, fs)
	if k.sweepSubstituted.Load() != 1 || fs.n() != 0 {
		t.Fatalf("the sweep did not take the ping (substituted %d, ordinary pings %d)", k.sweepSubstituted.Load(), fs.n())
	}
	// 481 s after the request, 200 s after the substitute: the entry lives until 281+300 = 581 s.
	clock.advance(200 * time.Second)
	if firstFor(k, sess1, true, modeD) {
		t.Fatal("D switched while the substitute kept the entry warm: that is a 2x rewrite instead of a read")
	}
	clock.advance(150 * time.Second) // 350 s after the substitute: gone
	if !firstFor(k, sess1, true, modeD) {
		t.Error("D did not switch once the entry was really gone")
	}
}

// A ping that MISSED (the entry had died) and re-wrote it started a fresh lifetime: the entry is warm, and a
// return inside it is not a rebuild.
func TestDDoesNotSwitchAfterAPingThatRewroteTheEntry(t *testing.T) {
	k, fd, clock := testKeeper(t)
	fd.setResp(func(DispatchRequest) (Usage, int, error) {
		return Usage{CacheRead: 0, CacheWrite: 49776, Output: 1}, http.StatusOK, nil // the ping missed
	})
	start := clock.now()
	recordWait(k, onWaitPolicy(), sess1, start, "tool_use", []string{"Bash"})
	clock.advance(240 * time.Second)
	k.Sweep(clock.now())
	waitPings(t, k, 1)
	clock.advance(200 * time.Second) // 440 s after the request, 200 s after the ping that re-wrote the entry
	if firstFor(k, sess1, true, modeD) {
		t.Fatal("D switched while a ping's write kept the entry warm")
	}
	clock.advance(150 * time.Second)
	if !firstFor(k, sess1, true, modeD) {
		t.Error("D did not switch once the entry was really gone")
	}
}

// Every long wait gets auto's plain pings. No ping carries a 1-hour marker, whatever the wait cause, the
// route or the model, and the count is auto's (no probe, no "only ping of the wait").
func TestNoOneHourPingOnAnyWait(t *testing.T) {
	for _, tc := range []struct {
		name, stop string
		names      []string
		bg, tm     int
	}{
		{"a person", "end_turn", nil, 0, 0},
		{"background work", "end_turn", nil, 1, 0},
		{"a teammate", "end_turn", nil, 0, 1},
		{"a tool", "tool_use", []string{"Bash"}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, fd, clock := waitKeeper(t, tc.bg, tc.tm)
			start := clock.now()
			recordWait(k, onWaitPolicy(), sess1, start, tc.stop, tc.names)
			if n := k.Sweep(start.Add(240 * time.Second)); n != 1 {
				t.Fatalf("no ping at the usual time (%d)", n)
			}
			waitPings(t, k, 1)
			if apply.AllBreakpointsAskExtendedTTL(fd.sent[0].Body) || gjson.GetBytes(fd.sent[0].Body, "system.0.cache_control.ttl").Exists() {
				t.Errorf("a ping carried 1-hour markers: %s", fd.sent[0].Body)
			}
			if e, ok := k.Entry(sess1); ok && e.TTL1h {
				t.Error("the entry was marked 1-hour after a plain ping")
			}
			// auto's count follows: the strategy does not cut it to one ping.
			if st := routeState(k); st.off {
				t.Errorf("a plain ping changed the route state: %+v", st)
			}
			if n := k.Sweep(start.Add(480 * time.Second)); n < 1 && tc.name != "a person" {
				t.Errorf("no second ping for %s (%d)", tc.name, n)
			}
			if got := k.Stats().SweepOneHour; got != 0 {
				t.Errorf("SweepOneHour = %d, want 0", got)
			}
		})
	}
}

// D on a route with no probe at all: on every route and model, a main thread stays auto until its first
// cold rebuild of a big prefix, and that rebuild is written at 1 hour.
func TestDSwitchesAThreadAtItsFirstBigColdRebuild(t *testing.T) {
	k, _, clock := testKeeper(t)
	big := Key{Tenant: "t1", Session: "big"}
	small := Key{Tenant: "t1", Session: "small"}
	realRequest(k, big, clock.now(), 49000, 776)  // a 49,776-token prefix, above the test threshold
	realRequest(k, small, clock.now(), 4000, 776) // below it
	// Before the rebuild the thread runs as auto.
	if firstFor(k, big, true, modeD) {
		t.Fatal("a thread was switched on its first request")
	}
	// The entry is still warm: no rebuild yet.
	clock.advance(4 * time.Minute)
	if firstFor(k, big, true, modeD) {
		t.Fatal("a thread was switched while its entry was still warm")
	}
	// A cold rebuild of a SMALL prefix stays auto.
	clock.advance(10 * time.Minute)
	if firstFor(k, small, true, modeD) {
		t.Error("a small prefix was switched")
	}
	// The big thread's entry has expired: its next request is the rebuild, written at 1 hour from now.
	if !firstFor(k, big, true, modeD) {
		t.Fatal("the cold rebuild of a big prefix was not sent at 1 hour")
	}
	if !firstFor(k, big, true, modeD) {
		t.Error("the thread did not stay at 1 hour after the switch")
	}
	// A subagent and a non-primary thread are never switched, however cold.
	sub := Key{Tenant: "t1", Session: "sub", Thread: "a:x"}
	realRequest(k, sub, clock.now().Add(-time.Hour), 49000, 776)
	if firstFor(k, sub, true, modeD) {
		t.Error("a subagent was relabelled")
	}
	// A request that declares no tools is never switched.
	if firstFor(k, Key{Tenant: "t1", Session: "big2"}, false, modeD) {
		t.Error("a request with no tools declared was relabelled")
	}
}

// D holds on every route and model: the keeper keeps no per-route proof, and the route key is the one of the
// final body's model.
func TestDHoldsOnEveryModel(t *testing.T) {
	for _, model := range []string{"aws/claude-sonnet-5", "aws/claude-opus-5-5", "aws/claude-haiku-5-5"} {
		k, _, clock := testKeeper(t)
		key := Key{Tenant: "t1", Session: "big"}
		realRequest(k, key, clock.now(), 49000, 776)
		clock.advance(30 * time.Minute)
		if !k.OneHourFirst(key.Tenant, key.Session, "", bschemas.Anthropic, "", "/v1/messages", model, true, modeD) {
			t.Errorf("%s: D did not switch a big cold thread", model)
		}
	}
}

// A ping that refreshed the entry moves its last touch: the entry is not gone, so there is no rebuild.
func TestDDoesNotCallARefreshedEntryGone(t *testing.T) {
	k, fd, clock := testKeeper(t)
	fd.setResp(func(DispatchRequest) (Usage, int, error) {
		return Usage{CacheRead: 49500, CacheWrite: 50, Output: 1}, http.StatusOK, nil
	})
	key := Key{Tenant: "t1", Session: "warmed"}
	recordWait(k, onWaitPolicy(), key, clock.now(), "tool_use", []string{"Bash"}) // a tool wait: plain auto pings
	n0 := fd.n()
	clock.advance(240 * time.Second)
	k.Sweep(clock.now())
	waitPings(t, k, int64(n0+1))
	clock.advance(2 * time.Minute) // 6 minutes after the request, 2 after the ping that refreshed the entry
	if firstFor(k, key, true, modeD) {
		t.Fatal("the entry was refreshed by a ping 2 minutes ago, and a rebuild was assumed")
	}
	clock.advance(4 * time.Minute) // 6 minutes after the ping: gone now
	if !firstFor(k, key, true, modeD) {
		t.Error("the entry is gone 6 minutes after its last ping, and no rebuild was assumed")
	}
}

// A negative threshold turns D off: the thread stays plain auto. C is not affected.
func TestANegativeRebuildThresholdTurnsDOff(t *testing.T) {
	k, _, clock := testKeeper(t)
	big := Key{Tenant: "t1", Session: "big"}
	realRequest(k, big, clock.now(), 49000, 776)
	clock.advance(30 * time.Minute)
	off := OneHourMode{RebuildTokens: -1}
	if firstFor(k, big, true, off) {
		t.Error("D switched a thread with the threshold at -1")
	}
	if !firstFor(k, big, true, modeD) {
		t.Error("the control: D with a positive threshold does not switch the same thread")
	}
}

// The whole D life of one thread through Record: auto's plain pings before the rebuild; the rebuild goes out
// with 1-hour markers and is written at 1 hour; after it the thread gets no pings on any wait.
func TestDLifeOfAThread(t *testing.T) {
	k, fd, clock := testKeeper(t)
	key := Key{Tenant: "t1", Session: "life"}
	pol := onWaitPolicy()
	// 1. Before the rebuild: a long wait gets auto's plain ping at 5 minutes.
	start := clock.now()
	recordWait(k, pol, key, start, "end_turn", nil)
	if n := k.Sweep(start.Add(240 * time.Second)); n != 1 {
		t.Fatalf("no plain ping before the rebuild (%d)", n)
	}
	waitPings(t, k, 1)
	if apply.AllBreakpointsAskExtendedTTL(fd.sent[0].Body) {
		t.Error("a ping before the rebuild carried 1-hour markers")
	}
	if firstFor(k, key, true, modeD) {
		t.Fatal("the thread switched while the ping kept its entry warm")
	}
	// 2. The pings stop, the person is away: the entry is gone and the next request is the rebuild.
	clock.advance(40 * time.Minute)
	if !firstFor(k, key, true, modeD) {
		t.Fatal("the cold rebuild of a big prefix was not written at 1 hour")
	}
	// 3. The rebuild went out with 1-hour markers and wrote at 1 hour. From then on: no pings on any wait.
	n0 := fd.n()
	recordFirst(k, key, clock.now(), Usage{CacheWrite: 49776, CacheWrite1h: 49776, StopReason: "end_turn"})
	for _, at := range []time.Duration{240, 480, 720, 3540, 3600} {
		if n := k.Sweep(clock.now().Add(at * time.Second)); n != 0 {
			t.Fatalf("a ping fired at %ds on a thread that writes at 1 hour (%d)", at, n)
		}
	}
	if fd.n() != n0 {
		t.Errorf("%d pings were sent after the rebuild", fd.n()-n0)
	}
	if st := routeState(k); st.off {
		t.Errorf("a write billed at 1 hour switched the mode off: %+v", st)
	}
}

// A subagent thread stays auto under D: it gets auto's pings, and it is never relabelled.
func TestSubagentKeepsItsPingsUnderD(t *testing.T) {
	k, fd, clock := testKeeper(t)
	sub := Key{Tenant: "t1", Session: "sess-1", Thread: "a:x"}
	start := clock.now()
	recordWait(k, onWaitPolicy(), sub, start, "end_turn", nil)
	if n := k.Sweep(start.Add(240 * time.Second)); n != 1 {
		t.Fatalf("a subagent got no ping (%d)", n)
	}
	waitPings(t, k, 1)
	if apply.AllBreakpointsAskExtendedTTL(fd.sent[0].Body) {
		t.Error("a subagent's ping was relabelled")
	}
}

// The probe is gone: a cold return after a long wait does not switch a route off, and no state is made for
// a route that only a request names.
func TestAColdReturnNeverSwitchesTheRouteOff(t *testing.T) {
	k, _, clock := testKeeper(t)
	start := clock.now()
	recordWait(k, onWaitPolicy(), sess1, start, "end_turn", nil)
	clock.advance(30 * time.Minute)
	realRequest(k, sess1, clock.now(), 0, 49776) // a cold rebuild
	if st := routeState(k); st.off {
		t.Errorf("a cold return changed the route: %+v", st)
	}
	k.mu.Lock()
	n := len(k.oneHourRoutes)
	k.mu.Unlock()
	if n != 0 {
		t.Errorf("%d route states were made with no downgrade", n)
	}
}

// A manual press on a thread that WROTE at 1 hour sends the held body with its own 1-hour markers: it keeps
// the entry at 1 hour and leaves the touch at 1 hour. A press never shortens a 1-hour entry.
func TestAManualPressOnAThreadThatWroteAtOneHourKeepsTheHour(t *testing.T) {
	k, fd, clock := testKeeper(t)
	fd.setResp(func(DispatchRequest) (Usage, int, error) {
		return Usage{CacheRead: 49000, CacheWrite: 100, Output: 1}, http.StatusOK, nil
	})
	key := Key{Tenant: "t1", Session: "hold"}
	pol := onWaitPolicy()
	pol.OneHourAlways = true // the thread writes at 1 hour: the schedule is off for it, a manual hold stays
	pol.ManualHold = true
	if !firstFor(k, key, true, modeC) {
		t.Fatal("not in the mode")
	}
	body := strings.ReplaceAll(kaBody, `"cache_control":{"type":"ephemeral"}`, `"cache_control":{"type":"ephemeral","ttl":"1h"}`)
	k.Record(Record{Key: key, StartedAt: clock.now(), Body: []byte(body), Provider: bschemas.Anthropic,
		Route: "/v1/messages", Status: http.StatusOK, UsageOK: true, Policy: pol,
		Usage:  Usage{CacheWrite: 49776, CacheWrite1h: 49776, StopReason: "end_turn"},
		Header: kaHeader(), Hold: fakeOf(k).hold(key), Store: storeOf(k)})
	clock.advance(time.Minute)
	res, err := k.PingNow(ManualRequest{Key: key, MinGap: ManualPingMinGap})
	if err != nil {
		t.Fatalf("a press on a 1-hour thread failed: %v", err)
	}
	if res.Status != http.StatusOK {
		t.Fatalf("status %d", res.Status)
	}
	if !apply.AllBreakpointsAskExtendedTTL(fd.sent[len(fd.sent)-1].Body) {
		t.Errorf("the press carried 5-minute markers on a 1-hour entry: %s", fd.sent[len(fd.sent)-1].Body)
	}
}

// The deprecated API stays callable and inert, so Cortex (pinned to v0.7.11) builds and runs against it.
func TestDeprecatedOneHourAPIsAreInert(t *testing.T) {
	k, _, clock := testKeeper(t)
	if k.ReadSetsTTL(bschemas.Anthropic, "", "/v1/messages", "aws/claude-opus-5-5", true) {
		t.Error("ReadSetsTTL returned true")
	}
	var nilK *Keeper
	if nilK.ReadSetsTTL(bschemas.Anthropic, "", "/v1/messages", "m", true) {
		t.Error("a nil keeper's ReadSetsTTL returned true")
	}
	if got := k.OneHourTouches("t1", true, "sess-1"); len(got) != 0 {
		t.Errorf("OneHourTouches = %v, want none", got)
	}
	if k.OneHourTouchLive(sess1) {
		t.Error("OneHourTouchLive returned true")
	}
	if _, ok := k.StoreOffPing("alias"); ok {
		t.Error("StoreOffPing found a ping")
	}
	if got := ManualPingBlock(false, clock.now(), time.Hour, clock.now()); got != "" {
		t.Errorf("ManualPingBlock = %q", got)
	}
	// Options.RouteStore is accepted and ignored: the keeper writes nothing to it.
	st := store.NewMemory(store.Options{})
	k2, _, _ := testKeeperWith(t, func(o *Options) { o.RouteStore = st })
	start := clock.now()
	recordWait(k2, onWaitPolicy(), sess1, start, "end_turn", nil)
	k2.Sweep(start.Add(240 * time.Second))
	if _, ok := store.PeekValue(st, store.RouteProofPrefix+oneHourKeyOf()); ok {
		t.Error("the keeper wrote a route proof")
	}
	// The components API still works.
	ctx, ask := components.WithOneHourMarkers(t.Context())
	components.NoteOneHour(ctx, true)
	if !ask.AllRelabelled() {
		t.Error("WithOneHourMarkers and NoteOneHour no longer work together")
	}
	_ = errors.Is(ErrAtOneHour, ErrAtOneHour)
}

// waitKeeper is testKeeper with the host's open-task counts set.
func waitKeeper(t *testing.T, bg, tm int) (*Keeper, *fakeDispatcher, *testClock) {
	return testKeeperWith(t, func(o *Options) {
		o.OpenTasks = func(string, string, string) (int, int) { return bg, tm }
	})
}
