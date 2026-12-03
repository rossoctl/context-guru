package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/campaign"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/predictive"
)

// Predictive keep-alive campaigns (spec cg.cache.campaign/2).
//
// A campaign is built offline from one tenant's own history (see campaignbuild.go and scripts/campaign) and then runs here in
// one of three modes:
//
//	off     loaded but inert
//	shadow  decides on live traffic, logs and scores what it WOULD have done, changes nothing
//	active  sets the number of keep-alive pings per request (CachePolicy.MaxPings). The spacing stays the tenant's own interval, or the shipped 240 s (config.DefaultKeepAliveIdle) when none is set;
//	        kvcache.DefaultPingIdle is only the spacing the decision is scored at
//
// The decision costs microseconds and needs only what the proxy sees when a response ends, so it runs inline in keeper.record.
// An active campaign acts only where the tenant's OWN policy has the keep-alive on: it can lower or shape the ping count, it never turns the mechanism on for a tenant that opted out
// (unlike a manager strategy, which forces it on). Shadow mode decides and scores whatever the tenant's setting, and retains nothing.
// A manager-created keep-alive strategy that matches the tenant wins over a campaign (it is the more explicit instruction), and
// a per-session override wins over both. The per-ping dollar ceiling is never widened.

const (
	campaignModeOff    = "off"
	campaignModeShadow = "shadow"
	campaignModeActive = "active"

	// The replay constants (campaign.Cliff, campaign.BenefitScale, ...) live in the campaign library package.

	predPendingMax = 4096
	predResolveTTL = 2 * time.Hour
)

// campaignMeta is the small mutable record next to a campaign's spec (<dir>/<id>/meta.json).
type campaignMeta struct {
	ID        string `json:"id"`
	Tenant    string `json:"tenant"`
	ScopeType string `json:"scope_type"`
	Mode      string `json:"mode"`
	CreatedAt int64  `json:"created_at"`
	Actor     string `json:"actor"`
	// ModeBy is who last changed the mode; Via is "adapt" for a campaign /api/adapt/cache built. A non-manager may not override a campaign a
	// manager last set, and an adapt revert undoes only the caller's own adapt campaign.
	ModeBy string `json:"mode_by,omitempty"`
	Via    string `json:"via,omitempty"`
}

// shadowStats is the running score of a campaign's decisions on live traffic. Dollars are CLOSED-FORM ESTIMATES of the same kind as the build's
// held-out table (counterfactual), not billed amounts; in active mode the billed pings carry the campaign id on their dash rows.
type shadowStats struct {
	Decisions   int64     `json:"decisions"`
	KHist       [13]int64 `json:"k_hist"`
	NoPrice     int64     `json:"skipped_no_price"`
	OptedOut    int64     `json:"active_skipped_tenant_opt_out"`
	Resolved    int64     `json:"resolved"`
	Returned    int64     `json:"returned"`
	WouldPings  int64     `json:"would_pings"`
	Rescues     int64     `json:"would_rescues"`
	EstPingUSD  float64   `json:"est_ping_usd"`
	EstRescUSD  float64   `json:"est_rescue_usd"`
	EstNetUSD   float64   `json:"est_net_usd"`
	LastDecided int64     `json:"last_decision_ms"`
}

type predPending struct {
	endMs, startMs int64
	k              int
	x              float64
	stake, ping    float64
	// t0Ms is the request's §6.4 t0 in unix millis (reqtiming.go), kept per thread so the NEXT
	// request on the same thread can read the previous request's t0 for the §6.4 gap fields
	// (gap_prev_start_ms, gap_prev_end_ms). endMs is the previous request's response end, so
	// (t0Ms, endMs) are the two gap inputs. This EXTENDS the existing per-thread memory rather
	// than adding a second one (Sub-plan B). Zero when no capture timing was in hand (the test
	// shim, or a request the dashboard and accountant both skipped). Sub-plan C reads these via
	// prevThreadTiming; Sub-plan B does not send them.
	t0Ms int64
}

