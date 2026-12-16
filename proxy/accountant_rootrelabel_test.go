package proxy

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/thread"
)

// #1760. The relabel of the top-level cache_control (automatic caching) to 1 hour carries the Option B
// fingerprint, anchored on the last element of the request, where the accountant puts the breakpoint.

// rootBody is a body with automatic caching (a top-level cache_control) and no block marks. root is the
// raw cache_control object, or "" for none.
func rootBody(root string) []byte {
	rc := ""
	if root != "" {
		rc = `"cache_control":` + root + `,`
	}
	return []byte(`{"model":"aws/claude-opus-5",` + rc + `"system":[{"type":"text","text":"head"}],` +
		`"tools":[{"name":"t1","input_schema":{"type":"object"}}],` +
		`"messages":[{"role":"user","content":"one"},{"role":"user","content":"` + strings.Repeat("three ", 2000) + `"}]}`)
}

func rootOps(ops []accountant.Operation) (out []accountant.Operation) {
	for _, o := range ops {
		if strings.Contains(o.ChangeID, "headttl:root") {
			out = append(out, o)
		}
	}
	return out
}

func TestRootRelabelAnchorsOnLastMessageWithFingerprint(t *testing.T) {
	c := rootBody(`{"type":"ephemeral"}`)
	_, ops := relabelled(t, c, thread.Primary)
	r := rootOps(ops)
	if len(r) != 1 {
		t.Fatalf("want one root op, got %+v", ops)
	}
	o := r[0]
	if o.At.Section != accountant.SectionMessages || o.At.Index != 1 {
		t.Errorf("anchor %+v, want the last message", o.At)
	}
	if o.SetsTTL != "1h" || o.BeforeHash == 0 || o.BeforeHash != o.AfterHash || o.SizeBefore != o.SizeAfter {
		t.Errorf("SetsTTL %q hashes %x %x sizes %v %v", o.SetsTTL, o.BeforeHash, o.AfterHash, o.SizeBefore, o.SizeAfter)
	}
}

func TestRootRelabelAnchorsOnLastSectionThatHasOne(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want accountant.Position
	}{
		{"no messages: last system block", `{"cache_control":{"type":"ephemeral"},"system":[{"type":"text","text":"a"},{"type":"text","text":"b"}],"tools":[{"name":"t"}],"messages":[]}`,
			accountant.Position{Section: accountant.SectionSystem, Index: 1}},
		{"only tools", `{"cache_control":{"type":"ephemeral"},"tools":[{"name":"t"},{"name":"u"}],"messages":[]}`,
			accountant.Position{Section: accountant.SectionTools, Index: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := []byte(tc.body)
			fw := []byte(strings.Replace(tc.body, `"type":"ephemeral"}`, `"type":"ephemeral","ttl":"1h"}`, 1))
			r := rootOps(envelopeOps(c, fw))
			if len(r) != 1 || r[0].At != tc.want {
				t.Fatalf("got %+v, want anchor %+v", r, tc.want)
			}
		})
	}
}

func TestRootRelabelBookingAcrossRequests(t *testing.T) {
	u1 := Usage{CacheWrite: 3000, CacheWrite1h: 3000}
	for _, tc := range []struct {
		name       string
		next       []byte // the client body of request 2
		stops      bool   // the host forwards request 2 as the client sent it
		wantActive int
	}{
		{"active: the host keeps relabelling", rootBody(`{"type":"ephemeral"}`), false, 1},
		{"stopped: the client root mark is 5 minutes", rootBody(`{"type":"ephemeral"}`), true, 0},
		{"stopped: the client root mark is gone", rootBody(""), true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c1 := rootBody(`{"type":"ephemeral"}`)
			f1, ops1 := relabelled(t, c1, thread.Primary)
			f2 := c2fwd(t, tc.next, tc.stops)
			with, without := logRun(t, tc.name, []fpStep{{c1, f1, ops1, u1}, {tc.next, f2, nil, Usage{CacheRead: 3000}}})
			if with[1].ActiveOps != tc.wantActive || len(with[1].Checks) != 0 {
				t.Errorf("fingerprints on: active %d (want %d), checks %+v", with[1].ActiveOps, tc.wantActive, with[1].Checks)
			}
			if len(without[1].Checks) != 0 {
				t.Errorf("fingerprints off: checks %+v", without[1].Checks)
			}
			// Off must give today's result: the size rules see equal sizes, so a stopped relabel stays
			// active (the bug). Pin it so a change of the off path shows.
			if tc.stops && without[1].ActiveOps != 1 {
				t.Errorf("fingerprints off: active %d, today's result is 1", without[1].ActiveOps)
			}
		})
	}
}

