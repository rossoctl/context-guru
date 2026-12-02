package accrec

import "github.com/rossoctl/context-guru/compactionpoint"

// ClientLimits turns what a host resolved for one request into the accountant's RequestMeta.Window and
// RequestMeta.CompactionPoint (R58). The accountant gets numbers only.
//
//   - window is the model's context window in tokens. It goes through only when exact, that is, published for
//     this model. A guessed window gives 0, and the accountant uses its own default.
//   - p is the client's compaction point. An absolute point (a client or operator number) does not depend on the
//     window and passes whatever the window is. A point that is a fraction of the window passes only when the
//     window is exact: a fraction of a guess is a guess.
//   - A point at or above an exact window adds nothing, and is dropped. This is the case when the client turned
//     auto-compact off, and when the table says 1.00 x window. The accountant caps at the lower of the two.
func ClientLimits(window int, exact bool, p compactionpoint.Point) (w, cp int) {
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
