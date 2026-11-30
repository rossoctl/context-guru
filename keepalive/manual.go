package keepalive

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/dispatch"
)

// A manual ping is the user pressing a button: ONE ping of the ordinary shape, sent now, on one
// held thread. It goes through the same Dispatcher, the same body rewrite and the same pricing as
// the scheduled ones, so what it costs and what it reads are what a scheduled ping would have.
//
// It is not one of the thread's K scheduled pings. It does not count against them, it never
// stops the automatic schedule, and it leaves the entry's feedback fields (refreshed, missed)
// alone, so the credit a later real request gets for the scheduled pings is never doubled by the
// button. What it does share with a scheduled ping is the one real effect: a ping that READS the
// cache refreshes the provider's entry, so the automatic clock restarts from it.

var (
	// ErrNotHeld means the keeper holds nothing to ping this thread with: an unknown thread,
	// another tenant's, or a thread of an account whose keep-alive is
	// off (no body and no credential are kept then, and pinging needs both).
	ErrNotHeld = errors.New("keepalive: nothing held for this thread")
	// ErrBusy means a real request is open on the thread. It refreshes the entry itself, and a
	// second request beside it would only crowd the tenant's budget.
	ErrBusy = errors.New("keepalive: a request is in flight on this thread")
	// ErrLimited means the tenant has no spare rate or concurrency for a ping right now.
	ErrLimited = errors.New("keepalive: no spare capacity for a ping")
	// ErrTooCostly means one ping on this thread would cost more than the policy's per-ping
	// ceiling, the same guard the scheduled path applies (Policy.Ceiling).
	ErrTooCostly = errors.New("keepalive: a ping on this thread costs more than the per-ping ceiling")
	// ErrAtOneHour means the thread's entry is at 1 hour after a free 1-hour ping. A press sends 5-minute
	// markers, and a read at 5 minutes moves the entry back to 5 minutes, so the press would shorten it (#1259).
	//
	// Deprecated: since v0.7.12 the keeper sends no free 1-hour ping, so a press never gets this error. A press
	// on a thread that WROTE at 1 hour (D, 1-hour-always) sends the held body with its own 1-hour markers, so
	// it keeps the entry at 1 hour. Removed in the release after v0.7.12 (N+1).
	ErrAtOneHour = errors.New("keepalive: this thread's entry is at 1 hour from a free 1-hour ping; a manual ping would shorten it to 5 minutes")
)

// TooSoonError is the per-thread rate limit: the thread was manually pinged less than MinGap ago.
type TooSoonError struct{ RetryAfter time.Duration }

func (e *TooSoonError) Error() string {
	return fmt.Sprintf("keepalive: this thread was pinged by hand a moment ago; try again in %s", e.RetryAfter.Round(time.Second))
}

// UpstreamError is a ping the provider answered with a failure, or answered with nothing usable.
type UpstreamError struct{ Status int }

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("keepalive: the provider answered the ping with status %d", e.Status)
}

// ManualRequest asks for one ping on Key's thread.
type ManualRequest struct {
	Key Key
	// MinGap is the least time between two manual pings of this thread; zero is no limit.
	MinGap time.Duration
	// RewriteUSD is the host's estimate of the write a manual ping avoids.
	//
	// Deprecated: the keeper ignores it (#1460). The accountant credits the rescue on the thread's next real request.
	RewriteUSD float64
}

// ManualResult is what one manual ping did.
type ManualResult struct {
	Status    int
	Usage     Usage
	StartedAt time.Time
	// CostUSD is the ping's own cost; Priced is false when the model has no rate.
	CostUSD float64
	Priced  bool
	// AvoidedUSD was the rewrite the ping saved.
	//
	// Deprecated: the keeper no longer sets it, so it is always 0 (#1460). The accountant credits the rescue on the thread's next real request.
	AvoidedUSD float64
}

