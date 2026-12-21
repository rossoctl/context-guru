package accrec

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/record"
	"github.com/rossoctl/accountant/host/snapshot"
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
	fail    bool          // the request ends with no usage: it writes nothing and the host drops the record
	reject  bool          // the request is answered with a 5xx that carries a usage: it writes nothing, Price books none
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
		if e.fail || e.reject {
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

// pHost drives the real host path: Begin and Record at the request's START, as the proxy does (its accountant job runs
// before the upstream call), then Price at the request's end, and PingSavings for a ping.
type pHost struct {
	win    map[string]string // the ping window each request read, from Record to Price
	rec    *Recorder
	pings  *record.PingStore
	open   map[string]*accountant.Request
	usage  map[string][3]int
	credit map[string]int
	note   map[string]string
}

func newPHost(usage map[string][3]int) *pHost {
	return &pHost{rec: NewRecorder(), pings: record.NewPingStore(), open: map[string]*accountant.Request{},
		usage: usage, credit: map[string]int{}, note: map[string]string{}, win: map[string]string{}}
}

func (h *pHost) begin(e pEv) {
	body := pBody(e.th, e.oneHour, !e.noMarks)
	req := h.rec.Begin(pMeta(e), body)
	h.open[e.id] = req
	out := h.rec.Record(req, RecordIn{Meta: pMeta(e), Client: body, Forwarded: body, ThreadID: e.th,
		Parent: e.parent, HasParent: e.parent != "", Provider: bschemas.Anthropic, Route: "h", Pings: h.pings})
	h.win[e.id] = out.Facts.PingWindow
}

func (h *pHost) end(e pEv) {
	req := h.open[e.id]
	u := h.usage[e.id]
	if e.fail { // a refused request: no usage, the host drops the record
		h.rec.Drop(req)
		return
	}
	status := 200
	if e.reject {
		status = 503
	}
	po := h.rec.Price(req, PriceIn{Status: status, Rounds: 1,
		Usage:   Usage{FreshInput: int64(u[2]), CacheRead: int64(u[0]), CacheWrite: int64(u[1])},
		Session: "s1", Thread: e.th, PingWindow: h.win[e.id], Pings: h.pings})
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
// request when it STARTS, so a, the later starter, counts b whichever request ends first, and b never counts a. The
// total does not depend on which one ends first. It is an UNDER-count (truth 4,400): b's write is not readable to a
// one second later (its first token is 2 s away), so a really missed. The store does not use a delay, so it cannot
// tell. The reader that started later gets its own part only. That is the safe direction (#1602).
func TestParallelRequestsCountBySTART(t *testing.T) {
	for _, tc := range []struct {
		name       string
		bEnd, aEnd time.Duration
	}{
		{"the later starter ends first", 10 * time.Second, 5 * time.Second},
		{"the earlier starter ends first", 5 * time.Second, 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			credit, truth, per := pScenario(t, "parallel, "+tc.name, pCat(pHistory(true, true), []pEv{
				pReq("b2", "b", 8*pMin, 8*pMin+tc.bEnd, 2*time.Second),
				pReq("a2", "a", 8*pMin+time.Second, 8*pMin+tc.aEnd, 2*time.Second),
			}))
			pWant(t, per, 416, 2200)
			if truth != 4400 || credit != 2616 {
				t.Fatalf("truth %d credit %d", truth, credit)
			}
		})
	}
}

// Overlap (#1602, case 1). a runs 8m00s to 9m00s. b runs 8m10s to 8m20s and ends first. a's write is readable to b, and
// a started first: b counts a at its own start, though a is still running. Truth 2,600. It was 4,400.
func TestOverlappingSiblingCountsFromItsStart(t *testing.T) {
	credit, truth, per := pScenario(t, "overlap", pCat(pHistory(true, true), []pEv{
		pReq("a2", "a", 8*pMin, 8*pMin+60*time.Second, time.Second),
		pReq("b2", "b", 8*pMin+10*time.Second, 8*pMin+20*time.Second, time.Second),
	}))
	pWant(t, per, 2200, 416)
	if truth != 2600 || credit != 2616 {
		t.Fatalf("truth %d credit %d", truth, credit)
	}
}

// Cache lifetime (#1602, case 2). a wrote the shared prefix at 1 hour at 0m. b (5 minutes) asks at 8m, after its own
// ping at 4m. The store checks a against a's OWN lifetime, 1 hour: a is alive, and b is credited its own turn.
// Truth 400. It was 2,200 (a was checked against b's 5 minutes).
func TestSiblingKeepsItsOwnCacheLifetime(t *testing.T) {
	credit, truth, per := pScenario(t, "cache lifetime", []pEv{
		{id: "a1", th: "a", start: pAt(0), end: pAt(500 * pMs), ttft: pTTFT, oneHour: true},
		{id: "b1", th: "b", start: pAt(time.Second), end: pAt(1500 * pMs), ttft: pTTFT},
		{id: "pb", th: "b", ping: true, start: pAt(4 * pMin), end: pAt(4*pMin + 500*pMs)},
		{id: "b2", th: "b", start: pAt(8 * pMin), end: pAt(8*pMin + 500*pMs), ttft: pTTFT},
	})
	if per["b2"] != 416 || truth != 400 || credit != 416 {
		t.Fatalf("b2 credit %d, truth %d, total %d, want 416, 400, 416", per["b2"], truth, credit)
	}
}

// A 5-minute sibling is dead after 5 minutes: b's ping keeps b's entry, not a's.
func TestFiveMinuteSiblingExpiresAfterFiveMinutes(t *testing.T) {
	_, truth, per := pScenario(t, "5m sibling", []pEv{
		{id: "a1", th: "a", start: pAt(0), end: pAt(500 * pMs), ttft: pTTFT},
		{id: "b1", th: "b", start: pAt(time.Second), end: pAt(1500 * pMs), ttft: pTTFT},
		{id: "pb", th: "b", ping: true, start: pAt(4 * pMin), end: pAt(4*pMin + 500*pMs)},
		{id: "b2", th: "b", start: pAt(8 * pMin), end: pAt(8*pMin + 500*pMs), ttft: pTTFT},
	})
	if truth != 2200 || per["b2"] != 2200 {
		t.Fatalf("b2 credit %d truth %d, want 2,200 for both: a (5m) is dead at 8m", per["b2"], truth)
	}
}

// Restart (#1602, case 3). The sibling store is in SnapshotState. b is pinged at 4m and asks at 6m. a asked at 2m. With no
// restart b sees a and is credited 416 (the control; truth 400). The recorder restarts after a's request ENDED, from a
// snapshot taken after a's end, so a restart-only fix is caught as well as a start-time fix. b still sees a: 416.
// It was 2,200.
func TestRestartKeepsTheSiblings(t *testing.T) {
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
		var snap snapshot.Payload
		restarted := false
		for _, a := range pActions(h, evs) {
			if restart && a.at.Equal(pAt(4*pMin+500*pMs)) && a.ord == 2 {
				h.rec = NewRecorder()
				if res := h.rec.RestoreFrom(snap, 30*time.Second, a.at); !res.Restored {
					t.Fatalf("restore failed: %+v", res)
				}
				h.pings = record.NewPingStore()
				restarted = true
			}
			a.run()
			// The snapshot is taken after a2 ENDED (the action just ran), so it holds a2 under any fix.
			if restart && a.at.Equal(pAt(2*pMin+500*pMs)) && a.ord == 1 {
				var err error
				if snap, err = h.rec.BuildPayload(a.at); err != nil {
					t.Fatal(err)
				}
			}
		}
		if restart && !restarted {
			t.Fatal("the restart step never ran")
		}
		return h.credit["b2"], truth
	}
	if control, truth := run(false); control != 416 || truth != 400 {
		t.Fatalf("control: b2 credit %d truth %d, want 416 and 400", control, truth)
	}
	if got, _ := run(true); got != 416 {
		t.Fatalf("after a restart b2 credit %d, want 416 (it was 2,200: the sibling store was lost)", got)
	}
}

