// Package bodystash holds the last request body a host forwarded upstream, per thread, so a later
// turn can put a question to the request's own model with the bytes the provider's prompt cache was
// populated from. It is a library package: a host (the proxy, the Cortex plugin) imports it; it
// never imports a host. imports_test.go enforces that.
//
// WHY THE SENT BODY. The cache upstream was populated by what the host emitted, which is the
// compacted form. The incoming body is uncompacted, so it diverges from the cached bytes at the
// first thing any component removed, and everything past that point is a fresh charge. Appending to
// the bytes actually sent is the only construction that reliably reads the cache -- measured at
// 19,595 read / 0 written in context-guru's docs/experiments/loca/iter019/results.md section 2.
//
// WHY IT IS WORTH THE MACHINERY. A component that must judge whether a tool output is still needed
// cannot answer that from the output alone: need is relevance MINUS whatever has already been
// captured elsewhere in the transcript, and that second term lives in the later turns. Sending those
// turns fresh costs ~10x a cache read; on the cheap model the required verbatim quoting also
// degraded to 20.8% at the batch sizes a bulk mechanism needs, against 0 of 59 on the request
// model. So the judgement wants the agent's own model AND the whole transcript, and only a cache
// read makes that affordable.
//
// TWO BODIES, NOT ONE. `forwarded` is what actually went upstream -- the bytes an asker appends its
// question to, because that is what the provider's prompt cache was populated from. `preBody` is
// what the pipeline itself received before any component rewrote a message. The two differ whenever
// a component that runs after the cache-aware summarizer edits a message before forwarding. The
// coverage check (CoversSpan, SnapshotCovering, SnapshotRead) MUST use preBody, because the
// summarizer computes its own span hash over the messages as the pipeline received them; `forwarded`
// is what an asker sends.
//
// BOUNDS. The stash exists to serve the NEXT turn of an ACTIVE thread, so retention beyond that is
// pure memory cost. A host picks the three bounds through NewBounded, or takes context-guru's
// calibrated defaults through New:
//
//   - maxBody MUST HOLD A FULL-WINDOW BODY. A 1M-token window is about 4 MB of request JSON, and the
//     summarizer's own trigger fires at 90% of it. At an old 1.5 MB cap no thread above about 375k
//     text tokens was ever stashed, so every summary on a 1M-window Anthropic model ended as
//     ErrNoPrefix (context-guru#703: 30 of 30). The 8 MB default leaves twice that room.
//   - maxSessions counts THREADS. maxBytes is the outer bound on the whole stash.
//
// WORST CASE, at New's defaults: one entry holds 2 bodies (forwarded and preBody) of up to 8 MB
// each, so 16 MB, and maxBytes caps the whole stash at 320 MB. Most context-guru installs are a
// local proxy serving one person, where that bound is rarely approached. A shared proxy serving many
// people is the case to monitor (context-guru#704).
//
// WHAT HAPPENS WHEN A BOUND IS HIT:
//
//   - a body larger than maxBody is NOT stashed at all, and PrefixStashOversized counts it. The next
//     turn's ask then finds nothing, reports ErrNoPrefix, and the sweep declines. One forgone
//     opportunity, no wrong answer. Put also DELETES whatever was stashed for that session before, so
//     a later, bigger body cannot leave a stale small body behind that CoversSpan would then compare
//     against a missing session and wrongly call "covered".
//   - past maxSessions or maxBytes the OLDEST entries (by put order) are dropped until the new one
//     fits -- never a wholesale drop, which would regularly throw away an active main thread's body
//     in favor of a short-lived subagent thread's (context-guru#423).
//
// DRIFT vs the Cortex plugin's own copy (accountant#150 Track B2, informational only):
//
//   - DIFFERENT LIMITS. context-guru's defaults are 256 threads / 8,000,000 bytes per body /
//     320,000,000 bytes total. Cortex uses 16 / 8 MiB / 96 MiB for its main store, plus a second,
//     smaller store (8 / 8 MiB / 32 MiB) for Task subagent threads (cortex#2289). The bounds are
//     constructor parameters here, so each host keeps its own calibrated numbers; New keeps
//     context-guru's, and neither host's numbers are imposed on the other.
//   - Cortex's copy also has a two-store split (a smaller store for Task subagent threads,
//     cortex#2289) that context-guru does not use. That stays out of this package until a host needs
//     it; a host that wants it keeps two Stash instances, one per NewBounded call.
package bodystash

import (
	"strings"
	"sync"
	"sync/atomic"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
)

