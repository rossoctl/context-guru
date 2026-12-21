package accrec

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/record"
	"github.com/rossoctl/accountant/host/snapshot"
	"github.com/rossoctl/context-guru/accwire"
)

func recMsg(role, text string) (string, int) {
	s := fmt.Sprintf(`{"role":%q,"content":%q}`, role, text)
	return s, len(s)
}

func recBody(msgs ...string) []byte { return []byte(`{"messages":[` + strings.Join(msgs, ",") + `]}`) }

var recFacts = accountant.EntryFacts{TTL: 5 * time.Minute, Lifetime: accountant.LifetimeExact}

func recMeta(n int, session string) accountant.RequestMeta {
	return accountant.RequestMeta{RequestID: fmt.Sprint("r", n), Session: session, At: time.Unix(int64(1000+n*10), 0),
		Billing: accountant.Billing{Mode: accountant.BillingAPI}}
}

// one request that masks a big message: it books a saving.
func recOneRequest(r *Recorder, n int, th accountant.Thread) *accountant.Request {
	big, nBig := recMsg("user", strings.Repeat("tool result ", 400))
	small, nSmall := recMsg("user", "[masked]")
	m0, _ := recMsg("user", "first")
	m2, _ := recMsg("assistant", "answer")
	op := accountant.Operation{Kind: accountant.KindRewrite, Operator: "context-guru.mask", ChangeID: "cg:mask:a1",
		At:         accountant.Position{Section: accountant.SectionMessages, Index: 1},
		SizeBefore: accountant.Size{Bytes: nBig}, SizeAfter: accountant.Size{Bytes: nSmall}}
	req := r.Begin(recMeta(n, "s"), recBody(m0, big, m2))
	r.End(req, th, recBody(m0, small, m2), []accountant.Operation{op}, recFacts)
	return req
}

func mustRecMsg(role, text string) string { s, _ := recMsg(role, text); return s }

func TestThreadOfCarriesTheParent(t *testing.T) {
	if got := ThreadOf("a", "p", true); got.ID != ThreadID("a") || got.Parent != ThreadID("p") {
		t.Fatalf("%+v", got)
	}
	if got := ThreadOf("a", "p", false); got.Parent != "" {
		t.Fatalf("parent %q set without hasParent", got.Parent)
	}
}

