package acadapter_test

import (
	"testing"

	"github.com/rossoctl/accountant/host/skip"
	"github.com/rossoctl/context-guru/accrec"
)

// There is NO skip adapter in acadapter, on purpose: host/skip is a drop-in for context-guru's own
// skip-reason check. This test proves it, so a future wiring step can call host/skip directly.
//
//  1. skip.Rejected is byte-identical in behavior to accrec.Rejected.
//  2. The reason strings host/skip returns are the same strings accrec already logs, so a reader who
//     greps acc_fallback for a reason finds the same text.
func TestSkipIsDropInForAccrec(t *testing.T) {
	for _, status := range []int{0, 100, 199, 200, 201, 299, 300, 400, 404, 500, 503} {
		if skip.Rejected(status) != accrec.Rejected(status) {
			t.Errorf("Rejected(%d): skip=%v accrec=%v", status, skip.Rejected(status), accrec.Rejected(status))
		}
	}
	if skip.ReasonRejectedStatus != accrec.RejectedStatus {
		t.Errorf("rejected reason: skip=%q accrec=%q", skip.ReasonRejectedStatus, accrec.RejectedStatus)
	}
	if skip.ReasonDeferralUnplaced != accrec.DeferralUnplaced {
		t.Errorf("deferral reason: skip=%q accrec=%q", skip.ReasonDeferralUnplaced, accrec.DeferralUnplaced)
	}
}

// accrec.ShouldCompute (the Price-time gate: the last three structural rows, in order) must agree
// with host/skip on the same facts, once a record is open (a session is present and the body is not
// server-held, which Price has already settled). This shows host/skip.Reason covers accrec's gate
// decisions with the same reason strings.
func TestShouldComputeAgreesWithSkipReason(t *testing.T) {
	type in struct {
		status, rounds int
		noResult       string
	}
	cases := []in{
		{200, 1, ""},
		{404, 1, ""},
		{200, 2, ""},
		{200, 1, accrec.DeferralUnplaced},
		{500, 1, accrec.DeferralUnplaced},
	}
	for _, c := range cases {
		compute, why := accrec.ShouldCompute(c.status, c.rounds, c.noResult)
		// Mirror accrec's gate with host/skip's primitives: a record is already open at Price time, so
		// SessionID is non-empty and ServerHeldHistory is false here.
		sr := skip.Reason(skip.Input{
			Status:           c.status,
			Rounds:           c.rounds,
			SessionID:        "s",
			UnplacedDeferral: c.noResult == accrec.DeferralUnplaced,
		})
		switch {
		case compute && sr != "":
			// accrec computes a multi-round request (it leaves the earlier reason and a later host
			// step names the round count), whereas skip.Reason returns upstream_rounds=N. That one
			// divergence is documented in cortex-wiring.md (record.Price keeps its own gate). Allow it.
			if c.rounds > 1 {
				continue
			}
			t.Errorf("%+v: accrec computes but skip says %q", c, sr)
		case !compute && c.status >= 200 && c.status <= 299 && c.rounds <= 1:
			// A deferral-unplaced skip: both must name the same reason.
			if why != sr {
				t.Errorf("%+v: accrec reason %q, skip reason %q", c, why, sr)
			}
		case !compute && (c.status < 200 || c.status > 299):
			if why != skip.ReasonRejectedStatus || sr != skip.ReasonRejectedStatus {
				t.Errorf("%+v: accrec %q skip %q, want rejected_status", c, why, sr)
			}
		}
	}
}
