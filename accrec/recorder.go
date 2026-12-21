package accrec

import (
	"bytes"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/record"
	"github.com/rossoctl/accountant/host/thinkcount"
	"github.com/rossoctl/accountant/host/wire"
	"github.com/rossoctl/context-guru/accwire"
)

// The Recorder lives in the accountant's host/record, once for every host. accrec adds only what is
// the host's own: the thread name "main" (ThreadID), Record (the envelope operations, the billed body
// and the entry facts), and the reasons a request books no figure (ShouldCompute, NoResultWhy). These
// aliases keep the names the proxy and the tests use.
type (
	// Usage is what one response billed, in tokens (record.Usage).
	Usage = record.Usage
	// EndRecord is what End gave EndRequest (record.EndRecord).
	EndRecord = record.EndRecord
	// PriceIn is what Price needs of one finished request (record.PriceIn).
	PriceIn = record.PriceIn
	// PriceOut is what Price decided (record.PriceOut).
	PriceOut = record.PriceOut
)

// Recorder runs the accountant calls around one request. It is record.Recorder with TrackRequests on,
// plus Record. A host builds one with NewRecorder and calls Begin, End and Price for each request. It
// keeps files, logs and metrics to itself (see SnapshotState and RestoreState for the state it keeps
// across a restart). Its methods that accept a nil Recorder are written out below, because a method
// promoted through the embedded pointer cannot.
type Recorder struct {
	*record.Recorder
}

// NewRecorder returns a Recorder with empty state.
func NewRecorder() *Recorder {
	r := record.NewRecorder()
	r.TrackRequests = true
	return &Recorder{Recorder: r}
}

// ThreadOf is the library thread for a thread id and, when the thread continues another by content, its parent.
// It maps the primary thread to "main" (ThreadID).
func ThreadOf(id string, parent string, hasParent bool) accountant.Thread {
	return record.ThreadOf(ThreadID(id), ThreadID(parent), hasParent)
}

// RecordThinking stores the thinking counts of one billed response. Nil-safe.
func (s *Recorder) RecordThinking(r thinkcount.Response) {
	if s != nil {
		s.Recorder.RecordThinking(r)
	}
}

// NoteRescueFactsMissing counts one priced request that followed pings and found no ping facts. Nil-safe.
func (s *Recorder) NoteRescueFactsMissing() {
	if s != nil {
		s.Recorder.NoteRescueFactsMissing()
	}
}

// RescueFactsMissing is the count NoteRescueFactsMissing keeps. Nil-safe.
func (s *Recorder) RescueFactsMissing() int64 {
	if s == nil {
		return 0
	}
	return s.Recorder.RescueFactsMissing()
}

// Drop forgets what a request that will never end holds. Nil-safe.
func (s *Recorder) Drop(req *accountant.Request) {
	if s != nil {
		s.Recorder.Drop(req)
	}
}

// RatioFor is the request ratio of an ended request, before Compute (record.Recorder.RatioFor). Nil-safe.
func (s *Recorder) RatioFor(req *accountant.Request, u Usage) *accountant.Ratio {
	if s == nil {
		return nil
	}
	return s.Recorder.RatioFor(req, u)
}

// RatioTextFor is the text counts of the request ratio that a thread keeps for its next turn
// (record.Recorder.RatioTextFor). Nil-safe.
func (s *Recorder) RatioTextFor(req *accountant.Request, u Usage, status, rounds int) (tokens, bytes int) {
	if s == nil {
		return 0, 0
	}
	return s.Recorder.RatioTextFor(req, u, status, rounds)
}

// LowerTTL sets the entry TTL to the tier the response billed, when a gateway downgraded the tier the request asked
// for (1h), and returns the facts (record.Recorder.LowerTTL, with the thread's PingKey). A host must call it only
// inside PriceIn.BeforeCompute. Nil-safe.
func (s *Recorder) LowerTTL(req *accountant.Request, session, thread string, f accountant.EntryFacts, cacheWrite, cacheWrite1h int64) accountant.EntryFacts {
	if s == nil {
		return f
	}
	return s.Recorder.LowerTTL(req, record.PingKey(session, thread), f, cacheWrite, cacheWrite1h)
}

