package lifecycle

import (
	"context"
	"testing"

	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/thread"
)

// fakePrefixAsker is a minimal components.PrefixAsker for identity checks below: ModeOpts must
// carry the value through unchanged, never wrap or drop it.
type fakePrefixAsker struct{}

func (fakePrefixAsker) Ask(context.Context, string, string) (string, components.PrefixUsage, error) {
	return "", components.PrefixUsage{}, nil
}

// TestModeOptsSetsExactlyTheModeFields checks that ModeOpts carries every argument onto the
// matching apply.Opts field, and leaves every field base.Opts() already set untouched (#1818:
// applyMode builds this value from host state field-by-field; a second host gets the same result
// from this function instead of copying the assignment by hand).
func TestModeOptsSetsExactlyTheModeFields(t *testing.T) {
	base := apply.Opts{
		Provider: "anthropic",
		Session:  "sess-1",
		Tenant:   "acct-1",
	}
	rates := components.TokenRates{Input: 1, Output: 2}
	ratesFor := func(string) components.TokenRates { return components.TokenRates{Input: 9} }
	threadOf := func(string) thread.Result { return thread.Result{ID: "t1"} }
	prefixAsk := fakePrefixAsker{}
	canSweep := func(session, thread string) bool { return session == "s" && thread == "th" }
	oneHourFirst := func(session, threadID, model string, toolsDeclared bool) bool { return toolsDeclared }

	got := ModeOpts(base, true, rates, ratesFor, threadOf, true, 4096, components.ModeObserve,
		prefixAsk, canSweep, oneHourFirst)

	// Fields ModeOpts owns.
	if !got.Bypass {
		t.Error("Bypass not carried")
	}
	if got.SelfRates != rates {
		t.Errorf("SelfRates = %+v, want %+v", got.SelfRates, rates)
	}
	if got.RatesFor == nil || got.RatesFor("x").Input != 9 {
		t.Error("RatesFor not carried")
	}
	if got.ThreadOf == nil || got.ThreadOf("").ID != "t1" {
		t.Error("ThreadOf not carried")
	}
	if !got.HeadTTL1h {
		t.Error("HeadTTL1h not carried")
	}
	if got.HeadTTLMinBytes != 4096 {
		t.Errorf("HeadTTLMinBytes = %d, want 4096", got.HeadTTLMinBytes)
	}
	if got.Mode != components.ModeObserve {
		t.Errorf("Mode = %q, want %q", got.Mode, components.ModeObserve)
	}
	if got.PrefixAsk != prefixAsk {
		t.Error("PrefixAsk not carried")
	}
	if got.CanSweepAtPing == nil || !got.CanSweepAtPing("s", "th") {
		t.Error("CanSweepAtPing not carried")
	}
	if got.OneHourFirst == nil || !got.OneHourFirst("s", "th", "m", true) {
		t.Error("OneHourFirst not carried")
	}

	// Fields base already set must survive untouched.
	if got.Provider != base.Provider || got.Session != base.Session || got.Tenant != base.Tenant {
		t.Errorf("base fields overwritten: got %+v", got)
	}
}

// TestModeOptsZeroHooksLeaveOptsNil checks that nil hooks pass through as nil rather than being
// wrapped into a non-nil func, since apply.Opts reads a nil PrefixAsk/CanSweepAtPing/OneHourFirst
// as "no component gets this feature" (see apply/opts.go's optsClass).
func TestModeOptsZeroHooksLeaveOptsNil(t *testing.T) {
	got := ModeOpts(apply.Opts{}, false, components.TokenRates{}, nil, nil, false, 0,
		components.ModeSync, nil, nil, nil)

	if got.RatesFor != nil {
		t.Error("RatesFor should be nil")
	}
	if got.ThreadOf != nil {
		t.Error("ThreadOf should be nil")
	}
	if got.PrefixAsk != nil {
		t.Error("PrefixAsk should be nil")
	}
	if got.CanSweepAtPing != nil {
		t.Error("CanSweepAtPing should be nil")
	}
	if got.OneHourFirst != nil {
		t.Error("OneHourFirst should be nil")
	}
}
