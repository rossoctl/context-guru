package accrec

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/components"
)

// The cache model behind the tests below. Model: one shared block (1800 tokens) and one own block per thread (400 tokens). A request
// caches at two breakpoints. A write is readable ttft after its request starts. Entries live
// ttl from their last use. "Truth" = write tokens without any ping minus write tokens with the
// pings, over the requests. That is the tokens a keeper saves by rescue, for these requests.

const (
	pModel  = "claude-haiku-5-5"
	pShared = 1800
	pTurn   = 400
)

var pBlock = strings.Repeat("s", 7200) // 4 bytes a token

var probeT0 = time.Unix(1_700_000_000, 0)

func pAt(d time.Duration) time.Time { return probeT0.Add(d) }

const pMin = time.Minute
const pMs = time.Millisecond

func pBody(th string, oneHour, marks bool) []byte {
	cc := ""
	if marks {
		cc = `,"cache_control":{"type":"ephemeral"}`
		if oneHour {
			cc = `,"cache_control":{"type":"ephemeral","ttl":"1h"}`
		}
	}
	return []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"` + pBlock + `"` + cc + `}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"` + th + strings.Repeat("t", 1599) + `"` + cc + `}]}]}`)
}

// pEv is one request (start, end) or one keep-alive ping (start, end).
//
// noMarks and parent are for the #1602 under-count cases (an Anthropic sibling with no cache markers; a main
// thread and a sub-agent). No test sets them yet.
type pEv struct {
	id      string
	th      string
	ping    bool
	start   time.Time
	end     time.Time
	ttft    time.Duration // a write of this request is readable this long after it starts
	oneHour bool          // breakpoints ask 1h
	noMarks bool          // no breakpoint at all (Anthropic: nothing cached)
	parent  string        // the thread this one continues by content, if any
}

func (e pEv) ttl() time.Duration {
	if e.oneHour {
		return time.Hour
	}
	return 5 * time.Minute
}

// pEntry keeps the lifetime it was written with. A read refreshes it by that lifetime, not the reader's.
type pEntry struct {
	visible, expires time.Time
	ttl              time.Duration
}

// psim is the provider cache: "S" is the shared block, "S|<thread>" the shared block plus the thread's own.
type psim map[string]pEntry

func (s psim) live(k string, at time.Time) bool {
	e, ok := s[k]
	return ok && !at.Before(e.visible) && at.Before(e.expires)
}

// use returns read, write and fresh input tokens of one request or ping, and updates the cache.
func (s psim) use(e pEv) (read, write, fresh int) {
	if e.noMarks {
		return 0, 0, pShared + pTurn
	}
	kS, kF := "S", "S|"+e.th
	ttl := e.ttl()
	refresh := func(k string) {
		old := s[k]
		s[k] = pEntry{old.visible, e.start.Add(old.ttl), old.ttl}
	}
	switch {
	case s.live(kF, e.start):
		read = pShared + pTurn
		refresh(kS)
		refresh(kF)
	case s.live(kS, e.start):
		read, write = pShared, pTurn
		refresh(kS)
		s[kF] = pEntry{e.start.Add(e.ttft), e.start.Add(ttl), ttl}
	default:
		write = pShared + pTurn
		s[kS] = pEntry{e.start.Add(e.ttft), e.start.Add(ttl), ttl}
		s[kF] = pEntry{e.start.Add(e.ttft), e.start.Add(ttl), ttl}
	}
	return
}

// pUsage runs the cache model over all events in start order. pings=false drops the pings.
func pUsage(evs []pEv, pings bool) map[string][3]int {
	sorted := append([]pEv(nil), evs...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].start.Before(sorted[j].start) })
	s := psim{}
	out := map[string][3]int{}
	for _, e := range sorted {
		if e.ping && !pings {
			continue
		}
		r, w, f := s.use(e)
		out[e.id] = [3]int{r, w, f}
	}
	return out
}

func pMeta(e pEv) accountant.RequestMeta {
	return accountant.RequestMeta{RequestID: e.id, Session: "s1", Model: pModel, At: e.start,
		Billing: accountant.Billing{Mode: accountant.BillingAPI}}
}

// pHost drives the real host path: Begin, Record (End inside), Price, PingSavings.
type pHost struct {
	rec    *Recorder
	pings  *PingStore
	open   map[string]*accountant.Request
	usage  map[string][3]int
	credit map[string]int
	note   map[string]string
}

func newPHost(usage map[string][3]int) *pHost {
	return &pHost{rec: NewRecorder(), pings: NewPingStore(), open: map[string]*accountant.Request{},
		usage: usage, credit: map[string]int{}, note: map[string]string{}}
}

func (h *pHost) begin(e pEv) {
	h.open[e.id] = h.rec.Begin(pMeta(e), pBody(e.th, e.oneHour, !e.noMarks))
}

func (h *pHost) end(e pEv) {
	req := h.open[e.id]
	body := pBody(e.th, e.oneHour, !e.noMarks)
	out := h.rec.Record(req, RecordIn{Meta: pMeta(e), Client: body, Forwarded: body, ThreadID: e.th,
		Parent: e.parent, HasParent: e.parent != "", Provider: bschemas.Anthropic, Route: "h", Pings: h.pings})
	u := h.usage[e.id]
	po := h.rec.Price(req, PriceIn{Status: 200, Rounds: 1,
		Usage:   Usage{FreshInput: int64(u[2]), CacheRead: int64(u[0]), CacheWrite: int64(u[1])},
		Session: "s1", Thread: e.th, PingWindow: out.Facts.PingWindow, Pings: h.pings})
	n := 0
	for _, ce := range po.Result.CacheEffects {
		if ce.Kind == accountant.EffectRescue {
			n += ce.Saved.CacheWrite5m + ce.Saved.CacheWrite1h
		}
	}
	h.credit[e.id] = n
	if !po.Priced {
		h.note[e.id] += " notPriced=" + po.NoResult
	}
	if len(po.Result.Checks) > 0 {
		h.note[e.id] += fmt.Sprintf(" checks=%d", len(po.Result.Checks))
	}
}

func (h *pHost) ping(e pEv) {
	u := h.usage[e.id]
	PingSavings(components.KeepAliveReport{Session: "s1", Thread: e.th, Model: pModel, Route: "h", Status: 200,
		CacheRead: int64(u[0]), CacheWrite: int64(u[1]), FreshInput: int64(u[2]), Output: 1,
		DurationMs: float64(e.end.Sub(e.start).Milliseconds()), TS: e.end.UnixMilli(),
		Window: e.start.Add(-time.Minute)}, h.pings, PingCalls{})
}

type pAct struct {
	at  time.Time
	ord int
	run func()
}

func pActions(h *pHost, evs []pEv) []pAct {
	var acts []pAct
	for _, e := range evs {
		e := e
		if e.ping {
			acts = append(acts, pAct{e.end, 2, func() { h.ping(e) }})
			continue
		}
		acts = append(acts, pAct{e.start, 0, func() { h.begin(e) }}, pAct{e.end, 1, func() { h.end(e) }})
	}
	sort.SliceStable(acts, func(i, j int) bool {
		if !acts[i].at.Equal(acts[j].at) {
			return acts[i].at.Before(acts[j].at)
		}
		return acts[i].ord < acts[j].ord
	})
	return acts
}

// pScenario runs the events through the host and compares the rescue credit with the truth.
func pScenario(t *testing.T, name string, evs []pEv) (credit, truth int, per map[string]int) {
	t.Helper()
	pw := pUsage(evs, true)
	nw := pUsage(evs, false)
	for _, e := range evs {
		if !e.ping {
			truth += nw[e.id][1] - pw[e.id][1]
		}
	}
	h := newPHost(pw)
	for _, a := range pActions(h, evs) {
		a.run()
	}
	per = h.credit
	var parts []string
	for _, e := range evs {
		if e.ping {
			continue
		}
		credit += h.credit[e.id]
		parts = append(parts, fmt.Sprintf("%s[r%d w%d f%d -> credit %d%s]", e.id,
			pw[e.id][0], pw[e.id][1], pw[e.id][2], h.credit[e.id], h.note[e.id]))
	}
	verdict := "MATCH"
	if credit != truth {
		verdict = fmt.Sprintf("DIFF %+d", credit-truth)
	}
	t.Logf("%-46s truth=%4d credit=%4d  %s", name, truth, credit, verdict)
	for _, p := range parts {
		t.Logf("    %s", p)
	}
	return credit, truth, per
}

const pTTFT = 300 * pMs

// history: round one (a then b, both write the shared block), then pings at 4 min for the pinged threads.
func pHistory(pingA, pingB bool) []pEv {
	evs := []pEv{
		{id: "a1", th: "a", start: pAt(0), end: pAt(time.Second), ttft: pTTFT},
		{id: "b1", th: "b", start: pAt(time.Second), end: pAt(2 * time.Second), ttft: pTTFT},
	}
	if pingA {
		evs = append(evs, pEv{id: "pa", th: "a", ping: true, start: pAt(4 * pMin), end: pAt(4*pMin + 500*pMs)})
	}
	if pingB {
		evs = append(evs, pEv{id: "pb", th: "b", ping: true, start: pAt(4*pMin + time.Second), end: pAt(4*pMin + 1500*pMs)})
	}
	return evs
}

func pCat(parts ...[]pEv) []pEv {
	var out []pEv
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func pReq(id, th string, start, end, ttft time.Duration) pEv {
	return pEv{id: id, th: th, start: pAt(start), end: pAt(end), ttft: ttft}
}

// pWant checks the credits of the second round and the total.
func pWant(t *testing.T, per map[string]int, a2, b2 int) {
	t.Helper()
	if per["a2"] != a2 || per["b2"] != b2 {
		t.Fatalf("credits a2=%d b2=%d, want a2=%d b2=%d", per["a2"], per["b2"], a2, b2)
	}
}

// Every test below runs the real host path: Recorder.Begin and Record, Price, and PingSavings into the same
// PingStore the requests read. Both threads are pinged at 4 minutes (pHistory). A change that feeds pings into the
// sibling store changes these credits.
//
// The credits are the rescue tokens the library books. 2,616 is 2,600 plus 16 tokens of rounding of the
// library's byte-to-token ratio (416 is 400 plus 16). The "truth" is the writes the pings avoided, from a model of the provider cache.

// Requests in sequence: the first pays the shared write, the second reads it. The pair is credited about 2,600
// tokens, in either order.
func TestSharedPrefixIsCreditedOnceForRequestsInSequence(t *testing.T) {
	t.Run("a asks first", func(t *testing.T) {
		credit, truth, per := pScenario(t, "sequence, a first", pCat(pHistory(true, true), []pEv{
			pReq("a2", "a", 8*pMin, 8*pMin+500*pMs, pTTFT),
			pReq("b2", "b", 8*pMin+time.Second, 8*pMin+1500*pMs, pTTFT),
		}))
		pWant(t, per, 2200, 416)
		if truth != 2600 || credit != 2616 {
			t.Fatalf("truth %d credit %d", truth, credit)
		}
	})
	t.Run("b asks first", func(t *testing.T) {
		credit, truth, per := pScenario(t, "sequence, b first", pCat(pHistory(true, true), []pEv{
			pReq("b2", "b", 8*pMin, 8*pMin+500*pMs, pTTFT),
			pReq("a2", "a", 8*pMin+time.Second, 8*pMin+1500*pMs, pTTFT),
		}))
		pWant(t, per, 416, 2200)
		if truth != 2600 || credit != 2616 {
			t.Fatalf("truth %d credit %d", truth, credit)
		}
	})
}

// Parallel requests. b starts first at 8m, a a second later, and both are in flight together. The store records a
// request when it ENDS, under its start time, and a reader never counts a sibling whose entry started after the
// reader's own start. So the total depends on which request ENDS first.
func TestParallelRequestsDependOnWhichEndsFirst(t *testing.T) {
	// The later starter (a) ends first. b started before a, so it does not count a. a ended before b was
	// recorded. Both are credited the shared prefix: 4,400. Right when neither write was readable to the other.
	t.Run("the later starter ends first", func(t *testing.T) {
		credit, truth, per := pScenario(t, "parallel, a ends first", pCat(pHistory(true, true), []pEv{
			pReq("b2", "b", 8*pMin, 8*pMin+10*time.Second, 2*time.Second),
			pReq("a2", "a", 8*pMin+time.Second, 8*pMin+5*time.Second, 2*time.Second),
		}))
		pWant(t, per, 2200, 2200)
		if truth != 4400 || credit != 4400 {
			t.Fatalf("truth %d credit %d", truth, credit)
		}
	})
	// The earlier starter (b) ends first. a sees b and is credited only its own turn: about 2,600 in all. This is
	// an UNDER-count (truth 4,400) when b's write was not yet readable at a's start. See #1602 (under-counts).
	t.Run("the earlier starter ends first", func(t *testing.T) {
		credit, truth, per := pScenario(t, "parallel, b ends first", pCat(pHistory(true, true), []pEv{
			pReq("b2", "b", 8*pMin, 8*pMin+5*time.Second, 2*time.Second),
			pReq("a2", "a", 8*pMin+time.Second, 8*pMin+10*time.Second, 2*time.Second),
		}))
		pWant(t, per, 416, 2200)
		if truth != 4400 || credit != 2616 {
			t.Fatalf("truth %d credit %d", truth, credit)
		}
	})
}

// KNOWN ERROR, see #1602 (overlap). a runs 8m00s to 9m00s. b runs 8m10s to 8m20s and ends first. The store does
// not know a until it ends, though a's write is readable to b. When a ends, b started after a, so a does not count
// b. Both are credited the shared prefix: 4,400. The truth is 2,600. The fix must flip this.
func TestKnownError1602Overlap(t *testing.T) {
	credit, truth, per := pScenario(t, "overlap", pCat(pHistory(true, true), []pEv{
		pReq("a2", "a", 8*pMin, 8*pMin+60*time.Second, time.Second),
		pReq("b2", "b", 8*pMin+10*time.Second, 8*pMin+20*time.Second, time.Second),
	}))
	pWant(t, per, 2200, 2200)
	if truth != 2600 || credit != 4400 {
		t.Fatalf("truth %d credit %d: the known error (4,400 against 2,600) changed; update this test with the fix for #1602", truth, credit)
	}
}

// KNOWN ERROR, see #1602 (cache lifetime). a wrote the shared prefix at 1 hour at 0m. b (5 minutes) asks at 8m,
// after its own ping at 4m. The store checks every sibling against the READER's lifetime, so a is 8 minutes old and
// does not count. b is credited 2,200. The truth is 400: a's 1-hour entry was alive. The fix must flip this.
func TestKnownError1602CacheLifetime(t *testing.T) {
	credit, truth, per := pScenario(t, "cache lifetime", []pEv{
		{id: "a1", th: "a", start: pAt(0), end: pAt(500 * pMs), ttft: pTTFT, oneHour: true},
		{id: "b1", th: "b", start: pAt(time.Second), end: pAt(1500 * pMs), ttft: pTTFT},
		{id: "pb", th: "b", ping: true, start: pAt(4 * pMin), end: pAt(4*pMin + 500*pMs)},
		{id: "b2", th: "b", start: pAt(8 * pMin), end: pAt(8*pMin + 500*pMs), ttft: pTTFT},
	})
	if per["b2"] != 2200 || truth != 400 || credit != 2200 {
		t.Fatalf("b2 credit %d, truth %d: the known error (2,200 against 400) changed; update this test with the fix for #1602", per["b2"], truth)
	}
}

// KNOWN ERROR, see #1602 (restart). The sibling store is not in SnapshotState. b is pinged at 4m and asks at 6m.
// a asked at 2m. With no restart b sees a and is credited 416 (the control; truth 400). If the recorder restarts
// after a's request, from a snapshot, b has lost a and is credited 2,200. The fix must flip the restart to 416.
func TestKnownError1602Restart(t *testing.T) {
	events := func() []pEv {
		return []pEv{
			{id: "b1", th: "b", start: pAt(0), end: pAt(time.Second), ttft: pTTFT},
			{id: "a2", th: "a", start: pAt(2 * pMin), end: pAt(2*pMin + 500*pMs), ttft: pTTFT},
			{id: "pb", th: "b", ping: true, start: pAt(4 * pMin), end: pAt(4*pMin + 500*pMs)},
			{id: "b2", th: "b", start: pAt(6 * pMin), end: pAt(6*pMin + 500*pMs), ttft: pTTFT},
		}
	}
	run := func(restart bool) (credit, truth int) {
		evs := events()
		pw, nw := pUsage(evs, true), pUsage(evs, false)
		truth = nw["b2"][1] - pw["b2"][1]
		h := newPHost(pw)
		var snap []byte
		restarted := false
		for _, a := range pActions(h, evs) {
			// The snapshot is taken BEFORE a2 is recorded (this check runs before the action). So a fix that only
			// saves the sibling store in the snapshot (#1602 proposal 3) leaves this test green. The fix PR must
			// move the snapshot to after a2's end.
			if restart && a.at.Equal(pAt(2*pMin+500*pMs)) && a.ord == 1 {
				var err error
				if snap, err = h.rec.SnapshotState(); err != nil {
					t.Fatal(err)
				}
			}
			if restart && a.at.Equal(pAt(4*pMin+500*pMs)) && a.ord == 2 {
				h.rec = NewRecorder()
				if res := h.rec.RestoreState(snap, 30*time.Second); !res.Restored {
					t.Fatalf("restore failed: %+v", res)
				}
				h.pings = NewPingStore()
				restarted = true
			}
			a.run()
		}
		if restart && !restarted {
			t.Fatal("the restart step never ran")
		}
		return h.credit["b2"], truth
	}
	if control, truth := run(false); control != 416 || truth != 400 {
		t.Fatalf("control: b2 credit %d truth %d, want 416 and 400", control, truth)
	}
	if got, _ := run(true); got != 2200 {
		t.Fatalf("after a restart b2 credit %d: the known error (2,200 against 400) changed; update this test with the fix for #1602", got)
	}
}