func TestPrice(t *testing.T) {
	usage := Usage{FreshInput: 10, CacheRead: 100}
	t.Run("prices and spends the ping facts", func(t *testing.T) {
		r, pings := NewRecorder(), record.NewPingStore()
		pings.Put(record.PingKey("s", "main"), accountant.PingFacts{PingWindow: "w1"}, time.Time{})
		req := recOneRequest(r, 1, ThreadOf("main", "", false))
		lowered := 0
		out := r.Price(req, PriceIn{Status: 200, Rounds: 1, Usage: usage, BeforeCompute: func() { lowered++ },
			Session: "s", Thread: "main", PingWindow: "w1", Pings: pings})
		if !out.Priced || out.NoResult != "" || lowered != 1 {
			t.Fatalf("priced=%v noResult=%q beforeCompute=%d", out.Priced, out.NoResult, lowered)
		}
		if _, ok := pings.Peek(record.PingKey("s", "main")); ok {
			t.Fatal("the ping facts the request read must be spent")
		}
	})
	t.Run("a rejected status books nothing and keeps the ping facts", func(t *testing.T) {
		r, pings := NewRecorder(), record.NewPingStore()
		pings.Put(record.PingKey("s", "main"), accountant.PingFacts{PingWindow: "w1"}, time.Time{})
		req := recOneRequest(r, 1, ThreadOf("main", "", false))
		out := r.Price(req, PriceIn{Status: 429, Rounds: 1, Usage: usage, BeforeCompute: func() { t.Fatal("must not run") },
			Session: "s", Thread: "main", PingWindow: "w1", Pings: pings})
		if out.Priced || out.NoResult != RejectedStatus {
			t.Fatalf("priced=%v noResult=%q", out.Priced, out.NoResult)
		}
		if _, ok := pings.Peek(record.PingKey("s", "main")); !ok {
			t.Fatal("a request that books nothing leaves the ping facts for the next one")
		}
	})
	t.Run("several rounds book nothing and keep the earlier reason", func(t *testing.T) {
		r := NewRecorder()
		out := r.Price(recOneRequest(r, 1, ThreadOf("main", "", false)), PriceIn{Status: 200, Rounds: 2, NoResult: "earlier_reason", Usage: usage})
		if out.Priced || out.NoResult != "earlier_reason" {
			t.Fatalf("priced=%v noResult=%q", out.Priced, out.NoResult)
		}
	})
	t.Run("a panic in the library is no result", func(t *testing.T) {
		r := NewRecorder()
		out := r.Price(nil, PriceIn{Status: 200, Rounds: 1, Usage: usage})
		if out.Priced || out.NoResult != ComputePanicked {
			t.Fatalf("priced=%v noResult=%q", out.Priced, out.NoResult)
		}
	})
	t.Run("the host books the result before the rescue counter and the ping-facts drop", func(t *testing.T) {
		r, pings := NewRecorder(), record.NewPingStore()
		pings.Put(record.PingKey("s", "main"), accountant.PingFacts{PingWindow: "w1"}, time.Time{})
		req := recOneRequest(r, 1, ThreadOf("main", "", false))
		calls := 0
		r.Price(req, PriceIn{Status: 200, Rounds: 1, Usage: usage, KaPings: 1, Session: "s", Thread: "main", Pings: pings,
			AfterCompute: func(accountant.Result) {
				calls++
				if _, ok := pings.Peek(record.PingKey("s", "main")); !ok {
					t.Error("the ping facts were spent before AfterCompute")
				}
				if r.RescueFactsMissing() != 0 {
					t.Error("the rescue counter ran before AfterCompute")
				}
			}})
		if calls != 1 || r.RescueFactsMissing() != 1 {
			t.Fatalf("AfterCompute calls=%d rescue=%d, want 1 and 1", calls, r.RescueFactsMissing())
		}
		r.Price(recOneRequest(r, 2, ThreadOf("main", "", false)), PriceIn{Status: 429, Rounds: 1, Usage: usage,
			AfterCompute: func(accountant.Result) { t.Error("AfterCompute ran for a request that books nothing") }})
	})
	t.Run("pings with no facts are counted", func(t *testing.T) {
		r := NewRecorder()
		r.Price(recOneRequest(r, 1, ThreadOf("main", "", false)), PriceIn{Status: 200, Rounds: 1, Usage: usage, KaPings: 2})
		r.Price(recOneRequest(r, 2, ThreadOf("main", "", false)), PriceIn{Status: 200, Rounds: 1, Usage: usage, KaPings: 2, PingWindow: "w"})
		if got := r.RescueFactsMissing(); got != 1 {
			t.Fatalf("RescueFactsMissing = %d, want 1", got)
		}
	})
}

