package proxy

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/dash"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

func rewriteOp(change string, at, before, after int) accountant.Operation {
	return accountant.Operation{Kind: accountant.KindRewrite, Operator: "context-guru.mask", ChangeID: change,
		At:         accountant.Position{Section: accountant.SectionMessages, Index: at},
		SizeBefore: accountant.Size{Bytes: before}, SizeAfter: accountant.Size{Bytes: after}}
}

// msg builds one message element and its byte length as hashed.
func msg(role, text string) (string, int) {
	s := fmt.Sprintf(`{"role":%q,"content":%q}`, role, text)
	return s, len(s)
}

func body(msgs ...string) []byte { return []byte(`{"messages":[` + strings.Join(msgs, ",") + `]}`) }

var accFacts = accountant.EntryFacts{TTL: 5 * time.Minute, Lifetime: accountant.LifetimeExact}

type accRun struct {
	s  *savingsTracker
	th accountant.Thread
}

func (c accRun) do(n int, client, fwd []byte, usage Usage, ops ...accountant.Operation) accountant.Result {
	meta := accountant.RequestMeta{RequestID: fmt.Sprint("r", n), Session: "s", At: time.Unix(int64(1000+n*10), 0), Billing: accountant.Billing{Mode: accountant.BillingAPI}}
	r := c.s.begin(meta, client)
	c.s.end(r, c.th, fwd, ops, accFacts)
	return c.s.compute(r, usage)
}

func countChange(res accountant.Result, id string) (n int, saved int) {
	for _, o := range res.Ops {
		if o.ChangeID == id {
			n++
			saved += o.Saved.Input + o.Saved.CacheWrite5m + o.Saved.CacheWrite1h + o.Saved.CacheRead
		}
	}
	return
}

func TestSavings_ReplayedChangeIsPricedOnce(t *testing.T) {
	c := accRun{newSavingsTracker(), accountant.Thread{ID: "main"}}
	big, nBig := msg("user", strings.Repeat("tool result ", 400))
	small, nSmall := msg("user", "[masked]")
	m0, _ := msg("user", "first")
	m2, _ := msg("assistant", "answer")
	client, fwd := body(m0, big, m2), body(m0, small, m2)
	usage := Usage{FreshInput: 10, CacheRead: 100}
	const id = "cg:mask:a1"

	// (a) first request: reported and priced.
	res := c.do(1, client, fwd, usage, rewriteOp(id, 1, nBig, nSmall))
	if len(res.Checks) != 0 {
		t.Fatalf("checks = %+v", res.Checks)
	}
	if n, _ := countChange(res, id); n != 1 {
		t.Fatalf("first request priced %d times, want 1", n)
	}

	// (b) the change is reported again while active: it is added, and the library prices it once.
	client2 := body(m0, big, m2, mustMsg("user", "next"))
	fwd2 := body(m0, small, m2, mustMsg("user", "next"))
	req := c.s.begin(accountant.RequestMeta{RequestID: "r2", Session: "s", At: time.Unix(1020, 0), Billing: accountant.Billing{Mode: accountant.BillingAPI}}, client2)
	c.s.end(req, c.th, fwd2, []accountant.Operation{rewriteOp(id, 1, nBig, nSmall)}, accFacts)
	res = c.s.compute(req, usage)
	if len(res.Checks) != 0 {
		t.Fatalf("checks = %+v (unique_change must not fire)", res.Checks)
	}
	if n, _ := countChange(res, id); n != 1 {
		t.Fatalf("replayed change priced %d times, want 1", n)
	}
	once := 0
	for _, o := range res.Ops {
		if o.ChangeID == id {
			once++
		}
	}
	if once != 1 {
		t.Fatalf("res.Ops holds the change %d times, want 1", once)
	}
}

func mustMsg(role, text string) string { s, _ := msg(role, text); return s }

