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
// hook once for the call, and marks in the record what the hook books (CallBooking), so the request that later
// takes the record books only the rest. The record still reaches that request, for the dashboard's rows.
//
// The two marks are separate because hosts differ. A host with a detached ledger (Cortex) books both the event
// and the spend in its hook. A host with no detached ledger (the context-guru proxy) sends the event in its
// hook and books the spend on the request that takes the record, so its figure is the same with events on and
// off.

// CallBooking says what a CallRecordHook books for each late call.
type CallBooking struct {
	// Event: the hook sends the call's accountant.call event. The call is marked ModelCall.EventSent, and
	// accrec.RunCalls and accrec.LateCalls skip it at the next request.
	Event bool
	// Spend: the hook books the call's spend (a detached ledger). The call is marked ModelCall.SpendBooked, and
	// accrec.LateSpendOps skips it at the next request.
	Spend bool
}

// CallRecordHook books one late call when its record is written. session is the session of the record. call has
// both marks false, so the host books it with the same functions as any late call (accrec.LateCall,
// accrec.LateSpendOps). It runs on the goroutine of the call, after the record is written, with no lock held.
// It must be quick and must not panic.
//
// Known gap: the record is written, with the marks set, before the hook runs. A hook that panics (recovered
// and logged) or a process that stops between the write and the hook books nothing, and the next request skips
// what the marks name. The library chose this over the opposite risk, a call booked twice.
type CallRecordHook func(session string, call ModelCall)

type callRecordHookKey struct{}

type callRecordHookReg struct {
	hook  CallRecordHook
	books CallBooking
}

// WithCallRecordHook registers hook on ctx, the request context the host gives the library, with what the
// hook books for each call. A late call keeps the context of the request that started it, so the hook is found
// when the call ends, also on the keeper's substitute and the sweep question. The hook captures what the host
// needs to book the call (its events emitter, the tenant, the pricer); it should not keep the whole request
// alive. A nil hook, or one that books nothing, registers nothing.
func WithCallRecordHook(ctx context.Context, hook CallRecordHook, books CallBooking) context.Context {
	if hook == nil || books == (CallBooking{}) {
		return ctx
	}
	return context.WithValue(ctx, callRecordHookKey{}, callRecordHookReg{hook: hook, books: books})
}

// CallRecordHookFrom returns the hook registered on ctx and what it books, or nil.
func CallRecordHookFrom(ctx context.Context) (CallRecordHook, CallBooking) {
	if ctx == nil {
		return nil, CallBooking{}
	}
	r, _ := ctx.Value(callRecordHookKey{}).(callRecordHookReg)
	return r.hook, r.books
}

// RunCallRecordHook calls hook for call, and recovers and logs a panic. A nil hook is a no-op.
func RunCallRecordHook(hook CallRecordHook, session string, call ModelCall) {
	if hook == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("cg.call_record_hook.panic: recovered; the call keeps its marks", "panic", fmt.Sprint(r))
		}
	}()
	hook(session, call)
}
