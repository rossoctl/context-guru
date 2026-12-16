// Package dispatchhost holds the generic machinery a host shares to implement a
// dispatch.Dispatcher: the HTTP send (credential mask/wipe, GetBody for a transport retry) behind a
// host header hook, and an idle-TTL dedup holder for a per-request credential ref. It is a library
// package: a host (the proxy, the Cortex plugin) imports it; it never imports a host.
// imports_test.go enforces that.
//
// Credential custody and transport are each host's own business, which is why this logic was
// host-specific until it became shared code. The package reads no host concept: the URL a host
// builds, the headers it sets and the credential it holds are the host's own, passed in. The
// generic send never names a provider, an auth slot or a server-held key.
package dispatchhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/rossoctl/context-guru/credmask"
	"github.com/rossoctl/context-guru/dispatch"
)

// Outgoing is one request to send, with the pieces a host resolves (URL, credential, extra headers)
// already in hand. Send turns it into an http.Request and sends it on a host's client.
type Outgoing struct {
	// URL is the full upstream URL the host resolved from the ref (scheme, host and path). A host
	// owns the base URL; Send never builds one.
	URL string
	// Method is the HTTP method. "" means POST.
	Method string
	// Body is the request body. Send copies it into a wipe reader and keeps no reference to the
	// slice past the send, so the caller may zero Body once Send returns. GetBody makes a fresh
	// wiped copy on demand, so net/http can retry a write that failed on a reused idle connection.
	Body []byte
	// Header is the non-secret header set the core built. Send copies it onto the request.
	Header http.Header
	// Auth is the host's held credential, masked (credmask). Send unmasks each value as late as
	// possible, adds it, and wipes that buffer at once, so the plaintext is bounded to this send.
	// Send mutates (unmasks then wipes) each Auth value in place, so pass a clone, not the held
	// copy. Send does not zero the slice itself: the host owns it and wipes its own copy.
	Auth []credmask.HeldHeader
	// SetHeaders, when not nil, runs AFTER Header and Auth are on the request. It is the host's seam
	// for the headers that differ between hosts: a provider-specific header, a server-held key
	// injection, or a scrub of the host's own token. The proxy passes setUpstreamAuth; the Cortex
	// plugin sets its Anthropic-Beta and sentinel here. The generic send never names one, so the
	// two hosts share the send without forking it (accountant#150 Track B).
	SetHeaders func(http.Header)
}

// Send builds one http.Request from out and sends it on client. A non-nil error is a transport
// failure or a request-build failure; a non-2xx status is returned in the Response with a nil
// error, exactly as dispatch.Dispatcher.Do requires. The response body is read bounded at
// dispatch.MaxResponseBytes.
//
// Send is bounded by ctx: a core call has no client waiting and must never hold a connection for a
// request path's full header timeout.
func Send(ctx context.Context, client *http.Client, out Outgoing) (dispatch.Response, error) {
	method := out.Method
	if method == "" {
		method = http.MethodPost
	}
	// The core zeroes out.Body when the call returns, and the transport may still be writing it
	// then, so the request reads a private copy that is wiped when the transport closes it.
	body := newWipeReader(out.Body)
	hreq, err := http.NewRequestWithContext(ctx, method, out.URL, body)
	if err != nil {
		body.Close()
		return dispatch.Response{}, err
	}
	// wipeReader is not *bytes.Reader, so http.NewRequest cannot auto-detect its length from the
	// type switch it uses for that — left unset, the request goes out chunked, which some minimal
	// HTTP servers (reading a body by Content-Length only, never dechunking) see as an empty body.
	hreq.ContentLength = int64(len(out.Body))
	// wipeReader is not *bytes.Reader either, so http.NewRequest cannot infer GetBody from it — and
	// without GetBody, net/http never retries a write that failed on a reused idle connection.
	// out.Body is still live here (the core zeroes it only after the call returns), so a fresh copy
	// for a retry is safe to make on demand.
	hreq.GetBody = func() (io.ReadCloser, error) { return newWipeReader(out.Body), nil }
	for name, vs := range out.Header {
		hreq.Header[name] = append([]string(nil), vs...)
	}
	// Unmask as late as possible and wipe the buffer at once. The value becomes a Go string in the
	// header map, which cannot be overwritten — so this bounds the plaintext to this send rather
	// than eliminating it.
	for _, a := range out.Auth {
		credmask.Mask(a.Val)
		hreq.Header.Add(a.Name, string(a.Val))
		credmask.Zero(a.Val)
	}
	if out.SetHeaders != nil {
		out.SetHeaders(hreq.Header)
	}
	resp, err := client.Do(hreq)
	if err != nil {
		return dispatch.Response{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, dispatch.MaxResponseBytes))
	if err != nil {
		return dispatch.Response{Status: resp.StatusCode}, err
	}
	return dispatch.Response{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: raw}, nil
}

