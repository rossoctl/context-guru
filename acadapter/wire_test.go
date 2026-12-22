package acadapter_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rossoctl/accountant"

	"github.com/rossoctl/context-guru/acadapter"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/adjudicate"
	"github.com/rossoctl/context-guru/expand"
)

// Owner must name the exact same injector components accwire's own envelope reporter names today.
// The names are not guessed: expand and adjudicate export the tool names, and accwire exports the
// operator components.
func TestOwnerNamesTheInjectors(t *testing.T) {
	o := acadapter.Owner()
	cases := []struct {
		name      string
		wantComp  string
		wantOwned bool
	}{
		{expand.ToolName, accwire.OpExpand, true},
		{adjudicate.ToolName, accwire.OpAdjudicate, true},
		{"get_weather", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := o(c.name)
		if got != c.wantComp || ok != c.wantOwned {
			t.Errorf("Owner()(%q) = (%q, %v), want (%q, %v)", c.name, got, ok, c.wantComp, c.wantOwned)
		}
	}
}

// The root relabel's ANCHOR now matches accwire's (accountant#223, accountant v0.23.0): both anchor
// on the last message, with the same size and ChangeID. Its FINGERPRINT fields are a NEW, separate
// divergence the version bump surfaces, not one #223 covers:
//   - accwire gates every fingerprint (relabel or plain rewrite) behind accwire.SetFingerprints, off
//     by default and on in the proxy today (proxyapp/main_run.go); host/wire's relabelOp has no such
//     gate at all, so it always fingerprints a message-anchored relabel.
//   - Even with the gate on, accwire also fingerprints a plain in-place rewrite of a tools
//     declaration or a system block (accwire/envelope.go's `fingerprinted` calls); accountant#230
//     (context-guru#1599 Part 1) extended host/wire to fingerprint that case too -- see
//     TestEnvelopeOpsPlainRewriteFingerprintMatchesAccwireWithTheGateOn, now byte-equal. A 1h
//     RELABEL anchored in tools or system (not a plain rewrite) was a SEPARATE case; its
//     fingerprint half closed in turn by accountant#233 (accountant v0.25.0) -- see
//     TestEnvelopeOpsSystemRelabelFingerprintMatchesAccwireWithTheGateOn. Its ChangeID still
//     differs, for the same reason as TestEnvelopeOpsSystemRewriteChangeIDDiffersFromAccwire.
//
// This table (TestEnvelopeOpsMatchAccwire) runs with the gate at its bare default (off), where this
// one case would still mismatch on host/wire's fields alone, so it stays out of that table.
func TestEnvelopeOpsRootRelabelFingerprintDiffersFromAccwire(t *testing.T) {
	const toolA = `{"name":"a","description":"da","input_schema":{"type":"object"}}`
	body := func(cc string) []byte {
		return []byte(`{"tools":[` + toolA + `],"system":"you are a bot","messages":[{"role":"user","content":"hi"}],"cache_control":` + cc + `}`)
	}
	client, forwarded := body(`{"type":"ephemeral"}`), body(`{"type":"ephemeral","ttl":"1h"}`)

	want := accwire.For(client).EnvelopeOps(client, forwarded)
	got := acadapter.EnvelopeOps(client, forwarded)
	if len(want) != 1 || len(got) != 1 {
		t.Fatalf("want 1 op on each side, got accwire=%+v acadapter=%+v", want, got)
	}
	// The anchor, size, ChangeID, operator and kind now agree (#223).
	if want[0].At != got[0].At {
		t.Errorf("anchor differs: adapter %+v, accwire %+v", got[0].At, want[0].At)
	}
	if want[0].SizeBefore != got[0].SizeBefore || want[0].SizeAfter != got[0].SizeAfter {
		t.Errorf("size differs: adapter %+v->%+v, accwire %+v->%+v", got[0].SizeBefore, got[0].SizeAfter, want[0].SizeBefore, want[0].SizeAfter)
	}
	if want[0].ChangeID != got[0].ChangeID {
		t.Errorf("ChangeID differs: adapter %q, accwire %q", got[0].ChangeID, want[0].ChangeID)
	}
	if want[0].Operator != got[0].Operator || want[0].Kind != got[0].Kind {
		t.Errorf("operator or kind differs: adapter %+v, accwire %+v", got[0], want[0])
	}
	// The fingerprint fields still do not: accwire's gate is off here, so it sets none; host/wire sets
	// them unconditionally for a message-anchored relabel.
	if want[0].BeforeHash != 0 || want[0].AfterHash != 0 || want[0].SetsTTL != "" {
		t.Errorf("accwire fingerprint = {before:%d after:%d ttl:%q}, want none with the gate off", want[0].BeforeHash, want[0].AfterHash, want[0].SetsTTL)
	}
	if got[0].BeforeHash == 0 || got[0].AfterHash == 0 || got[0].SetsTTL == "" {
		t.Errorf("host/wire fingerprint = {before:%d after:%d ttl:%q}, want all set: if this changed, host/wire caught up (or dropped it); update this test", got[0].BeforeHash, got[0].AfterHash, got[0].SetsTTL)
	}
}

// A standalone Bedrock cachePoint entry (one tools or system element holding nothing but
// {"cachePoint":{...}}) is a THIRD, newly-surfaced divergence (accountant#216, accountant v0.23.0):
// host/wire now reports its relabel with standaloneCachePointOps, a case accwire never added. accwire
// has no concept of a standalone cachePoint: its toolsOps treats the entry as an ordinary (unnamed)
// declaration and reports a plain toolschema rewrite on IT, at its own index. host/wire instead skips
// it as a position and reports a headttl relabel anchored on the PRECEDING kept declaration. The two
// sides disagree on the operator, the anchor, the size and the ChangeID. Follow-up: same list as the
// other two divergences above, before the wiring PR (phase 5 item 2).
func TestEnvelopeOpsStandaloneCachePointDiffersFromAccwire(t *testing.T) {
	const toolA = `{"name":"a","description":"da","input_schema":{"type":"object"}}`
	body := func(cp string) []byte {
		return []byte(`{"tools":[` + toolA + `,{"cachePoint":` + cp + `}],"system":"you are a bot","messages":[{"role":"user","content":"hi"}]}`)
	}
	client, forwarded := body(`{"type":"default"}`), body(`{"type":"default","ttl":"1h"}`)

	want := accwire.For(client).EnvelopeOps(client, forwarded)
	got := acadapter.EnvelopeOps(client, forwarded)
	if len(want) != 1 || len(got) != 1 {
		t.Fatalf("want 1 op on each side, got accwire=%+v acadapter=%+v", want, got)
	}
	// accwire anchors on the cachePoint entry itself, tools index 1, as a plain toolschema rewrite.
	if want[0].At != (accountant.Position{Section: accountant.SectionTools, Index: 1}) || want[0].Operator != accwire.Operator("toolschema") {
		t.Errorf("accwire = %+v, want a toolschema rewrite at tools[1]", want[0])
	}
	// host/wire anchors on the PRECEDING kept declaration, tools index 0, as a headttl relabel.
	if got[0].At != (accountant.Position{Section: accountant.SectionTools, Index: 0}) || got[0].Operator != accwire.Operator(accwire.OpHeadTTL) {
		t.Errorf("acadapter = %+v, want a headttl relabel at tools[0]; if this changed, host/wire caught up: update this test", got[0])
	}
	if want[0].At == got[0].At || want[0].Operator == got[0].Operator || want[0].ChangeID == got[0].ChangeID {
		t.Errorf("want accwire and acadapter to disagree on anchor, operator and ChangeID; got accwire=%+v acadapter=%+v", want[0], got[0])
	}
}

// EnvelopeOps must produce the same operations as accwire.For(client).EnvelopeOps for the cases that
// do not touch a system block. host/wire took the proxy's behavior for the tools section, so that
// section matches byte for byte. This table runs with accwire's fingerprint flag at its default
// (off): accwire gates BeforeHash/AfterHash/SetsTTL behind accwire.SetFingerprints, off until a host
// turns it on; host/wire has no such gate (see TestEnvelopeOpsRootRelabelFingerprintDiffersFromAccwire
// for why). The "declaration rewritten in place" case is NOT in this table (moved to
// TestEnvelopeOpsPlainRewriteFingerprintMatchesAccwireWithTheGateOn below, context-guru#1599 Part 1 /
// accountant#230): it is an in-place rewrite, and with the gate at its default (off) accwire reports
// no fingerprint for it while host/wire (since accountant#230) always does, which would fail here.
// With the gate ON -- the proxy's own production default -- the two now agree byte for byte.
// The top-level cache_control relabel's ANCHOR now matches (accountant#223, accountant v0.23.0):
// host/wire's root relabel moved to the #1762 anchor. Its fingerprint fields still differ; see the
// test above. A system-block edit's ChangeID still differs by design on BOTH its branches: the
// relabel (headttl:<index>:<hash> vs accwire's bare headttl:<hash>) and the in-place rewrite
// (system-rewritten:<index>:<hash> vs accwire's bare system-rewritten:<hash>) -- the same W6.4 fix for
// two identical system blocks touched both branches of systemOps, not only the relabel one. See
// TestEnvelopeOpsSystemRewriteChangeIDDiffersFromAccwire.
func TestEnvelopeOpsMatchAccwire(t *testing.T) {
	const expandTool = `{"name":"` + expand.ToolName + `","description":"d","input_schema":{"type":"object"}}`
	const adjTool = `{"name":"` + adjudicate.ToolName + `","description":"d","input_schema":{"type":"object"}}`
	const toolA = `{"name":"a","description":"da","input_schema":{"type":"object"}}`
	const toolAbig = `{"name":"a","description":"da-rewritten-longer","input_schema":{"type":"object"}}`
	const toolB = `{"name":"b","description":"db","input_schema":{"type":"object"}}`
	const toolRand = `{"name":"random_tool","description":"dr","input_schema":{"type":"object"}}`
	const sys = `"you are a bot"`
	const msgs = `[{"role":"user","content":"hi"}]`

	body := func(tools, cc string) []byte {
		s := `{"tools":[` + tools + `],"system":` + sys + `,"messages":` + msgs
		if cc != "" {
			s += `,"cache_control":` + cc
		}
		return []byte(s + `}`)
	}

	cases := []struct {
		name              string
		client, forwarded []byte
	}{
		{"expand injector added", body(toolA, ""), body(toolA+","+expandTool, "")},
		{"adjudicate injector added", body(toolA, ""), body(toolA+","+adjTool, "")},
		{"non-injector added (toolschema)", body(toolA, ""), body(toolA+","+toolRand, "")},
		{"declaration removed (toolfilter)", body(toolA+","+toolB, ""), body(toolA, "")},
		{"no change", body(toolA, ""), body(toolA, "")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := accwire.For(c.client).EnvelopeOps(c.client, c.forwarded)
			got := acadapter.EnvelopeOps(c.client, c.forwarded)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("EnvelopeOps mismatch\nadapter: %+v\naccwire: %+v", got, want)
			}
		})
	}
}

