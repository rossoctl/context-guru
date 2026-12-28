package keepalive

import (
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/hostcheck"
	"github.com/rossoctl/context-guru/store"
)

// bareKeeper builds a *Keeper the way New does, but without New's panic on a nil Dispatcher: the
// only way to get a *Keeper whose Options.Check() is non-empty, since New's panic on Dispatcher
// makes that unreachable through the normal constructor (#1796, see Start's doc). It fills Now and
// Go exactly as New does, even though Dispatcher stays unset: Start launches the sweep goroutine
// regardless of Check(), and a nil o.Now would panic that goroutine's first tick.
func bareKeeper(o Options) *Keeper {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Go == nil {
		o.Go = func(f func()) { go f() }
	}
	return &Keeper{o: o, stop: make(chan struct{}), done: make(chan struct{}),
		live: map[string]*kaEntry{}, turns: map[string]int{}, tier1h: map[string]bool{}, headTok: map[string]int64{}, toolSeen: map[string]bool{}, lastVary: map[string]int{}, oneHourRoutes: map[string]*oneHourRouteState{}, oneHourFirst: map[string]bool{}, lastTouch: map[string]touchRec{}, inflight: map[string]int{},
		routeFails: map[string]int{}, routeTripped: map[string]time.Time{}, credDead: map[string]time.Time{}}
}

// TestOptionsClassCoversEveryField guards optionsClass against drift from Options (#1796): a new
// field with no entry would otherwise ship with no decision on whether every host must set it.
func TestOptionsClassCoversEveryField(t *testing.T) {
	if missing := hostcheck.Unclassified(reflect.TypeOf(Options{}), optionsClass); len(missing) > 0 {
		t.Errorf("Options field(s) with no class in optionsClass: %v", missing)
	}
	if stale := hostcheck.Stale(reflect.TypeOf(Options{}), optionsClass); len(stale) > 0 {
		t.Errorf("optionsClass names field(s) Options no longer has: %v", stale)
	}
}

// TestRecordClassCoversEveryField is the same guard for Record.
func TestRecordClassCoversEveryField(t *testing.T) {
	if missing := hostcheck.Unclassified(reflect.TypeOf(Record{}), recordClass); len(missing) > 0 {
		t.Errorf("Record field(s) with no class in recordClass: %v", missing)
	}
	if stale := hostcheck.Stale(reflect.TypeOf(Record{}), recordClass); len(stale) > 0 {
		t.Errorf("recordClass names field(s) Record no longer has: %v", stale)
	}
}

// TestTouchInputClassCoversEveryField is the same guard for TouchInput (#1818): a new field with
// no entry in touchInputClass would ship with no decision on whether every host must set it, the
// exact gap #1796 added recordClass and optionsClass to close.
func TestTouchInputClassCoversEveryField(t *testing.T) {
	if missing := hostcheck.Unclassified(reflect.TypeOf(TouchInput{}), touchInputClass); len(missing) > 0 {
		t.Errorf("TouchInput field(s) with no class in touchInputClass: %v", missing)
	}
	if stale := hostcheck.Stale(reflect.TypeOf(TouchInput{}), touchInputClass); len(stale) > 0 {
		t.Errorf("touchInputClass names field(s) TouchInput no longer has: %v", stale)
	}
}

func TestOptionsCheckReportsRequiredFieldsOnly(t *testing.T) {
	zero := Options{}.Check()
	if len(zero) != 1 || !strings.HasPrefix(zero[0], "Dispatcher unset:") {
		t.Errorf("Check() = %v; want exactly one line, starting %q", zero, "Dispatcher unset:")
	}
	wired := Options{Dispatcher: &fakeDispatcher{}}
	if got := wired.Check(); len(got) != 0 {
		t.Errorf("a fully-wired Options reported %v; want none", got)
	}
}

func TestRecordCheckReportsRequiredFieldsOnly(t *testing.T) {
	zero := Record{}.Check()
	if len(zero) == 0 {
		t.Fatal("a zero Record must report its unset Required fields")
	}
	found := false
	for _, line := range zero {
		if strings.HasPrefix(line, "Store unset:") {
			found = true
		}
	}
	if !found {
		t.Errorf("Check() = %v; want a line starting %q", zero, "Store unset:")
	}

	wired := Record{
		Key:       Key{Session: "s"},
		StartedAt: time.Now(),
		Body:      []byte("{}"),
		Provider:  "anthropic",
		Status:    200,
		Usage:     Usage{FreshInput: 1},
		UsageOK:   true,
		Policy:    Policy{MaxPings: 1},
		Store:     store.NewMemory(store.Options{}),
	}
	if got := wired.Check(); len(got) != 0 {
		t.Errorf("a fully-wired Record reported %v; want none", got)
	}
}

func TestTouchInputCheckReportsRequiredFieldsOnly(t *testing.T) {
	zero := TouchInput{}.Check()
	if len(zero) == 0 {
		t.Fatal("a zero TouchInput must report its unset Required fields")
	}
	found := false
	for _, line := range zero {
		if strings.HasPrefix(line, "Store unset:") {
			found = true
		}
	}
	if !found {
		t.Errorf("Check() = %v; want a line starting %q", zero, "Store unset:")
	}

	k, _, _ := testKeeper(t)
	wired := baseTouch(k, nil)
	wired.Store = store.NewMemory(store.Options{})
	if got := wired.Check(); len(got) != 0 {
		t.Errorf("a fully-wired TouchInput reported %v; want none", got)
	}
}

