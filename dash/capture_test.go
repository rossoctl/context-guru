package dash

import (
	"context"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cachecause"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/internal/testutil/testdb"
)

// TestCaptureDropsRatherThanBlocks is the property that lets the dashboard exist
// at all: with the queue full and the writer wedged, Record must return
// immediately and count the loss. If this ever blocks, enabling observability
// becomes a latency incident.
func TestCaptureDropsRatherThanBlocks(t *testing.T) {
	// The writer must not drain the queue during the burst. A large BatchSize does not do that: the
	// writer still moves each event from the queue into its in-memory batch, so how many drop
	// depended on how often it got the CPU (#1241: 170 of 500 on a 10-core laptop). So hold the
	// writer instead. It writes after every event (BatchSize 1), and a second connection holds an
	// exclusive lock on the file, so the first insert waits on busy_timeout. Then at most 1 event is
	// in the writer and QueueSize are in the queue: everything else must drop, on any machine.
	path := filepath.Join(t.TempDir(), "d.db")
	const queue = 4
	r, err := NewRecorder(Options{DBPath: path, QueueSize: queue, BatchSize: 1, FlushInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			r.Close()
		}
	}()
	lock, err := testdb.Open(t, path).Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock.ExecContext(context.Background(), "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	unlock := func() {
		if lock != nil {
			if _, err := lock.ExecContext(context.Background(), "ROLLBACK"); err != nil {
				t.Logf("release the writer lock: %v (later steps may wait on busy_timeout)", err)
			}
			lock.Close()
			lock = nil
		}
	}
	defer unlock()

	const n = 500
	done := make(chan struct{})
	go func() {
		for i := 0; i < n; i++ {
			r.Record(&Event{SessionID: "s"})
		}
		close(done)
	}()
	awaitSignal(t, "500 Record calls to return (Record must not block on a full queue; capture must never block a request)", done)

	// Release the writer before reading Stats. The read itself would not wait (WAL), but Stats can
	// take a new connection from the pool, and a new connection first runs the DSN's
	// journal_mode(WAL) pragma, which needs a lock: under the lock that took the full 5 s of
	// busy_timeout (measured). The burst is over, so Captured and Dropped no longer change.
	unlock()
	s := r.Stats()
	if s.Captured != n {
		t.Errorf("captured = %d; want %d", s.Captured, n)
	}
	if s.Dropped == 0 {
		t.Fatal("a full queue dropped nothing; either the drop is not counted or the queue grew")
	}
	// With the writer held, only the queue and the one event in the writer's hands survive. Anything
	// more means the queue grew to absorb the burst.
	if want := int64(n - queue - 1); s.Dropped < want {
		t.Errorf("only %d of %d dropped through a depth-%d queue with the writer held, want at least %d; "+
			"is the queue unbounded?", s.Dropped, n, s.QueueCap, want)
	}
	// The drop must be VISIBLE, not merely survived — every other number depends on
	// the viewer knowing coverage was incomplete.
	if s.QueueCap != queue {
		t.Errorf("queue cap = %d; want the configured %d", s.QueueCap, queue)
	}

	// Close: every captured event is now written, counted as dropped, or counted as a write error.
	// None is lost without a count.
	err = r.Close()
	closed = true // before the check: a second Close would panic on close(r.done) and hide err
	if err != nil {
		t.Fatal(err)
	}
	if s := r.Stats(); s.Written+s.Dropped+s.Errors != s.Captured {
		t.Errorf("written %d + dropped %d + errors %d != captured %d: an event was lost without a count",
			s.Written, s.Dropped, s.Errors, s.Captured)
	}
}

func TestCloseDrainsQueuedEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.db")
	r, err := NewRecorder(Options{DBPath: path, QueueSize: 1024,
		BatchSize: 10000, FlushInterval: time.Hour}) // nothing flushes until Close
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		r.Record(mkEvent(int64(1000+i), "s", "m", 100, 90))
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	page, err := db.Requests(Filter{}, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 25 {
		t.Errorf("Close persisted %d of 25 queued events", page.Total)
	}
}