// TestEnvelopeOpsPlainRewriteFingerprintMatchesAccwireWithTheGateOn pins accountant#230
// (context-guru#1599 Part 1, delta 1): a tools declaration rewritten in place now gets the same
// real BeforeHash/AfterHash from host/wire as accwire gives it with accwire.SetFingerprints on --
// the proxy's own production default (proxyapp/main_run.go). Before accountant#230, host/wire never
// fingerprinted this case in any section; TestEnvelopeOpsMatchAccwire's table above only passed
// because it runs with the gate at its (non-production) default of off, where both sides agreed by
// both being empty. This test runs the real production gate state and checks the operations are now
// byte-identical, not just both non-empty.
func TestEnvelopeOpsPlainRewriteFingerprintMatchesAccwireWithTheGateOn(t *testing.T) {
	accwire.SetFingerprints(true)
	defer accwire.SetFingerprints(false)
	const toolA = `{"name":"a","description":"da","input_schema":{"type":"object"}}`
	const toolAbig = `{"name":"a","description":"da-rewritten-longer","input_schema":{"type":"object"}}`
	body := func(tool string) []byte {
		return []byte(`{"tools":[` + tool + `],"system":"you are a bot","messages":[{"role":"user","content":"hi"}]}`)
	}
	client, forwarded := body(toolA), body(toolAbig)
	want := accwire.For(client).EnvelopeOps(client, forwarded)
	got := acadapter.EnvelopeOps(client, forwarded)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("EnvelopeOps mismatch with the fingerprint gate on\nadapter: %+v\naccwire: %+v", got, want)
	}
	if len(got) != 1 || got[0].BeforeHash == 0 || got[0].AfterHash == 0 || got[0].BeforeHash == got[0].AfterHash {
		t.Fatalf("expected one op with a real, differing fingerprint, got %+v", got)
	}
}

