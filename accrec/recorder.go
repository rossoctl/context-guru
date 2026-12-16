package accrec

import (
	"bytes"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/thinkcount"
)

// Usage is what one response billed, in tokens.
type Usage struct {
	FreshInput, CacheRead, CacheWrite, CacheWrite1h int64
}

// Accountant is the usage in the library's type. It is the one conversion: every host site that builds an
// accountant.Usage from a billed usage calls it.
func (u Usage) Accountant() accountant.Usage {
	return accountant.Usage{Input: int(u.FreshInput), CacheRead: int(u.CacheRead),
		CacheWrite: int(u.CacheWrite), CacheWrite1h: int(u.CacheWrite1h)}
}

// Recorder runs the accountant calls around one request. It holds the one Trackers of a host: a
// thread's state lives there between requests. A host builds one with NewRecorder and calls
// Begin, End and Price for each request. It keeps files, logs and metrics to itself (see
// SnapshotState and RestoreState for the state it keeps across a restart).
type Recorder struct {
	// Trackers holds each thread's state. Exported so a host test can break it on purpose.
	Trackers *accountant.Trackers
	// Siblings holds each thread's last forwarded body, for EntryFacts.SharedWarm.
	Siblings *SiblingStore
	// Tiers is the tier each thread's last write was billed at, for BilledTTL (issue #1078).
	Tiers *TierStore
	// Thinking holds the token count of each thinking block a response made, by its signature's key, so a block
	// the client sends back is priced at its own count (issue #1187, accountant design D16). Saved with the state.
	Thinking *thinkcount.Table
	// Clients holds the hash of each open request's client body, by request, from Begin to End.
	Clients sync.Map // *accountant.Request -> clientHash
	// Forwarded holds the forwarded body of each ended request, by request, from End to Price or Drop (#1533): the
	// request ratio is built from it, before Compute, for a cost the host reports as an operation.
	Forwarded sync.Map // *accountant.Request -> accountant.Body
	// Ended holds what Price needs of each ended request, by request, from End to Price or Drop: the thread, the
	// breakpoints, the facts and the request's place in the sibling store.
	Ended sync.Map // *accountant.Request -> endedRequest
	// OnEnd, when set, is called with each record after EndRequest. Tests only.
	OnEnd func(*accountant.Request, EndRecord)

	// rescueFactsMissing counts priced requests that followed keep-alive pings but found no ping facts.
	rescueFactsMissing atomic.Int64
}

// NewRecorder returns a Recorder with empty state.
func NewRecorder() *Recorder {
	return &Recorder{Trackers: accountant.NewTrackers(), Siblings: NewSiblingStore(), Tiers: NewTierStore(),
		Thinking: thinkcount.NewTable(0)}
}

// RecordThinking stores the thinking counts of one billed response. Nil-safe.
func (s *Recorder) RecordThinking(r thinkcount.Response) {
	if s != nil {
		s.Thinking.Record(r)
	}
}

// NoteRescueFactsMissing counts one priced request that followed pings and found no ping facts. Nil-safe.
func (s *Recorder) NoteRescueFactsMissing() {
	if s != nil {
		s.rescueFactsMissing.Add(1)
	}
}

// RescueFactsMissing is the count NoteRescueFactsMissing keeps. Nil-safe.
func (s *Recorder) RescueFactsMissing() int64 {
	if s == nil {
		return 0
	}
	return s.rescueFactsMissing.Load()
}

// clientHash is what Begin built from the client body, kept until End so a request that was forwarded unchanged does
// not hash the same bytes again. Hashing a 600 KB body costs 3 to 4 ms.
type clientHash struct {
	meta accountant.RequestMeta // the library keeps its record private, so End reads the meta from here
	raw  []byte
	body accountant.Body
	bps  []accountant.Breakpoint
}

// endedRequest is what End keeps for Price. Hashes, sizes and times only.
type endedRequest struct {
	thread accountant.Thread
	bps    []accountant.Breakpoint
	facts  accountant.EntryFacts
	ref    SiblingRef
	at     time.Time // the request's own time (meta.At), for the tier store's trim
}

// EndRecord is what End gave EndRequest. The library keeps its record in unexported fields, so a test
// that checks the bodies the library saw reads them here. ClientBP/ForwardBP are Client's/Forwarded's
// own breakpoints: a component can add or remove a cache mark on the way upstream, so the two lists can
// differ (docs/events/events.md §6.5, body.in/body.out).
type EndRecord struct {
	Client, Forwarded   accountant.Body
	ClientBP, ForwardBP []accountant.Breakpoint
}

