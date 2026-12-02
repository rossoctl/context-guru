package accrec

import (
	"testing"

	"github.com/rossoctl/context-guru/compactionpoint"
)

func TestClientLimits(t *testing.T) {
	frac := func(f float64) compactionpoint.Point { return compactionpoint.Point{Frac: f} }
	abs := func(n int) compactionpoint.Point { return compactionpoint.Point{Abs: n} }
	for _, c := range []struct {
		name          string
		window        int
		exact         bool
		p             compactionpoint.Point
		wantW, wantCP int
	}{
		{"client point below the window", 200000, true, abs(199200), 200000, 199200},
		{"fraction below an exact window", 200000, true, frac(0.996), 200000, 199200},
		{"bob about half", 1000000, true, abs(500000), 1000000, 500000},
		{"auto-compact off: point equals window", 1000000, true, frac(1), 1000000, 0},
		{"default 1.00 x window", 1000000, true, frac(1), 1000000, 0},
		{"point above the window is dropped", 200000, true, abs(250000), 200000, 0},
		{"guessed window, fraction point", 200000, false, frac(0.5), 0, 0},
		{"guessed window, absolute point", 200000, false, abs(150000), 0, 150000},
		{"guessed window, absolute point above it", 200000, false, abs(250000), 0, 250000},
		{"unknown window, absolute point", 0, false, abs(150000), 0, 150000},
		{"nothing resolved", 0, false, compactionpoint.Point{}, 0, 0},
	} {
		w, cp := ClientLimits(c.window, c.exact, c.p)
		if w != c.wantW || cp != c.wantCP {
			t.Errorf("%s: got (%d,%d), want (%d,%d)", c.name, w, cp, c.wantW, c.wantCP)
		}
	}
}