func TestSavings_ReReportsAfterChangeEnded(t *testing.T) {
	c := accRun{newSavingsTracker(), accountant.Thread{ID: "main"}}
	big, nBig := msg("user", strings.Repeat("tool result ", 400))
	small, nSmall := msg("user", "[masked]")
	m0, _ := msg("user", "first")
	m2, _ := msg("assistant", "answer")
	usage := Usage{FreshInput: 10, CacheRead: 100}
	const id = "cg:mask:a1"

	c.do(1, body(m0, big, m2), body(m0, small, m2), usage, rewriteOp(id, 1, nBig, nSmall))

	// The client edits message 0 (at or before the change): the library ends the change.
	m0b, _ := msg("user", "first, edited")
	c.do(2, body(m0b, big, m2), body(m0b, big, m2), usage)

	// Request 3 reports the same ChangeID again: it is added and priced (no filter).
	req := c.s.begin(accountant.RequestMeta{RequestID: "r3", Session: "s", At: time.Unix(1030, 0), Billing: accountant.Billing{Mode: accountant.BillingAPI}}, body(m0b, big, m2))
	c.s.end(req, c.th, body(m0b, small, m2), []accountant.Operation{rewriteOp(id, 1, nBig, nSmall)}, accFacts)
	res := c.s.compute(req, usage)
	if len(res.Checks) != 0 {
		t.Fatalf("checks = %+v", res.Checks)
	}
	n, saved := countChange(res, id)
	if n != 1 || saved == 0 {
		t.Fatalf("re-reported change: priced %d times, saved %d tokens; want 1 and non-zero", n, saved)
	}
}

// TestSavings_RespelledModelDoesNotBookAModelChangeBreak pins context-guru#1913's second
// behavior change: filling RequestMeta.ModelKey makes the library compare models by key, not
// by the raw id (accountant v0.34.0, RequestMeta.modelID(), modelChangeBreak). A gateway id and
// a dated id of the same model share a key, so a thread that respells its model id between
// requests no longer books a model-change break (InBaseline, Cause "model_changed"): the break
// still fires (the change ended), but it is charged plainly, the same as
// TestRow1WithNoModelChangeIsStillCharged in accountant's own modelswitch_test.go.
func TestSavings_RespelledModelDoesNotBookAModelChangeBreak(t *testing.T) {
	c := accRun{newSavingsTracker(), accountant.Thread{ID: "main"}}
	big, nBig := msg("user", strings.Repeat("tool result ", 400))
	small, nSmall := msg("user", "[masked]")
	m0, _ := msg("user", "first")
	m2, _ := msg("assistant", "answer")
	usage := Usage{FreshInput: 10, CacheRead: 100}
	const id = "cg:mask:a1"

	model1, model2 := "aws/claude-sonnet-4-5", "claude-sonnet-4-5-20250929"
	if accrec.ModelKey(model1) != accrec.ModelKey(model2) || accrec.ModelKey(model1) == "" {
		t.Fatalf("precondition: model1/model2 must share one non-empty key, got %q/%q",
			accrec.ModelKey(model1), accrec.ModelKey(model2))
	}

	// Request 1 warms the cache: the host masks messages[1], and the respelled model (below)
	// shares its ModelKey.
	req1 := c.s.begin(accountant.RequestMeta{RequestID: "r1", Session: "s", Model: model1, ModelKey: accrec.ModelKey(model1),
		At: time.Unix(1000, 0), Billing: accountant.Billing{Mode: accountant.BillingAPI}}, body(m0, big, m2))
	c.s.end(req1, c.th, body(m0, small, m2), []accountant.Operation{rewriteOp(id, 1, nBig, nSmall)}, accFacts)
	if res := c.s.compute(req1, usage); len(res.Checks) != 0 {
		t.Fatalf("first request checks = %+v", res.Checks)
	}

	// Request 2 respells the model id and does not replay the mask: the change ended, so the
	// forwarded body differs from the previous print at messages[1] (a row-1 break).
	req2 := c.s.begin(accountant.RequestMeta{RequestID: "r2", Session: "s", Model: model2, ModelKey: accrec.ModelKey(model2),
		At: time.Unix(1010, 0), Billing: accountant.Billing{Mode: accountant.BillingAPI}}, body(m0, big, m2))
	c.s.end(req2, c.th, body(m0, big, m2), nil, accFacts)
	// The mask stopped, so the forwarded body is now the full (unmasked) one: most of it is fresh,
	// not read from cache, matching the real bytes forwarded.
	res2 := c.s.compute(req2, Usage{FreshInput: int64(nBig), CacheRead: 10})
	if len(res2.Checks) != 0 {
		t.Fatalf("second request checks = %+v, want none", res2.Checks)
	}

	var br *accountant.CacheEffect
	for i := range res2.CacheEffects {
		if res2.CacheEffects[i].Kind == accountant.EffectBreak {
			br = &res2.CacheEffects[i]
		}
	}
	if br == nil {
		t.Fatalf("no break on the respell request, want one (the ended change): %+v", res2.CacheEffects)
	}
	if br.Cause == accountant.CauseModelChanged {
		t.Fatalf("break %+v: a respelled model id booked a model-change break, want no model-change cause", br)
	}
	if br.InBaseline {
		t.Fatalf("break %+v: a respelled model id put the break in the baseline, want it charged plainly", br)
	}
}