// RecordIn is what Record needs of one request, after the pipeline ran.
type RecordIn struct {
	Meta accountant.RequestMeta
	// Client is the body the agent sent. PreDefer is the body tool deferral read, nil on a request it did not change.
	Client, PreDefer []byte
	// Forwarded is the body sent upstream. Ops are the pipeline's operations; Record appends the envelope ones.
	Forwarded []byte
	Ops       []accountant.Operation
	// ThreadID is the thread's id. Parent is the thread it continues by content, when HasParent.
	ThreadID, Parent string
	HasParent        bool
	Provider         bschemas.ModelProvider
	Route            string
	Pings            *record.PingStore
}

// RecordOut is what Record decided. NoResult is set only when the request books no figure (a deferral that
// could not be placed). Client/Forwarded and ClientBP/ForwardBP are End's own EndRecord, carried through
// for the accountant.request record's body.in/body.out (docs/events/events.md §6.5, Sub-plan C6).
type RecordOut struct {
	Thread   string
	Facts    accountant.EntryFacts
	NoResult string

	Client, Forwarded   accountant.Body
	ClientBP, ForwardBP []accountant.Breakpoint
}

// Record records the thread, the forwarded body and the operations of an open request. A thread that continues
// another by content names it as its parent, but starts with no state of its own: accountant carries Thread.Parent
// and does not read it (design §4.1).
func (s *Recorder) Record(req *accountant.Request, in RecordIn) RecordOut {
	t := ThreadOf(in.ThreadID, in.Parent, in.HasParent)
	out := RecordOut{Thread: t.ID}
	// The envelope changes report no operation of their own: EnvelopeOpsFor finds them from the two
	// bodies. Appended after the pipeline's ops, because the tools and system positions do not move
	// with a message splice.
	//
	// The library gets the prompt the provider BILLS (accountant R56, billedBody), not the bytes sent: a tool
	// deferred with defer_loading is a stub in it. The sent bytes still decide the cache facts below.
	billed, noResult := BilledForwarded(in.Forwarded, in.PreDefer)
	out.NoResult = noResult
	ops := append(append([]accountant.Operation(nil), in.Ops...), EnvelopeOpsFor(in.Client, billed, in.PreDefer)...)
	// The splice lists are all or nothing: one splice without them takes them off every splice of the request.
	accwire.SpliceListsAllOrNothing(ops)
	facts := EntryFacts(in.Provider, in.Meta.Model, in.Forwarded, in.Pings, in.Meta.Session, t)
	out.Facts = facts
	rec := s.End(req, t, billed, ops, facts)
	// The library's EndRecord holds the forwarded (billed) breakpoints only. When the client body is the billed body
	// they are the client's too; else parse the client body for its own list (a component changed the body).
	out.Client = rec.Client
	if bytes.Equal(in.Client, billed) {
		out.ClientBP = rec.Breakpoints
	} else {
		_, out.ClientBP, _ = wire.ParseCounted(in.Client, s.Thinking.Lookup)
	}
	// events.md §6.5: body.out is the body that went upstream. billed is what the accountant prices
	// (accrec/billed.go: under tool deferral it is a stub of the forwarded definition, smaller than
	// what was actually sent), not the sent bytes — End's own parse of it is right for the accountant,
	// wrong for the events copy. The common case (no deferral, or nothing to defer) has billed ==
	// in.Forwarded byte for byte, so End's parse already is the sent body's parse: reuse it, no second
	// parse. Only a placed deferral needs its own parse of the real sent bytes.
	if bytes.Equal(billed, in.Forwarded) {
		out.Forwarded, out.ForwardBP = rec.Forwarded, rec.Breakpoints
	} else {
		out.Forwarded, out.ForwardBP, _ = wire.ParseCounted(in.Forwarded, s.Thinking.Lookup)
	}
	return out
}
