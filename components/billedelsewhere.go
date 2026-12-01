package components

import "context"

// The "billed elsewhere" mark (rossoctl/cortex#2199).
//
// Some model calls the library makes are already booked by one of its own records: the keeper books a
// substitute call (a summary or a sweep question sent in place of a ping) on the ping it replaced
// (accrec.KeepAliveEntries). A host that meters its own dispatcher books every call it sends, so it
// would book such a call a second time. The library sets this mark on the context of those calls. A
// metered host reads it and skips the call.
//
// The library does not read the mark. The context-guru proxy does not meter its dispatcher, so it never
// does. A call that no other record carries (the warm question, the summary a turn commissions) never
// gets the mark: for a metered host, the meter is its only record.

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