// The calibrated defaults New uses. See the package comment for why each one is the value it is.
const (
	DefaultMaxSessions = 256
	DefaultMaxBody     = 8_000_000
	DefaultMaxBytes    = 320_000_000
)

// entry is one thread's stashed state, plus the provider so a later CoversSpan can re-derive the
// same message boundaries over its own freshly-normalized request.
type entry struct {
	forwarded []byte
	preBody   []byte
	provider  bschemas.ModelProvider
	// seq orders entries by the time they were put, for oldest-first eviction.
	seq uint64
}

// Stash holds the last body forwarded upstream per thread, keyed by a host-chosen key (the proxy
// uses thread.Key(session, thread)), plus the pre-pipeline body that produced it. It is safe for
// concurrent use.
type Stash struct {
	// bounds, set at construction. maxBody caps one body; a body over it is not stashed. maxSessions
	// caps the thread count; maxBytes caps the whole stash.
	maxSessions int
	maxBody     int
	maxBytes    int
	// afterEntryRead, set only by tests, runs in SnapshotRead right after the entry is read, so a
	// test can replace the stash at the exact point a second read would have gone wrong.
	afterEntryRead func()
	mu             sync.Mutex
	m              map[string]entry
	bytes          int
	seq            uint64
}

// New returns a Stash with context-guru's calibrated defaults.
func New() *Stash { return NewBounded(DefaultMaxSessions, DefaultMaxBody, DefaultMaxBytes) }

// NewBounded returns a Stash with host-chosen bounds, so a host that calibrated its own numbers (the
// Cortex plugin) keeps them without a package change.
func NewBounded(maxSessions, maxBody, maxBytes int) *Stash {
	return &Stash{maxSessions: maxSessions, maxBody: maxBody, maxBytes: maxBytes, m: map[string]entry{}}
}

// oversized counts bodies Put refused for being over maxBody. Each one leaves that thread with
// nothing stashed, so its next prefix ask returns ErrNoPrefix. Without this count that looks the
// same as a session's ordinary first turn (context-guru#703).
var oversized atomic.Int64

// PrefixStashOversized returns the process-wide count of bodies refused for being over the per-body
// cap, for a host's /stats.
func PrefixStashOversized() int64 { return oversized.Load() }

// Put records this session's forwarded body AND the pre-pipeline body it was built from, replacing
// any previous entry.
//
// Either body over maxBody is NOT stashed, and this DELETES whatever was stashed for the session
// before -- see the package comment's "what happens when a bound is hit". A stale body is worse than
// none: none makes an asker return ErrNoPrefix, which every caller already handles; a stale one
// makes an asker succeed with an answer about the wrong conversation. Checked on BOTH bodies, so an
// oversized preBody cannot leave a forwarded body stashed with no coverage check possible against it.
//
// Past maxSessions or maxBytes the OLDEST entries (by seq) are evicted until the new one fits --
// never a wholesale drop. Both bodies' bytes are charged and released together, since neither is
// useful without the other.
func (s *Stash) Put(session string, provider bschemas.ModelProvider, preBody, forwarded []byte) {
	if s == nil || session == "" || len(forwarded) == 0 {
		return
	}
	if len(forwarded) > s.maxBody || len(preBody) > s.maxBody {
		oversized.Add(1)
		s.mu.Lock()
		if old, ok := s.m[session]; ok {
			s.bytes -= len(old.forwarded) + len(old.preBody)
			delete(s.m, session)
		}
		s.mu.Unlock()
		return
	}
	cpF := make([]byte, len(forwarded))
	copy(cpF, forwarded)
	cpP := make([]byte, len(preBody))
	copy(cpP, preBody)
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.m[session]; ok {
		s.bytes -= len(old.forwarded) + len(old.preBody)
		delete(s.m, session)
	}
	for len(s.m) > 0 && (len(s.m) >= s.maxSessions || s.bytes+len(cpF)+len(cpP) > s.maxBytes) {
		oldestKey, oldest := "", uint64(0)
		for k, e := range s.m {
			if oldestKey == "" || e.seq < oldest {
				oldestKey, oldest = k, e.seq
			}
		}
		s.bytes -= len(s.m[oldestKey].forwarded) + len(s.m[oldestKey].preBody)
		delete(s.m, oldestKey)
	}
	s.seq++
	s.m[session] = entry{forwarded: cpF, preBody: cpP, provider: provider, seq: s.seq}
	s.bytes += len(cpF) + len(cpP)
}

// Get returns the stashed forwarded body for session, or nil when nothing is stashed.
func (s *Stash) Get(session string) []byte {
	if s == nil || session == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[session].forwarded
}