// TestEnvelopeOpsSystemRelabelFingerprintMatchesAccwireWithTheGateOn used to document a SECOND,
// still-open residual of delta 1 (context-guru#1599 Part 1), found by round-3 review:
// accountant#230 fixed host/wire's PLAIN-REWRITE fingerprinting (see the test above) but left
// `relabelOp`'s own `at.Section != accountant.SectionMessages` gate untouched, so a 1h relabel of
// a TOOLS or SYSTEM mark got no `SetsTTL` and no fingerprint from host/wire, unlike accwire (with
// its gate on, the proxy's production default), which set both for every relabel regardless of
// section. That mattered in practice: apply/headttl.go's own strategy relabels exactly the tools
// and system marks (headTTLPaths), so it was the COMMON 1h-relabel shape, not an edge case.
//
// accountant#233 (accountant v0.25.0) closed the FINGERPRINT half of this: relabelOp now
// fingerprints every relabel, in every section, the same as accwire with its gate on. The engine's
// hash-based end rule (markByHash) stays messages-only -- it is built for a splice, which never
// touches tools or system -- so a tools/system relabel now falls to the position rule instead,
// which decides it the same way. The ChangeID still differs, for the SAME, already-documented
// reason as TestEnvelopeOpsMatchAccwire's own comment above gives for both of a system block's
// branches (the W6.4 fix keyed every system-block ChangeID by block index; accwire still books the
// bare hash). This test checks only the fingerprint fields now agree; the ChangeID divergence is
// TestEnvelopeOpsSystemRewriteChangeIDDiffersFromAccwire's to pin for the rewrite branch.
func TestEnvelopeOpsSystemRelabelFingerprintMatchesAccwireWithTheGateOn(t *testing.T) {
	accwire.SetFingerprints(true)
	defer accwire.SetFingerprints(false)
	const toolA = `{"name":"a","description":"da","input_schema":{"type":"object"}}`
	body := func(cc string) []byte {
		return []byte(`{"tools":[` + toolA + `],"system":{"type":"text","text":"you are a bot","cache_control":` + cc + `},"messages":[{"role":"user","content":"hi"}]}`)
	}
	client, forwarded := body(`{"type":"ephemeral"}`), body(`{"type":"ephemeral","ttl":"1h"}`)
	want := accwire.For(client).EnvelopeOps(client, forwarded)
	got := acadapter.EnvelopeOps(client, forwarded)
	if len(want) != 1 || len(got) != 1 {
		t.Fatalf("want 1 op on each side, got accwire=%+v acadapter=%+v", want, got)
	}
	if want[0].SetsTTL != "1h" || want[0].BeforeHash == 0 {
		t.Fatalf("accwire (gate on) should set SetsTTL and a real fingerprint for this relabel, got %+v", want[0])
	}
	if got[0].BeforeHash != want[0].BeforeHash || got[0].AfterHash != want[0].AfterHash || got[0].SetsTTL != want[0].SetsTTL {
		t.Errorf("fingerprint mismatch with the fingerprint gate on (accountant#233 should have closed this)\nadapter: %+v\naccwire: %+v", got[0], want[0])
	}
	// The ChangeID itself still differs (see TestEnvelopeOpsMatchAccwire's own comment above):
	// accwire books the bare hash, host/wire books the index-keyed form.
	if got[0].ChangeID == want[0].ChangeID {
		t.Errorf("expected the already-documented ChangeID divergence to persist, got the same ChangeID %q on both sides", got[0].ChangeID)
	}
}

