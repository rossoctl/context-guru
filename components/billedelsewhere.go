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
//     cache) is booked nowhere (#1590).
//  4. An ordinary keep-alive ping carries no mark. Its dispatch states Purpose keepalive.ping
//     (dispatch.Request.Purpose). The host must skip that purpose too.
//
// The library does not read the mark. The context-guru proxy does not meter its dispatcher, so it never
// does. A call that no keeper ping row carries (the warm question, the summary a turn commissions) never
// gets the mark. The deferred replay is a record, but a host may not read it. For such a host, the meter
// is the only record of those calls.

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
