package proxy

import (
	"context"
	"strconv"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/logging"
	"github.com/rossoctl/context-guru/lifecycle"
	"github.com/rossoctl/context-guru/thread"
)

// Operating modes on the request path (#31).
//
//	sync    — run the pipeline inline and forward its output. Unchanged from before modes
//	          existed, down to the bytes; this is the default.
//	observe — forward the ORIGINAL body, byte for byte, and run the pipeline off-path on a
//	          copy purely to record what it WOULD have saved.
//
// Byte-identity in observe mode is structural, not a property of careful copying: the
// request path never touches the pipeline at all. Fail-open follows from that too — there
// is nothing for a failure to damage, because the forwarded body is the input.

// applyMode rewrites body for forwarding according to the handler's mode, and returns the
// body to forward, the wall time to charge to the request path, and the observational
// trace the dashboard's capture reads. Never returns a nil body.
//
// In observe mode the returned trace is the ZERO value, and deliberately so: the enforced
// path ran nothing, so there is nothing about this request to observe. Reporting the
// off-path projection here would credit a hypothetical saving to a request that was
// forwarded untouched — the exact confusion the potential_* namespace exists to prevent.
func (h *Handler) applyMode(r *reqInfo) ([]byte, time.Duration, apply.Trace) {
	mode := r.tn.Mode
	start := time.Now()

	// Observe: the enforced path does nothing at all. Not "runs and discards" — it never
	// runs, which is what makes the byte-identity guarantee structural. The measurement
	// happens off-path, on a copy, and the request pays only the enqueue.
	if lifecycle.Observing(mode, r.bypassed) {
		h.observe(r)
		return r.body, time.Since(start), apply.Trace{}
	}

	res := lifecycle.ApplyMode(r.ctx, r.tn.Pipe, r.tn.Store, h.modeInputOf(r, mode))
	added := time.Since(start)
	if res.Body == nil {
		return r.body, added, res.Trace
	}
	return res.Body, added, res.Trace
}

// modeInputOf is the input of lifecycle.ApplyMode for one request. It is a method of its own so a
// test can run ModeInput.Check on what this host really builds (#1850).
//
// The mixed-TTL head: the tenant's own cache policy, OR a manager-controlled strategy that matches
// right now and asks for the 1h tier — see keeper.resolveHeadTTL for why this is a second
// resolution, not just a field read off r.tn.Cache: a strategy's write-tier decision has to be
// visible to the request that creates the entry, not only to the ping that later refreshes it.
// Off for every account unless opted in (by either path); see apply/headttl.go for why it is off
// even then — the ttl field reaches the provider, but Bedrock grants the 1h tier only for the
// Claude 4.5 family and silently downgrades the models this service actually runs.
// The strategy list and the clock are this host's state, so the host gives the resolution as a
// function. lifecycle.ApplyMode owns the order of the steps.
//
// The asker a component may use to put a question to the request's own model over its
// cached transcript. nil on a non-Anthropic route or without an incoming client; a
// component decides for itself what nil means. See prefixask.go.
//
// Whether the sweep can ask its question at a ping of this thread, so a component that prepares
// something for a ping keeps nothing for a thread that will never get one. See keeper.canSweepAtPing.
//
// The 1-hour modes (#1261): 1-hour-always, and 1-hour-on-wait (fallback D: a main thread writes at 1 hour
// from its first cold rebuild of a big prefix; keepalive.Keeper.OneHourFirst). Only for an account that opted in.
func (h *Handler) modeInputOf(r *reqInfo, mode components.Mode) lifecycle.ModeInput {
	return lifecycle.ModeInput{
		Request: h.requestOf(r),
		Bypass:  r.bypassed, SelfRates: r.rates, RatesFor: r.ratesFor, ThreadOf: r.threadOf, Mode: mode,
		Cache: r.tn.Cache,
		ResolveHeadTTL: func(accountHeadTTL1h bool, accountHeadTTLMinBytes int) (bool, int) {
			return h.keeper.resolveHeadTTL(r.tn.ID, h.keeper.clockNow(), accountHeadTTL1h, accountHeadTTLMinBytes)
		},
		PrefixAsk: h.prefixAskerForAPI(r.provider, r.api, r.models),
		CanSweepAtPing: func(session, thread string) bool {
			return h.keeper.canSweepAtPing(r.tn, session, thread, r.provider)
		},
		OneHourFirst: h.oneHourFirstFor(r),
	}
}