func TestObserveDetectsColdStartOncePerSessionAndModel(t *testing.T) {
	r, err := NewRecorder(Options{DBPath: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	seenSess, seenModel, since := r.Observe("", "s1", "m1", 1000)
	if seenSess || seenModel {
		t.Error("first request for a session+model must report both unseen (cold start)")
	}
	if since != 0 {
		t.Errorf("since = %d on a first request; want 0", since)
	}
	seenSess, seenModel, since = r.Observe("", "s1", "m1", 4000)
	if !seenSess || !seenModel {
		t.Error("second request must report the session and model as seen")
	}
	if since != 3000 {
		t.Errorf("since = %d; want 3000", since)
	}
	// A NEW session on an already-seen model is still a session cold start.
	if s, m, _ := r.Observe("", "s2", "m1", 5000); s || !m {
		t.Errorf("new session on known model: seenSession=%v seenModel=%v; want false,true", s, m)
	}
}

func TestAttributeCacheBuckets(t *testing.T) {
	const ttl = 300_000
	cases := []struct {
		name                   string
		read                   int64
		seenSession, seenModel bool
		sinceMs                int64
		prefixChanged          bool
		want                   string
	}{
		{"a cache read is a hit", 5000, true, true, 1000, false, cachecause.CacheHit},
		{"first request of a session is a cold start", 0, false, true, 0, true, cachecause.CacheColdStart},
		{"first request for a model is a cold start", 0, true, false, 0, true, cachecause.CacheColdStart},
		{"a gap past the TTL is expiry", 0, true, true, ttl + 1, false, cachecause.CacheTTLExpiry},
		{"TTL wins the tie against a changed prefix", 0, true, true, ttl + 1, true, cachecause.CacheTTLExpiry},
		{"a changed prefix inside the TTL is a bust", 0, true, true, 1000, true, cachecause.CachePrefixChange},
		{"otherwise unknown", 0, true, true, 1000, false, cachecause.CacheUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := &Event{CacheRead: tc.read, CacheWrite: 1000}
			e.AttributeCache(tc.seenSession, tc.seenModel, tc.sinceMs, ttl, causeIf(tc.prefixChanged), 0)
			if e.CacheMissReason != tc.want {
				t.Errorf("got %q, want %q", e.CacheMissReason, tc.want)
			}
		})
	}
}

func TestMarkUniqueDedupsByContentKey(t *testing.T) {
	r, err := NewRecorder(Options{DBPath: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// First sighting: all of it is new.
	if got := r.MarkUnique("", "extract", []string{"k1", "k2"}, 200); got != 200 {
		t.Errorf("first sighting = %d; want 200", got)
	}
	// Same compaction re-sent on the next turn: nothing new.
	if got := r.MarkUnique("", "extract", []string{"k1", "k2"}, 200); got != 0 {
		t.Errorf("re-sent compaction = %d; want 0 (this is what stops gross from lying)", got)
	}
	// Half new: proportional attribution.
	if got := r.MarkUnique("", "extract", []string{"k2", "k3"}, 200); got != 100 {
		t.Errorf("half-new = %d; want 100", got)
	}
	// Keys are namespaced per component, so two components stashing the same content
	// each get credit for their own work.
	if got := r.MarkUnique("", "dedup", []string{"k1"}, 50); got != 50 {
		t.Errorf("other component = %d; want 50 (keys must be per-component)", got)
	}
	// No keys at all: count the run once (the Aggregator's rule).
	if got := r.MarkUnique("", "collapse", nil, 70); got != 70 {
		t.Errorf("keyless run = %d; want 70", got)
	}
}

func TestFromTraceMapsPipelineOutcome(t *testing.T) {
	tr := apply.Trace{
		Session: "s1", CacheAware: true, MaxCachedIdx: 3, Messages: 8,
		AttemptedTokens: 400, FrozenTokens: 600,
		Run: &components.RunReport{
			TokensBefore: 1000, TokensAfter: 800,
			Components: []components.Report{
				{Component: "extract", Kind: "offload", TokensBefore: 1000, TokensAfter: 800},
				{Component: "dedup", Kind: "offload", TokensBefore: 800, TokensAfter: 800, Skipped: true},
				{Component: "boom", Kind: "offload", TokensBefore: 800, TokensAfter: 800, Reverted: true},
			},
		},
		Changes: []apply.Change{{Path: "messages.4", BeforeTokens: 200, AfterTokens: 0,
			Before: "big output", After: ""}},
	}
	var e Event
	e.FromTrace(tr, map[string]int{"extract": 150})

	if e.SessionID != "s1" || !e.CacheAware || e.Messages != 8 {
		t.Errorf("header fields wrong: %+v", e)
	}
	if e.TokensBefore != 1000 || e.TokensAfter != 800 || e.Saved() != 200 {
		t.Errorf("token accounting wrong: %d -> %d", e.TokensBefore, e.TokensAfter)
	}
	if e.AttemptedTokens != 400 || e.FrozenTokens != 600 {
		t.Errorf("eligibility wrong: attempted=%d frozen=%d", e.AttemptedTokens, e.FrozenTokens)
	}
	if e.SavedUnique != 150 {
		t.Errorf("unique saved = %d; want the deduped 150, not the gross 200", e.SavedUnique)
	}
	if e.Reverts != 1 {
		t.Errorf("reverts = %d; want 1", e.Reverts)
	}
	if len(e.Components) != 3 {
		t.Fatalf("component rows = %d; want 3", len(e.Components))
	}
	if !e.Components[0].Acted || !e.Components[0].Mutated {
		t.Error("the acting component was not marked acted+mutated")
	}
	if e.Components[1].Mutated || !e.Components[1].Skipped {
		t.Error("a skipped component must not be marked mutated")
	}
	if e.Components[2].Mutated {
		t.Error("a reverted component must not be marked mutated")
	}
	if len(e.Content) != 1 || e.Content[0].Path != "messages.4" {
		t.Errorf("content not carried: %+v", e.Content)
	}
	if e.UncompressedReason != "" {
		t.Errorf("a request that saved tokens must have no uncompressed reason, got %q", e.UncompressedReason)
	}
}

func TestUncompressedReasonBuckets(t *testing.T) {
	cases := []struct {
		name string
		tr   apply.Trace
		// tools is Meta.Tools, filled before FromTrace on the real path. It is what splits
		// "nothing mutated" into a request that COULD not carry a tool_result and one that
		// could and held nothing any component recognised.
		tools int
		want  string
	}{
		{"bypassed", apply.Trace{Bypassed: true}, 0, ReasonBypassed},
		{"no run", apply.Trace{}, 0, ReasonNoMessages},
		{"no messages", apply.Trace{Messages: 0, Run: &components.RunReport{}}, 0, ReasonNoMessages},
		// Nothing mutated, and the request declared no tools — so it cannot have carried a
		// tool_result, which is the only content any deployed component rewrites. This used to
		// be reported as ReasonBelowTrigger, which named a mechanism that is not consulted in
		// the decision at all; see the constants for what that label cost.
		{"no tool output", apply.Trace{Messages: 3, Run: &components.RunReport{
			TokensBefore: 100, TokensAfter: 100,
			Components: []components.Report{{Component: "extract", Skipped: true}},
		}}, 0, ReasonNoToolOutput},
		{"tools present, no candidate", apply.Trace{Messages: 3, Run: &components.RunReport{
			TokensBefore: 100, TokensAfter: 100,
			Components: []components.Report{{Component: "extract", Skipped: true}},
		}}, 12, ReasonNoCandidate},
		{"all frozen", apply.Trace{Messages: 3, CacheAware: true, AttemptedTokens: 0,
			Run: &components.RunReport{TokensBefore: 100, TokensAfter: 100,
				Components: []components.Report{{Component: "extract"}}}}, 0, ReasonAllFrozen},
		{"all reverted", apply.Trace{Messages: 3, Run: &components.RunReport{
			TokensBefore: 100, TokensAfter: 100,
			Components: []components.Report{{Component: "extract", Reverted: true}},
		}}, 0, ReasonReverted},
		{"ran, found nothing", apply.Trace{Messages: 3, AttemptedTokens: 100,
			Run: &components.RunReport{TokensBefore: 100, TokensAfter: 100,
				Components: []components.Report{{Component: "extract"}}}}, 0, ReasonNoSavings},
		{"compacted", apply.Trace{Messages: 3, AttemptedTokens: 100,
			Run: &components.RunReport{TokensBefore: 100, TokensAfter: 50,
				Components: []components.Report{{Component: "extract", TokensBefore: 100, TokensAfter: 50}}}}, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var e Event
			e.Tools = tc.tools
			e.FromTrace(tc.tr, nil)
			if e.UncompressedReason != tc.want {
				t.Errorf("reason = %q; want %q", e.UncompressedReason, tc.want)
			}
		})
	}
}

func TestPriceNeverReportsUnknownCostAsFree(t *testing.T) {
	p := modelinfo.Price{Input: 2e-06, Output: 1e-05, CacheRead: 2e-07, CacheWrite: 2.5e-06}

	// Complete accounting: the cost. Price books no saving of ours (the accountant library does, in
	// PriceMode), so the baseline is the cost.
	e := &Event{TokensBefore: 1000, TokensAfter: 800, SavedUnique: 200, FreshInput: 10,
		CacheRead: 5000, CacheWrite: 500, OutputTokens: 100}
	e.Price(p, true)
	if e.TokenAccounting != AccountingComplete {
		t.Errorf("accounting = %q; want complete", e.TokenAccounting)
	}
	// Compare with a tolerance, not ==. Price.Cost is a sum of four products, and
	// Go PERMITS the compiler to contract `x*y + z` into a fused multiply-add (FMA),
	// which rounds once instead of twice. Whether it does so differs between the two
	// evaluations here — the test's literal arguments fold differently from the
	// struct-field loads inside Price — so on arm64 the two mathematically identical
	// sums land one bit apart (0.00327 vs 0.0032700000000000003) and an exact
	// comparison fails. amd64 has no FMA contraction for this shape, so CI is green
	// and the failure only appears on Apple Silicon. The property under test is the
	// accounting, which a 1-ULP difference does not affect.
	const eps = 1e-12
	wantCost := p.Cost(10, 5000, 500, 100)
	if math.Abs(e.CostUSD-wantCost) > eps {
		t.Errorf("cost = %v; want %v", e.CostUSD, wantCost)
	}
	if e.BaselineCostUSD != e.CostUSD {
		t.Errorf("baseline = %v; want the cost %v: Price books no saving", e.BaselineCostUSD, e.CostUSD)
	}

	// No usage data: partial, and NOT priced — a cost we cannot compute must read as
	// unknown, never as zero.
	e2 := &Event{TokensBefore: 1000, TokensAfter: 800}
	e2.Price(p, false)
	if e2.TokenAccounting != AccountingPartial {
		t.Errorf("accounting = %q; want partial", e2.TokenAccounting)
	}
	if e2.CostUSD != 0 || e2.BaselineCostUSD != 0 {
		t.Error("an unpriceable request must leave costs at zero AND be flagged, not be priced")
	}

	// No pricing table and no content either: missing.
	e3 := &Event{}
	e3.Price(modelinfo.Price{}, true)
	if e3.TokenAccounting != AccountingMissing {
		t.Errorf("accounting = %q; want missing", e3.TokenAccounting)
	}
}

func TestAgentClassification(t *testing.T) {
	cases := map[string]string{
		"claude-cli/2.0.14 (external, cli)": "claude-cli",
		"claude-code/1.2.3":                 "claude-code",
		"codex_cli_rs/0.4.0":                "codex",
		"Gemini-CLI/1.0":                    "gemini-cli",
		"":                                  "unknown",
		"curl/8.5.0":                        "curl",
		"codex_exec/0.160.1":                "codex",
		// Bob's real User-Agents, seen live 2026-11-02 (IDE 2.3.0, Bob Shell 2.2.1).
		"IBM Bob/2.3.0": "bob",
		"ai-sdk/openai-compatible/3.0.36 ai-sdk/provider-utils/5.0.29 runtime/node.js/v24.15.0 IBM Bob/2.3.0": "bob",
		"bob-shell/2.2.1": "bob",
		"SomeVeryLongUnknownAgentNameWithNoDelimiterAtAllThatKeepsGoingForever": "someverylongunknownagentnamewith",
	}
	for ua, want := range cases {
		if got := agent.IdentifyUserAgent(ua).Label; got != want {
			t.Errorf("IdentifyUserAgent(%q).Label = %q; want %q", ua, got, want)
		}
	}
}

// TestConcurrentCaptureIsRaceFree drives every shared structure at once. Run under
// -race, this is the mandatory check on the capture path.
func TestConcurrentCaptureIsRaceFree(t *testing.T) {
	r, err := NewRecorder(Options{DBPath: ":memory:", QueueSize: 256, BatchSize: 16,
		FlushInterval: 2 * time.Millisecond, CaptureContent: true, ContentCap: 1024})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				e := mkEvent(int64(1000+i), "sess", "model", 1000, 900)
				e.Content = []ContentRow{{Path: "messages.1", Before: "before", After: "after"}}
				r.Observe("", e.SessionID, e.Model, e.TS)
				r.MarkUnique("", "extract", []string{"k1", "k2"}, 100)
				r.Record(e)
				if i%20 == 0 {
					_ = r.Stats()
				}
			}
		}(g)
	}
	// Concurrent readers, racing the writer's commits.
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				if _, err := r.DB().Overview(Filter{}); err != nil {
					t.Errorf("Overview during concurrent writes: %v", err)
					return
				}
				if _, err := r.DB().Requests(Filter{}, 0, 10); err != nil {
					t.Errorf("Requests during concurrent writes: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

// A declined rebuild forwards the original body (#1179): the event books no saving and no component acted.
func TestFromTraceBooksNoSavingWhenTheRebuildIsDeclined(t *testing.T) {
	tr := apply.Trace{
		Messages: 3, AttemptedTokens: 1000, Declined: true,
		Run: &components.RunReport{
			TokensBefore: 1000, TokensAfter: 100,
			Components: []components.Report{{Component: "cache_aware_summarizer", Kind: "offload", TokensBefore: 1000, TokensAfter: 100}},
		},
	}
	var e Event
	e.FromTrace(tr, map[string]int{"cache_aware_summarizer": 900})
	if e.TokensAfter != 1000 || e.SavedUnique != 0 || e.AttemptedTokens != 0 {
		t.Fatalf("tokens after %d, saved unique %d, attempted %d: want 1000, 0, 0", e.TokensAfter, e.SavedUnique, e.AttemptedTokens)
	}
	c := e.Components[0]
	if c.SavedGross != 0 || c.SavedUnique != 0 || c.Acted || c.Mutated {
		t.Fatalf("component row = %+v, want no saving, not acted, not mutated", c)
	}
}