// Drop forgets the client hash of a request that will never end: a panic between Begin and End makes the host
// send the original body, and End is the only other place that removes the entry. Nil-safe.
func (s *Recorder) Drop(req *accountant.Request) {
	if s != nil && req != nil {
		s.Clients.Delete(req)
		s.Forwarded.Delete(req)
		// A request that ends here without a Price got no usage: it did not write the cache, so the sibling store
		// forgets it. Price removes the entry first for a request that was priced, so this does nothing for it.
		if v, ok := s.Ended.LoadAndDelete(req); ok {
			s.Siblings.Forget(v.(endedRequest).ref)
		}
	}
}

// Begin opens the request record with the client body, before any component ran. The Trackers bound
// their own memory (accountant design §6.1, Memory), so there is nothing to sweep here.
func (s *Recorder) Begin(meta accountant.RequestMeta, client []byte) *accountant.Request {
	body, bps := accwire.For(client).Parse(client, s.Thinking.Lookup)
	req := s.Trackers.BeginRequest(meta, body, bps)
	s.Clients.Store(req, clientHash{meta: meta, raw: client, body: body, bps: bps})
	return req
}

// End records the operations, then the thread and the forwarded body. Every op is added, replays
// included: the library replaces an active change by the reported op with the same ChangeID
// (accountant internal/engine/compute.go, items()), so a change is priced once and unique_change never fires.
// Skipping a replay here would lose the op whenever Compute ends the change on this request.
func (s *Recorder) End(req *accountant.Request, th accountant.Thread, forwarded []byte, ops []accountant.Operation, facts accountant.EntryFacts) EndRecord {
	for _, op := range ops {
		req.Add(op)
	}
	var fwd accountant.Body
	var fwdBP []accountant.Breakpoint
	var client accountant.Body
	var clientBP []accountant.Breakpoint
	var meta accountant.RequestMeta
	if v, ok := s.Clients.LoadAndDelete(req); ok {
		client, meta = v.(clientHash).body, v.(clientHash).meta
		clientBP = v.(clientHash).bps
		if bytes.Equal(v.(clientHash).raw, forwarded) {
			fwd, fwdBP = client, clientBP
		} else {
			fwd, fwdBP = accwire.For(forwarded).Parse(forwarded, s.Thinking.Lookup)
		}
	} else {
		fwd, fwdBP = accwire.For(forwarded).Parse(forwarded, s.Thinking.Lookup)
	}
	var ref SiblingRef
	// A ping gates the sibling scan: only a thread a ping kept warm can earn a rescue that reads SharedWarm.
	facts.SharedWarm, ref = s.Siblings.Enter(meta, th.ID, facts.TTL, fwd, fwdBP, facts.PingWindow != "")
	req.EndRequest(th, fwd, fwdBP, facts)
	s.Ended.Store(req, endedRequest{thread: th, bps: fwdBP, facts: facts, ref: ref, at: meta.At})
	s.Forwarded.Store(req, fwd)
	rec := EndRecord{Client: client, Forwarded: fwd, ClientBP: clientBP, ForwardBP: fwdBP}
	if s.OnEnd != nil {
		s.OnEnd(req, rec)
	}
	return rec
}

// ThreadOf is the library thread for a thread id and, when the thread continues another by content, its parent.
// A continuing thread starts with no state of its own: accountant carries Thread.Parent and does not read it
// (design §4.1).
func ThreadOf(id string, parent string, hasParent bool) accountant.Thread {
	t := accountant.Thread{ID: ThreadID(id)}
	if hasParent {
		t.Parent = ThreadID(parent)
	}
	return t
}

// Compute prices the request. It stores the new ThreadState (so a shadow run still advances it).
func (s *Recorder) Compute(req *accountant.Request, u Usage) accountant.Result {
	return req.Compute(u.Accountant())
}

// ComputeSafe is Compute for the request path. The library asks the host to wrap Compute, and the rule is
// to fail open: a panic here would unwind through the host's finish and lose the log line and the dashboard row
// of a request that was already forwarded. It reports ok=false instead, the request is recorded with no saving
// (PriceMode falls back with no_result), and the panic is logged. Tests call Compute, so a panic still fails them.
func (s *Recorder) ComputeSafe(req *accountant.Request, u Usage) (res accountant.Result, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("accountant: Compute panicked; the request is recorded with no saving", "panic", r)
			res, ok = accountant.Result{}, false
		}
	}()
	return s.Compute(req, u), true
}

