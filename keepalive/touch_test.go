package keepalive

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/store"
)

// touchCalls counts, in order, which of Touch's host hooks fired, so a test can assert both
// whether a hook ran and the order it ran in relative to the others.
type touchCalls struct {
	order []string
}

func (c *touchCalls) note(name string) { c.order = append(c.order, name) }

// baseTouch is a TouchInput that would pass every gate: tracked (a 2xx, a body, a start time),
// MayHold, not ended, a policy that is on, usage that cached something. Each test mutates the
// one field its gate is about.
func baseTouch(k *Keeper, calls *touchCalls) TouchInput {
	key := Key{Tenant: "t1", Session: "sess-touch"}
	return TouchInput{
		Key: key, StartedAt: time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC),
		Body: []byte(kaBody), Provider: bschemas.Anthropic, Endpoint: "https://api.anthropic.com",
		Route: "/v1/messages", Status: http.StatusOK,
		Usage:        Usage{CacheRead: 48576, CacheWrite: 1200},
		UsageOK:      true,
		ToolUseNames: []string{"Bash"},
		Account:      kaPolicy(),
		Header:       kaHeader(),
		Ended:        false,
		MayHold:      true,
		Campaign: func() {
			if calls != nil {
				calls.note("campaign")
			}
		},
		CauseOf: func(*TaskCounts) string { return "" },
		OneHourTier: func() bool {
			if calls != nil {
				calls.note("onehourtier")
			}
			return false
		},
		Resolve: func(p Policy, ignoreWindows bool) (Policy, string) {
			if calls != nil {
				calls.note("resolve")
			}
			return p, ""
		},
		Cred: func() string {
			if calls != nil {
				calls.note("cred")
			}
			return "cred-1"
		},
		Hold: fakeOf(k).hold(key),
		MarkRecording: func() {
			if calls != nil {
				calls.note("markrecording")
			}
		},
	}
}

// TestTouchEndedSkipsTheRestAndHoldsNothing: the client-ended gate, applied first, zeroes the
// policy before the campaign, the windows or the credential id ever run — matching the inline
// order recordTouch had before #1818.
func TestTouchEndedSkipsTheRestAndHoldsNothing(t *testing.T) {
	k, _, _ := testKeeper(t)
	calls := &touchCalls{}
	in := baseTouch(k, calls)
	in.Ended = true
	plan := k.Touch(in)
	if plan != nil {
		t.Errorf("Touch with Ended=true built a plan: %+v", plan)
	}
	for _, c := range calls.order {
		if c == "campaign" || c == "resolve" || c == "cred" {
			t.Errorf("Touch with Ended=true still called %q", c)
		}
	}
}

// TestTouchNoMayHoldSkipsTheRestAndHoldsNothing is the same gate for the host's own
// credential-custody refusal (no audit sink, hosted mode).
func TestTouchNoMayHoldSkipsTheRestAndHoldsNothing(t *testing.T) {
	k, _, _ := testKeeper(t)
	calls := &touchCalls{}
	in := baseTouch(k, calls)
	in.MayHold = false
	plan := k.Touch(in)
	if plan != nil {
		t.Errorf("Touch with MayHold=false built a plan: %+v", plan)
	}
	for _, c := range calls.order {
		if c == "campaign" || c == "resolve" || c == "cred" {
			t.Errorf("Touch with MayHold=false still called %q", c)
		}
	}
}

// TestTouchOrdersCampaignBeforeResolveBeforeCred: on the path every gate passes, the campaign
// hook runs before Resolve (so a host's Resolve closure can read what Campaign just set), and
// Cred and MarkRecording run only once the policy is known to be held, immediately before the
// hand-off to Record.
func TestTouchOrdersCampaignBeforeResolveBeforeCred(t *testing.T) {
	k, _, _ := testKeeper(t)
	// A session's FIRST request is never pingable (kaEntry.pingable, e.turn < 1): prime the
	// thread with one earlier touch, exactly as recordOne does for the inline keepalive.Record
	// tests, before the one Touch call this test asserts on.
	prime := baseTouch(k, nil)
	prime.StartedAt = prime.StartedAt.Add(-time.Second)
	k.Touch(prime)
	calls := &touchCalls{}
	in := baseTouch(k, calls)
	plan := k.Touch(in)
	if plan == nil {
		t.Fatal("Touch built no plan on an input that should pass every gate")
	}
	want := []string{"campaign", "resolve", "cred", "markrecording"}
	if len(calls.order) < len(want) {
		t.Fatalf("Touch's hooks ran %v, want at least %v", calls.order, want)
	}
	for i, name := range want {
		if calls.order[i] != name {
			t.Errorf("hook %d ran %q, want %q (full order %v)", i, calls.order[i], name, calls.order)
		}
	}
}

