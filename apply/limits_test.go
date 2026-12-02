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
			CompactionPointSource: string(compactionpoint.Configured),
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
