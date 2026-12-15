package dispatchhost

import (
	"strconv"
	"sync"
	"time"

	"github.com/rossoctl/context-guru/credmask"
	"github.com/rossoctl/context-guru/dispatch"
)

// HeldTable is the ref table behind a host's dispatch.Dispatcher: per dispatch.Ref, the host's own
// target (T: its upstream fields, never a credential) and the masked credential to send with it.
// The core holds only the Ref. It owns the generic custody rules both hosts need:
//
//   - a held credential is zeroed (credmask.ZeroHeaders) when its Ref is released, swept or
//     expires, and never otherwise;
//   - an incoming ref (Incoming) is deduped by a host key and expires idle past its TTL. Its
//     last-use refreshes on BOTH paths that touch it, Incoming and Lookup, so a detached call that
//     keeps calling Do does not lose its credential partway through;
//   - Lookup hands out a clone of the credential under the lock, so a Release racing an in-flight
//     call zeroes the held copy and never the one being sent.
//
// A host keeps only what differs: its target fields, how it masks which header slots, the URL it
// builds and its header hook (Outgoing.SetHeaders).
//
// HeldTable is safe for concurrent use. Its lock is a leaf: nothing here calls into the core, so a
// host may call Hold and Release under the keeper's lock. Incoming's issue callback runs under the
// lock and must not call back into the table.
type HeldTable[T any] struct {
	refPrefix string

	mu       sync.Mutex
	next     uint64
	held     map[dispatch.Ref]*heldEntry[T]
	incoming *IdleHolder[string, dispatch.Ref]
}

type heldEntry[T any] struct {
	target T
	auth   []credmask.HeldHeader
	// dedupKey is set only for an incoming ref: its key into the incoming IdleHolder. "" marks a ref
	// the host releases itself (a keep-alive hold, a pinned target).
	dedupKey string
}

// NewHeldTable returns an empty table. Each Ref is refPrefix and a sequence number. An incoming ref
// expires idle past ttl, by the clock now; now must not be nil, and is read on each call, so a host
// that wraps its own reassignable clock is honored.
func NewHeldTable[T any](refPrefix string, ttl time.Duration, now func() time.Time) *HeldTable[T] {
	return &HeldTable[T]{refPrefix: refPrefix, held: map[dispatch.Ref]*heldEntry[T]{},
		incoming: NewIdleHolder[string, dispatch.Ref](ttl, now)}
}

func (h *HeldTable[T]) issueLocked(target T, auth []credmask.HeldHeader, dedupKey string) dispatch.Ref {
	h.next++
	ref := dispatch.Ref(h.refPrefix + strconv.FormatUint(h.next, 10))
	h.held[ref] = &heldEntry[T]{target: target, auth: auth, dedupKey: dedupKey}
	return ref
}

// Hold keeps target and auth (already masked) under a new Ref until Release. It is the path for a
// ref the host owns the lifetime of: a keep-alive hold the keeper releases, a pinned target.
func (h *HeldTable[T]) Hold(target T, auth []credmask.HeldHeader) dispatch.Ref {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.issueLocked(target, auth, "")
}

// Incoming returns the live incoming ref for dedupKey (DedupKey), refreshing its last-use. On a
// miss, or when the ref for dedupKey has expired (its credential is zeroed), it calls issue for the
// target and masked credential and holds them under a new Ref. issue runs under the lock, only on a
// miss.
func (h *HeldTable[T]) Incoming(dedupKey string, issue func() (T, []credmask.HeldHeader)) dispatch.Ref {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ref, ok := h.incoming.Get(dedupKey, h.releaseLocked); ok {
		return ref
	}
	target, auth := issue()
	ref := h.issueLocked(target, auth, dedupKey)
	h.incoming.Put(dedupKey, ref)
	return ref
}

// Lookup returns ref's target and a CLONE of its credential, which the caller must zero
// (credmask.ZeroHeaders) once the send returns. For an incoming ref, a Lookup counts as use: it
// refreshes the last-use, and an expired ref is released and reported as not held. ok is false for
// an unknown, released or expired Ref; auth is then nil.
func (h *HeldTable[T]) Lookup(ref dispatch.Ref) (target T, auth []credmask.HeldHeader, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.held[ref]
	if ok && e.dedupKey != "" {
		if _, live := h.incoming.Get(e.dedupKey, h.releaseLocked); !live {
			ok = false
		}
	}
	if !ok {
		return target, nil, false
	}
	auth = make([]credmask.HeldHeader, len(e.auth))
	for i, a := range e.auth {
		auth[i] = a.Clone()
	}
	return e.target, auth, true
}

// Release zeroes and forgets what ref held. Safe on an unknown Ref.
func (h *HeldTable[T]) Release(ref dispatch.Ref) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.releaseLocked(ref)
}

// releaseLocked zeroes and forgets ref's entry. It is also the incoming holder's onEvict, so an
// expired or swept incoming ref frees its credential. Runs under h.mu; safe on an unknown Ref.
func (h *HeldTable[T]) releaseLocked(ref dispatch.Ref) {
	if e, ok := h.held[ref]; ok {
		credmask.ZeroHeaders(e.auth)
		delete(h.held, ref)
	}
}

// Sweep releases every incoming ref idle past the TTL as of now: the backstop for a ref nothing
// asks about again. A host's periodic sweep passes its own clock's now.
func (h *HeldTable[T]) Sweep(now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.incoming.Sweep(now, h.releaseLocked)
}

// ReleaseIncoming releases every incoming ref, live or not, and leaves the refs a host releases
// itself (Hold) alone. A host calls it when it stops, so an old instance holds no caller credential.
func (h *HeldTable[T]) ReleaseIncoming() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ref, e := range h.held {
		if e.dedupKey != "" {
			credmask.ZeroHeaders(e.auth)
			delete(h.held, ref)
		}
	}
	clear(h.incoming.m)
}

// Len is how many Refs hold something.
func (h *HeldTable[T]) Len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.held)
}

// Range calls f for each held Ref, under the lock, with the held (not cloned) masked credential,
// until f returns false. For a host's tests and debugging: f must not keep auth or call the table.
func (h *HeldTable[T]) Range(f func(ref dispatch.Ref, target T, auth []credmask.HeldHeader) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ref, e := range h.held {
		if !f(ref, e.target, e.auth) {
			return
		}
	}
}