// TestTouchSkipsCampaignForOpenAI: the campaign hook is Anthropic-only, as the inline version
// gated it (provider != OpenAI).
func TestTouchSkipsCampaignForOpenAI(t *testing.T) {
	k, _, _ := testKeeper(t)
	calls := &touchCalls{}
	in := baseTouch(k, calls)
	in.Provider = bschemas.OpenAI
	in.Endpoint = "https://api.openai.com"
	k.Touch(in)
	for _, c := range calls.order {
		if c == "campaign" {
			t.Error("Touch scored a campaign for an OpenAI request")
		}
	}
}

// TestTouchManualHoldRequestedSetsManualHoldAndStillPaysForCred: a manual-hold request still
// gets a credential id, because Touch's Cred gate is "tracked and (On or ManualHold)", not "On"
// alone — even when the account's own policy is off.
func TestTouchManualHoldRequestedSetsManualHoldAndStillPaysForCred(t *testing.T) {
	k, _, _ := testKeeper(t)
	calls := &touchCalls{}
	in := baseTouch(k, calls)
	in.Account = Policy{} // off
	in.Resolve = func(p Policy, ignoreWindows bool) (Policy, string) { return p, "" }
	in.ManualHoldRequested = true
	k.Touch(in)
	found := false
	for _, c := range calls.order {
		if c == "cred" {
			found = true
		}
	}
	if !found {
		t.Error("Touch with ManualHoldRequested=true and an off account policy never called Cred")
	}
}

// TestTouchNeverCallsCredWhenNothingWillBeHeld: an off policy with no manual-hold ask must not
// pay for a credential id nothing will use.
func TestTouchNeverCallsCredWhenNothingWillBeHeld(t *testing.T) {
	k, _, _ := testKeeper(t)
	calls := &touchCalls{}
	in := baseTouch(k, calls)
	in.Account = Policy{}
	in.Resolve = func(p Policy, ignoreWindows bool) (Policy, string) { return p, "" }
	k.Touch(in)
	for _, c := range calls.order {
		if c == "cred" {
			t.Error("Touch called Cred for a request nothing will hold")
		}
	}
}

// TestTouchWarnSkipsAnUntrackedFirstCall pins round 2's fix: the live, once-per-process
// TouchInput.Check() WARN must not fire from the first call that happens to reach Touch, if that
// call is not Tracked (here: no session, no body) -- a request the Ended/MayHold/kill-switch
// gates would have skipped anyway is not evidence a host left a field unset, only a request shape
// Required fields never claimed to cover. touchWarnOnce is reset first: an earlier test of this
// package may already have spent it.
func TestTouchWarnSkipsAnUntrackedFirstCall(t *testing.T) {
	touchWarnOnce = sync.Once{}
	buf := captureLog(t)
	k, _, _ := testKeeper(t)

	k.Touch(TouchInput{}) // untracked: no Session, no Body, zero StartedAt -- every Required field also unset
	if got := buf.String(); got != "" {
		t.Fatalf("Touch WARNed on an untracked call; log = %q", got)
	}

	wired := baseTouch(k, nil)
	wired.Store = store.NewMemory(store.Options{})
	k.Touch(wired) // tracked and UsageOK: the WARN's first real chance to fire
	if got := buf.String(); got != "" {
		t.Errorf("a fully-wired, tracked Touch call WARNed; log = %q", got)
	}
}

// TestTouchWarnFiresOnceForATrackedUsageOKCallMissingAField is the same gate from the other
// side: a tracked, UsageOK call that is missing a Required field (Store, here) must WARN exactly
// once, and MayHold:false must never appear in that WARN -- it is a documented choice (#1457),
// not a gap.
func TestTouchWarnFiresOnceForATrackedUsageOKCallMissingAField(t *testing.T) {
	touchWarnOnce = sync.Once{}
	buf := captureLog(t)
	k, _, _ := testKeeper(t)

	in := baseTouch(k, nil)
	in.MayHold = false // a deliberate, documented choice -- must never be reported
	// Store left unset on purpose: the one Required field this call is missing.
	k.Touch(in)
	first := buf.String()
	if !strings.Contains(first, "keepalive.TouchInput") || !strings.Contains(first, "Store unset:") {
		t.Fatalf("Touch did not WARN about its missing Required field; log = %q", first)
	}
	if strings.Contains(first, "MayHold unset:") {
		t.Errorf("Touch WARNed about MayHold, a deliberate false; log = %q", first)
	}

	wired := baseTouch(k, nil)
	wired.Store = store.NewMemory(store.Options{})
	k.Touch(wired) // a second tracked, UsageOK call must not log again: the sync.Once already fired
	if second := buf.String(); second != first {
		t.Errorf("a second Touch call logged again: got %q, want no change from %q", second, first)
	}
}