// A sibling whose request failed wrote nothing: it does not count. a is refused (no usage, record dropped) at 8m, b asks
// at 8m10s. b gets no reduction. Without the removal a would count and b would be credited 416.
func TestFailedSiblingDoesNotCount(t *testing.T) {
	evs := pCat(pHistory(true, true), []pEv{
		{id: "a2", th: "a", start: pAt(8 * pMin), end: pAt(8*pMin + time.Second), ttft: pTTFT, fail: true},
		pReq("b2", "a", 8*pMin+10*time.Second, 8*pMin+11*time.Second, pTTFT),
	})
	evs[len(evs)-1].th = "b"
	_, _, per := pScenario(t, "failed sibling", evs)
	if per["b2"] != 2200 {
		t.Fatalf("b2 credit %d, want 2,200: a failed and wrote nothing", per["b2"])
	}
}

// The same for a request answered with a 5xx (Price books none and forgets it).
func TestRejectedSiblingDoesNotCount(t *testing.T) {
	evs := pCat(pHistory(true, true), []pEv{
		{id: "a2", th: "a", start: pAt(8 * pMin), end: pAt(8*pMin + time.Second), ttft: pTTFT, reject: true},
		{id: "b2", th: "b", start: pAt(8*pMin + 10*time.Second), end: pAt(8*pMin + 11*time.Second), ttft: pTTFT},
	})
	_, _, per := pScenario(t, "rejected sibling", evs)
	if per["b2"] != 2200 {
		t.Fatalf("b2 credit %d, want 2,200: a was answered with a 503 and wrote nothing", per["b2"])
	}
}