// PingNow sends one ping on r.Key's thread now. It fails open in the sense that matters here: any
// refusal sends nothing and changes nothing, and the scheduled pings are unaffected.
func (k *Keeper) PingNow(r ManualRequest) (ManualResult, error) {
	if k == nil || r.Key.Session == "" {
		return ManualResult{}, ErrNotHeld
	}
	id := r.Key.id()
	now := k.now()
	k.mu.Lock()
	e, ok := k.live[id]
	if !ok || e.manualExpired(now) || k.stoppedAndBlockedLocked(e, now) {
		k.mu.Unlock()
		return ManualResult{}, ErrNotHeld
	}
	if k.inflight[id] > 0 {
		k.mu.Unlock()
		return ManualResult{}, ErrBusy
	}
	if last, ok := k.manualAt[id]; ok && r.MinGap > 0 && now.Sub(last) < r.MinGap {
		k.mu.Unlock()
		return ManualResult{}, &TooSoonError{RetryAfter: r.MinGap - now.Sub(last)}
	}
	// The scheduled path's cost guard applies to a press too: with no limiter configured the
	// per-thread gap is the only other brake, and a huge prefix would pass it every 30 s.
	if e.verdict() != VerdictOK {
		k.mu.Unlock()
		return ManualResult{}, ErrTooCostly
	}
	// A live free 1-hour ping is refused before anything is claimed or cleared: the press changes nothing (#1259).
	if k.oneHourTouchLiveLocked(id, now) {
		k.mu.Unlock()
		return ManualResult{}, ErrAtOneHour
	}
	// Claimed under the lock, so two presses racing each other send one ping, not two.
	k.noteManualLocked(id, now, r.MinGap)
	// Copied out under the lock for the reason pingJob is: the entry may be retired, its body and
	// credential dropped, while this runs.
	raw := append([]byte(nil), e.body...)
	mask(raw)
	job := pingJob{e: e, raw: raw, hdr: e.hdr.Clone(), key: e.key, ref: e.ref, route: e.route,
		provider: e.provider, model: e.model, tenant: e.tenant, session: e.session,
		thread: e.thread, st: e.st, emitter: e.emitter, touchAlias: e.touchAlias,
		// The gap this press serves began at the last real request; a press never moves it.
		gapStart: e.gapStart}
	endpoint, prefix, agent, preset := e.endpoint, e.prefix, e.agentLabel(), e.preset
	k.mu.Unlock()
	defer zero(raw)

	release, err := k.spare(r.Key.Tenant)
	if err != nil {
		k.unclaimManual(id, now)
		return ManualResult{}, ErrLimited
	}
	defer release()
	// A press is a ping too: it takes the thread's next step, at dispatch time (nextVaryLocked).
	k.mu.Lock()
	job.vary = k.nextVaryLocked(id)
	k.mu.Unlock()
	body, ok := pingBodyN(raw, job.route, job.vary)
	if !ok {
		k.unclaimManual(id, now)
		return ManualResult{}, ErrNotHeld
	}
	// The press now really dispatches. It sends the held body with its own markers: 5-minute ones, or 1-hour ones on a
	// thread that writes at 1 hour. A read at 5 minutes moves a 1-hour entry back to 5 minutes. The press is the thread's new last touch and is not a free
	// 1-hour ping, so any stale touch (an hour old, or on a route switched off) ends here, as at a real request
	// (#1258). A refused or failed-early press never reaches this line.
	k.mu.Lock()
	delete(k.oneHourThreads, id)
	k.mu.Unlock()
	job.sentOneHour = apply.AllBreakpointsAskExtendedTTL(body)
	start := k.now()
	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	resp, err := k.o.Dispatcher.Do(ctx, dispatch.Request{Purpose: dispatch.PurposeKeepAlivePing,
		Ref: job.ref, Provider: job.provider, Method: http.MethodPost, Path: job.route, Header: job.hdr,
		Body: body})
	cancel()
	zero(body)
	if err != nil {
		// A deadline or cancel may have left a billed request behind, so the gap stays claimed.
		// Any other transport error means nothing reached the provider: let them retry.
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			k.unclaimManual(id, now)
		}
		return ManualResult{}, err
	}
	u := PingUsage(resp.Body)
	res := ManualResult{Status: resp.Status, Usage: u, StartedAt: start}
	switch {
	case resp.Status == http.StatusTooManyRequests || resp.Status >= 500:
		return res, &UpstreamError{Status: resp.Status}
	case resp.Status >= 400:
		// Reported, not acted on. A scheduled ping stops its thread on a 4xx; a button press must not
		// switch off the whole automatic schedule over one answer (a proxy hiccup is enough to give a
		// 400). The route breaker and the stop are the scheduled path's business.
		return res, &UpstreamError{Status: resp.Status}
	case u.FreshInput == 0 && u.CacheRead == 0 && u.CacheWrite == 0:
		return res, &UpstreamError{Status: resp.Status}
	}
	res.CostUSD, res.Priced = k.pingCost(endpoint, job.model, prefix, u)
	if u.CacheRead > 0 || u.CacheWrite > 0 {
		// A ping that read the entry refreshed it; one that wrote re-created it and started a fresh
		// lifetime (#580). The same rule record1 applies, and the same two clocks it moves. The
		// switch above returns on 429, 5xx, 4xx and on no usage, so in practice only a 2xx reaches here.
		job.touch(job.provider, start.UnixMilli(), job.sentOneHour, oneHourRoute(job.provider, endpoint, job.route, job.model))
		k.mu.Lock()
		e.refreshedAt = start
		// An automatic entry's schedule restarts from a ping that read the cache. A write does not
		// restart it here, although a scheduled writing ping does (Sweep moves startedAt before it
		// dispatches): the next slot is at most one Idle away, inside the re-created entry's lifetime.
		// A manual-only hold does NOT restart either: its life is measured
		// from the last real request, so a press can never extend how long a credential is held
		// (manualhold.go).
		if u.CacheRead > 0 && !e.manualOnly {
			e.startedAt = start
		}
		k.mu.Unlock()
	}
	k.mu.Lock()
	e.spent += res.CostUSD
	k.mu.Unlock()
	k.addSpent(res.CostUSD)
	if ka, ok := job.emitter.(components.KeepAliveEmitter); ok {
		ka.KeepAlivePing(components.KeepAliveReport{
			Tenant: job.tenant, Session: job.session, Thread: job.thread, Model: job.model,
			Provider: string(job.provider), Route: job.route, CacheRead: u.CacheRead,
			CacheWrite: u.CacheWrite, Output: u.Output, CostUSD: res.CostUSD, Status: resp.Status,
			DurationMs: float64(k.now().Sub(start).Microseconds()) / 1000.0, TS: k.now().UnixMilli(),
			Agent: agent, Preset: preset, StopReason: u.StopReason, FreshInput: u.FreshInput,
			CacheWrite1h: u.CacheWrite1h, MaxTokens: pingOutputBudget(job.route) + job.vary%pingVary,
			Manual: true, Strategy: ManualStrategyID,
			Window: job.gapStart, Header: resp.Header,
		})
	}
	return res, nil
}

