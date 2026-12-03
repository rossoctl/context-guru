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
		{"guessed window, auto-compact off", 200000, false, Point{Frac: 1, Source: Configured}, KindFractional, 0, 0},
		{"exact window, auto-compact off", 200000, true, Point{Frac: 1, Source: Configured}, KindFractional, 200000, 0},
	} {
		l := PointLimits(c.window, c.exact, c.p)
		w, cp := l.ForAccountant()
		if l.Kind != c.wantKind || w != c.wantW || cp != c.wantCP {
			t.Errorf("%s: got (%q,%d,%d), want (%q,%d,%d)", c.name, l.Kind, w, cp, c.wantKind, c.wantW, c.wantCP)
		}
	}
}

// legacyPair is the rule #1607 shipped in accrec.ClientLimits, written out again here on purpose.
func legacyPair(window int, exact bool, p Point) (w, cp int) {
	known := exact && window > 0
	if known {
		w = window
	}
	switch {
	case p.Abs > 0:
		cp = p.Abs
	case known:
		cp = p.Tokens(window)
	}
	if known && cp >= window {
		cp = 0
	}
	return w, max(cp, 0)
}

// Every Point a real constructor builds gives the legacy pair, on the route apply takes
// (tokens, source and kind carried in Opts) and on the PointLimits route.
func TestLimitsEveryConstructorKeepsTheLegacyPair(t *testing.T) {
	type built struct {
		name string
		p    Point
	}
	var pts []built
	add := func(name string, p Point, ok bool) {
		if ok {
			pts = append(pts, built{name, p})
		}
	}
	for _, w := range []int{0, 200_000, 1_000_000} {
		p, ok := ClaudeCode{EnvDisableAuto: "1"}.Resolve("claude-opus-5", w)
		add("claude auto-compact off", p, ok)
		p, ok = ClaudeCode{EnvWindow: "300000"}.Resolve("claude-opus-5", w)
		add("claude window", p, ok)
		p, ok = ClaudeCode{EnvPct: "50"}.Resolve("claude-haiku-4-5", w)
		add("claude percent", p, ok)
		p, ok = Bob{Read: true}.Resolve(w, 0)
		add("bob default", p, ok)
		p, ok = Bob{Read: true, Threshold: "0.7"}.Resolve(w, 400_000)
		add("bob set", p, ok)
		p, ok = Codex{Limit: "150000"}.Resolve(w)
		add("codex", p, ok)
		ac := ClaudeCode{Read: true}
		p, ok = ac.Assume("claude-opus-5", w)
		add("claude assumed", p, ok)
		raisedPt, rok := RaiseIfProvenWrong(Point{Abs: 367_000, Source: ClaudeAssumed}, "claude-opus-5", w, "limits-test-"+string(rune('a'+w/200_000)), 900_000)
		add("claude raised", raisedPt, rok)
		add("recorded raised", Recorded("claude-opus-5", 1_000_000, string(ClaudeRaised)), true)
		add("recorded assumed", Recorded("claude-opus-5", 367_000, string(ClaudeAssumed)), true)
		add("operator", Resolve("claude-opus-5", 300_000, w), true)
		add("table haiku", For("claude-haiku-4-5"), true)
		add("table opus", For("claude-opus-5"), true)
		add("table unknown", For("some-model"), true)
		add("recorded configured", Recorded("claude-opus-5", 250_000, string(Configured)), true)
		add("recorded client default", Recorded("claude-opus-5", 250_000, string(ClientDefault)), true)
		add("recorded none", Recorded("claude-opus-5", 0, ""), true)
		add("recorded learned", Recorded("claude-opus-5", 367_000, string(Learned)), true)
		lp, lok := Learner{}.Point(learnedKV(), LearnKey{Client: ClientClaude, Model: "claude-opus-5", Version: "1"}, w)
		add("learned", lp, lok)
		add("zero", Point{}, true)
	}
	if len(pts) < 30 {
		t.Fatalf("only %d points built", len(pts))
	}
	for _, b := range pts {
		for _, w := range []int{0, 200_000, 1_000_000} {
			for _, exact := range []bool{false, true} {
				wantW, wantCP := legacyPair(w, exact, b.p)
				viaPoint := PointLimits(w, exact, b.p)
				viaOpts := LimitsOf(w, exact, b.p.Tokens(w), b.p.Source, b.p.Kind())
				if viaPoint != viaOpts {
					t.Errorf("%s w=%d exact=%v: PointLimits %+v, Opts route %+v", b.name, w, exact, viaPoint, viaOpts)
				}
				gotW, gotCP := viaOpts.ForAccountant()
				if gotW != wantW || gotCP != wantCP {
					t.Errorf("%s w=%d exact=%v: got (%d,%d), legacy (%d,%d)", b.name, w, exact, gotW, gotCP, wantW, wantCP)
				}
			}
		}
	}
}

// learnedKV holds a learned record for the constructor test above.
func learnedKV() KV {
	kv := &memKV{}
	l := Learner{}
	for i := 0; i < 3; i++ {
		l.Observe(kv, LearnKey{Client: ClientClaude, Model: "claude-opus-5", Version: "1"}, 367_000)
	}
	return kv
}
