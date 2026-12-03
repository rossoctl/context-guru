package compactionpoint

// Kind says how a resolved C was stated.
type Kind string

const (
	// KindNone: no C was resolved (0 tokens).
	KindNone Kind = ""
	// KindAbsolute: a number of billed tokens (a client setting, a client default or an operator
	// statement). It does not depend on the window.
	KindAbsolute Kind = "absolute"
	// KindFractional: a fraction of the window (the built-in table, or the window itself).
	KindFractional Kind = "fractional"
)

// Kind says how the point was stated: absolute when it carries Abs, else a fraction of the window.
// It is the one place that classifies a Point. A host copies the answer and does not derive it.
func (p Point) Kind() Kind {
	if p.Abs > 0 {
		return KindAbsolute
	}
	return KindFractional
}

// Limits is C for one request, as the library resolved it. A host copies it. It adds no rule.
// apply puts it on apply.Trace.Limits.
type Limits struct {
	// Tokens is C in provider-billed tokens. 0 = unknown.
	Tokens int
	// Source says where C came from.
	Source Source
	// Kind says whether C was an absolute number or a fraction of the window.
	Kind Kind
	// Window is the model's context window in tokens. 0 = unknown.
	Window int
	// WindowExact says Window is published for this model, not guessed.
	WindowExact bool
}

// LimitsOf builds Limits from the resolved values. kind is Point.Kind() of the point they came from.
// A C of 0 has no kind. An unknown kind with a C is read as fractional: the fraction rule is the
// careful one (it passes nothing with a guessed window).
func LimitsOf(window int, exact bool, tokens int, src Source, kind Kind) Limits {
	l := Limits{Tokens: max(tokens, 0), Source: src, Window: max(window, 0), WindowExact: exact, Kind: kind}
	switch {
	case l.Tokens == 0:
		l.Kind = KindNone
	case kind != KindAbsolute:
		l.Kind = KindFractional
	}
	return l
}

// PointLimits is LimitsOf for a Point and the window it was resolved against.
func PointLimits(window int, exact bool, p Point) Limits {
	return LimitsOf(window, exact, p.Tokens(window), p.Source, p.Kind())
}

// ForAccountant is the pair the accountant takes as RequestMeta.Window and
// RequestMeta.CompactionPoint. The accountant gets numbers only. The rules:
//
//   - The window goes through only when exact. A guessed window gives 0.
//   - An absolute C always passes. A fractional C passes only with an exact window: a fraction
//     of a guess is a guess.
//   - A C at or above an exact window adds nothing and is dropped (auto-compact off, or the table's
//     1.00 x window). The accountant caps at the lower of the two.
func (l Limits) ForAccountant() (window, point int) {
	known := l.WindowExact && l.Window > 0
	if known {
		window = l.Window
	}
	switch {
	case l.Kind == KindAbsolute:
		point = l.Tokens
	case known:
		point = l.Tokens
	}
	if known && point >= window {
		point = 0
	}
	return window, max(point, 0)
}