func TestSavings_DryRunAndNonRewriteAlwaysAdded(t *testing.T) {
	c := accRun{newSavingsTracker(), accountant.Thread{ID: "main"}}
	big, nBig := msg("user", strings.Repeat("x", 2000))
	small, nSmall := msg("user", "y")
	usage := Usage{FreshInput: 10}
	c.do(1, body(big), body(small), usage, rewriteOp("c1", 0, nBig, nSmall))
	dry := rewriteOp("c1", 0, nBig, nSmall)
	dry.DryRun = true
	spend := accountant.Operation{Kind: accountant.KindSpend, ChangeID: "c1"}
	req := c.s.begin(accountant.RequestMeta{RequestID: "r2", Session: "s", At: time.Unix(1020, 0)}, body(big))
	c.s.end(req, c.th, body(big), []accountant.Operation{dry, spend}, accFacts)
	res := c.s.compute(req, Usage{FreshInput: 10})
	dryOps := 0
	for _, o := range res.Ops {
		if o.DryRun {
			dryOps++
		}
	}
	if len(res.Ops) < 2 || dryOps != 1 {
		t.Fatalf("both reported operations must be priced, the dry run marked: ops=%d dry=%d", len(res.Ops), dryOps)
	}
}

func TestSavings_ConcurrentRequests(t *testing.T) {
	s := newSavingsTracker()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var fresh, recomputed int
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			b := body(mustMsg("user", "x"))
			r := s.begin(accountant.RequestMeta{RequestID: fmt.Sprint("r", i), Session: "s", At: time.Now(), Billing: accountant.Billing{Mode: accountant.BillingAPI}}, b)
			s.end(r, accountant.Thread{ID: "main"}, b, nil, accFacts)
			res := s.compute(r, Usage{FreshInput: 5})
			mu.Lock()
			defer mu.Unlock()
			if res.Recomputed {
				recomputed++
			} else {
				fresh++
			}
		}(i)
	}
	wg.Wait()
	if fresh < 1 {
		t.Fatalf("fresh = %d, recomputed = %d; want at least one non-recomputed result", fresh, recomputed)
	}
}

