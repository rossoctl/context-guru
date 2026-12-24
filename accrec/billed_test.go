package accrec

import (
	"strings"
	"testing"

	"github.com/rossoctl/accountant"
)

// bigToolDef is a tool definition large enough that stubbing it (DeferredStub) shrinks the body a
// lot: BilledBody assumes the provider bills nothing for a defer_loading definition (#1653's proposal).
func bigToolDef(name string) string {
	return `{"name":"` + name + `","description":"` + strings.Repeat("d", 2000) + `","input_schema":{}}`
}

// issue1653Bodies returns the client/preDefer body (the big tool still loaded) and the forwarded
// body (the proxy deferred it: defer_loading is set, the definition is unchanged on the wire).
func issue1653Bodies() (client, forwarded []byte) {
	small := `{"name":"small","input_schema":{}}`
	big := bigToolDef("big")
	bigDeferred := `{"name":"big","defer_loading":true,"description":"` + strings.Repeat("d", 2000) + `","input_schema":{}}`
	msg := `{"role":"user","content":"hi"}`
	client = []byte(`{"tools":[` + small + `,` + big + `],"messages":[` + msg + `]}`)
	forwarded = []byte(`{"tools":[` + small + `,` + bigDeferred + `],"messages":[` + msg + `]}`)
	return
}

// TestBilledBodyMismatchFailsRatioRange shows the mechanism behind context-guru#1653: BilledBody
// stubs a proxy-deferred tool on the assumption the provider bills nothing for its definition. When
// a provider does NOT honor that (it still bills the definition's tokens), the accountant sees a
// body far smaller than what was actually billed, and the tokens-per-byte ratio falls outside
// accountant's 0.05-2.0 range (check 9): the request fails ratio_range and books nothing, exactly
// the symptom in the issue (997 forwarded bytes, 2,099 billed input tokens).
//
// This is a synthetic reproduction of the MECHANISM, not the real captured request from #1653: it
// confirms stubbing a deferred tool can produce this failure mode, which is the open hypothesis for
// what happened on the real request. It does not confirm the real request actually went through
// this path.
func TestBilledBodyMismatchFailsRatioRange(t *testing.T) {
	client, forwarded := issue1653Bodies()
	own := OwnDeferred(forwarded, client) // the proxy deferred "big" on this request
	if len(own) != 1 || !own["big"] {
		t.Fatalf("own = %v, want {big}", own)
	}
	billed, ok := BilledBody(forwarded, own)
	if !ok {
		t.Fatalf("BilledBody did not place the stub")
	}
	if len(billed) >= len(forwarded)/2 {
		t.Fatalf("billed body %d bytes, forwarded %d bytes: want the stub to shrink it a lot", len(billed), len(forwarded))
	}

	r := NewRecorder()
	req := r.Begin(recMeta(1, "s"), client)
	// EnvelopeOpsFor reports the stub as an ordinary shrink, the way Recorder.Record does in
	// production, so the only failure left to see is the one #1653 is about.
	ops := EnvelopeOpsFor(client, billed, client)
	r.End(req, ThreadOf("main", "", false), billed, ops, recFacts)

	// The provider did not actually exempt the deferred definition: it billed as if "big"'s full
	// description were still in the prompt. That is far more input than the stub-sized billed body
	// can justify within the 0.05-2.0 tokens-per-byte range.
	res := r.Compute(req, Usage{FreshInput: 600})

	for _, o := range res.Ops {
		if o.Saved != (accountant.TierTokens{}) || o.Caused != (accountant.TierTokens{}) {
			t.Fatalf("op %+v priced a figure, want nothing priced (the check must fail safe)", o)
		}
	}
	found := false
	for _, c := range res.Checks {
		if c.Check == "ratio_range" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Checks = %+v, want a ratio_range failure", res.Checks)
	}
}