// Keys returns the keys of the stashed entries, in no particular order. For a host's /stats and for
// a test that must find the key a host derived for a request.
func (s *Stash) Keys() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.m))
	for k := range s.m {
		out = append(out, k)
	}
	return out
}

// Len reports the number of stashed entries. For a host's /stats and for a bounds test.
func (s *Stash) Len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// Has reports whether session has a stashed entry.
func (s *Stash) Has(session string) bool {
	if s == nil || session == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.m[session]
	return ok
}

// Forget deletes every entry of session: the key session itself and every thread key
// thread.Key(session, thread), which is session, NUL, thread. A host calls this when a session
// ends, for example on a user-triggered erase, so no thread of that session keeps its bytes.
func (s *Stash) Forget(session string) {
	if s == nil || session == "" {
		return
	}
	prefix := session + "\x00"
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.m {
		if k == session || strings.HasPrefix(k, prefix) {
			s.bytes -= len(e.forwarded) + len(e.preBody)
			delete(s.m, k)
		}
	}
}

// ForgetPrefix deletes every entry whose key starts with prefix, as a raw string prefix: unlike
// Forget, it does not add a NUL boundary. A host whose own session key already carries a wider
// scope (for example a tenant-scoped session, "tenantID:base") calls this with that scope's own
// prefix (here, "tenantID:") to erase every session and thread of that scope in one call --
// thread.Key's NUL-joined thread suffix keeps the same prefix, so this one string also covers it.
func (s *Stash) ForgetPrefix(prefix string) {
	if s == nil || prefix == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.m {
		if strings.HasPrefix(k, prefix) {
			s.bytes -= len(e.forwarded) + len(e.preBody)
			delete(s.m, k)
		}
	}
}

// ForgetAll deletes every stashed entry.
func (s *Stash) ForgetAll() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m = map[string]entry{}
	s.bytes = 0
}

// CoversSpan implements components.PrefixCoverage: it reports whether the stashed PRE-pipeline body
// for session (never the forwarded body; see the package comment), re-normalized the way the
// forwarding path normalizes a wire body (apply.NormalizeMessages), has AT LEAST `count` messages
// and those first `count` messages hash (components.SpanHash) to exactly `hash`.
//
// A MISSING session reports true -- covered -- rather than false. With nothing stashed an asker
// returns components.ErrNoPrefix, which every caller treats as the ordinary "nothing to read yet"
// case. This method exists to catch a DIFFERENT failure: a stash that HOLDS something, but not
// enough of it, or not the right bytes. So false here is reserved for the one dangerous case: a
// PRESENT stash whose coverage falls short.
func (s *Stash) CoversSpan(session string, count int, hash string) bool {
	if s == nil || session == "" || count < 0 {
		return true
	}
	s.mu.Lock()
	e, ok := s.m[session]
	s.mu.Unlock()
	if !ok {
		return true
	}
	norm := apply.NormalizeMessages(e.provider, e.preBody)
	if count > len(norm) {
		return false
	}
	return components.SpanHash(norm[:count]) == hash
}

// SnapshotCovering returns the stashed forwarded body for session if the stashed PRE-pipeline body
// covers the first count normalized messages hashed to hash, from ONE read of the entry: the
// returned body is the one that was checked. A missing session is components.ErrNoPrefix; a present
// one that falls short, components.ErrStalePrefix.
func (s *Stash) SnapshotCovering(session string, count int, hash string) ([]byte, error) {
	b, _, err := s.SnapshotRead(session, count, hash)
	return b, err
}

// SnapshotRead is SnapshotCovering that also returns the provider of the stashed entry, so a caller
// can render the body it got. A count below zero skips the coverage check.
func (s *Stash) SnapshotRead(session string, count int, hash string) ([]byte, bschemas.ModelProvider, error) {
	if s == nil || session == "" {
		return nil, "", components.ErrNoPrefix
	}
	s.mu.Lock()
	e, ok := s.m[session]
	s.mu.Unlock()
	if s.afterEntryRead != nil {
		s.afterEntryRead()
	}
	if !ok || len(e.forwarded) == 0 {
		return nil, "", components.ErrNoPrefix
	}
	// e's slices are never mutated after Put (a replacement installs new ones), so reading them
	// outside the lock is safe and is the same entry that was just selected.
	if count >= 0 {
		norm := apply.NormalizeMessages(e.provider, e.preBody)
		if count > len(norm) || components.SpanHash(norm[:count]) != hash {
			return nil, "", components.ErrStalePrefix
		}
	}
	return e.forwarded, e.provider, nil
}