// TestEnvelopeOpsToolsRelabelFingerprintMatchesAccwireWithTheGateOn is the other half of the
// common 1h-relabel shape (round-1 review on this PR): apply/headttl.go's headTTLPaths relabels
// both the tools and the system mark, and the test above only covered system. The tools path runs
// through different caller code on each side (host/wire's toolsOps, accwire/envelope.go's own
// tools branch) before both end in relabelOp/relabelled, so this pins the shared path too.
func TestEnvelopeOpsToolsRelabelFingerprintMatchesAccwireWithTheGateOn(t *testing.T) {
	accwire.SetFingerprints(true)
	defer accwire.SetFingerprints(false)
	body := func(cc string) []byte {
		return []byte(`{"tools":[{"name":"a","description":"da","input_schema":{"type":"object"},"cache_control":` + cc + `}],"system":"you are a bot","messages":[{"role":"user","content":"hi"}]}`)
	}
	client, forwarded := body(`{"type":"ephemeral"}`), body(`{"type":"ephemeral","ttl":"1h"}`)
	want := accwire.For(client).EnvelopeOps(client, forwarded)
	got := acadapter.EnvelopeOps(client, forwarded)
	if len(want) != 1 || len(got) != 1 {
		t.Fatalf("want 1 op on each side, got accwire=%+v acadapter=%+v", want, got)
	}
	if want[0].SetsTTL != "1h" || want[0].BeforeHash == 0 {
		t.Fatalf("accwire (gate on) should set SetsTTL and a real fingerprint for this relabel, got %+v", want[0])
	}
	if got[0].BeforeHash != want[0].BeforeHash || got[0].AfterHash != want[0].AfterHash || got[0].SetsTTL != want[0].SetsTTL {
		t.Errorf("fingerprint mismatch with the fingerprint gate on (accountant#233 should have closed this)\nadapter: %+v\naccwire: %+v", got[0], want[0])
	}
}

