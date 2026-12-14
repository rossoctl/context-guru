package proxy

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/credmask"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/dispatchhost"
	"github.com/rossoctl/context-guru/keepalive"
)

// IncomingRefTTL is how long an incoming-model ref (the caller's own endpoint and credential,
// resolved per request for a NeedsModel component) is kept after its last use. A detached call
// (cache_aware_summarizer's own background summary, a keep-alive substitute) can still be running
// after its triggering request returned, so the ref is not dropped at request end — but a request
// that spawns no such call must not hold the caller's credential forever either.
const IncomingRefTTL = 2 * time.Hour

// Dispatcher is cmd/context-guru-proxy's dispatch.Dispatcher: every call a core package makes —
// keep-alive pings, cheap-model completions — leaves the proxy here. It holds, per Ref, the
// upstream and the credential, MASKED; the core holds only the Ref.
//
// Lock order: hold and Release may run under the keeper's lock and take d.mu; Do takes only d.mu.
// Nothing here calls back into the core.
type Dispatcher struct {
	// client never follows a redirect: Go strips Authorization on a cross-host redirect but not
	// x-api-key or x-goog-api-key, so a 307 could carry a key to a host nobody chose.
	client *http.Client
	// price answers Price; nil prices nothing. Set by the Handler from its price table.
	price func(ctx context.Context, endpoint, model string, promptTokens int64) (dispatch.Price, bool)
	now   func() time.Time

	mu   sync.Mutex
	next uint64
	held map[dispatch.Ref]*target
	// incomingHolder indexes the kindIncoming entries by their dedup key and owns their idle-TTL
	// expiry, so incoming() resolves in O(1) instead of scanning every held ref (session and pinned
	// refs included) on every proxied request. The generic hold-with-TTL mechanism lives in
	// dispatchhost so the Cortex plugin can share it (accountant#150 Track B); this holder's values
	// are the Refs whose targets stay in held.
	incomingHolder *dispatchhost.IdleHolder[string, dispatch.Ref]
}

type targetKind uint8

const (
	kindSession  targetKind = iota // a keep-alive hold; released by the keeper
	kindPinned                     // the operator's configured model; lives as long as the proxy
	kindIncoming                   // a per-request cheap-model ref, deduped and TTL-expired
)

type target struct {
	kind targetKind
	up   upstream
	auth []credmask.HeldHeader
	// key is the keep-alive entry a session target belongs to; for tests and debugging only.
	key keepalive.Key
	// dedupKey is kindIncoming-only: it groups refs by (base, credential) so repeated calls for
	// the same caller share one, and it is the key into incomingHolder, which owns the ref's
	// last-use clock and its IncomingRefTTL expiry.
	dedupKey string
}

// NewDispatcher returns an empty Dispatcher sending on a copy of c (nil: a default upstream
// transport) that never follows a redirect.
func NewDispatcher(c *http.Client) *Dispatcher {
	var cc http.Client
	if c != nil {
		cc = *c
	} else {
		cc.Transport = upstreamTransport(0)
	}
	cc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	d := &Dispatcher{client: &cc, now: time.Now, held: map[dispatch.Ref]*target{}}
	// The holder reads d.now() on each call, so a test that reassigns d.now after construction is
	// honored. The whole hold/send/sweep path runs under d.mu, so the holder needs no lock of its
	// own.
	d.incomingHolder = dispatchhost.NewIdleHolder[string, dispatch.Ref](IncomingRefTTL,
		func() time.Time { return d.now() })
	return d
}

func (d *Dispatcher) issueLocked(t *target) dispatch.Ref {
	d.next++
	ref := dispatch.Ref("r" + strconv.FormatUint(d.next, 10))
	d.held[ref] = t
	return ref
}

// Pin holds base and auth for the life of the proxy and returns their Ref — the operator's
// configured cheap model, or a cmd/ tool's single target.
func (d *Dispatcher) Pin(base string, auth http.Header) dispatch.Ref {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.issueLocked(&target{kind: kindPinned, up: upstream{base: base}, auth: credmask.MaskHeaders(auth)})
}

// CheapModelConfig is the operator's own "config"-source cheap model: a dedicated endpoint and
// credential, pinned once at startup rather than resolved per request.
type CheapModelConfig struct {
	Provider  string // anthropic (default) | openai
	BaseURL   string // default: the provider's public API
	APIKey    string
	Auth      string // anthropic only: "" | x-api-key (default) | bearer
	Model     string
	MaxTokens int
}

// pinCheapModel pins cfg's endpoint and credential and returns the components.Model to call it.
func (d *Dispatcher) pinCheapModel(cfg CheapModelConfig) components.Model {
	if cfg.Provider == "openai" {
		base := cfg.BaseURL
		if base == "" {
			base = "https://api.openai.com"
		}
		ref := d.Pin(base, AuthHeader(bschemas.OpenAI, cfg.APIKey, ""))
		return cheapmodel.OpenAI{D: d, Ref: ref, Model: cfg.Model, MaxTokens: cfg.MaxTokens}
	}
	base := cfg.BaseURL
	if base == "" {
		base = "https://api.anthropic.com"
	}
	ref := d.Pin(base, AuthHeader(bschemas.Anthropic, cfg.APIKey, cfg.Auth))
	return cheapmodel.Anthropic{D: d, Ref: ref, Model: cfg.Model, MaxTokens: cfg.MaxTokens}
}