// TestTouchInputCheckNeverFlagsMayHoldFalse pins round 2's fix: MayHold:false is a deliberate,
// documented choice (#1457, a hosted deployment with no audit sink), not a sign a host forgot to
// wire the field, so Check must never report it, whatever else is set.
func TestTouchInputCheckNeverFlagsMayHoldFalse(t *testing.T) {
	k, _, _ := testKeeper(t)
	wired := baseTouch(k, nil)
	wired.Store = store.NewMemory(store.Options{})
	wired.MayHold = false
	for _, line := range wired.Check() {
		if strings.HasPrefix(line, "MayHold unset:") {
			t.Fatalf("Check() = %v; MayHold:false must never be reported", wired.Check())
		}
	}
}

// TestStartWarnsWhenARequiredFieldIsMissing drives Keeper.Start itself, not just
// Options.Check(), so a regression that drops the hostcheck.Warn call from Start (or moves it
// back ahead of the kill-switch check) shows here. It uses bareKeeper because New's own panic on
// a nil Dispatcher makes a *Keeper with an unset Required field unreachable in real use — see
// Start's doc comment for why the call is a forward-looking guard today, not a live one.
func TestStartWarnsWhenARequiredFieldIsMissing(t *testing.T) {
	buf := captureLogs(t)
	k := bareKeeper(Options{}) // Dispatcher unset: the only Required field in optionsClass today

	k.Start()
	t.Cleanup(k.Shutdown)

	if got := buf.String(); !strings.Contains(got, "keepalive.Options") || !strings.Contains(got, "Dispatcher unset:") {
		t.Fatalf("Start did not WARN about its missing Required field; log = %q", got)
	}
}

// TestStartDoesNotWarnWhenTheKillSwitchIsSet pins the ordering fix: Start must not log the WARN
// at all when CONTEXT_GURU_KEEPALIVE turns the sweep off, matching its doc comment ("no-op: no
// sweep, no WARN").
func TestStartDoesNotWarnWhenTheKillSwitchIsSet(t *testing.T) {
	t.Setenv("CONTEXT_GURU_KEEPALIVE", "off")
	buf := captureLogs(t)
	k := bareKeeper(Options{})

	k.Start()

	if got := buf.String(); strings.Contains(got, "keepalive.Options") {
		t.Errorf("Start WARNed with the kill switch set; log = %q", got)
	}
}

// TestSweepAtPingClassCoversEveryField is the same guard for SweepAtPingInput (#1850).
func TestSweepAtPingClassCoversEveryField(t *testing.T) {
	if missing := hostcheck.Unclassified(reflect.TypeOf(SweepAtPingInput{}), sweepAtPingClass); len(missing) > 0 {
		t.Errorf("SweepAtPingInput field(s) with no class in sweepAtPingClass: %v", missing)
	}
	if stale := hostcheck.Stale(reflect.TypeOf(SweepAtPingInput{}), sweepAtPingClass); len(stale) > 0 {
		t.Errorf("sweepAtPingClass names field(s) SweepAtPingInput no longer has: %v", stale)
	}
}

// TestSweepAtPingCheckReportsTheForgottenHook: a zero input reports ToolSeen only, a wired one nothing.
func TestSweepAtPingCheckReportsTheForgottenHook(t *testing.T) {
	got := SweepAtPingInput{}.Check()
	if len(got) != 1 || !strings.HasPrefix(got[0], "ToolSeen unset:") {
		t.Errorf("Check() = %v; want one line starting %q", got, "ToolSeen unset:")
	}
	if got := (SweepAtPingInput{ToolSeen: func() bool { return false }}).Check(); len(got) != 0 {
		t.Errorf("a wired input reported %v; want none", got)
	}
}

// TestCanSweepAtPingWarnsOnceAndKeepsItsAnswer drives CanSweepAtPing itself. A call the cheap gates
// stop does not WARN. The first call past them WARNs once, and the answer is the same as before.
func TestCanSweepAtPingWarnsOnceAndKeepsItsAnswer(t *testing.T) {
	sweepWarnOnce = sync.Once{}
	buf := captureLogs(t)
	on := Policy{KeepAlive: true, Idle: time.Minute, MaxPings: 1}
	if CanSweepAtPing(SweepAtPingInput{KillSwitchOn: true, Policy: on, Session: "s"}) {
		t.Fatal("the kill switch must answer no")
	}
	if strings.Contains(buf.String(), "SweepAtPingInput") {
		t.Fatalf("a call stopped by a cheap gate logged a WARN: %q", buf.String())
	}
	if !CanSweepAtPing(SweepAtPingInput{Policy: on, Session: "s"}) {
		t.Fatal("a policy that is on, with no per-wait plan, must answer yes; the WARN must not change it")
	}
	first := buf.String()
	if !strings.Contains(first, "keepalive.SweepAtPingInput") || !strings.Contains(first, "ToolSeen unset:") {
		t.Fatalf("no WARN for the forgotten ToolSeen; log = %q", first)
	}
	CanSweepAtPing(SweepAtPingInput{Policy: on, Session: "s"})
	if second := buf.String(); second != first {
		t.Errorf("a second call logged again: got %q, want no change from %q", second, first)
	}
}