// PriceIn is what Price needs of one finished request.
type PriceIn struct {
	Status, Rounds int
	// NoResult is the reason an earlier step gave for booking no figure (a deferral that could not be placed). "" if none.
	NoResult string
	Usage    Usage
	// BeforeCompute, when set, runs once, just before the library prices the request and only when it will. The
	// host uses it to set the entry's billed tier on its facts (BilledTTL), which Compute reads.
	BeforeCompute func()
	// AfterCompute, when set, runs once with the result, right after the library priced the request and before the
	// rescue counter and the ping-facts drop. It does not run when the request books no figure. The host books the
	// result here (event, metrics), so those side effects keep their order.
	AfterCompute func(accountant.Result)
	// Session and Thread are the ping store's key. KaPings is how many pings went out in the gap this request ended.
	// PingWindow is the window of the ping facts the request read when it opened, "" if it read none.
	Session, Thread string
	KaPings         int
	PingWindow      string
	Pings           *PingStore
}

// PriceOut is what Price decided. NoResult is PriceIn.NoResult, or the reason the request books no figure.
type PriceOut struct {
	Result   accountant.Result
	Priced   bool // Result is set
	NoResult string
}

// Price prices one finished request, or says why it books no figure. The rules for which request books none are
// ShouldCompute's (a rejected status, a deferral that could not be placed, several upstream rounds) and a panic in
// the library (ComputePanicked). It also counts a request that followed pings and found no ping facts, and
// spends the ping facts it read: they belong to the next priced request only.
func (s *Recorder) Price(req *accountant.Request, in PriceIn) PriceOut {
	defer s.Forwarded.Delete(req) // the body served BeforeCompute (RatioFor); nothing reads it after the request is priced
	defer s.Ended.Delete(req)
	out := PriceOut{NoResult: in.NoResult}
	ended, tracked := s.Ended.Load(req)
	compute, why := ShouldCompute(in.Status, in.Rounds, in.NoResult)
	if !compute {
		if tracked && Rejected(in.Status) { // a refused request wrote nothing: it is no sibling
			s.Siblings.Forget(ended.(endedRequest).ref)
		}
		out.NoResult = why
		return out
	}
	if tracked {
		s.overruleSibling(req, ended.(endedRequest), in.Usage)
	}
	if in.BeforeCompute != nil {
		in.BeforeCompute()
	}
	if res, ok := s.ComputeSafe(req, in.Usage); ok {
		out.Result, out.Priced = res, true
		if in.AfterCompute != nil {
			in.AfterCompute(res)
		}
	} else {
		out.NoResult = ComputePanicked
	}
	// Pings went out in the gap this request ended, yet no ping facts were found for its thread:
	// the credit for them is lost. Count it, so a host that does not wire the ping side shows.
	if in.KaPings > 0 && in.PingWindow == "" {
		s.NoteRescueFactsMissing()
	}
	// The ping facts were read for this request; now that it is priced they are spent.
	in.Pings.Drop(PingKey(in.Session, in.Thread), in.PingWindow)
	return out
}

// sharedWriteMargin is the allowance for the byte-to-token estimate of the shared prefix, as a divisor: the reader
// must have read less than the prefix by more than 1/16 of it to count as having written it. A miss to be
// judged a hit costs a too high saving; a hit judged a miss costs a too low one, which is the safe direction.
const sharedWriteMargin = 16

// overruleSibling lets the usage overrule the sibling store. The store said a sibling kept a prefix of the request
// warm (EntryFacts.SharedWarm), and the library takes that prefix off the ping rescue. If the response shows that
// the request WROTE part of that prefix, it read less of it than the prefix holds, the sibling's write was not readable
// to it (the two started almost together) and the request paid for the prefix itself. Then the sibling reduces
// nothing: SharedWarm is cleared and the library gets the request again with the same thread, body, breakpoints and
// facts. It runs before the host's BeforeCompute, which lowers the TTL on the record. EndRequest takes a new
// copy of the thread's state, which is the state at this call, and the replace is guarded by its version as before.
func (s *Recorder) overruleSibling(req *accountant.Request, e endedRequest, u Usage) {
	w := e.facts.SharedWarm
	if w == nil || u.CacheWrite <= 0 {
		return
	}
	v, ok := s.Forwarded.Load(req)
	if !ok {
		return
	}
	fwd := v.(accountant.Body)
	ratio := s.RatioFor(req, u)
	if ratio == nil {
		return
	}
	var idx int
	switch w.Section {
	case accountant.SectionTools:
		idx = 0
	case accountant.SectionSystem:
		idx = 1
	case accountant.SectionMessages:
		idx = 2
	default:
		return
	}
	last := fwd.Start[idx] + w.Index
	if w.Index < 0 || last >= len(fwd.Pos) {
		return
	}
	// text leaves out the media and the opaque bytes, so shared is below the billed tokens of the prefix. That
	// biases the overrule to "keep the credit" (the safe direction).
	text := 0
	for _, p := range fwd.Pos[:last+1] {
		text += int(p.Bytes - p.Media - p.Opaque)
	}
	shared := int64(ratio.Tokens(text))
	// On a small prefix, shared/16 can be smaller than one 128-token read step, so a warm read short by one step
	// can be judged a miss. The over-credit is then bounded by one read step.
	if u.CacheRead >= shared-shared/sharedWriteMargin {
		return
	}
	e.facts.SharedWarm = nil
	req.EndRequest(e.thread, fwd, e.bps, e.facts)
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
	Pings            *PingStore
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
	out.Client, out.ClientBP = rec.Client, rec.ClientBP
	// events.md §6.5: body.out is the body that went upstream. billed is what the accountant prices
	// (accrec/billed.go: under tool deferral it is a stub of the forwarded definition, smaller than
	// what was actually sent), not the sent bytes — End's own parse of it is right for the accountant,
	// wrong for the events copy. The common case (no deferral, or nothing to defer) has billed ==
	// in.Forwarded byte for byte, so End's parse already is the sent body's parse: reuse it, no second
	// parse. Only a placed deferral needs its own parse of the real sent bytes.
	if bytes.Equal(billed, in.Forwarded) {
		out.Forwarded, out.ForwardBP = rec.Forwarded, rec.ForwardBP
	} else {
		out.Forwarded, out.ForwardBP = accwire.For(in.Forwarded).Parse(in.Forwarded, s.Thinking.Lookup)
	}
	return out
}

