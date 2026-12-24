package components

import "context"

// The "billed elsewhere" mark (rossoctl/cortex#2199).
//
// Some model calls the library makes are already booked by one of its own records: the keeper books a
// substitute call (a summary or a sweep question sent in place of a ping) on the ping it replaced
// (accrec.KeepAliveEntries). A host that meters its own dispatcher books every call it sends, so it
// would book such a call a second time. The library sets this mark on the context of those calls. The
// host skips its BOOKING of a marked call. The call itself still goes out.
//
// For a host that meters its dispatcher:
//  1. Read the mark on the ctx that Dispatcher.Do receives, not on the host's own request ctx.
//  2. The library sets the mark BEFORE the call, when it does not yet know the result.
//  3. The keeper books a marked call on a ping row only when the call replaces the ping. A marked call
//     that does not replace the ping (a summary that does not commit, a sweep question that touches no
//     cache, or a panic that skips the usual booking) is booked nowhere by the library either (#1590).
//     A host that needs that usage registers a BilledElsewhereCallback with WithBilledElsewhereCallback
//     before passing ctx into the library; the library calls it via ReportBilledElsewhereUnbooked at
//     each of these points, so the host can book the call once, itself.
//  4. An ordinary keep-alive ping carries no mark. Its dispatch states Purpose keepalive.ping
//     (dispatch.Request.Purpose). The host must skip that purpose too.
//
// The library does not read the mark, except to find a registered BilledElsewhereCallback. The
// context-guru proxy does not meter its dispatcher, so it registers no callback, and
// ReportBilledElsewhereUnbooked is then a no-op for it. A call that no keeper ping row carries (the
// warm question, the summary a turn commissions) never gets the mark. The deferred replay is a
// record, but a host may not read it. For such a host without a callback, the meter is the only
// record of those calls.

type billedElsewhereKey struct{}

// WithBilledElsewhere marks ctx: another record already carries the spend of the call made with the
// returned context, so a host that meters its dispatcher must not book it again.
func WithBilledElsewhere(ctx context.Context) context.Context {
	return context.WithValue(ctx, billedElsewhereKey{}, true)
}

// BilledElsewhere reports whether ctx carries the mark (WithBilledElsewhere). A host that meters its
// dispatcher skips the call when it is true.
func BilledElsewhere(ctx context.Context) bool {
	v, _ := ctx.Value(billedElsewhereKey{}).(bool)
	return v
}

// BilledElsewhereCallback is a host's answer to ReportBilledElsewhereUnbooked: book usage for a call
// the host already skipped (because it carried WithBilledElsewhere), now that the library has found
// that no record of its own ends up booking that call either.
type BilledElsewhereCallback func(ctx context.Context, usage PrefixUsage)

type billedElsewhereCallbackKey struct{}

// WithBilledElsewhereCallback registers cb on ctx, in addition to whatever WithBilledElsewhere marks
// elsewhere on ctx later. A host that meters its own dispatcher calls this once, before passing ctx
// into the library, so cb stays reachable through every WithBilledElsewhere call the library makes
// downstream (a context.Value lookup walks up to a parent's value). The context-guru proxy registers
// no callback, so ReportBilledElsewhereUnbooked is a no-op for it.
func WithBilledElsewhereCallback(ctx context.Context, cb BilledElsewhereCallback) context.Context {
	return context.WithValue(ctx, billedElsewhereCallbackKey{}, cb)
}

// ReportBilledElsewhereUnbooked tells the callback registered by WithBilledElsewhereCallback, if any,
// that a call made under ctx was marked WithBilledElsewhere and, in the end, no library record books
// it either (#1590): a summary substitute or sweep question that did not commit or touch cache, or a
// panic that skipped the usual booking. usage is what that call actually cost. A no-op when ctx
// carries no callback.
func ReportBilledElsewhereUnbooked(ctx context.Context, usage PrefixUsage) {
	if cb, ok := ctx.Value(billedElsewhereCallbackKey{}).(BilledElsewhereCallback); ok && cb != nil {
		cb(ctx, usage)
	}
}
