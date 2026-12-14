package accrec

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/rossoctl/accountant"
)

// SiblingRef names one request's entry in the store, so the request can take it out again (Forget).
type SiblingRef struct {
	session, thread string
	seq             uint64
}

// siblingsMax bounds SiblingStore by session, and siblingThreadsMax by thread within a session. A
// session past the thread cap drops its oldest thread: a sibling that old is past any TTL anyway.
const (
	siblingsMax       = 4096
	siblingThreadsMax = 64
)

// SiblingStore remembers, per session, the last forwarded body each thread sent and when. It gives
// EntryFacts.SharedWarm: the prefix of a request's forwarded body that another thread of the session
// kept warm inside the sibling's own cache lifetime, which a keep-alive rescue must not credit
// (accountant R54). It holds the library's Body (hashes and sizes only, R2) and the breakpoints, never content.
//
// A request enters the store when it STARTS (the host calls Record before the upstream call), so a sibling
// that is still running counts for a request that starts after it. The store does not wait for a write to
// become readable: two requests that start very close together both miss in fact, and the later one is
// credited its own part only. That is an under-count, which is the safe direction. Price takes the
// reader's usage into account (Recorder.Price). A request that fails leaves the store again (Forget).
//
// The store lock is held only to find or create a session; each session has its own lock, so
// requests of different sessions do not wait on each other's scans.
type SiblingStore struct {
	mu   sync.Mutex
	m    map[string]*siblingSession
	tick uint64 // a use counter, for least-recently-used eviction of sessions
	seq  atomic.Uint64
}

type siblingSession struct {
	mu      sync.Mutex
	used    uint64 // the store's tick at the last use; read and written under the store lock
	threads map[string]siblingEntry
}

// siblingEntry is a thread's last request. ttl is the lifetime that request's entry has. A breakpoint that
// asks for 1 hour or 5 minutes lives that long, whatever ttl says (bpLife). prev is the entry this one
// replaced, one level deep: a request that fails gives the thread its earlier entry back.
type siblingEntry struct {
	at   time.Time
	fwd  accountant.Body
	bps  []accountant.Breakpoint
	ttl  time.Duration
	seq  uint64
	prev *siblingEntry
}

// bpLife is how long the cache entry that ends at breakpoint bp lives, counted from its request's start.
// Mirrors the engine's own segTTL rule (internal/engine/compute.go): "1h" and "5m" are explicit
// cases, and anything else (including "") falls back to the entry's own ttl.
func (e siblingEntry) bpLife(bp accountant.Breakpoint) time.Duration {
	switch bp.TTL {
	case "1h":
		return OneHourTTL
	case "5m":
		return 5 * time.Minute
	}
	return e.ttl
}

func NewSiblingStore() *SiblingStore { return &SiblingStore{m: map[string]*siblingSession{}} }

// session returns the session's entry, creating it; at the cap it drops the least recently used
// session, which only loses that session's sibling facts.
func (s *SiblingStore) session(id string) *siblingSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tick++
	if ss, ok := s.m[id]; ok {
		ss.used = s.tick
		return ss
	}
	if len(s.m) >= siblingsMax {
		oldest, at := "", uint64(0)
		for k, v := range s.m {
			if oldest == "" || v.used < at {
				oldest, at = k, v.used
			}
		}
		delete(s.m, oldest)
	}
	ss := &siblingSession{used: s.tick, threads: map[string]siblingEntry{}}
	s.m[id] = ss
	return ss
}

// lookup returns the session without creating it, or nil.
func (s *SiblingStore) lookup(id string) *siblingSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[id]
}

// SharedWarm is Enter without the reference. ttl is the lifetime of the entry this request writes.
func (s *SiblingStore) SharedWarm(session, thread string, at time.Time, ttl time.Duration,
	fwd accountant.Body, bps []accountant.Breakpoint) *accountant.Position {
	pos, _ := s.Enter(session, thread, at, ttl, fwd, bps)
	return pos
}

// Enter returns the last position of fwd that a sibling of thread kept warm before at, then records this
// request as the thread's last. ttl is the lifetime of the entry this request writes: a breakpoint that asks
// for 1 hour lives 1 hour. The host chooses the siblings: another thread of the session that started
// before this request (or with it) and is still inside its OWN lifetime at the start of this request, never this
// request's lifetime. The library decides where the shared prefix ends (accountant.SharedWarmFrom, R54).
// Nil when no sibling did. The reference lets the request leave the store again (Forget).
func (s *SiblingStore) Enter(session, thread string, at time.Time, ttl time.Duration,
	fwd accountant.Body, bps []accountant.Breakpoint) (*accountant.Position, SiblingRef) {
	if s == nil || session == "" {
		return nil, SiblingRef{}
	}
	ss := s.session(session)
	ss.mu.Lock()
	defer ss.mu.Unlock()
	var sibs []accountant.Sibling
	for id, e := range ss.threads {
		if id == thread || e.at.After(at) {
			continue
		}
		age := at.Sub(e.at)
		if len(e.bps) == 0 { // no breakpoint: automatic prefix caching, the whole prefix lives e.ttl
			if age <= e.ttl {
				sibs = append(sibs, accountant.Sibling{Body: e.fwd})
			}
			continue
		}
		var live []accountant.Breakpoint // an expired breakpoint is left out; none left means no sibling (an empty list would mean "all")
		for _, bp := range e.bps {
			if age <= e.bpLife(bp) {
				live = append(live, bp)
			}
		}
		if len(live) > 0 {
			sibs = append(sibs, accountant.Sibling{Body: e.fwd, Breakpoints: live})
		}
	}
	old, had := ss.threads[thread]
	if !had && len(ss.threads) >= siblingThreadsMax {
		oldest := ""
		for id, e := range ss.threads {
			if oldest == "" || e.at.Before(ss.threads[oldest].at) {
				oldest = id
			}
		}
		delete(ss.threads, oldest)
	}
	e := siblingEntry{at: at, fwd: fwd, bps: bps, ttl: ttl, seq: s.seq.Add(1)}
	if had {
		old.prev = nil
		e.prev = &old
	}
	ss.threads[thread] = e
	return accountant.SharedWarmFrom(fwd, sibs), SiblingRef{session: session, thread: thread, seq: e.seq}
}