// LowerTTL sets the entry TTL to the tier the response billed, when a gateway downgraded the tier the request asked
// for (1h), and returns the facts. It applies BilledTTL, which holds the rule. It runs after the usage arrives and
// before Compute, which reads the facts' TTL for the verdict and stores it as the entry's TTL. The library lowers the
// facts' TTL and the TTL of every 1h breakpoint together, on a copy. Nil-safe: a nil request changes nothing.
// A host must call LowerTTL only after Price starts (inside BeforeCompute): when the overrule fires, its second
// EndRequest passes the breakpoints as they were at End, so a lowering made before Price is lost.
func (s *Recorder) LowerTTL(req *accountant.Request, session, thread string, f accountant.EntryFacts, cacheWrite, cacheWrite1h int64) accountant.EntryFacts {
	if req == nil {
		return f
	}
	var at time.Time // a request with no End has no time; the tier store then trims it first
	if v, ok := s.Ended.Load(req); ok {
		at = v.(endedRequest).at
	}
	if BilledTTL(s.Tiers, PingKey(session, thread), f, cacheWrite, cacheWrite1h, at) {
		f.TTL = BaseTTL
		req.LowerTTL(BaseTTL)
		if v, ok := s.Ended.Load(req); ok { // the sibling store holds the 1-hour breakpoints of this request: they live 5 minutes
			s.Siblings.LowerOneHour(v.(endedRequest).ref)
		}
	}
	return f
}

// RatioFor is the request ratio of an ended request, before Compute: the provider's billed tokens of the forwarded
// text (accountant.NewRatio), the same ratio Compute builds. A host uses it to convert the bytes of a cost it
// reports as an operation, so the operation and the figure share one ratio (#1533). nil when the request has no
// forwarded body here, the usage bills nothing, or the ratio is out of range (accountant check 9): the host keeps its fallback. Nil-safe.
func (s *Recorder) RatioFor(req *accountant.Request, u Usage) *accountant.Ratio {
	if s == nil || req == nil {
		return nil
	}
	v, ok := s.Forwarded.Load(req)
	if !ok {
		return nil
	}
	a := u.Accountant()
	billed := a.Input + a.CacheRead + a.CacheWrite
	if billed <= 0 {
		return nil
	}
	r := accountant.NewRatio(billed, v.(accountant.Body))
	if !r.InRange() {
		return nil // Compute would refuse this ratio (check 9) and set no Result.Ratio: a host keeps its fallback
	}
	return &r
}

// RatioTextFor is the request ratio's text counts that a thread keeps for its next turn (#1533): the provider's billed
// tokens of the forwarded text and its bytes. It is the rule for which ratio a thread keeps, so a host only calls it.
// 0, 0 (keep none) when the request books no figure (ShouldCompute: a rejected status, or several upstream rounds,
// where the body is the first round's and the usage is the last's), when the ratio is out of range or missing
// (RatioFor), or when it is capped (its text ratio is a floor). Nil-safe.
func (s *Recorder) RatioTextFor(req *accountant.Request, u Usage, status, rounds int) (tokens, bytes int) {
	if compute, _ := ShouldCompute(status, rounds, ""); !compute {
		return 0, 0
	}
	r := s.RatioFor(req, u)
	if r == nil || r.Capped() {
		return 0, 0
	}
	return r.Text()
}