// M2: a ChangeID that changes between turns for the same rewrite (an earlier component started or
// stopped acting) used to leave the old change active and report the new one: the library priced
// both, twice the real saving. The sum check caught it, and PriceMode fell back to the legacy
// figures with reason check_sum, so no inflated override was stored.
//
// Accountant v0.34.0 (#263, "supersede an active change by claim when the ChangeID form changes")
// fixes this at the source: withReported now replaces the old-form active change with the new one
// when both claim the same span, so the library prices the change once, not twice. The sum check no
// longer fires on this scenario, and PriceMode stores the real accountant figures directly, with no
// fallback. This test now pins that fixed behavior: no double count, no fallback, no inflated
// override. See the PR for #1913 for the inherited-bump note.
func TestSavings_ChangedChangeIDDoubleCountIsSuperseded(t *testing.T) {
	c := accRun{newSavingsTracker(), accountant.Thread{ID: "main"}}
	big, nBig := msg("user", strings.Repeat("tool result ", 400))
	small, nSmall := msg("user", "[masked]")
	m0, _ := msg("user", "first")
	m2, _ := msg("assistant", "answer")
	usage := Usage{FreshInput: 10, CacheRead: 100}
	r1 := c.do(1, body(m0, big, m2), body(m0, small, m2), usage, rewriteOp("cg:mask:1:h1", 1, nBig, nSmall))
	if len(r1.Checks) != 0 {
		t.Fatalf("first request checks = %+v", r1.Checks)
	}
	next := mustMsg("user", "next")
	r2 := c.do(2, body(m0, big, m2, next), body(m0, small, m2, next), usage, rewriteOp("cg:mask:1:h2", 1, nBig, nSmall))
	n1, _ := countChange(r2, "cg:mask:1:h1")
	n2, _ := countChange(r2, "cg:mask:1:h2")
	if n1 != 0 || n2 != 1 {
		t.Fatalf("h1 priced %d, h2 priced %d, want h1 superseded (0) and h2 priced once (1)", n1, n2)
	}
	for _, ch := range r2.Checks {
		if ch.Check == "sum" {
			t.Fatalf("the sum check must not fire now that the library supersedes by claim: %+v", r2.Checks)
		}
	}
	e := &dash.Event{Model: "m", FreshInput: 100, CacheRead: 1000, OutputTokens: 1, TokensBefore: 100000,
		Components: []dash.CompRow{{Component: "mask", Acted: true, Mutated: true, SavedGross: 10, SavedUnique: 10}}}
	e.SetAccountant(r2)
	e.PriceMode(accPrice, true)
	if fb := e.AccountantFallback(); fb != "" {
		t.Fatalf("fallback = %q, want none: the library no longer double-counts this change", fb)
	}
}

var accPrice = modelinfo.Price{Input: 3e-6, CacheWrite: 3.75e-6, CacheRead: 0.3e-6, Output: 15e-6}

// The client moves its cache mark to the newest message every turn, as Claude Code does. A change made on turn 1
// and replayed on turns 2 and 3 sits inside what the provider keeps reading, so on a hot turn it is priced at
// the READ tier. With the mark in the hash, the previous message looked edited every turn, the library found
// no common prefix, and the replay was priced at the WRITE tier: the booked saving grew each turn while the
// real one did not (context-guru#768 B1: 2.0x, 2.9x, 3.7x on turns 2 to 4).
func TestSavings_AMovingCacheMarkDoesNotRepriceAReplayAtTheWriteRate(t *testing.T) {
	c := accRun{newSavingsTracker(), accountant.Thread{ID: "main"}}
	const id = "cg:mask:mm"
	big, nBig := msg("user", strings.Repeat("tool result ", 400))
	small, nSmall := msg("user", "[masked]")
	// withMark puts the mark on a message's single text block.
	withMark := func(text string) string {
		return fmt.Sprintf(`{"role":"assistant","content":[{"type":"text","text":%q,"cache_control":{"type":"ephemeral"}}]}`, text)
	}
	plain := func(text string) string {
		return fmt.Sprintf(`{"role":"assistant","content":[{"type":"text","text":%q}]}`, text)
	}
	m0 := mustMsg("user", "first")
	op := rewriteOp(id, 1, nBig, nSmall)

	// turn 1: the mark is on message 2. Nothing cached before it.
	c.do(1, body(m0, big, withMark("a")), body(m0, small, withMark("a")), Usage{CacheWrite: 100}, op)
	// turn 2 and 3: the mark moves to the newest message. The text of the earlier ones did not change.
	c.do(2, body(m0, big, plain("a"), withMark("b")), body(m0, small, plain("a"), withMark("b")),
		Usage{CacheRead: 100, CacheWrite: 10}, op)
	res := c.do(3, body(m0, big, plain("a"), plain("b"), withMark("c")), body(m0, small, plain("a"), plain("b"), withMark("c")),
		Usage{CacheRead: 110, CacheWrite: 10}, op)

	var got *accountant.PricedOp
	for i := range res.Ops {
		if res.Ops[i].ChangeID == id {
			got = &res.Ops[i]
		}
	}
	if got == nil {
		t.Fatalf("the replayed change is not priced: %+v", res.Ops)
	}
	if got.Saved.CacheWrite5m != 0 || got.Saved.Input != 0 || got.Saved.CacheRead == 0 {
		t.Fatalf("turn 3 priced the replay at %+v, want the read tier (the provider read it)", got.Saved)
	}
	// The mark moved; the text did not. A hash that includes the mark reads that as an edit and the
	// library reports a cache break that never happened.
	for _, e := range res.CacheEffects {
		if e.Kind == accountant.EffectBreak {
			t.Fatalf("turn 3 reports a cache break %+v: the moving mark was read as an edit", e)
		}
	}
}