// reqInfo is the per-request input both the inline pass and an off-path observation need.
// Bundled because an off-path run outlives the *http.Request it came from and must
// therefore hold a copy of everything, never a pointer into request-scoped state.
type reqInfo struct {
	// endpoint and route are the upstream base and path this request goes to. The keeper keys its route state
	// by them (the 1-hour write modes).
	endpoint, route string
	// threadOf resolves the request's session thread once apply knows the session id; see
	// apply.Opts.ThreadOf. nil leaves the request to be resolved after the pipeline.
	threadOf func(session string) thread.Result
	ctx      context.Context
	client   agent.Client
	provider bschemas.ModelProvider
	api      string
	body     []byte
	session  string
	// requestID is the id of the request's accountant record (Ctx.RequestID); "" when none.
	requestID string
	// project and at are the request's project and start time. The off-path run of observe mode needs them for the
	// call events of its model calls (sendRunCalls).
	project  string
	at       time.Time
	bypassed bool
	models   components.ModelSpec
	window   int
	// windowExact says window is published for THIS model rather than a family guess —
	// carried alongside it so a component deciding "how full is the context" can decline
	// rather than act on a figure the substring table of last resort got 5x wrong.
	windowExact bool
	// compactionPoint is C in provider-billed tokens: where the CONVERSATION'S OWN compaction
	// mechanism acts, which is the denominator a fill fraction belongs over rather than the window.
	// 0 = unknown. compactionPointSource is "measured" | "assumed" | "configured" | "client_default" | "window_fallback", carried so a
	// decision made on a guess is distinguishable from one made on a measurement.
	// See compactionpoint.
	compactionPoint       int
	compactionPointSource string
	compactionPointKind   compactionpoint.Kind
	// rates are the request model's per-token rates, so a component that calls that same
	// model (model.source: incoming) can price its own calls at the right rates instead of
	// a built-in constant. Zero when the pricer cannot name the model.
	rates components.TokenRates
	// ratesFor is the same card as a lookup by model name (lifecycle.RequestRates). nil without a pricer.
	ratesFor func(string) components.TokenRates
	// tn is the authenticated caller's tenancy: its pipeline, its state store, its
	// mode. Carried here rather than read off the Handler because in a hosted
	// deployment there is no such thing as "the" pipeline — and because this bundle
	// is already the thing an off-path observation copies, so the store an
	// observation writes to cannot drift from the tenant it belongs to.
	tn *Tenancy
}

func (h *Handler) mode() components.Mode {
	if h.opts.Mode == "" {
		return components.ModeSync
	}
	return h.opts.Mode
}