// t0UnixMillis converts a §6.4 t0 to unix millis, returning 0 for the zero time so an absent t0 is
// 0 and not a huge negative. Named apart from the predPending.t0Ms field and prevThreadTiming's
// t0Ms named return, so the three don't read as the same thing. Sub-plan B of the events
// integration.
func t0UnixMillis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// prevThreadTiming is the SEAM Sub-plan C reads: the previous request's §6.4 t0 and response end
// (unix millis) for one session+thread, from the per-thread predictive memory that recordTouch and
// arrive fill. ok is false when the thread has no remembered request yet — which includes every
// tenant with no live predictive campaign, because pc.pending exists only under one. Sub-plan B
// populates the memory and exposes this reader; it does not compute or send the gap fields.
//
// currentT0Ms is the calling request's own §6.4 t0 (reqtiming.t0Ms). It exists for two reasons,
// both found by review on PR #1628:
//
//  1. This request's own entry may already be in pc.pending by the time an accounting hook calls
//     this: the append (recordTouch, during lifecycle.Finish's Touch step) can run before the hook
//     that reads this seam. When the newest entry IS the current request (its t0Ms matches), the
//     previous request is the one before it in pc.pending.
//  2. On a normal, non-overlapping thread, the previous request's entry is gone from pc.pending
//     well before (1) can even apply: arrive() (called near the very start of the CURRENT request,
//     proxy.go's chat) purges any entry whose response already ended, which the previous request's
//     always has. So by the time this request appends its own entry, pc.pending holds at most that
//     one entry, never the true previous one. arrive() stashes the last entry it purges per thread
//     in pc.lastResolved before discarding it from pending, specifically so this function has
//     somewhere to fall back to.
func (pc *predCampaign) prevThreadTiming(session, thread string, currentT0Ms int64) (t0Ms, endMs int64, ok bool) {
	if pc == nil {
		return 0, 0, false
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	key := session + "\x00" + thread
	if ps := pc.pending[key]; len(ps) > 0 {
		idx := len(ps) - 1
		if currentT0Ms != 0 && ps[idx].t0Ms == currentT0Ms {
			idx--
		}
		if idx >= 0 {
			prev := ps[idx]
			return prev.t0Ms, prev.endMs, true
		}
	}
	// Nothing usable in pending (case 2 above): fall back to the last entry arrive() purged for
	// this thread, unless that IS the current request's own entry (a request whose own arrive()
	// purged its own still-pending entry from an earlier, since-resolved decision cannot happen —
	// t0Ms values differ — but a defensive check costs nothing).
	if last, ok := pc.lastResolved[key]; ok && (currentT0Ms == 0 || last.t0Ms != currentT0Ms) {
		return last.t0Ms, last.endMs, true
	}
	return 0, 0, false
}

type predCampaign struct {
	meta  campaignMeta
	spec  *predictive.Spec
	model predictive.Model
	tr    *predictive.Tracker

	mu      sync.Mutex
	stats   shadowStats
	pending map[string][]predPending // per thread, one entry per decided request: overlapping requests on a thread each keep their own
	// lastResolved is, per thread, the newest entry that has left pending (via arrive, sweepLocked
	// or sessionEnded — every removal site stashes here, via stashResolvedLocked). On a normal,
	// non-overlapping thread this is the ONLY place the previous request's §6.4 t0/end survive once
	// the next request's own arrive() purges pending — see prevThreadTiming (events Sub-plan B, PR
	// #1628 rounds 2-3 review). Each entry remembers when it was stashed (stashedAtMs, NOT the
	// resolved request's own endMs: a thread swept after sitting idle past predResolveTTL would
	// otherwise be stashed already-expired and evicted on the very next sweep before any request
	// could read it) and sweepLastResolvedLocked evicts it predResolveTTL after that, so this does
	// not grow for the life of the campaign the way an earlier version of this code did.
	lastResolved map[string]lastResolvedEntry
	npend        int
	calls        int
	logf         *os.File
}

// lastResolvedEntry is a predPending plus when stashResolvedLocked wrote it — see
// predCampaign.lastResolved.
type lastResolvedEntry struct {
	predPending
	stashedAtMs int64
}

// predDecision is what record() needs back.
type predDecision struct {
	campaign *predCampaign
	k        int
	idleS    float64
	active   bool
}

// predRuntime is the set of loaded campaigns, one per tenant.
type predRuntime struct {
	dir      string
	mu       sync.RWMutex
	byTenant map[string]*predCampaign
}

func newPredRuntime(dir string) *predRuntime {
	rt := &predRuntime{dir: dir, byTenant: map[string]*predCampaign{}}
	if dir != "" {
		rt.loadAll()
	}
	return rt
}

// forTenant is the hot-path lookup: nil for every tenant without a live campaign.
func (rt *predRuntime) forTenant(id string) *predCampaign {
	if rt == nil {
		return nil
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.byTenant[id]
}

func readCampaignFiles(dir, id string) (campaignMeta, *predictive.Spec, predictive.Model, error) {
	var m campaignMeta
	base := filepath.Join(dir, id)
	b, err := os.ReadFile(filepath.Join(base, "meta.json"))
	if err != nil {
		return m, nil, nil, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, nil, nil, err
	}
	sb, err := os.ReadFile(filepath.Join(base, "spec.json"))
	if err != nil {
		return m, nil, nil, err
	}
	spec, err := predictive.ParseSpec(sb)
	if err != nil {
		return m, nil, nil, err
	}
	var model predictive.Model
	if spec.Policy.Model != nil {
		// A model file that does not match the digest the spec was built with is not the model that was evaluated: refuse it.
		mb, err := os.ReadFile(filepath.Join(base, filepath.Base(spec.Policy.Model.Ref)))
		if err != nil {
			return m, nil, nil, err
		}
		sum := sha256.Sum256(mb)
		if hex.EncodeToString(sum[:]) != spec.Policy.Model.SHA256 {
			return m, nil, nil, fmt.Errorf("model digest does not match the spec")
		}
		if model, err = predictive.ParseModel(mb); err != nil {
			return m, nil, nil, err
		}
	}
	return m, spec, model, nil
}

// load puts a campaign (read from disk) into service for its tenant, replacing any earlier one. Mode off removes it.
func (rt *predRuntime) load(id string) error {
	m, spec, model, err := readCampaignFiles(rt.dir, id)
	if err != nil {
		return err
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if old := rt.byTenant[m.Tenant]; old != nil && old.meta.ID != id {
		// one live campaign per tenant: the replaced one must not come back at the next restart
		old.meta.Mode = campaignModeOff
		_ = writeJSONFile(filepath.Join(rt.dir, old.meta.ID, "meta.json"), old.meta)
		old.close()
		delete(rt.byTenant, m.Tenant)
	}
	if cur := rt.byTenant[m.Tenant]; cur != nil && cur.meta.ID == id {
		cur.mu.Lock()
		cur.meta.Mode, cur.meta.ModeBy = m.Mode, m.ModeBy
		cur.mu.Unlock()
		if m.Mode == campaignModeOff {
			delete(rt.byTenant, m.Tenant)
			cur.close()
		}
		return nil
	}
	if m.Mode == campaignModeOff {
		return nil
	}
	pc := &predCampaign{meta: m, spec: spec, model: model, tr: predictive.NewTracker(), pending: map[string][]predPending{}, lastResolved: map[string]lastResolvedEntry{}}
	if f, err := os.OpenFile(filepath.Join(rt.dir, id, "shadow.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		pc.logf = f
	}
	rt.byTenant[m.Tenant] = pc
	return nil
}

func (rt *predRuntime) loadAll() {
	ents, err := os.ReadDir(rt.dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		if err := rt.load(e.Name()); err != nil {
			slog.Warn("context-guru: could not load a cache campaign", "campaign", e.Name(), "err", err)
		}
	}
}

func (pc *predCampaign) close() {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.logf != nil {
		_ = pc.logf.Close()
		pc.logf = nil
	}
}

func (pc *predCampaign) snapshot() (shadowStats, string) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.stats, pc.meta.Mode
}

// arrive is called when a request on a thread starts: it feeds the tracker, returns the request's Arrival (carry it to the response: it is the request's identity),
// and scores the earlier shadow decisions of this thread whose response had ended before this request started (they returned). Nil when no campaign applies.
func (rt *predRuntime) arrive(tenantID, session, thread string, now time.Time) *predictive.Arrival {
	pc := rt.forTenant(tenantID)
	if pc == nil || session == "" {
		return nil
	}
	ms := now.UnixMilli()
	key := session + "\x00" + thread
	a := pc.tr.Arrive(predictive.Request{Tenant: tenantID, Session: session, Thread: thread, TsMs: ms})
	pc.mu.Lock()
	defer pc.mu.Unlock()
	keep := pc.pending[key][:0]
	for _, p := range pc.pending[key] {
		if p.endMs <= ms {
			pc.npend--
			pc.resolveLocked(p, float64(ms-p.endMs)/1000, true)
			pc.stashResolvedLocked(key, p, ms)
		} else {
			keep = append(keep, p)
		}
	}
	if len(keep) == 0 {
		delete(pc.pending, key)
	} else {
		pc.pending[key] = keep
	}
	return a
}

// stashResolvedLocked keeps p as thread key's "last resolved" entry, for prevThreadTiming's
// fallback (events Sub-plan B, PR #1628), whenever p is newer than whatever is already stashed.
// Call this at every place pc.pending loses an entry — arrive, sweepLocked, sessionEnded — not
// only arrive: on a normal, non-overlapping thread, arrive is the only removal that ever has a
// true "previous request" to offer (the entry is still fresh), but a thread that also goes
// through sweepLocked or sessionEnded before its next request must still have ITS last entry
// stashed, or prevThreadTiming's fallback returns an older, wrong request instead (round-3
// review finding). Caller holds pc.mu.
func (pc *predCampaign) stashResolvedLocked(key string, p predPending, nowMs int64) {
	if prev, ok := pc.lastResolved[key]; ok && p.t0Ms < prev.t0Ms {
		return
	}
	if pc.lastResolved == nil {
		// Defensive, not the normal path: the real constructor (newCampaign) makes this map up
		// front. Some tests build a predCampaign literal directly without it.
		pc.lastResolved = map[string]lastResolvedEntry{}
	}
	pc.lastResolved[key] = lastResolvedEntry{predPending: p, stashedAtMs: nowMs}
}

// sweepLastResolvedLocked evicts a lastResolved entry predResolveTTL after it was WRITTEN (not
// after the resolved request's own endMs — a thread that sweepLocked just purged for sitting idle
// past predResolveTTL would otherwise be stashed already-expired and evicted on the very next
// sweep, before any request had a chance to read it; this must give it a fresh grace window
// instead). Without this, lastResolved grows for the life of the campaign, one entry per distinct
// thread ever seen (round-3 review finding). Call this alongside sweepLocked, under pc.mu.
func (pc *predCampaign) sweepLastResolvedLocked(nowMs int64) {
	for key, e := range pc.lastResolved {
		if nowMs-e.stashedAtMs > predResolveTTL.Milliseconds() {
			delete(pc.lastResolved, key)
		}
	}
}

// resolveLocked scores one decision in closed form: ping j starts at j*x - u + late after the response end, fires if the conversation has not returned yet,
// and the entry survives to the return if the last touch is within the cache lifetime of it. Same arithmetic as plan_eval in the build.
func (pc *predCampaign) resolveLocked(p predPending, gap float64, returned bool) {
	pc.resolveStopLocked(p, gap, returned, math.Inf(1))
}

// resolveStopLocked is resolveLocked when the client ended the session stop seconds after the response ended: pings that would start later are never sent.
func (pc *predCampaign) resolveStopLocked(p predPending, gap float64, returned bool, stop float64) {
	sc := campaign.ScoreDecision(p.k, p.x, float64(p.endMs-p.startMs)/1000, gap, returned, stop, p.ping, p.stake)
	fired, rescued, net := sc.Fired, sc.Rescued, sc.NetUSD
	st := &pc.stats
	st.Resolved++
	st.WouldPings += int64(fired)
	st.EstPingUSD += sc.PingUSD
	if returned {
		st.Returned++
	}
	if rescued {
		st.Rescues++
		st.EstRescUSD += sc.RescUSD
	}
	st.EstNetUSD += net
	if pc.logf != nil {
		g := any(nil)
		if returned {
			g = math.Round(gap*10) / 10
		}
		line, _ := json.Marshal(map[string]any{"t": time.Now().UnixMilli(), "k": p.k, "gap_s": g, "fired": fired, "rescued": rescued, "net_usd": math.Round(net*1e4) / 1e4})
		_, _ = pc.logf.Write(append(line, '\n'))
	}
}

// sweepLocked scores decisions that never saw a successor within predResolveTTL as no-return.
func (pc *predCampaign) sweepLocked(nowMs int64) {
	for k, ps := range pc.pending {
		keep := ps[:0]
		for _, p := range ps {
			if nowMs-p.endMs > predResolveTTL.Milliseconds() {
				pc.npend--
				pc.resolveLocked(p, 0, false)
				pc.stashResolvedLocked(k, p, nowMs)
			} else {
				keep = append(keep, p)
			}
		}
		if len(keep) == 0 {
			delete(pc.pending, k)
		} else {
			pc.pending[k] = keep
		}
	}
	pc.sweepLastResolvedLocked(nowMs)
}

// decide runs the campaign for one finished response. ok=false means no campaign applies (the caller proceeds exactly as before).
func (k *keeper) predictiveDecide(a *predictive.Arrival, optedOut bool, tenantID, session, thread, provider string, startedAt, reqT0 time.Time, body []byte, cl agent.Client, u Usage) (d predDecision, ok bool) {
	// A campaign must never change what the keeper does by failing: any panic in the model or the tracker means "no campaign applies" for this response.
	defer func() {
		if r := recover(); r != nil {
			slog.Error("context-guru: a cache campaign panicked; the response proceeds without it", "panic", r)
			d, ok = predDecision{}, false
		}
	}()
	return k.predictiveDecideInner(a, optedOut, tenantID, session, thread, provider, startedAt, reqT0, body, cl, u)
}

func (k *keeper) predictiveDecideInner(a *predictive.Arrival, optedOut bool, tenantID, session, thread, provider string, startedAt, reqT0 time.Time, body []byte, cl agent.Client, u Usage) (predDecision, bool) {
	pc := k.pred.forTenant(tenantID)
	if pc == nil || u.CacheRead+u.CacheWrite <= 0 {
		return predDecision{}, false
	}
	model := gjson.GetBytes(body, "model").String()
	// The decision (Choose, the segment test, the pending stake and ping) runs on the same economics as
	// the replay (campaign.PriceDecision): the rates of the request's own prompt size, and a ping priced
	// at its own. A tiered model decides on the tiers that replay saw.
	//
	// The MODEL INPUTS keep the rates that the model was trained on. The training data (scripts/campaign/dpbuild.py)
	// reads each model's base rates (p_in, p_out, p_read, p_write5m), so the Response carries the base
	// rates (the price at size 0), and its CostUSD is the stored bill of the request (below).
	// One price lookup for the whole response, with no memo and no closure that outlives the call: the
	// lookup answers from memory, and a memo would keep an old rate after the price list changes.
	mp, priced := k.h.livePrice(model)
	var dp campaign.DecisionPrices
	var pIn, pOut, pRead, pWrite float64
	if priced {
		at := func(_ string, n int64) (float64, float64, float64, float64, bool) {
			q := mp.At(n)
			return q.Input, q.Output, q.CacheRead, q.CacheWrite, true
		}
		dp, _ = campaign.PriceDecisionHead(at, model, u.CacheRead+u.CacheWrite, modelinfo.PromptTokens(u.FreshInput, u.CacheRead, u.CacheWrite), u.CacheWrite1h > 0, keepalive.MixedHead(u.CacheWrite, u.CacheWrite1h))
		pIn, pOut, pRead, pWrite, _ = at(model, 0)
	}
	now := k.now()
	pc.mu.Lock()
	pc.calls++
	if pc.calls%256 == 0 {
		pc.sweepLocked(now.UnixMilli())
	}
	pc.mu.Unlock()
	if a == nil { // the request started before the campaign was loaded, or on a path that did not carry its arrival
		a = pc.tr.Arrive(predictive.Request{Tenant: tenantID, Session: session, Thread: thread, TsMs: startedAt.UnixMilli()})
	}
	if !campaign.Priced(pRead, pWrite) {
		pc.mu.Lock()
		pc.stats.NoPrice++
		pc.mu.Unlock()
		return predDecision{}, false
	}
	lf := u.Live
	if lf == nil { // a path that did not hand over the capture's facts: read what the body says
		lf = &LiveFacts{Messages: int(gjson.GetBytes(body, "messages.#").Int()), Tools: int(gjson.GetBytes(body, "tools.#").Int()), Thinking: gjson.GetBytes(body, "thinking.type").String(),
			Stream: gjson.GetBytes(body, "stream").Bool(), Agent: cl.ModelAgent(provider), MaxTokens: int(gjson.GetBytes(body, "max_tokens").Int())}
	}
	nowMs := now.UnixMilli()
	var cost float64
	if priced {
		cost = billedCostOf(mp, model, startedAt, u)
	}
	resp := &predictive.Response{
		Request: predictive.Request{Tenant: tenantID, Session: session, Thread: thread, Model: model, TsMs: startedAt.UnixMilli()},
		EndMs:   nowMs, DecMs: nowMs, Provider: provider, CacheTTL: lf.CacheTTL, Effort: lf.Effort, MaxTokens: lf.MaxTokens, SystemBlocks: lf.SystemBlocks,
		TTFBMs: lf.TTFBMs, UpstreamMs: float64(nowMs - startedAt.UnixMilli()), CostUSD: cost,
		Prefix: u.CacheRead + u.CacheWrite, CacheWrite: u.CacheWrite, Fresh: u.FreshInput, Output: u.Output, Messages: lf.Messages, Tools: lf.Tools,
		StopReason: u.StopReason, Agent: lf.Agent, Thinking: lf.Thinking, Stream: lf.Stream, PIn: pIn, POut: pOut, PRead: pRead, PWrite5m: pWrite,
	}
	pc.tr.Ended(a, resp)
	pingCost := dp.Ping
	st := startedAt.UTC()
	facts := campaign.NewFacts(model, u.StopReason, resp.Agent, int64(resp.Prefix), pingCost, st.Hour(), int(st.Weekday()))
	pc.mu.Lock()
	spec := pc.spec // an auto campaign's refresh swaps it (refreshAutoCampaigns)
	pc.mu.Unlock()
	var row *predictive.Row
	if pc.model != nil { // the tracker must see every response, whichever rule the segment applies
		row = predictive.NewRow()
		pc.tr.Features(a, resp, row)
	} else {
		pc.tr.Release(a, resp) // plan-only campaign: no features, and no history to accumulate
	}
	kk, idle := campaign.Choose(spec, pc.model, row, &facts, predictive.Econ{PrefixTok: float64(resp.Prefix), PWrite5m: dp.PWrite, PRead: dp.PRead, PingCost: pingCost})
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.stats.Decisions++
	pc.stats.KHist[min(kk, 12)]++
	pc.stats.LastDecided = now.UnixMilli()
	if pc.npend >= predPendingMax {
		pc.sweepLocked(now.UnixMilli())
	}
	if optedOut && pc.meta.Mode == campaignModeActive {
		pc.stats.OptedOut++
	}
	if pc.npend < predPendingMax {
		pc.npend++
		tk := session + "\x00" + thread
		pc.pending[tk] = append(pc.pending[tk], predPending{endMs: resp.EndMs, startMs: startedAt.UnixMilli(), k: kk, x: idle, stake: dp.Stake, ping: pingCost, t0Ms: t0UnixMillis(reqT0)})
	}
	return predDecision{campaign: pc, k: kk, idleS: idle, active: pc.meta.Mode == campaignModeActive && !optedOut}, true
}

// livePrice is the price of a model for one live decision: ok is false with no price source, no model, no
// price, or a price with no rates. It answers from memory.
func (h *Handler) livePrice(model string) (modelinfo.Price, bool) {
	if h.opts.Prices == nil || model == "" {
		return modelinfo.Price{}, false
	}
	p, ok := h.opts.Prices.Price(context.Background(), model)
	return p, ok && !p.Zero()
}

// billedCostOf is the bill of one request, as the dashboard stores it (cost_usd) and as the model was
// trained on: the rates of the request's own prompt size, and the 1-hour part of the write at the
// 1-hour rate. The accountant prices it (accountant.RequestCost).
func billedCostOf(p modelinfo.Price, model string, at time.Time, u Usage) float64 {
	usd, _ := accountant.RequestCost(accountant.RequestCostInput{Model: model, At: at,
		Billed: accountant.Usage{Input: int(u.FreshInput), CacheRead: int(u.CacheRead), CacheWrite: int(u.CacheWrite), CacheWrite1h: int(u.CacheWrite1h)},
		Output: int(u.Output), PromptTokens: modelinfo.PromptTokens(u.FreshInput, u.CacheRead, u.CacheWrite)}, modelinfo.OnePrice{Model: model, Price: p})
	return usd
}

// campaignStrategyID tags the pings a campaign bought on their dash rows.
func campaignStrategyID(id string) string { return "campaign:" + id }

// apply writes an ACTIVE campaign's decision into the entry's policy. Account-level bounds (the per-ping dollar ceiling) are left alone.
func (d predDecision) apply(pol CachePolicy) CachePolicy {
	return campaign.Apply(pol, d.k, d.active)
}

// listCampaignIDs returns campaign ids on disk, newest first.
func listCampaignIDs(dir string) []string {
	ents, _ := os.ReadDir(dir)
	type idt struct {
		id string
		t  int64
	}
	var out []idt
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		if fi, err := e.Info(); err == nil {
			out = append(out, idt{e.Name(), fi.ModTime().UnixNano()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].t > out[j].t })
	ids := make([]string, len(out))
	for i, o := range out {
		ids[i] = o.id
	}
	return ids
}

// campaignDir is where built campaigns live: CG_CAMPAIGN_DIR, else a "campaigns" directory beside the dashboard database. "" when neither exists.
func (h *Handler) campaignDir() string {
	if d := os.Getenv("CG_CAMPAIGN_DIR"); d != "" {
		return d
	}
	if h.opts.Dashboard != nil && h.opts.Dashboard.DB() != nil && h.opts.Dashboard.DB().Path() != "" && h.opts.Dashboard.DB().Path() != ":memory:" {
		return filepath.Join(filepath.Dir(h.opts.Dashboard.DB().Path()), "campaigns")
	}
	return ""
}

// eraseTenant removes a tenant's campaigns from memory and disk. They are derived from the history a purge or a delete removes, and they hold a model
// fitted to it, so they go with it. Nil-safe.
func (rt *predRuntime) eraseTenant(tenantID string) {
	if rt == nil || rt.dir == "" {
		return
	}
	rt.mu.Lock()
	if pc := rt.byTenant[tenantID]; pc != nil {
		pc.close()
		delete(rt.byTenant, tenantID)
	}
	rt.mu.Unlock()
	for _, id := range listCampaignIDs(rt.dir) {
		var m campaignMeta
		if b, err := os.ReadFile(filepath.Join(rt.dir, id, "meta.json")); err == nil && json.Unmarshal(b, &m) == nil && m.Tenant == tenantID {
			_ = os.RemoveAll(filepath.Join(rt.dir, id))
		}
	}
}

// sessionEnded scores a campaign's open decisions of an ended session as never-returned with the pings after the end cancelled.
// This is what the client's SessionEnd (or SessionStart compact: the old prefix is dead) signal is worth to the policy; it is called by the signal handler.
// Only decisions whose request started before cutoff are resolved (a zero cutoff resolves them all): a late compact event must not score the
// post-compaction request's own decision as never-returned. A non-zero cutoff is the compact path, which (like retireSessionStartedBefore)
// covers the main thread only: a subagent's or teammate's open decision stays open. Nil-safe.
func (rt *predRuntime) sessionEnded(tenantID, session string, now, cutoff time.Time) {
	pc := rt.forTenant(tenantID)
	if pc == nil {
		return
	}
	pre := session + "\x00"
	pc.mu.Lock()
	defer pc.mu.Unlock()
	for key, ps := range pc.pending {
		if !strings.HasPrefix(key, pre) || (!cutoff.IsZero() && key != pre) {
			continue
		}
		keep := ps[:0]
		for _, p := range ps {
			if !cutoff.IsZero() && p.startMs >= cutoff.UnixMilli() {
				keep = append(keep, p)
				continue
			}
			pc.npend--
			pc.resolveStopLocked(p, 0, false, float64(now.UnixMilli()-p.endMs)/1000)
			pc.stashResolvedLocked(key, p, now.UnixMilli())
		}
		if len(keep) == 0 {
			delete(pc.pending, key)
		} else {
			pc.pending[key] = keep
		}
	}
}