// The library asks the host to wrap Compute, and the repo's rule is to fail open (context-guru#768, major 1).
// A panic in Compute used to unwind through finish and lose the request's log line and its dashboard row.
// computeSafe turns it into "no result": the request is recorded with no saving. A nil request is a panic the
// test can cause on purpose; the real library has none that anyone has triggered.
func TestComputeSafeTurnsAPanicIntoNoResult(t *testing.T) {
	s := newSavingsTracker()
	if _, ok := s.computeSafe(nil, Usage{CacheRead: 10}); ok {
		t.Fatal("a panic in Compute was reported as a result")
	}
	// A real request still prices, through the same wrapper.
	c := accRun{s, accountant.Thread{ID: "main"}}
	m0 := mustMsg("user", "hi")
	req := c.s.begin(accountant.RequestMeta{RequestID: "r1", Session: "s", At: time.Unix(1000, 0),
		Billing: accountant.Billing{Mode: accountant.BillingAPI}}, body(m0))
	c.s.end(req, c.th, body(m0), nil, accFacts)
	res, ok := c.s.computeSafe(req, Usage{FreshInput: 10, CacheWrite: 100})
	if !ok || res.Phase == "" {
		t.Fatalf("a normal request did not price through computeSafe: ok=%v phase=%q", ok, res.Phase)
	}
}

// A summary splices away messages and one of them carries the client's cache mark. The splice's SizeBefore is the
// wire size (marks included), and the library compares it with the client span's bytes to guess whether the splice
// saw the original (sawOriginal). If the Body's byte table leaves the marks out while Pos.Bytes keeps them, the
// byte counts disagree and the library fails a check (conservation here: its client token total is built from
// mark-free bytes, the operations' deltas from wire bytes): the request books no saving (review of #893, finding 2).
func TestSavings_ASpliceOverAMarkedMessageKeepsTheSumCheck(t *testing.T) {
	c := accRun{newSavingsTracker(), accountant.Thread{ID: "main"}}
	long := strings.Repeat("tool result ", 300)
	m0, n0 := msg("user", long)
	m1, n1 := msg("assistant", long)
	masked, nMasked := msg("assistant", "[masked]")
	m2raw := fmt.Sprintf(`{"role":"user","content":[{"type":"text","text":%q,"cache_control":{"type":"ephemeral"}}]}`, long)
	n2 := len(m2raw)
	m3, _ := msg("assistant", "answer")
	sum, nSum := msg("user", "[summary]")

	// Request 1: a mask reduces message 1.
	c.do(1, body(m0, m1, m2raw, m3), body(m0, masked, m2raw, m3), Usage{CacheWrite: 1800},
		rewriteOp("cg:mask:a", 1, n1, nMasked))
	// Request 2: a summary replaces messages 0 to 2 with one. Its SizeBefore counts the wire bytes of those
	// three messages as the pipeline saw them: message 1 is already masked.
	splice := accountant.Operation{Kind: accountant.KindRewrite, Operator: "context-guru.summarize", ChangeID: "cg:sum:a",
		At:         accountant.Position{Section: accountant.SectionMessages, Index: 0},
		SizeBefore: accountant.Size{Bytes: n0 + nMasked + n2}, SizeAfter: accountant.Size{Bytes: nSum},
		MessageSplice: &accountant.MessageSplice{At: 0, Removed: 3, Inserted: 1}}
	res := c.do(2, body(m0, m1, m2raw, m3), body(sum, m3), Usage{CacheWrite: 30}, splice)
	for _, ch := range res.Checks {
		t.Errorf("check %s failed: %+v", ch.Check, ch)
	}
}

