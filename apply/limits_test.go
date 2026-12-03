package apply_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/store"
)

// The per-request result carries the window and C the request ran with, also when the request is bypassed.
func TestTraceCarriesLimits(t *testing.T) {
	p, err := pipe(t, "pipeline: [format]\n").Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, bypass := range []bool{false, true} {
		res := apply.BodyOpts(context.Background(), p, store.NewMemory(store.Options{}), apply.Opts{
			Provider: bschemas.Anthropic, Body: []byte(turn(1)), Session: "s1", Bypass: bypass,
			Window: 1000000, WindowExact: true, CompactionPoint: 367000,
			CompactionPointSource: string(compactionpoint.Configured), CompactionPointKind: compactionpoint.KindAbsolute,
		})
		want := compactionpoint.Limits{Tokens: 367000, Source: compactionpoint.Configured,
			Kind: compactionpoint.KindAbsolute, Window: 1000000, WindowExact: true}
		if res.Limits != want {
			t.Errorf("bypass=%v: Limits %+v, want %+v", bypass, res.Limits, want)
		}
		if w, cp := res.Limits.ForAccountant(); w != 1000000 || cp != 367000 {
			t.Errorf("bypass=%v: accountant pair (%d,%d)", bypass, w, cp)
		}
	}
}

// Auto-compact off on a guessed window: the accountant gets (0, 0), as before #1633.
func TestTraceLimitsAutoCompactOffGuessedWindow(t *testing.T) {
	p, err := pipe(t, "pipeline: [format]\n").Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	pt := compactionpoint.Point{Frac: 1, Source: compactionpoint.Configured}
	res := apply.BodyOpts(context.Background(), p, store.NewMemory(store.Options{}), apply.Opts{
		Provider: bschemas.Anthropic, Body: []byte(turn(1)), Session: "s1",
		Window: 200000, CompactionPoint: pt.Tokens(200000), CompactionPointSource: string(pt.Source),
		CompactionPointKind: pt.Kind(),
	})
	if w, cp := res.Limits.ForAccountant(); w != 0 || cp != 0 {
		t.Errorf("accountant pair (%d,%d), want (0,0)", w, cp)
	}
}

// A session that grows past the assumed point raises it, and the raise reaches Trace.Limits (the
// accountant's pair). The raise keeps while the session lives. Another session is not touched.
func TestAssumedPointRaisedByAGrowingSession(t *testing.T) {
	p, err := pipe(t, "pipeline: [format]\n").Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewMemory(store.Options{})
	// Session ids unique to the run: the raised set is process-wide, so -count=2 must not see the first run's.
	tag := fmt.Sprintf("-%d", time.Now().UnixNano())
	grow, small := "grow"+tag, "small"+tag
	run := func(session string) apply.Result {
		return apply.BodyOpts(context.Background(), p, st, apply.Opts{
			Provider: bschemas.Anthropic, Body: []byte(turn(1)), Session: session,
			Window: 1000000, WindowExact: true, CompactionPoint: 367000,
			CompactionPointSource: string(compactionpoint.ClaudeAssumed), CompactionPointKind: compactionpoint.KindAbsolute,
		})
	}
	first := run(grow)
	if w, cp := first.Limits.ForAccountant(); w != 1000000 || cp != 367000 || first.Limits.Source != compactionpoint.ClaudeAssumed {
		t.Fatalf("first turn: %+v", first.Limits)
	}
	// 400k is above the assumed point and under the 1.25 factor: no change.
	apply.RecordBilledInputThread(st, first.Session, first.Thread.ID, 400000)
	if got := run(grow); got.Limits.Tokens != 367000 {
		t.Errorf("400k: %+v", got.Limits)
	}
	apply.RecordBilledInputThread(st, first.Session, first.Thread.ID, 500000)
	got := run(grow)
	if got.Limits.Source != compactionpoint.ClaudeRaised || got.Limits.Kind != compactionpoint.KindAbsolute || got.Limits.Tokens != 1000000 {
		t.Fatalf("500k: %+v", got.Limits)
	}
	if w, cp := got.Limits.ForAccountant(); w != 1000000 || cp != 0 {
		t.Errorf("accountant pair after the raise (%d,%d), want (1000000,0)", w, cp)
	}
	apply.RecordBilledInputThread(st, first.Session, first.Thread.ID, 100000)
	if again := run(grow); again.Limits.Source != compactionpoint.ClaudeRaised {
		t.Errorf("the session must stay raised: %+v", again.Limits)
	}
	if other := run(small); other.Limits.Source != compactionpoint.ClaudeAssumed {
		t.Errorf("another session: %+v", other.Limits)
	}
}