// Forget takes a request out of the store: it did not write the cache (a refused or failed request, or one
// with no usage). The thread gets its earlier entry back. Nothing happens for a request that is not there.
func (s *SiblingStore) Forget(ref SiblingRef) {
	s.edit(ref, func(ss *siblingSession, e siblingEntry) {
		switch {
		case e.seq == ref.seq && e.prev != nil:
			ss.threads[ref.thread] = *e.prev
		case e.seq == ref.seq:
			delete(ss.threads, ref.thread)
		case e.prev != nil && e.prev.seq == ref.seq: // a later request already replaced it
			e.prev = nil
			ss.threads[ref.thread] = e
		}
	})
}

// LowerOneHour sets the 1-hour breakpoints of a request's entry to 5 minutes: its usage showed that the gateway
// billed no 1-hour write (Recorder.LowerTTL).
func (s *SiblingStore) LowerOneHour(ref SiblingRef) {
	lower := func(e *siblingEntry) {
		bps := append([]accountant.Breakpoint(nil), e.bps...)
		for i := range bps {
			if bps[i].TTL == "1h" {
				bps[i].TTL = "5m"
			}
		}
		e.bps = bps
		e.ttl = min(e.ttl, BaseTTL)
	}
	s.edit(ref, func(ss *siblingSession, e siblingEntry) {
		switch {
		case e.seq == ref.seq:
			lower(&e)
		case e.prev != nil && e.prev.seq == ref.seq:
			p := *e.prev
			lower(&p)
			e.prev = &p
		default:
			return
		}
		ss.threads[ref.thread] = e
	})
}

func (s *SiblingStore) edit(ref SiblingRef, f func(*siblingSession, siblingEntry)) {
	if s == nil || ref.session == "" {
		return
	}
	ss := s.lookup(ref.session)
	if ss == nil {
		return
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if e, ok := ss.threads[ref.thread]; ok {
		f(ss, e)
	}
}

// siblingWire is one thread's entry in the state file: hashes, sizes, times and lifetimes, never content.
type siblingWire struct {
	At  time.Time               `json:"at"`
	Fwd accountant.Body         `json:"fwd"`
	BPs []accountant.Breakpoint `json:"bps,omitempty"`
	TTL time.Duration           `json:"ttl"`
}

// Export returns the store for the state file, session by session and thread by thread.
func (s *SiblingStore) Export() map[string]map[string]siblingWire {
	out := map[string]map[string]siblingWire{}
	if s == nil {
		return out
	}
	s.mu.Lock()
	sessions := make(map[string]*siblingSession, len(s.m))
	for k, v := range s.m {
		sessions[k] = v
	}
	s.mu.Unlock()
	for id, ss := range sessions {
		ss.mu.Lock()
		th := make(map[string]siblingWire, len(ss.threads))
		for t, e := range ss.threads {
			th[t] = siblingWire{At: e.at, Fwd: e.fwd, BPs: e.bps, TTL: e.ttl}
		}
		ss.mu.Unlock()
		if len(th) > 0 {
			out[id] = th
		}
	}
	return out
}

// Import replaces the store with what Export made. It keeps the same bounds as the live store: at most
// siblingsMax sessions and siblingThreadsMax threads of a session (the newest ones).
// At the session cap it keeps an arbitrary subset of sessions (map order), and restored sessions start with
// used 0. Only a hand-made file can exceed the cap, because Export never does.
func (s *SiblingStore) Import(in map[string]map[string]siblingWire) {
	m := map[string]*siblingSession{}
	for id, th := range in {
		if len(m) >= siblingsMax {
			break
		}
		ss := &siblingSession{threads: map[string]siblingEntry{}}
		for t, w := range th {
			ss.threads[t] = siblingEntry{at: w.At, fwd: w.Fwd, bps: w.BPs, ttl: w.TTL, seq: s.seq.Add(1)}
		}
		for len(ss.threads) > siblingThreadsMax {
			oldest := ""
			for t, e := range ss.threads {
				if oldest == "" || e.at.Before(ss.threads[oldest].at) {
					oldest = t
				}
			}
			delete(ss.threads, oldest)
		}
		m[id] = ss
	}
	s.mu.Lock()
	s.m = m
	s.mu.Unlock()
}