// observe runs the pipeline off-path on a COPY of the request, against observe's own
// disjoint store, and records the result into the hypothetical metric namespace. Two
// independent reasons the enforced request cannot be affected: it was already forwarded
// from the untouched original, and this run touches no state the live path reads.
func (h *Handler) observe(r *reqInfo) {
	if h.pool == nil {
		return
	}
	// The job runs after the response is written, so nothing may alias request-scoped
	// memory — and the context must be the pool's, not the request's, which is cancelled
	// the moment the handler returns.
	info := *r
	info.body = append([]byte(nil), r.body...)
	// The request's LOGGER is part of "everything an off-path run must copy". The job runs
	// under the pool's context — deliberately, since the request's is cancelled — and the
	// pool's is context.Background(), so logging.From inside the pipeline would fall
	// through to the process default and every line this observation writes would lose the
	// tenant, the route, and the provider. A `{tenant="X"}` selector would then show that
	// tenant's requests and none of its pipeline decisions, and apply's panic recovery —
	// the line most worth attributing to a tenant — would be anonymous on this path. The
	// logger is a value, immutable and safe to outlive the request; only cancellation
	// belongs to the pool's context, which is why only the context is swapped.
	//
	// The mode stamp that keeps a projection from being summed with an enforced run is
	// apply's, not ours: it stamps `mode` from Opts.Mode onto the same logger, so every
	// line of every caller carries it and this one cannot forget to.
	lg := logging.From(r.ctx)
	// A plain counter as the dedup key: one observation per call, coalescing nothing. Also
	// why observe needs no session resolve on the request path — one more thing the
	// enforced path does not pay for. The tenant is in the key because the pool's own two
	// lines — queue full, and the last-resort panic recovery — hold a job rather than a
	// request, so the key is the only place they can name whose measurement was lost.
	key := "observe:" + tenantLabel(info.tn.ID) + ":" + strconv.FormatUint(h.observeSeq.Add(1), 10)

	h.pool.Enqueue(key, func(ctx context.Context) {
		oo := h.requestOf(&info).Opts()
		oo.Mode = components.ModeObserve
		// The thread, resolved from the same facts the response path's billed-input write
		// uses (serve), so the per-thread figure the off-path run READS (cg:bint:) is the one
		// that write PUT. Without it every observed run reads the primary thread's key.
		oo.ThreadOf = info.threadOf
		// The Tracker (set by requestOf), so the projection is measured under the SAME cached-prefix
		// boundary an enforcing mode would use. Without it the boundary is unknown,
		// MaxCachedIdx is -1, the tail gate never fires, and every message in the
		// transcript looks compactable — which inflates the projection against what
		// sync actually achieves. Measured on SWE-bench: 9.5% projected against 0.8%
		// enforced, because 50 extract_llm candidates passed the gate instead of 5.
		//
		// Out-of-order jobs no longer leave the boundary untouched: since the
		// compaction reset (modes.Boundary) a late job carrying a SHORTER turn reads
		// as a compaction, rebases the boundary on its own length, and bumps
		// compaction_resets. That errs toward a LOWER boundary — a bigger tail, so a
		// projection that over- rather than under-states what sync would achieve —
		// and it cannot touch an enforced request, because observe mode's enforced
		// path never calls BodyOpts at all. Read compaction_resets in observe mode as
		// "resets plus off-path reordering", not as a compaction count.
		oo.SelfRates, oo.RatesFor = r.rates, r.ratesFor
		// info.tn.Shadow, not the live store: see Handler.shadow. The live store must stay
		// clean (a real request must never replay a decision that was never enforced),
		// but the frozen decisions still have to accumulate across turns or the
		// projection under-reports what enforcing would achieve.
		res := apply.BodyOpts(logging.With(ctx, lg), info.tn.Pipe, info.tn.Shadow, oo)
		// The off-path run makes real model calls (extraction, summaries), and the request path gets no trace of
		// them (applyMode gives the zero trace in observe mode). So this job sends their call events: once, as
		// the request path does in the other modes (#1844).
		sendRunCalls(h.opts.Events, res.Trace, info.tn.ID, info.project, accrec.RawUserKey(info.client, info.body), info.at, h.opts.Prices)
		// The pipeline already emitted mode-stamped reports through the emitter; the
		// Aggregator routes anything stamped observe into the potential_* namespace. No
		// separate recording call here, which is what keeps the two namespaces from
		// drifting apart.
	})
}

// requestOf is the part of apply.Opts the enforced path, the observation and /compact share.
func (h *Handler) requestOf(r *reqInfo) lifecycle.Request {
	return lifecycle.Request{
		Provider: r.provider, API: r.api, Body: r.body, Session: r.session, RequestID: r.requestID, Tenant: r.tn.ID, Client: r.client,
		Models: r.models, Window: r.window, WindowExact: r.windowExact, CacheMode: h.opts.CacheMode,
		CompactionPoint: r.compactionPoint, CompactionPointSource: r.compactionPointSource,
		CompactionPointKind: r.compactionPointKind,
		Tracker:             h.tracker,
	}
}