// wipeReader is a request body over a private copy of the caller's bytes, zeroed on Close. The
// transport always closes a request body, and only once it has finished reading it.
type wipeReader struct {
	*bytes.Reader
	buf  []byte
	once sync.Once
}

func newWipeReader(b []byte) *wipeReader {
	buf := append([]byte(nil), b...)
	return &wipeReader{Reader: bytes.NewReader(buf), buf: buf}
}

func (w *wipeReader) Close() error {
	w.once.Do(func() { credmask.Zero(w.buf) })
	return nil
}

// DedupKey groups a held ref by its upstream base URL and the exact credential presented,
// order-independent over header names and values: two calls differ only if the caller or the
// destination actually differs. A host uses it as the key for an IdleHolder; the hash never leaves
// the process, so it needs no cryptographic strength beyond collision resistance.
func DedupKey(base string, auth http.Header) string {
	h := sha256.New()
	h.Write([]byte(base))
	names := make([]string, 0, len(auth))
	for name := range auth {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		h.Write([]byte{0})
		h.Write([]byte(name))
		vs := append([]string(nil), auth[name]...) //arch:ok c2 hashes every header the host passed, by name in sort order; it reads no header for client detection
		sort.Strings(vs)
		for _, v := range vs {
			h.Write([]byte{0})
			h.Write([]byte(v))
		}
	}
	return string(h.Sum(nil))
}

// IdleHolder holds one live value per dedup key, with an idle TTL: a value idle past TTL since its
// last access is dropped. It is the generic shape of a per-request credential-ref holder — the
// proxy's incoming-model ref, the Cortex plugin's own credHolds — without the held material, which
// stays the host's own (a dispatch.Ref, a masked credential). The host maps the value to its real
// state; the holder owns only the dedup index and the last-use clock.
//
// Refresh-on-access is the mechanism: Get refreshes a key's last-use on every hit. A host may call
// Get on every access to the value, not only when it first holds it.
//
// DRIFT (accountant#150 Track B): the proxy refreshes the last-use on BOTH paths that touch a ref —
// when it hands the ref out (incoming) and when a detached call uses it (Do) — so a long-running
// detached call does not lose its credential mid-flight. The Cortex plugin's own credHolds today
// refreshes only when it first holds the credential, so a long call there can outlive its hold.
// context-guru's two-path refresh is the bugfix; it is KEPT, not changed, by this move. This note
// is informational for Cortex's future B2 adoption; this package changes neither host's behavior.
//
// IdleHolder is NOT safe for concurrent use. The host serializes every call under its own lock (the
// Dispatcher's d.mu), the same lock the whole hold/send/sweep path already runs under. Get's now
// clock is the host's (set at construction); Sweep takes an explicit now, because a host's periodic
// sweep may run on a different clock than the request path (the proxy's keeper drives the sweep).
type IdleHolder[K comparable, V any] struct {
	ttl time.Duration
	now func() time.Time
	m   map[K]*slot[V]
}

type slot[V any] struct {
	v       V
	lastUse time.Time
}

// NewIdleHolder returns an IdleHolder that expires a value idle past ttl. now is the clock Get reads
// for its last-use refresh and freshness check; it must not be nil.
func NewIdleHolder[K comparable, V any](ttl time.Duration, now func() time.Time) *IdleHolder[K, V] {
	return &IdleHolder[K, V]{ttl: ttl, now: now, m: map[K]*slot[V]{}}
}

// Get returns the live value for key. On a hit within TTL it refreshes the last-use to now and
// returns the value with ok=true. On a hit idle past TTL it drops the entry, calls onEvict with the
// evicted value (so the host can release what the value points at) and returns ok=false. A miss
// returns ok=false and does not call onEvict.
func (h *IdleHolder[K, V]) Get(key K, onEvict func(V)) (V, bool) {
	s, ok := h.m[key]
	if !ok {
		var zero V
		return zero, false
	}
	now := h.now()
	if now.Sub(s.lastUse) <= h.ttl {
		s.lastUse = now
		return s.v, true
	}
	delete(h.m, key)
	if onEvict != nil {
		onEvict(s.v)
	}
	var zero V
	return zero, false
}

// Put stores v under key with its last-use set to now. It replaces any existing entry for key
// without evicting it, matching the host's own "the stale entry was already dropped first" flow.
func (h *IdleHolder[K, V]) Put(key K, v V) {
	h.m[key] = &slot[V]{v: v, lastUse: h.now()}
}

// Sweep drops every entry idle past TTL as of now, calling onEvict for each evicted value. It is
// the backstop for a value nothing asks about again: Get only expires the one key it is asked about.
func (h *IdleHolder[K, V]) Sweep(now time.Time, onEvict func(V)) {
	for k, s := range h.m {
		if now.Sub(s.lastUse) > h.ttl {
			delete(h.m, k)
			if onEvict != nil {
				onEvict(s.v)
			}
		}
	}
}

// Len is how many entries the holder tracks, for tests.
func (h *IdleHolder[K, V]) Len() int { return len(h.m) }