// c2fwd is the forwarded body of request 2: the relabelled body, or the client body when the host stopped.
func c2fwd(t *testing.T, client []byte, stops bool) []byte {
	t.Helper()
	if stops {
		return client
	}
	f, _ := relabelled(t, client, thread.Primary)
	return f
}

func TestRootRelabelClientAlreadySendsOneHour(t *testing.T) {
	c := rootBody(`{"type":"ephemeral","ttl":"1h"}`)
	f, ops := relabelled(t, c, thread.Primary)
	if r := rootOps(ops); len(r) != 0 {
		t.Fatalf("a 1-hour client root mark is not a relabel: %+v", r)
	}
	with, without := logRun(t, "client 1h", []fpStep{
		{c, f, ops, Usage{CacheWrite: 3000, CacheWrite1h: 3000}},
		{c, f, nil, Usage{CacheRead: 3000}},
	})
	for i := range with {
		if len(with[i].Checks) != 0 || len(without[i].Checks) != 0 {
			t.Errorf("step %d: checks with %+v without %+v", i, with[i].Checks, without[i].Checks)
		}
	}
}

func TestRootRelabelFingerprintsOffGivesNoSetsTTL(t *testing.T) {
	accwire.SetFingerprints(false)
	defer accwire.SetFingerprints(true)
	_, ops := relabelled(t, rootBody(`{"type":"ephemeral"}`), thread.Primary)
	r := rootOps(ops)
	if len(r) != 1 || r[0].SetsTTL != "" || r[0].BeforeHash != 0 || r[0].SizeBefore != r[0].SizeAfter {
		t.Fatalf("off must report the plain op: %+v", r)
	}
}

// growBody is rootBody with n messages: a conversation that appends one message a turn.
func growBody(n int, root string) []byte {
	var m []string
	for i := 0; i < n; i++ {
		m = append(m, `{"role":"user","content":"turn `+string(rune('a'+i))+` `+strings.Repeat("word ", 1500)+`"}`)
	}
	rc := ""
	if root != "" {
		rc = `"cache_control":` + root + `,`
	}
	return []byte(`{"model":"aws/claude-opus-5",` + rc + `"system":[{"type":"text","text":"head"}],"messages":[` + strings.Join(m, ",") + `]}`)
}

// turn is one request of a growing thread: the client body, whether the host relabels it, the gap since
// the request before, and the usage.
type turn struct {
	client []byte
	relab  bool
	gap    time.Duration
	usage  Usage
	// mod changes the reported ops (the upgrade case).
	mod func([]accountant.Operation) []accountant.Operation
}

func runTurns(t *testing.T, fp bool, turns []turn) []accountant.Result {
	t.Helper()
	st := newSavingsTracker()
	at := time.Unix(1_700_000_000, 0)
	var out []accountant.Result
	for i, tn := range turns {
		at = at.Add(tn.gap)
		fwd, ops := tn.client, []accountant.Operation(nil)
		if tn.relab {
			fwd, ops = relabelled(t, tn.client, thread.Primary)
		}
		if tn.mod != nil {
			ops = tn.mod(ops)
		}
		if !fp {
			ops = stripFingerprint(ops)
		}
		req := st.begin(accountant.RequestMeta{RequestID: "r" + strings.Repeat("x", i+1), Session: "s", Model: "m", At: at}, tn.client)
		st.end(req, accountant.Thread{ID: "main"}, fwd, ops, accountant.EntryFacts{TTL: time.Hour, Lifetime: accountant.LifetimeExact})
		out = append(out, st.compute(req, tn.usage))
	}
	return out
}

func effects(r accountant.Result, k string) (n int) {
	for _, e := range r.CacheEffects {
		if string(e.Kind) == string(k) {
			n++
		}
	}
	return n
}

const rootMark = `{"type":"ephemeral"}`