// hold is what proxy's record passes as keepalive.Record.Hold: only the auth slots, only after our
// own token has been scrubbed out of them, and masked. A server-held key (up.setKey) retains
// nothing — Do injects it at send time, exactly as the request path does.
func (d *Dispatcher) hold(key keepalive.Key, up upstream, reqHeaders http.Header) dispatch.Ref {
	auth := heldAuth(up, reqHeaders)
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.issueLocked(&target{kind: kindSession, up: up, auth: auth, key: key})
}

// Release zeroizes and forgets what a Ref held. Safe on an unknown Ref.
func (d *Dispatcher) Release(ref dispatch.Ref) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dropHeldLocked(ref)
}

// dropHeldLocked zeroizes and forgets what ref held in the held map. For a swept or expired
// incoming ref, incomingHolder has already dropped its own entry; this cleans the ref->target
// side. Called under d.mu, and safe on an unknown Ref.
func (d *Dispatcher) dropHeldLocked(ref dispatch.Ref) {
	if t, ok := d.held[ref]; ok {
		credmask.ZeroHeaders(t.auth)
		delete(d.held, ref)
	}
}

// incoming resolves the ref for a NeedsModel component calling the request's own endpoint and
// credential (incomingModel). Two calls for the same (base, credential) share one ref and one
// last-use clock, via incomingHolder. An idle one expires after IncomingRefTTL: checked here and in
// Do (both touch the ref directly, so expiring it there is free), and otherwise by sweepIncoming,
// which the keeper's OnTick drives — the backstop for a ref nothing ever asks about again.
func (d *Dispatcher) incoming(up upstream, auth http.Header) dispatch.Ref {
	key := dispatchhost.DedupKey(up.base, auth)
	d.mu.Lock()
	defer d.mu.Unlock()
	if ref, ok := d.incomingHolder.Get(key, d.dropHeldLocked); ok {
		return ref
	}
	ref := d.issueLocked(&target{kind: kindIncoming, up: up, auth: credmask.MaskHeaders(auth),
		dedupKey: key})
	d.incomingHolder.Put(key, ref)
	return ref
}

// sweepIncoming drops every kindIncoming entry idle past IncomingRefTTL. Driven by the keeper's
// OnTick (proxy/keepalive.go), so a ref nothing asks about again — the common case: a request
// whose component never calls the model, or a caller whose key is never reused — is freed on its
// own instead of surviving for the life of the process. The keeper's own clock drives the sweep,
// so it passes now rather than reading d.now().
func (d *Dispatcher) sweepIncoming(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.incomingHolder.Sweep(now, d.dropHeldLocked)
}

// AuthHeader is the header a provider credential goes in, in the exact shape incomingModel and
// cmd/ tools present it: x-api-key (or bearer, for an Anthropic gateway that wants one) for
// Anthropic, Authorization: Bearer for OpenAI.
func AuthHeader(p bschemas.ModelProvider, key, scheme string) http.Header {
	if p == bschemas.OpenAI || scheme == "bearer" {
		return http.Header{"Authorization": {"Bearer " + key}}
	}
	return http.Header{"X-Api-Key": {key}}
}

func (d *Dispatcher) Price(ctx context.Context, endpoint, model string, promptTokens int64) (dispatch.Price, bool) {
	if d.price == nil {
		return dispatch.Price{}, false
	}
	return d.price(ctx, endpoint, model, promptTokens)
}

// heldCount is how many Refs hold something, for tests.
func (d *Dispatcher) heldCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.held)
}

// Do sends one request. It copies the held material under its own lock, so a Release racing an
// in-flight call zeroizes the held copy and never the one this request is using.
//
// Bounded by the caller's ctx: a core call has no client waiting and must never hold a connection
// for the ten minutes the request path's header timeout allows.
func (d *Dispatcher) Do(ctx context.Context, req dispatch.Request) (dispatch.Response, error) {
	d.mu.Lock()
	t, ok := d.held[req.Ref]
	if ok && t.kind == kindIncoming {
		// A Do counts as use too, matching IncomingRefTTL's own "without use" wording — otherwise
		// a detached call that keeps calling Do past 2h since the last incoming() could get
		// ErrNotHeld partway through a long-running substitute. Get refreshes the last-use on a
		// live ref and evicts an idle one (dropping its held target), so an expired ref falls
		// through to ErrNotHeld below.
		if _, live := d.incomingHolder.Get(t.dedupKey, d.dropHeldLocked); !live {
			ok = false
		}
	}
	var up upstream
	var auth []credmask.HeldHeader
	if ok {
		up = t.up
		auth = make([]credmask.HeldHeader, len(t.auth))
		for i, a := range t.auth {
			auth[i] = a.Clone()
		}
	}
	d.mu.Unlock()
	defer credmask.ZeroHeaders(auth)
	if !ok {
		return dispatch.Response{}, dispatch.ErrNotHeld
	}
	if up.base == "" {
		return dispatch.Response{}, errNoUpstream
	}
	// The generic send (build the request, mask/wipe the credential, GetBody for a transport
	// retry) lives in dispatchhost so the Cortex plugin can share it. Only the host-coupled parts
	// stay here: the URL this proxy builds from up.base, and setUpstreamAuth, the header hook that
	// scrubs our own token or injects a server-held key.
	return dispatchhost.Send(ctx, d.client, dispatchhost.Outgoing{
		URL:        strings.TrimRight(up.base, "/") + req.Path,
		Method:     req.Method,
		Body:       req.Body,
		Header:     req.Header,
		Auth:       auth,
		SetHeaders: func(h http.Header) { setUpstreamAuth(h, up) },
	})
}
