package components

import (
	"context"
	"fmt"
	"log/slog"
)

// The late-call record hook (#1844, rossoctl/cortex#2600 option B).
//
// A late call (a detached summary, a sweep question, a keep-alive substitute, a late call that failed) is
// written to the session's deferred record when it ends. Without a hook, the host books it only when the
// session's next request takes that record, so a session with no next request loses it, and the host books
// it late. A host that registers a hook books each late call when its record is written: the library calls the
// hook once for the call, and marks the call Booked, so the request that later takes the record does not book
// it again (accrec.LateCalls and accrec.LateSpendOps skip a Booked call). The record still reaches that request,
// for the dashboard's rows.

// CallRecordHook books one late call when its record is written. session is the session of the record. call has
// Booked false, so the host books it with the same functions as any late call (accrec.LateCall,
// accrec.LateSpendOps). It runs
// on the goroutine of the call, after the record is written, with no lock held. It must be quick and must not
// panic; a panic is recovered and logged, and the call stays marked Booked.
type CallRecordHook func(session string, call ModelCall)

type callRecordHookKey struct{}

// WithCallRecordHook registers hook on ctx, the request context the host gives the library. A late call keeps
// the context of the request that started it, so the hook is found when the call ends, also on the keeper's
// substitute and the sweep question. The hook captures what the host needs to book the call (its events
// emitter, the tenant, the pricer); it should not keep the whole request alive.
func WithCallRecordHook(ctx context.Context, hook CallRecordHook) context.Context {
	if hook == nil {
		return ctx
	}
	return context.WithValue(ctx, callRecordHookKey{}, hook)
}

// CallRecordHookFrom returns the hook registered on ctx, or nil.
func CallRecordHookFrom(ctx context.Context) CallRecordHook {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(callRecordHookKey{}).(CallRecordHook)
	return h
}

// RunCallRecordHook calls hook for call, and recovers and logs a panic. A nil hook is a no-op.
func RunCallRecordHook(hook CallRecordHook, session string, call ModelCall) {
	if hook == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("cg.call_record_hook.panic: recovered; the call stays booked", "panic", fmt.Sprint(r))
		}
	}()
	hook(session, call)
}
