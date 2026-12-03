package apply_test

import (
	"context"
	"testing"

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
