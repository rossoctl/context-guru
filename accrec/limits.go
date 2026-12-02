package accrec

// ClientLimits turns what a host resolved for one request into the accountant's RequestMeta.Window and
// RequestMeta.CompactionPoint (R58). The accountant gets numbers only.
//
//   - window is the model's context window in tokens. It goes through only when exact, that is, published for
//     this model. A guessed window gives 0, and the accountant uses its own default.
//   - point is the client's compaction point in billed tokens (0 = unknown). It goes through only when it is
//     below the window, or when the window is unknown. A point at the window adds nothing: this is the case when
//     the client turned auto-compact off, and when the table says 1.00 x window. The provider window still
//     stops such a client, and the accountant already caps at Window.
func ClientLimits(window int, exact bool, point int) (w, cp int) {
	if exact && window > 0 {
		w = window
	}
	if point > 0 && (window <= 0 || point < window) {
		cp = point
	}
	return w, cp
}