// A system block rewritten in place (not a head-TTL relabel, e.g. a Responses declaration-filter
// edit) gets a different ChangeID from acadapter than from accwire: host/wire's W6.4 fix keyed
// EVERY system-block ChangeID by block index, not only the head-TTL relabel's. accwire still books
// the bare hash. This documents the divergence instead of a silent deep-equal pass -- a live thread
// that holds accwire's old ChangeID for a system rewrite fails the sum check and withholds its whole
// figure until that change ends, so the wiring PR (phase 5 item 2) needs this named, not inherited.
func TestEnvelopeOpsSystemRewriteChangeIDDiffersFromAccwire(t *testing.T) {
	const sys = `"you are a bot"`
	const sysRewritten = `"you are a rewritten bot"`
	const msgs = `[{"role":"user","content":"hi"}]`
	body := func(sys string) []byte {
		return []byte(`{"tools":[],"system":` + sys + `,"messages":` + msgs + `}`)
	}
	client, forwarded := body(sys), body(sysRewritten)

	want := accwire.For(client).EnvelopeOps(client, forwarded)
	got := acadapter.EnvelopeOps(client, forwarded)
	if len(want) != 1 || len(got) != 1 {
		t.Fatalf("want 1 op on each side, got accwire=%+v acadapter=%+v", want, got)
	}
	if want[0].ChangeID == got[0].ChangeID {
		t.Fatalf("expected the documented divergence (different ChangeIDs), got the same: %q", want[0].ChangeID)
	}
	wantHash := strings.TrimPrefix(want[0].ChangeID, "cg:toolfilter:system-rewritten:")
	wantIndexed := "cg:toolfilter:system-rewritten:0:" + wantHash
	if got[0].ChangeID != wantIndexed {
		t.Errorf("acadapter ChangeID = %q, want the index-keyed form over accwire's hash suffix: %q", got[0].ChangeID, wantIndexed)
	}
}

// The injector-add cases must book the operator under context-guru's prefix, so the component label
// (prefix off) is "expand"/"adjudicate", not the default "toolschema".
func TestEnvelopeOpsInjectorOperator(t *testing.T) {
	const toolA = `{"name":"a","description":"da","input_schema":{"type":"object"}}`
	const sys = `"you are a bot"`
	const msgs = `[{"role":"user","content":"hi"}]`
	body := func(tools string) []byte {
		return []byte(`{"tools":[` + tools + `],"system":` + sys + `,"messages":` + msgs + `}`)
	}
	expandTool := `{"name":"` + expand.ToolName + `","description":"d","input_schema":{"type":"object"}}`

	ops := acadapter.EnvelopeOps(body(toolA), body(toolA+","+expandTool))
	if len(ops) != 1 {
		t.Fatalf("want 1 op, got %d: %+v", len(ops), ops)
	}
	if want := accwire.Operator(accwire.OpExpand); ops[0].Operator != want {
		t.Errorf("Operator = %q, want %q", ops[0].Operator, want)
	}
}