// ManualStrategyID is the keepalive_strategy_id a manual ping's row carries. It names no real
// strategy, so no strategy ledger matches it.
const ManualStrategyID = "manual"

// manualAtMax bounds the per-thread last-press map. It holds one time per thread pressed, so it
// stays tiny; the cap is only so a pathological caller cannot grow it.
const manualAtMax = 4096

func (k *Keeper) noteManualLocked(id string, at time.Time, gap time.Duration) {
	if k.manualAt == nil {
		k.manualAt = map[string]time.Time{}
	}
	if len(k.manualAt) >= manualAtMax {
		// Only expired claims go: dropping a live one would reset its gap.
		for key, t := range k.manualAt {
			if at.Sub(t) >= gap {
				delete(k.manualAt, key)
			}
		}
	}
	k.manualAt[id] = at
}

// unclaimManual releases a press that sent nothing, so a refusal does not cost the user the gap.
func (k *Keeper) unclaimManual(id string, at time.Time) {
	k.mu.Lock()
	if k.manualAt[id].Equal(at) {
		delete(k.manualAt, id)
	}
	k.mu.Unlock()
}

// ManualPingMinGap is the least time between two manual pings of the same thread.
const ManualPingMinGap = 30 * time.Second

// Why a manual ping is refused before the keeper is asked, from the host's view of the thread's cache.
const (
	// ManualBlockAtOneHour is never returned since v0.7.12 (no free 1-hour ping).
	//
	// Deprecated: removed in the release after v0.7.12 (N+1).
	ManualBlockAtOneHour = "at one hour"
	ManualBlockCold      = "cold"
)

// ManualPingBlock is the cold gate of the Ping button. It reports why a press must not be sent, or ""
// when it may be.
//
// A live free 1-hour ping comes first: the billed tier is 5 minutes, so the cold gate would give a
// press 5 to 60 minutes after the ping the wrong reason ("cold") for an entry that is still warm
// (#1259), and a press would move the entry back to 5 minutes. Then the cold gate: the entry is cold
// when its last touch (lastTouch) plus the TTL it was written at has passed. oneHourLive is
// Keeper.OneHourTouchLive.
func ManualPingBlock(oneHourLive bool, lastTouch time.Time, ttl time.Duration, now time.Time) string {
	if oneHourLive {
		return ManualBlockAtOneHour
	}
	if !now.Before(lastTouch.Add(ttl)) {
		return ManualBlockCold
	}
	return ""
}

// ManualSavedUSD is the money one manual ping kept by an estimate: the rewrite it avoided less its own cost.
//
// Deprecated: nothing books or shows it any more (#1460). The accountant credits the rescue on the thread's next
// real request. It stays so that importers still build.
func ManualSavedUSD(rewriteUSD float64, res ManualResult) float64 {
	saved := rewriteUSD - res.CostUSD
	if saved < 0 || res.AvoidedUSD == 0 {
		return 0
	}
	return saved
}
