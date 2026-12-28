package components

import (
	"context"
	"fmt"
	"log/slog"
)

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
//     cache, or a panic that skips the usual booking) is never booked on a ping row (#1590). The
//     library's own deferred ledger (deferUsage/deferDetailOnly) still queues most of these for a later
//     real request, but a host that cannot read that ledger — the reason this mark exists at all — has
//     no other record of them. A host that needs that usage registers a BilledElsewhereCallback with
//     WithBilledElsewhereCallback before passing ctx into the library; the library calls it via
//     ReportBilledElsewhereUnbooked at each of these points, so the host can book the call once, itself.
//  4. An ordinary keep-alive ping carries no mark. Its dispatch states Purpose keepalive.ping
//     (dispatch.Request.Purpose). The host must skip that purpose too.
//
// The library does not read the mark itself, except that one call site (askOneBatch) also reads it to
// decide whether a panicked batch's usage is worth reporting at all. Finding a registered
// BilledElsewhereCallback is a separate lookup, by its own context key. The context-guru proxy does
// not meter its dispatcher, so it registers no callback, and ReportBilledElsewhereUnbooked is then a
// no-op for it. A call that no keeper ping row carries (the warm question, the summary a turn
// commissions) never gets the mark. For a host without a callback, the deferred ledger or the meter is
// the only record of these calls, and the meter alone for a host that cannot read that ledger.

//
// One booking path (#1844) replaces this for a host that books from the library's own records. Such a host's
// model writes each call to the call's sink (cheapmodel.BeginCall and Call.End), and the host books from
// Report.Calls only: accrec.CallOps for the inline calls, accrec.LateCalls for the late ones. It does not
// meter its dispatcher, so it reads no mark and registers no callback. A substitute that the keeper books
// on its ping is already a BilledElsewhere record: CallOps makes no spend for it, and its call event has no
// cost. The mark and the callback stay for a host that still meters its dispatcher.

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
//
// Deprecated: a host books from Report.Calls instead (cheapmodel.BeginCall in its model, then
// accrec.CallOps and accrec.LateCalls), so no call needs a callback. It stays until the last host moves.
type BilledElsewhereCallback func(ctx context.Context, usage PrefixUsage)

type billedElsewhereCallbackKey struct{}

// WithBilledElsewhereCallback registers cb on ctx, in addition to whatever WithBilledElsewhere marks
// elsewhere on ctx later. A host that meters its own dispatcher calls this once, before passing ctx
// into the library, so cb stays reachable through every WithBilledElsewhere call the library makes
// downstream (a context.Value lookup walks up to a parent's value). The context-guru proxy registers
// no callback, so ReportBilledElsewhereUnbooked is a no-op for it.
//
// Deprecated: see BilledElsewhereCallback. A host that books from Report.Calls must not register it, or
// it books those calls twice.
func WithBilledElsewhereCallback(ctx context.Context, cb BilledElsewhereCallback) context.Context {
	return context.WithValue(ctx, billedElsewhereCallbackKey{}, cb)
}

// ReportBilledElsewhereUnbooked tells the callback registered by WithBilledElsewhereCallback, if any,
// that a call made under ctx was marked WithBilledElsewhere and did not end up booked on a ping row
// (#1590): a summary substitute or sweep question that did not commit or touch cache, or a panic that
// skipped the usual booking. The library's own deferred ledger may still carry some of these for a
// later real request; a host registers a callback precisely because it cannot read that ledger, so
// this reports on every such call regardless. usage is what that call actually cost. A no-op when ctx
// carries no callback. Several call sites call this from inside their own panic recover, including one
// (callReportingPanicUnbooked) that then re-panics — a host callback that itself panics must not turn
// that into a second, different crash, so this recovers it and logs rather than propagating it.
func ReportBilledElsewhereUnbooked(ctx context.Context, usage PrefixUsage) {
	cb, ok := ctx.Value(billedElsewhereCallbackKey{}).(BilledElsewhereCallback)
	if !ok || cb == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("cg.billed_elsewhere.callback_panic: recovered; the call's own outcome stands",
				"panic", fmt.Sprint(r))
		}
	}()
	cb(ctx, usage)
}