// (a) and (b): the conversation grows and the host keeps relabelling. The op stays one active op, with no
// check failure, and the rescue of a read after a gap over 5 minutes is booked.
func TestRootRelabelGrowingConversation(t *testing.T) {
	for _, gap := range []time.Duration{time.Minute, 10 * time.Minute} {
		turns := []turn{
			{growBody(2, rootMark), true, 0, Usage{CacheWrite: 3000, CacheWrite1h: 3000}, nil},
			{growBody(3, rootMark), true, gap, Usage{CacheRead: 3000, CacheWrite: 1500, CacheWrite1h: 1500}, nil},
		}
		for _, fp := range []bool{true, false} {
			r := runTurns(t, fp, turns)
			name := gap.String() + map[bool]string{true: " fp on", false: " fp off"}[fp]
			if r[1].ActiveOps != 1 || len(r[1].Checks) != 0 || len(r[0].Checks) != 0 {
				t.Errorf("%s: active %d (want 1), checks %+v %+v", name, r[1].ActiveOps, r[0].Checks, r[1].Checks)
			}
			if got := effects(r[0], string(accountant.EffectTTLPremium)); got != 1 {
				t.Errorf("%s: request 1 premiums %d, want 1", name, got)
			}
			if got := effects(r[1], string(accountant.EffectTTLPremium)); got != 1 {
				t.Errorf("%s: request 2 premiums %d, want 1 (the new message only)", name, got)
			}
			wantRescue := 0
			if gap > 5*time.Minute {
				wantRescue = 1
			}
			if got := effects(r[1], string(accountant.EffectTTLRescue)); got != wantRescue {
				t.Errorf("%s: rescues %d, want %d", name, got, wantRescue)
			}
		}
	}
}

// (c) the host stops relabelling and the client root mark is 5 minutes. The op ends with fingerprints
// on. The request then asks 5m, so the 1h entry that request 1 wrote is read after 10 minutes with no
// 1h mark in the request: the library books no rescue for it (the rescue needs an active relabel).
func TestRootRelabelStoppedAfterAGap(t *testing.T) {
	turns := []turn{
		{growBody(2, rootMark), true, 0, Usage{CacheWrite: 3000, CacheWrite1h: 3000}, nil},
		{growBody(3, rootMark), false, 10 * time.Minute, Usage{CacheRead: 3000, CacheWrite: 1500}, nil},
	}
	r := runTurns(t, true, turns)
	if r[1].ActiveOps != 0 || len(r[1].Checks) != 0 {
		t.Errorf("fp on: active %d (want 0), checks %+v", r[1].ActiveOps, r[1].Checks)
	}
	if got := effects(r[1], string(accountant.EffectTTLRescue)); got != 0 {
		t.Errorf("fp on: rescues %d, want 0 once the relabel ended", got)
	}
}

// (d) fingerprints off: a growing thread keeps one active root op, not one per turn.
func TestRootRelabelOffPathStaysBounded(t *testing.T) {
	var turns []turn
	for i := 0; i < 5; i++ {
		turns = append(turns, turn{growBody(2+i, rootMark), true, time.Minute, Usage{CacheRead: 3000, CacheWrite: 500, CacheWrite1h: 500}, nil})
	}
	for _, fp := range []bool{false, true} {
		r := runTurns(t, fp, turns)
		for i := range r {
			if r[i].ActiveOps != 1 || len(r[i].Checks) != 0 {
				t.Errorf("fp %v turn %d: active %d (want 1), checks %+v", fp, i, r[i].ActiveOps, r[i].Checks)
			}
		}
	}
}

// (e) upgrade: a thread holds a root op as the old code reported it (first-element anchor, no
// fingerprint). The new report replaces it by ChangeID, so one op stays active.
func TestRootRelabelReplacesTheOldStyleOp(t *testing.T) {
	old := func(ops []accountant.Operation) []accountant.Operation {
		out := stripFingerprint(ops)
		for i := range out {
			if strings.Contains(out[i].ChangeID, "headttl:root") {
				out[i].At = accountant.Position{Section: accountant.SectionSystem}
				out[i].ChangeID = accwire.ContentChangeID("headttl:root:", json.RawMessage(`{"type":"text","text":"head"}`))
			}
		}
		return out
	}
	turns := []turn{
		{growBody(2, rootMark), true, 0, Usage{CacheWrite: 3000, CacheWrite1h: 3000}, old},
		{growBody(3, rootMark), true, time.Minute, Usage{CacheRead: 3000, CacheWrite: 1500, CacheWrite1h: 1500}, nil},
	}
	for _, fp := range []bool{true, false} {
		r := runTurns(t, fp, turns)
		if r[1].ActiveOps != 1 || len(r[1].Checks) != 0 {
			t.Errorf("fp %v: active %d (want 1), checks %+v", fp, r[1].ActiveOps, r[1].Checks)
		}
	}
}
