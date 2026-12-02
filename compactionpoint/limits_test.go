package compactionpoint

import "testing"

func TestLimitsForAccountant(t *testing.T) {
	frac := func(f float64) Point { return Point{Frac: f, Source: Assumed} }
	abs := func(n int) Point { return Point{Abs: n, Source: Configured} }
	for _, c := range []struct {
		name          string
		window        int
		exact         bool
		p             Point
		wantKind      Kind
		wantW, wantCP int
	}{
		{"absolute below the window", 200000, true, abs(199200), KindAbsolute, 200000, 199200},
		{"fraction below an exact window", 200000, true, frac(0.996), KindFractional, 200000, 199200},
		{"auto-compact off: point equals window", 1000000, true, frac(1), KindFractional, 1000000, 0},
		{"absolute above the window is dropped", 200000, true, abs(250000), KindAbsolute, 200000, 0},
		{"guessed window, fraction", 200000, false, frac(0.5), KindFractional, 0, 0},
		{"guessed window, absolute", 200000, false, abs(150000), KindAbsolute, 0, 150000},
		{"guessed window, absolute above it", 200000, false, abs(250000), KindAbsolute, 0, 250000},
		{"unknown window, absolute", 0, false, abs(150000), KindAbsolute, 0, 150000},
		{"nothing resolved", 0, false, Point{}, KindNone, 0, 0},
	} {
		l := PointLimits(c.window, c.exact, c.p)
		w, cp := l.ForAccountant()
		if l.Kind != c.wantKind || w != c.wantW || cp != c.wantCP {
			t.Errorf("%s: got (%q,%d,%d), want (%q,%d,%d)", c.name, l.Kind, w, cp, c.wantKind, c.wantW, c.wantCP)
		}
	}
}

// LimitsOf with the source alone (what apply has) must agree with PointLimits for every point
// this package builds.
func TestLimitsOfSourceAgreesWithPoint(t *testing.T) {
	for _, p := range []Point{
		{Abs: 300000, Source: Configured}, {Abs: 300000, Source: ClientDefault}, {Abs: 300000, Source: Operator},
		{Frac: 0.9, Source: Measured}, {Frac: 1, Source: Assumed}, {Frac: 1, Source: WindowFallback},
	} {
		want := PointLimits(200000, true, p)
		got := LimitsOf(200000, true, p.Tokens(200000), p.Source, p.Source.AbsoluteSource())
		if got != want {
			t.Errorf("%s: LimitsOf %+v, PointLimits %+v", p.Source, got, want)
		}
	}
}
