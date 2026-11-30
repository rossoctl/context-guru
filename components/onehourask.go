package components

import (
	"context"
	"sync/atomic"
)

// The 1-hour question (#1561). DEPRECATED since v0.7.12: the keeper never sets it, and the whole file is
// removed in the release after v0.7.12 (N+1).
//
// A prefix question reads the cache entry of the held request. When it stands in for the 1-hour ping of a
// 1-hour-on-wait wait, it must leave that entry at 1 hour, so every cache marker of its body is relabelled
// to 1 hour, the same relabel the ping uses (apply.RelabelAllTTL1h). The keeper asks for that with
// WithOneHourMarkers. The host's PrefixAsker reads the request on its context, relabels the body it sends
// (apply.RelabelPrefixBodyForAsk does both steps) and reports what it did with NoteOneHour, so the keeper can
// see whether the question really went out at 1 hour. A host asker that does nothing counts nothing, and the
// keeper then treats the question as a 5-minute call and still sends the 1-hour ping.

type oneHourKey struct{}

// OneHourAsk counts the prefix calls that were asked to relabel. Safe for concurrent use.
// Deprecated: since v0.7.12 the keeper never asks for 1-hour markers on a prefix call, so this is inert. It
// stays so that a host (Cortex) that calls it still builds. Removed in the release after v0.7.12 (N+1).
type OneHourAsk struct {
	relabelled, plain atomic.Int64
}

// WithOneHourMarkers asks every prefix call made with the returned context to relabel all cache
// markers to 1 hour. The returned OneHourAsk tells what the calls did.
// Deprecated: since v0.7.12 the keeper never asks for 1-hour markers on a prefix call, so this is inert. It
// stays so that a host (Cortex) that calls it still builds. Removed in the release after v0.7.12 (N+1).
func WithOneHourMarkers(ctx context.Context) (context.Context, *OneHourAsk) {
	a := &OneHourAsk{}
	return context.WithValue(ctx, oneHourKey{}, a), a
}

// OneHourRequested reports whether the caller of a prefix call asked for 1-hour markers
// (WithOneHourMarkers). A host's own PrefixAsker that builds its own body reads it, relabels with
// apply.RelabelAllTTL1h when it is true, and then reports the result with NoteOneHour.
// Deprecated: since v0.7.12 the keeper never asks for 1-hour markers on a prefix call, so this is inert. It
// stays so that a host (Cortex) that calls it still builds. Removed in the release after v0.7.12 (N+1).
func OneHourRequested(ctx context.Context) bool {
	a, _ := ctx.Value(oneHourKey{}).(*OneHourAsk)
	return a != nil
}

// NoteOneHour records that a prefix call asked for 1-hour markers went out relabelled or plain. It does
// nothing when none was asked for. A host asker that never calls it leaves the question counted as plain.
// Deprecated: since v0.7.12 the keeper never asks for 1-hour markers on a prefix call, so this is inert. It
// stays so that a host (Cortex) that calls it still builds. Removed in the release after v0.7.12 (N+1).
func NoteOneHour(ctx context.Context, relabelled bool) {
	a, _ := ctx.Value(oneHourKey{}).(*OneHourAsk)
	if a == nil {
		return
	}
	if relabelled {
		a.relabelled.Add(1)
	} else {
		a.plain.Add(1)
	}
}

// AllRelabelled reports whether at least one call went out and every call that went out carried its
// markers at 1 hour. Nil-safe: no ask means false.
func (a *OneHourAsk) AllRelabelled() bool {
	return a != nil && a.relabelled.Load() > 0 && a.plain.Load() == 0
}