// A request that fails does not erase the thread's earlier entry: a2 (ok) at 7m, a3 (refused) at 8m. b at 8m10s sees a2.
func TestFailedRequestRestoresTheEarlierEntry(t *testing.T) {
	evs := pCat(pHistory(true, true), []pEv{
		pReq("a2", "a", 7*pMin, 7*pMin+time.Second, pTTFT),
		{id: "a3", th: "a", start: pAt(8 * pMin), end: pAt(8*pMin + time.Second), ttft: pTTFT, fail: true},
		{id: "b2", th: "b", start: pAt(8*pMin + 10*time.Second), end: pAt(8*pMin + 11*time.Second), ttft: pTTFT},
	})
	_, _, per := pScenario(t, "failed request keeps the earlier entry", evs)
	if per["b2"] != 416 {
		t.Fatalf("b2 credit %d, want 416: a2 is still a warm sibling", per["b2"])
	}
}

// The usage overrules the store. b asks 1 s after a, so a is a sibling for b by start order. b's response shows that it
// read only 1,000 tokens of the shared prefix (1,800) and wrote the rest: it really missed, the sibling's write was not
// readable to it. b keeps the credit for what its ping kept alive (1,000). With a read of the whole prefix, the sibling
// counts as before.
func TestUsageOverrulesTheSibling(t *testing.T) {
	run := func(read, write int) int {
		evs := pCat(pHistory(true, true), []pEv{
			pReq("a2", "a", 8*pMin, 8*pMin+5*time.Second, 2*time.Second),
			pReq("b2", "b", 8*pMin+time.Second, 8*pMin+6*time.Second, 2*time.Second),
		})
		pw := pUsage(evs, true)
		pw["b2"] = [3]int{read, write, 0}
		h := newPHost(pw)
		for _, a := range pActions(h, evs) {
			a.run()
		}
		return h.credit["b2"]
	}
	if got := run(1000, 1200); got < 990 || got > 1010 {
		t.Fatalf("b2 credit %d, want about 1,000: b wrote part of the shared prefix, so the sibling reduces nothing", got)
	}
	if got := run(2200, 0); got != 416 {
		t.Fatalf("b2 credit %d, want 416: b read the whole shared prefix, so the sibling counts", got)
	}
	// It reads the shared prefix and writes its own turn: the normal case. The sibling still counts.
	if got := run(1800, 400); got > 50 {
		t.Fatalf("b2 credit %d, want a small figure: b read the shared prefix and wrote only its own turn", got)
	}
}