// R53 (issue 702): two overlapping requests of ONE thread, each reporting its own operation on different content
// (message 1 and message 3). Both are begun and ended before either is computed. Each EndRequest that reports a
// change bumps the ThreadState version, so A starts at version 1 and B at version 2. A's Compute always sees a
// moved version. B's does only when A's Compute replaced the state first, so the test asserts nothing on Recomputed. Both forwarded bodies carry both masks: the library ends a change that the forwarded body does not hold, so a
// body without the other request's mask would end that change in whichever Compute ran second (library rule, not a
// proxy bug). No operation may be lost or priced twice: each ChangeID is priced once in the result of the request that reported it, the sum check (R15, spec 6.5) must not
// fire, and the thread keeps both changes. The Computes run in goroutines so -race sees the Tracker's locking.
func TestSavings_TwoParallelRequestsOfOneThreadLoseNoOperation(t *testing.T) {
	big1, nBig1 := msg("user", strings.Repeat("tool result one ", 400))
	big3, nBig3 := msg("user", strings.Repeat("tool result three ", 400))
	small, nSmall := msg("user", "[masked]")
	m0, m2, m4 := mustMsg("user", "first"), mustMsg("assistant", "answer"), mustMsg("user", "last")
	client := body(m0, big1, m2, big3, m4)
	// usage is about 1 token per 4 bytes of the forwarded body, which the ratio_range check expects.
	usageFor := func(fwd []byte) Usage { return Usage{FreshInput: 10, CacheRead: int64(len(fwd)/4 - 10)} }
	const idA, idB = "cg:mask:A", "cg:mask:B"

	for round := 0; round < 50; round++ {
		s := newSavingsTracker()
		th := accountant.Thread{ID: "main"}
		meta := func(id string, sec int64) accountant.RequestMeta {
			return accountant.RequestMeta{RequestID: id, Session: "s", At: time.Unix(1000+sec, 0), Billing: accountant.Billing{Mode: accountant.BillingAPI}}
		}
		rA := s.begin(meta("A", 0), client)
		rB := s.begin(meta("B", 1), client)
		fwdA, fwdB := body(m0, small, m2, small, m4), body(m0, small, m2, small, m4)
		s.end(rA, th, fwdA, []accountant.Operation{rewriteOp(idA, 1, nBig1, nSmall)}, accFacts)
		s.end(rB, th, fwdB, []accountant.Operation{rewriteOp(idB, 3, nBig3, nSmall)}, accFacts)

		var resA, resB accountant.Result
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); resA = s.compute(rA, usageFor(fwdA)) }()
		go func() { defer wg.Done(); resB = s.compute(rB, usageFor(fwdB)) }()
		wg.Wait()

		for name, r := range map[string]accountant.Result{"A": resA, "B": resB} {
			for _, c := range r.Checks {
				if c.Check == "sum" || c.Check == "conservation" || c.Check == "unique_change" {
					t.Fatalf("round %d request %s: check %+v (the sum over operators must hold)", round, name, c)
				}
			}
			for _, id := range []string{idA, idB} {
				if n, _ := countChange(r, id); n > 1 {
					t.Fatalf("round %d request %s: %s priced %d times", round, name, id, n)
				}
			}
		}
		// No operation is lost: each request prices the one it reported, with a saving.
		if n, saved := countChange(resA, idA); n != 1 || saved <= 0 {
			t.Fatalf("round %d: request A prices %s %d times, saved %d", round, idA, n, saved)
		}
		if n, saved := countChange(resB, idB); n != 1 || saved <= 0 {
			t.Fatalf("round %d: request B prices %s %d times, saved %d; B=%+v A=%+v", round, idB, n, saved, resB, resA)
		}
		// The thread keeps both changes: a later request that reports nothing carries both, once each.
		rC := s.begin(meta("C", 100), client)
		s.end(rC, th, fwdB, nil, accFacts)
		resC := s.compute(rC, usageFor(fwdB))
		for _, id := range []string{idA, idB} {
			if n, _ := countChange(resC, id); n != 1 {
				t.Fatalf("round %d: follow-up lost or doubled %s (priced %d times); checks=%+v", round, id, n, resC.Checks)
			}
		}
		for _, c := range resC.Checks {
			if c.Check == "sum" || c.Check == "unique_change" {
				t.Fatalf("round %d: follow-up check %+v", round, c)
			}
		}
	}
}