func TestStateRoundTripAndRefusals(t *testing.T) {
	r := NewRecorder()
	recOneRequest(r, 1, ThreadOf("main", "", false))
	req := recOneRequest(r, 2, ThreadOf("main", "", false))
	r.Compute(req, Usage{FreshInput: 10, CacheRead: 100})
	p, err := r.BuildPayload(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if res := NewRecorder().RestoreFrom(p, time.Minute, time.Time{}); !res.Restored || res.Err != nil || res.TooOld {
		t.Fatalf("a fresh snapshot must restore: %+v", res)
	}
	if res := NewRecorder().RestoreFrom(p, StateMaxAge+time.Minute, time.Time{}); res.Restored || !res.TooOld {
		t.Fatalf("an old snapshot must be refused as too old: %+v", res)
	}
	old := p
	old.Format = StateVersion - 1
	if res := NewRecorder().RestoreFrom(old, time.Minute, time.Time{}); res.Restored || res.Err == nil {
		t.Fatalf("another version must be refused: %+v", res)
	}
	// A zero-value Payload (the shape snapshot.Load gives back for malformed JSON or a missing
	// Format) carries Format 0, which also fails the version check above.
	if res := NewRecorder().RestoreFrom(snapshot.Payload{}, time.Minute, time.Time{}); res.Restored || res.Err == nil {
		t.Fatalf("an empty/zero payload must be refused: %+v", res)
	}
}

func TestBilledForwardedKeepsTheBodyWhenNothingIsDeferred(t *testing.T) {
	fw := recBody(mustRecMsg("user", "x"))
	if b, nr := BilledForwarded(fw, nil); string(b) != string(fw) || nr != "" {
		t.Fatalf("nil preDefer: %q %q", b, nr)
	}
	if b, nr := BilledForwarded(fw, fw); string(b) != string(fw) || nr != "" {
		t.Fatalf("no deferred tool: %q %q", b, nr)
	}
}

func TestRecordNamesTheThreadAndKeepsTheFacts(t *testing.T) {
	r := NewRecorder()
	m0 := mustRecMsg("user", "first")
	body := recBody(m0)
	req := r.Begin(recMeta(1, "s"), body)
	var seen string
	r.OnEnd = func(*accountant.Request, EndRecord) { seen = "ended" }
	out := r.Record(req, RecordIn{Meta: recMeta(1, "s"), Client: body, Forwarded: body, ThreadID: "main"})
	// Provider.ReadSetsTTL stays false: the recorder no longer sets it (v0.7.12).
	if out.Thread != ThreadID("main") || out.NoResult != "" || seen != "ended" || out.Facts.Provider.ReadSetsTTL {
		t.Fatalf("%+v %q", out, seen)
	}
}

func TestLowerTTLLowersTheFactsToTheBilledTier(t *testing.T) {
	r := NewRecorder()
	req := recOneRequest(r, 1, ThreadOf("main", "", false))
	asked := accountant.EntryFacts{TTL: time.Hour, Lifetime: accountant.LifetimeExact}
	// The request asked for 1h and the gateway billed the write at 5m (no 1h tokens).
	if got := r.LowerTTL(req, "s", "main", asked, 300, 0); got.TTL != BaseTTL {
		t.Fatalf("TTL = %v, want %v", got.TTL, BaseTTL)
	}
	// A mixed write (1-hour head, 5-minute tail) keeps the asked tier on the facts and on the 1h breakpoints.
	if got := r.LowerTTL(req, "s", "mixed", asked, 300, 200); got.TTL != time.Hour {
		t.Fatalf("mixed write: TTL = %v, want 1h", got.TTL)
	}
	// A write billed at 1h keeps the asked tier.
	if got := r.LowerTTL(req, "s", "other", asked, 300, 300); got.TTL != time.Hour {
		t.Fatalf("TTL = %v, want 1h", got.TTL)
	}
}

// A deferred tool: the client body holds the definition, the forwarded body marks it defer_loading.
const (
	deferDef    = `a long definition of a tool that is deferred, long enough that its stub is much smaller`
	deferClient = `{"tools":[{"name":"big","description":"` + deferDef + `"}],"messages":[{"role":"user","content":"hi"}]}`
	deferFwd    = `{"tools":[{"name":"big","description":"` + deferDef + `","defer_loading":true}],"messages":[{"role":"user","content":"hi"}]}`
)

func recordWith(t *testing.T, client, preDefer, fwd []byte) (RecordOut, EndRecord, accountant.Result) {
	t.Helper()
	r := NewRecorder()
	var rec EndRecord
	r.OnEnd = func(_ *accountant.Request, e EndRecord) { rec = e }
	req := r.Begin(recMeta(1, "s"), client)
	out := r.Record(req, RecordIn{Meta: recMeta(1, "s"), Client: client, PreDefer: preDefer, Forwarded: fwd, ThreadID: "main"})
	return out, rec, r.Compute(req, Usage{FreshInput: 10, CacheRead: 100})
}

func TestRecordGivesTheLibraryTheStubbedBodyOfADeferral(t *testing.T) {
	client, fwd := []byte(deferClient), []byte(deferFwd)
	out, rec, res := recordWith(t, client, client, fwd)
	billed, ok := BilledBody(fwd, map[string]bool{"big": true})
	if !ok {
		t.Fatal("test setup: the stub was not placed")
	}
	stubbed, _ := accwire.For(billed).Parse(billed, nil)
	plain, _ := accwire.For(fwd).Parse(fwd, nil)
	if out.NoResult != "" {
		t.Errorf("NoResult = %q, want none", out.NoResult)
	}
	if !reflect.DeepEqual(rec.Forwarded, stubbed) || reflect.DeepEqual(rec.Forwarded, plain) {
		t.Error("End must get the body the provider bills (the stub), not the bytes sent")
	}
	// events.md §6.5: body.out is the body that went upstream, the full definition, not the
	// accountant's own billed stub (Sub-plan C6a round-1 review finding).
	if !reflect.DeepEqual(out.Forwarded, plain) || reflect.DeepEqual(out.Forwarded, stubbed) {
		t.Error("RecordOut.Forwarded (the events copy) must be the body sent upstream, not the billed stub")
	}
	found := false
	for _, o := range res.Ops {
		found = found || o.Operator == "context-guru.tooldefer"
	}
	if !found {
		t.Errorf("no tooldefer operation was appended: %+v", res.Ops)
	}
}

func TestRecordNamesAnUnplacedDeferralAndKeepsTheForwardedBody(t *testing.T) {
	// The stub is as large as the definition, so it cannot be placed.
	client := []byte(`{"tools":[{"name":"b","defer_loading":true}],"messages":[{"role":"user","content":"hi"}]}`)
	out, rec, _ := recordWith(t, client, []byte(`{}`), client)
	plain, _ := accwire.For(client).Parse(client, nil)
	if out.NoResult != DeferralUnplaced {
		t.Errorf("NoResult = %q, want %q", out.NoResult, DeferralUnplaced)
	}
	if !reflect.DeepEqual(rec.Forwarded, plain) {
		t.Error("End must get the forwarded body as it was")
	}
	if !reflect.DeepEqual(out.Forwarded, plain) {
		t.Error("RecordOut.Forwarded must be the body as it was too, when nothing was billed differently")
	}
}

// Sub-plan C6a (docs/accountant/events-integration-plan.md): Record's caller needs the client's and the
// forwarded body's own breakpoints kept apart, since a component can add or move a cache mark on the way
// upstream. The client here marks message 0; the forwarded body strips that mark and marks message 1
// instead, so ClientBP and ForwardBP must each report a different position, and RecordOut must carry
// EndRecord's own Client/Forwarded/ClientBP/ForwardBP through unchanged.
func TestRecordKeepsClientAndForwardBreakpointsApart(t *testing.T) {
	client := []byte(`{"messages":[` +
		`{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]},` +
		`{"role":"user","content":"bye"}]}`)
	fwd := []byte(`{"messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"user","content":[{"type":"text","text":"bye","cache_control":{"type":"ephemeral"}}]}]}`)
	out, rec, _ := recordWith(t, client, nil, fwd)
	if len(out.ClientBP) != 1 || out.ClientBP[0].Pos.Index != 0 {
		t.Fatalf("ClientBP = %+v, want one breakpoint at message 0", out.ClientBP)
	}
	if len(out.ForwardBP) != 1 || out.ForwardBP[0].Pos.Index != 1 {
		t.Fatalf("ForwardBP = %+v, want one breakpoint at message 1", out.ForwardBP)
	}
	// billed == forwarded here, so the library's own breakpoints are the forwarded ones.
	if !reflect.DeepEqual(out.ForwardBP, rec.Breakpoints) {
		t.Errorf("ForwardBP %+v must match EndRecord's Breakpoints %+v", out.ForwardBP, rec.Breakpoints)
	}
	if !reflect.DeepEqual(out.Client, rec.Client) || !reflect.DeepEqual(out.Forwarded, rec.Forwarded) {
		t.Error("RecordOut's Client/Forwarded must match EndRecord's")
	}
}

// When the forwarded bytes equal the client's (the common case, no component changed the body), ClientBP
// and ForwardBP must be the same list: there is only one parse, so there is only one set of breakpoints.
func TestRecordGivesTheSameBreakpointsBothWaysWhenForwardedIsUnchanged(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`)
	out, _, _ := recordWith(t, body, nil, body)
	if len(out.ClientBP) != 1 || len(out.ForwardBP) != 1 {
		t.Fatalf("ClientBP = %+v, ForwardBP = %+v, want one breakpoint each", out.ClientBP, out.ForwardBP)
	}
	if !reflect.DeepEqual(out.ClientBP, out.ForwardBP) {
		t.Errorf("ClientBP %+v and ForwardBP %+v must be equal when the body was not changed", out.ClientBP, out.ForwardBP)
	}
}

// #1351: a fold that the host applies again never causes a miss. When a new sweep cut lands on the folded
// message, the rewrite is charged to the sweep and nothing to searchfold.
func TestARewriteFromANewSweepCutIsNotChargedToARepeatedFold(t *testing.T) {
	for _, reportAgain := range []bool{false, true} {
		t.Run(fmt.Sprint("fold reported again=", reportAgain), func(t *testing.T) {
			r := NewRecorder()
			th := ThreadOf("main", "", false)
			user := func(text string) (string, int) { return recMsg("user", text) }
			big, nBig := user(strings.Repeat("tool result ", 400))
			folded, nFolded := user(strings.Repeat("fold ", 100))
			cut, nCut := user("[cut]")
			first := mustRecMsg("user", "first")
			last := `{"role":"assistant","content":"answer","cache_control":{"type":"ephemeral"}}`
			pad := mustRecMsg("user", strings.Repeat("pad ", 300))
			at := accountant.Position{Section: accountant.SectionMessages, Index: 1}
			fold := accountant.Operation{Kind: accountant.KindRewrite, Operator: "context-guru.searchfold", ChangeID: "cg:searchfold:f1", At: at,
				SizeBefore: accountant.Size{Bytes: nBig}, SizeAfter: accountant.Size{Bytes: nFolded}}
			sweep := accountant.Operation{Kind: accountant.KindRewrite, Operator: "context-guru.extract_llm_sweep", ChangeID: "cg:extract_llm_sweep:c1", At: at,
				SizeBefore: accountant.Size{Bytes: nFolded}, SizeAfter: accountant.Size{Bytes: nCut}}
			run := func(n int, fwd string, ops []accountant.Operation, u Usage) accountant.Result {
				req := r.Begin(recMeta(n, "s"), recBody(first, big, pad, last))
				r.End(req, th, recBody(first, fwd, pad, last), ops, recFacts)
				return r.Compute(req, u)
			}
			run(1, big, nil, Usage{CacheWrite: 3000})
			run(2, folded, []accountant.Operation{fold}, Usage{CacheRead: 100, CacheWrite: 2000})
			ops3 := []accountant.Operation{sweep}
			if reportAgain { // the proxy reports every operation on every turn
				ops3 = []accountant.Operation{fold, sweep}
			}
			res := run(3, cut, ops3, Usage{CacheWrite: 2000})
			charged := map[string]int{}
			for _, e := range res.CacheEffects {
				if e.Kind == accountant.EffectBreak {
					charged[e.ChangeID]++
				}
			}
			if charged["cg:extract_llm_sweep:c1"] != 1 || charged["cg:searchfold:f1"] != 0 {
				t.Fatalf("break charged to %v, want the sweep only", charged)
			}
		})
	}
}

// A panic in the library books no figure, so the ping facts the request read stay for the next request (the
// library's rule since accountant v0.21.0; the copy dropped them).
func TestAPanicInComputeKeepsThePingFacts(t *testing.T) {
	r, pings := NewRecorder(), record.NewPingStore()
	pings.Put(record.PingKey("s", "main"), accountant.PingFacts{PingWindow: "w1"}, time.Time{})
	out := r.Price(nil, PriceIn{Status: 200, Rounds: 1, Usage: Usage{FreshInput: 10},
		Session: "s", Thread: "main", PingWindow: "w1", Pings: pings})
	if out.Priced || out.NoResult != ComputePanicked {
		t.Fatalf("priced=%v noResult=%q", out.Priced, out.NoResult)
	}
	if _, ok := pings.Peek(record.PingKey("s", "main")); !ok {
		t.Fatal("a request that panicked must leave the ping facts for the next one")
	}
}

// The library parser finds a cache mark nested in a tool_result and counts a top-level cache_control (known
// limit #1631).
func TestBeginSeesANestedMarkAndAnAutoCacheMark(t *testing.T) {
	r := NewRecorder()
	body := []byte(`{"cache_control":{"type":"ephemeral"},"messages":[{"role":"user","content":"a"},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]},` +
		`{"role":"assistant","content":"b"}]}`)
	var got EndRecord
	r.OnEnd = func(_ *accountant.Request, rec EndRecord) { got = rec }
	req := r.Begin(recMeta(1, "s"), body)
	r.End(req, ThreadOf("main", "", false), body, nil, recFacts)
	want := []accountant.Breakpoint{{Pos: accountant.Position{Section: accountant.SectionMessages, Index: 1}, TTL: "1h"},
		{Pos: accountant.Position{Section: accountant.SectionMessages, Index: 2}, TTL: "5m"}}
	if !reflect.DeepEqual(got.Breakpoints, want) {
		t.Fatalf("breakpoints %+v, want the nested 1h mark at message 1 and the auto 5m mark at the last message: %+v", got.Breakpoints, want)
	}
	r.Drop(req)
}

// A cache_control key written with a \u escape is the same key to the JSON reader: the library strips it from the hash
// and counts it as a mark (the copy did neither). The hash equals the hash of the body with no mark.
func TestAnEscapedCacheControlKeyIsAMarkAndLeavesTheHash(t *testing.T) {
	end := func(body string) EndRecord {
		r := NewRecorder()
		var got EndRecord
		r.OnEnd = func(_ *accountant.Request, rec EndRecord) { got = rec }
		req := r.Begin(recMeta(1, "s"), []byte(body))
		r.End(req, ThreadOf("main", "", false), []byte(body), nil, recFacts)
		r.Drop(req)
		return got
	}
	marked := end(`{"messages":[{"role":"user","content":[{"type":"text","text":"a","cache\u005fcontrol":{"type":"ephemeral"}}]}]}`)
	plain := end(`{"messages":[{"role":"user","content":[{"type":"text","text":"a"}]}]}`)
	want := []accountant.Breakpoint{{Pos: accountant.Position{Section: accountant.SectionMessages, Index: 0}, TTL: "5m"}}
	if !reflect.DeepEqual(marked.Breakpoints, want) || len(plain.Breakpoints) != 0 {
		t.Fatalf("breakpoints marked=%+v plain=%+v, want %+v and none", marked.Breakpoints, plain.Breakpoints, want)
	}
	if marked.Forwarded.Pos[0].Hash != plain.Forwarded.Pos[0].Hash {
		t.Fatal("an escaped cache_control key must leave the hash")
	}
}
