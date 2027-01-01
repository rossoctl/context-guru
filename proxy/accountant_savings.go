package proxy

import (
	"sync"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/thinkcount"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/cachecause"
)

// savingsTracker is the proxy's host of the accrec.Recorder. The Recorder holds the accountant logic and the
// state of every thread. This type adds what only the proxy has: the state file (accountant_state.go) and the
// proxy's Usage type. The fields below are views of the Recorder's own pieces, so the host code reads them by name.
type savingsTracker struct {
	*accrec.Recorder
	thinking *thinkcount.Table
	clients  *sync.Map
	// onEnd, when set, is called with each record after EndRequest. Tests only.
	onEnd func(*accountant.Request, endRecord)
	// onFinish, when set, is called with each finished chat request's capture, after the accountant priced it. Tests only.
	onFinish func(c *capture, u Usage, usageOK bool)
	// written is the last state file's bytes, for save to skip an unchanged write.
	written lastSaved
	// missHist is cache.host_miss_reason's per-thread history for the DASHBOARD-OFF path only
	// (issue #1912): finishAccountant calls it. The dashboard-on path keeps reading
	// dash.Recorder.ObservePrefix exactly as before, so the one row the dashboard shows is never
	// second-guessed by a second store. Built once, process-wide, like the rest of this tracker.
	missHist *cachecause.History
}

// endRecord is what end gave EndRequest (accrec.EndRecord).
type endRecord = accrec.EndRecord

func newSavingsTracker() *savingsTracker {
	r := accrec.NewRecorder()
	s := &savingsTracker{Recorder: r, thinking: r.Thinking, clients: &r.Clients, missHist: cachecause.NewHistory(0)}
	r.OnEnd = func(req *accountant.Request, rec endRecord) {
		if s.onEnd != nil {
			s.onEnd(req, rec)
		}
	}
	return s
}

// recordThinking stores the thinking counts of one billed response. Nil-safe.
func (s *savingsTracker) recordThinking(r thinkcount.Response) {
	if s != nil {
		s.Recorder.RecordThinking(r)
	}
}

// noteRescueFactsMissing counts one priced request that followed pings and found no ping facts. Nil-safe.
func (s *savingsTracker) noteRescueFactsMissing() {
	if s != nil {
		s.Recorder.NoteRescueFactsMissing()
	}
}

// RescueFactsMissing is the count noteRescueFactsMissing keeps. Nil-safe.
func (s *savingsTracker) RescueFactsMissing() int64 {
	if s == nil {
		return 0
	}
	return s.Recorder.RescueFactsMissing()
}

// drop forgets the client hash of a request that will never end. Nil-safe.
func (s *savingsTracker) drop(req *accountant.Request) {
	if s != nil {
		s.Recorder.Drop(req)
	}
}

func (s *savingsTracker) begin(meta accountant.RequestMeta, client []byte) *accountant.Request {
	return s.Recorder.Begin(meta, client)
}

func (s *savingsTracker) end(req *accountant.Request, th accountant.Thread, forwarded []byte, ops []accountant.Operation, facts accountant.EntryFacts) endRecord {
	return s.Recorder.End(req, th, forwarded, ops, facts)
}

// usage converts the proxy's Usage to the Recorder's.
func (u Usage) accrec() accrec.Usage {
	return accrec.Usage{FreshInput: u.FreshInput, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, CacheWrite1h: u.CacheWrite1h}
}

func (s *savingsTracker) computeSafe(req *accountant.Request, u Usage) (accountant.Result, bool) {
	return s.Recorder.ComputeSafe(req, u.accrec())
}

func (s *savingsTracker) compute(req *accountant.Request, u Usage) accountant.Result {
	return s.Recorder.Compute(req, u.accrec())
}

// finished tells the test hook (onFinish) that a request ended. Nil-safe.
func (s *savingsTracker) finished(c *capture, u Usage, usageOK bool) {
	if s != nil && s.onFinish != nil {
		s.onFinish(c, u, usageOK)
	}
}
