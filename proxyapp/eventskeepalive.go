package proxyapp

import (
	"log/slog"
	"sync/atomic"

	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/context-guru/components"
)

// eventsKeepAliveSink implements components.KeepAliveEmitter so a tee'd-in instance makes the
// events stream (Sub-plan C3, docs/accountant/events-integration-plan.md) emit one
// accountant.ping record per ping decision the keeper attempts. Component and Run are no-ops, the
// same reason dashEmitter and components.NopEmitter carry them: the events schema's ping shape has
// no per-component or per-run facts.
//
// em is set after construction, the same reason dashEmitter's metrics field is (see its own
// comment): this value is threaded into the boot-time Tee before eventsexport.Start has run.
// atomic.Pointer, not a plain field, for the same reason dashEmitter uses one for its late-set
// field: the keeper calls KeepAlivePing from its own goroutine.
type eventsKeepAliveSink struct {
	em atomic.Pointer[events.Emitter]
}

func (*eventsKeepAliveSink) Component(components.Report) {}
func (*eventsKeepAliveSink) Run(components.RunReport)    {}

// KeepAlivePing is nil-safe on an unset emitter (events.enabled off, the default, or before boot
// has set it). A panic here must not end the process, so recover and drop the row, the same rule
// issue #918 set for the dashboard's own sink.
func (s *eventsKeepAliveSink) KeepAlivePing(r components.KeepAliveReport) {
	em := s.em.Load()
	if em == nil {
		return
	}
	defer func() {
		if p := recover(); p != nil {
			slog.Error("context-guru: events ping row panicked; the row is dropped", "panic", p)
		}
	}()
	p := accrec.BuildPing(r)
	// x.thread_kind (context-guru#1916): accrec cannot set this itself (accrec.CallEvent's own
	// doc comment on the import cycle applies here too), so the caller sets it, from the SAME raw
	// r.Thread id BuildPing already gave Ping.ThreadID.
	p.Extra = map[string]any{cgevents.ExtraThreadKind: cgevents.ThreadKind(r.Thread)}
	em.Ping(p)
}

// KeepAliveRefused emits a ping the keeper decided not to send (components.KeepAliveRefusalEmitter): one
// record with outcome "refused" and its reason (accrec.PingFields). Nil-safe and fail-open, as KeepAlivePing.
func (s *eventsKeepAliveSink) KeepAliveRefused(r components.KeepAliveReport) {
	if r.RefuseReason == "" {
		return
	}
	s.KeepAlivePing(r)
}
