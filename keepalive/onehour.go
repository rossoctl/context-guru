package keepalive

import (
	"log/slog"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/store"
)

// 1-HOUR-ON-WAIT IS FALLBACK D (decided 2026-11-30; #1243).
//
// It used to ping a prompt cached at 5 minutes with a 1-hour request, to move the entry to 1 hour for the
// price of one read, and to run a probe that tested if the switch kept the entry. That switch depends on
// the MODEL. Direct to the gateway on 2026-11-30, with no Cortex or context-guru in the path: a 5-minute to
// 1-hour READ kept the entry on Haiku 5.5 (7 of 7 runs) and did NOT keep it on Opus 5.5 (cold, 13 of 13). The
// main agent is Opus. A 1-hour WRITE works on Opus (7 of 7, to 15 minutes), also when a later return carries
// 5-minute markers. So the keeper has no probe and no 1-hour read ping any more.
//
// 1-hour-on-wait now means fallback D (below), on every route and model: a main thread runs as auto (5-minute
// cache, with pings) until its first cold rebuild of a big prefix. That rebuild is written at 1 hour, and
// from then on the thread writes at 1 hour and gets no pings.

// oneHourRoute names the route and model a 1-hour write goes to.
func oneHourRoute(provider bschemas.ModelProvider, endpoint, route, model string) string {
	return string(provider) + "|" + endpoint + "|" + route + "|" + model
}

// oneHourRoutesMax bounds the route map. Routes are few; past it the map starts over.
const oneHourRoutesMax = 256

// oneHourRouteState is the run-time state of the 1-hour WRITE per provider, endpoint, route and model.
type oneHourRouteState struct {
	// off: a request with 1-hour markers wrote tokens and was billed at 5 minutes (a silent downgrade, see
	// checkOneHourFirstDowngrade). The 1-hour write mode is over for the route and model, for the life of the
	// process.
	off bool
}

// ReadSetsTTL always returns false.
//
// Deprecated: since v0.7.12 nothing proves that a read sets the entry's TTL: the 5-minute to 1-hour read
// switch is a read on Haiku 5.5 and a cold rebuild on Opus 5.5. The proxy no longer sets
// Provider.ReadSetsTTL. The method stays so that a host (Cortex) that calls it still builds. It is removed in
// the release after v0.7.12 (N+1). Nil-safe.
func (k *Keeper) ReadSetsTTL(provider bschemas.ModelProvider, endpoint, route, model string, pinged bool) bool {
	return false
}

// oneHourSwitchOff turns the route off for the life of the process, with one WARN.
func (k *Keeper) oneHourSwitchOff(rk string, provider bschemas.ModelProvider, route, endpoint, model, why string, kv ...any) {
	k.mu.Lock()
	st := k.oneHourRoutes[rk]
	if st == nil {
		if len(k.oneHourRoutes) >= oneHourRoutesMax {
			k.oneHourRoutes = map[string]*oneHourRouteState{}
		}
		st = &oneHourRouteState{}
		k.oneHourRoutes[rk] = st
	}
	first := !st.off
	st.off = true
	// The pings this route gave no longer count. The one record is the store's, so ending it there ends it for
	// the cold check, the dashboard and the manual ping at once.
	var ended []oneHourThread
	for _, t := range k.oneHourThreads {
		if t.route == rk {
			ended = append(ended, t)
		}
	}
	k.mu.Unlock()
	for _, t := range ended {
		apply.EndTouchTier(t.st, t.alias, apply.RouteTag(t.route))
	}
	if first {
		slog.Warn("context-guru: no more 1-hour writes on this route; the threads fall back to the plain schedule: "+why,
			append([]any{"provider", string(provider), "route", route, "endpoint", endpoint, "model", model}, kv...)...)
	}
}

// oneHourThread is the index entry of a thread whose ping was a free 1-hour ping: WHERE the one record of the fact
// lives (the store and the alias) and which route made the ping. It holds no tier and no time, so it cannot
// disagree with the store: a reader asks the store (apply.LiveOneHourPing) and uses the entry only to find it.
// Metadata only.
type oneHourThread struct {
	key   Key
	route string
	// provider and model give the lifetime (apply.EntryLifetime), so no duration is stored.
	provider bschemas.ModelProvider
	model    string
	// st and alias are the record: cg:seen:<alias>, "<ms>:1h" or "<ms>^<pingMs>".
	st    store.Store
	alias string
	// storeOffAt is the time of the ping, in milliseconds, ONLY when the store keeps nothing (store.Keeps is
	// false: storage switched off, or a host with no store). Then there is no stored record to read, and the keeper
	// answers as it did before the store was the one record: from this. With a real store it is always 0, and the
	// store alone says the tier and the time (a test pins it). It is a fallback for a store that holds nothing,
	// never a second opinion next to a store that does.
	storeOffAt int64
}

// standing is the time of the live free 1-hour ping the store holds for this thread, asked of the one function.
func (t oneHourThread) standing(now time.Time) (atMs int64, live bool) {
	if !store.Keeps(t.st) {
		// Storage is off: nothing was stored, so nothing can be read. The ping time kept at the ping stands for
		// the hour, as before. The same lifetime function decides when it ends.
		if t.storeOffAt <= 0 || now.UnixMilli() >= t.storeOffAt+apply.EntryLifetime(apply.CacheFacts{Provider: t.provider, Model: t.model, LastOneHour: true}).Milliseconds() {
			return 0, false
		}
		return t.storeOffAt, true
	}
	return apply.LiveOneHourPing(t.st, t.alias, t.provider, t.model, now.UnixMilli())
}

// touchAliasOf is the cold clock's key for a job: the one the host handed in, else the one its body derives.
func touchAliasOf(j pingJob) string {
	if j.touchAlias != "" {
		return j.touchAlias
	}
	return apply.TouchAliasFor(j.tenant, j.raw, j.provider)
}

// The keeper reads the store while it holds k.mu (here, in OneHourTouches). That
// costs one map lookup on store.Memory. A slow store would hold the lock for each read, one per thread of the
// asked session: such a host must give the keeper a store with a fast PeekValue.
//
// oneHourTouchLiveLocked reports whether the thread's last touch was a free 1-hour ping that still counts: the store
// says a ping stands and is under an hour old (apply.LiveOneHourPing), on a route not switched off. The same test
// as OneHourTouches. The caller holds k.mu.
func (k *Keeper) oneHourTouchLiveLocked(id string, now time.Time) bool {
	t, ok := k.oneHourThreads[id]
	if !ok {
		return false
	}
	if _, live := t.standing(now); !live {
		return false
	}
	st := k.oneHourRoutes[t.route]
	return st == nil || !st.off
}

// OneHourTouchLive reports whether key's thread is at 1 hour from a live free 1-hour ping. A host reads it to give
// a refused press the right reason before its own gates. Nil-safe.
//
// Deprecated: since v0.7.12 the keeper sends no free 1-hour ping, so it always returns false. Removed in the
// release after v0.7.12 (N+1).
func (k *Keeper) OneHourTouchLive(key Key) bool {
	if k == nil || key.Session == "" {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.oneHourTouchLiveLocked(key.id(), k.now())
}

// StoreOffPing is the keeper's record of the free 1-hour ping that was the last touch of a conversation, for a store
// that keeps nothing (storeOffAt), found by the cold clock's alias. It is what the cold check reads then, so a
// cold-only cut cannot fire inside the ping's hour at any storage level (#1350). It answers only for that case: with
// a real store the stored clock is the one record and this says no. A route that is switched off gave no tier, so it
// says no too. It is the latest time a ping started:
// the caller decides how long it counts (EntryLifetime). Nil-safe.
//
// Deprecated: since v0.7.12 the keeper sends no free 1-hour ping, so nothing fills the index and it always
// says no. Removed in the release after v0.7.12 (N+1).
//
// By alias, not by session id and thread: the stored clock is keyed by the alias, and one conversation may arrive
// under two session ids (with and without the client's session header). It scans the index, which holds at most
// MaxTurnKeys entries, and only a request with no store asks.
func (k *Keeper) StoreOffPing(alias string) (atMs int64, ok bool) {
	if k == nil || alias == "" {
		return 0, false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, t := range k.oneHourThreads {
		if t.alias != alias || store.Keeps(t.st) || t.storeOffAt <= 0 || t.storeOffAt <= atMs {
			continue
		}
		if st := k.oneHourRoutes[t.route]; st != nil && st.off {
			continue
		}
		atMs, ok = t.storeOffAt, true
	}
	return atMs, ok
}

// endStoreOffPings ends the free 1-hour pings whose record is the keeper's own (store.Keeps is false) for this alias:
// the end of storeOffAt, as apply.ConfirmRealTouch is for the stored clock. It ends only a ping that started BEFORE
// the request's clock step (atMs). A ping that started after it (the inflight guard is per thread key, so another
// thread of the same conversation can ping while the request runs) is newer than the request's touch and stands.
// A ping at the same millisecond stands too: that errs warm. A thread with a real store is left alone.
func (k *Keeper) endStoreOffPings(alias string, atMs int64) {
	if k == nil || alias == "" || atMs <= 0 {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for id, t := range k.oneHourThreads {
		if t.alias == alias && !store.Keeps(t.st) && t.storeOffAt > 0 && t.storeOffAt < atMs {
			delete(k.oneHourThreads, id)
		}
	}
}

// OneHourTouch is what the dashboard needs of it.
//
// Deprecated: since v0.7.12 no free 1-hour ping is sent, so OneHourTouches is always empty. Removed in the
// release after v0.7.12 (N+1).
type OneHourTouch struct {
	At time.Time
	// Proven is always false since v0.7.12.
	Proven bool
}

// OneHourTouches lists, by thread id, the threads of one session whose last touch was a free 1-hour ping
// that is under an hour old. A thread drops out at its next real request (Record), at the ping plus an
// hour, or when its route is switched off: a route that does not grant never shows an hour. Nil-safe.
//
// Deprecated: since v0.7.12 the keeper sends no free 1-hour ping, so nothing fills the index and the result is
// always empty. Removed in the release after v0.7.12 (N+1).
func (k *Keeper) OneHourTouches(tenant string, all bool, session string) map[string]OneHourTouch {
	if k == nil || session == "" {
		return nil
	}
	now := k.now()
	k.mu.Lock()
	defer k.mu.Unlock()
	out := map[string]OneHourTouch{}
	for _, t := range k.oneHourThreads {
		if t.key.Session != session || (!all && t.key.Tenant != tenant) {
			continue
		}
		at, live := t.standing(now)
		if !live {
			continue
		}
		st := k.oneHourRoutes[t.route]
		if st != nil && st.off {
			continue
		}
		out[t.key.Thread] = OneHourTouch{At: time.UnixMilli(at)}
	}
	return out
}

// WRITING AT 1 HOUR ON THE MAIN THREAD: D AND C (#1261).
//
// Two ways put a main thread on the 1-hour tier. Both relabel every existing marker of every real request to
// 1 hour (apply.RelabelAllTTL1h; no marker is added):
//
//   - D, 1-hour-on-wait. A main thread runs as auto until its first COLD REBUILD of a prefix of at least
//     OneHourRebuildTokens (150,000). That rebuild is sent with 1-hour markers, so it is written at 1 hour,
//     and from then on the thread writes at 1 hour with no pings. It holds on every route and model: it
//     does not depend on a probe. The rebuild is decided BEFORE the request is sent, from what the keeper
//     knows: the thread's last touch (its last response, or a successful ping) is older than the entry's
//     lifetime (5 minutes, or 1 hour if that request carried 1-hour markers), and the prefix of that last
//     request (cache read plus write) was at least the threshold. The rebuild is sized by the previous
//     prefix: after a compaction it can be smaller. Simulated (150,000): hosted -12% against auto, owner's
//     laptop -25%.
//   - C, the explicit opt-in (OneHourAlways, strategy 1-hour-always): every new main thread writes at 1 hour
//     from its first request, on any route. ON MOST USERS IT DOES NOT PAY OFF: it pays the 0.75x premium on
//     every write, and most sessions have few long waits. Simulated on Bedrock-shaped data, main threads only:
//     hosted, 97 main sessions, +22% cost against auto, 77 worse, the premium 39% of the cost; the owner's
//     laptop -25% (33 sessions). So it is never a default and never turns on by itself.
//
// Rules both share:
//
//   - the main thread is the primary thread that declares tools (a title or quota request declares none);
//     a subagent is never relabelled;
//   - a thread in the mode gets NO ping on any wait cause, and no 59-minute ping;
//   - a request with 1-hour markers that WROTE tokens but was billed at 5 minutes means the gateway
//     downgraded the tier: the mode stops for that route and model (checkOneHourFirstDowngrade). A request
//     that wrote nothing proves nothing.
//
// C and D together: C wins on a main thread (its 1-hour markers leave nothing to ping).

// OneHourMode is what the host passes with each question: the account's resolved choices. The host asks only
// when 1-hour-on-wait or 1-hour-always is on: a mode with Always false is D.
type OneHourMode struct {
	// Always is the C opt-in.
	Always bool
	// RebuildTokens is D's threshold. 0 = 150,000. NEGATIVE turns D off: the thread stays plain auto.
	RebuildTokens int64
}

// DefaultOneHourRebuildTokens is D's default threshold.
const DefaultOneHourRebuildTokens = 150000

// touchRec is what the keeper remembers of a thread's last touch, to see before sending that its entry is
// gone (D). Metadata only.
type touchRec struct {
	at     time.Time     // the end of the last response, or of a successful ping
	ttl    time.Duration // the entry's lifetime then: 5 minutes, or 1 hour when its markers were all 1 hour
	prefix int64         // billed prefix tokens of the last real request: cache read plus write
	// persist is true when a real request of this thread ran with 1-hour-on-wait or 1-hour-always on: only then
	// does the keeper write the thread's record to the store. A ping or a substitute keeps it.
	persist bool
}

// noteTouch remembers a thread's last touch. A request sets the prefix; a ping keeps it. Bounded.
//
// It returns the write for the thread's stored copy (onehourstate.go). The caller runs it after it releases the lock.
func (k *Keeper) noteTouchLocked(st store.Store, tk Key, at time.Time, ttl time.Duration, prefix int64, modeOn bool) touchWrite {
	key := tk.id()
	if len(k.lastTouch) >= MaxTurnKeys {
		k.lastTouch = map[string]touchRec{}
	}
	if prefix <= 0 {
		prefix = k.lastTouch[key].prefix
	}
	persist := modeOn || k.lastTouch[key].persist || k.oneHourFirst[key]
	k.lastTouch[key] = touchRec{at: at, ttl: ttl, prefix: prefix, persist: persist}
	if !persist {
		return touchWrite{} // no 1-hour mode is on for this thread: nothing reads a record
	}
	return touchWrite{st: st, key: tk, rec: k.lastTouch[key], inMode: k.oneHourFirst[key]}
}

// OneHourFirst reports whether this request must carry 1-hour markers on every breakpoint. The host asks at
// the end of apply, once the thread is known. Nil-safe.
func (k *Keeper) OneHourFirst(tenant, session, threadID string, provider bschemas.ModelProvider, endpoint, route, model string, toolsDeclared bool, mode OneHourMode) bool {
	return k.OneHourFirstStore(nil, tenant, session, threadID, provider, endpoint, route, model, toolsDeclared, mode)
}

// OneHourFirstStore is OneHourFirst with the tenant's store. After a restart the keeper reads the thread's
// 1-hour state back from it (onehourstate.go): a thread that was in the mode stays in it, and a known last touch
// feeds the entry rule. st nil, or a store that keeps nothing: the state is in memory only.
func (k *Keeper) OneHourFirstStore(st store.Store, tenant, session, threadID string, provider bschemas.ModelProvider, endpoint, route, model string, toolsDeclared bool, mode OneHourMode) bool {
	if k == nil || session == "" || threadID != "" || IsSubagentThread(threadID) || !toolsDeclared {
		return false
	}
	key := Key{Tenant: tenant, Session: session, Thread: threadID}.id()
	rk := oneHourRoute(provider, endpoint, route, model)
	// A thread this keeper has not seen since it started: read its stored state, outside the lock.
	k.mu.Lock()
	_, known := k.lastTouch[key]
	known = known || k.oneHourFirst[key]
	k.mu.Unlock()
	var saved storedThread
	haveSaved := false
	if !known {
		saved, haveSaved = loadThreadState(st, session, k.now())
	}
	var persist *touchWrite
	defer func() { // registered before the unlock below, so it runs after it
		if persist != nil {
			persist.put()
		}
	}()
	k.mu.Lock()
	defer k.mu.Unlock()
	if haveSaved {
		// Memory wins: a thread that came in while the store was read is newer than the stored copy.
		if _, ok := k.lastTouch[key]; !ok && len(k.lastTouch) < MaxTurnKeys {
			saved.rec.persist = true
			k.lastTouch[key] = saved.rec
		}
		if saved.inMode && !k.oneHourFirst[key] && len(k.oneHourFirst) < MaxTurnKeys {
			k.oneHourFirst[key] = true
		}
	}
	rs := k.oneHourRoutes[rk]
	if rs != nil && rs.off {
		return false // the gateway downgraded 1-hour markers here: the mode is over for the route and model
	}
	if k.oneHourFirst[key] {
		return true // decided: the thread stays in the mode
	}
	enter := false
	switch {
	case mode.Always:
		enter = true // C: every new main thread, from its first request
	default:
		// D: the first cold rebuild of a big prefix, on every route and model.
		need := mode.RebuildTokens
		if need == 0 {
			need = DefaultOneHourRebuildTokens
		}
		lt, seen := k.lastTouch[key]
		enter = need > 0 && seen && k.now().Sub(lt.at) > lt.ttl && lt.prefix >= need
	}
	if !enter {
		return false
	}
	if len(k.oneHourFirst) >= MaxTurnKeys {
		k.oneHourFirst = map[string]bool{}
	}
	k.oneHourFirst[key] = true
	if rec, ok := k.lastTouch[key]; ok {
		rec.persist = true
		k.lastTouch[key] = rec
		persist = &touchWrite{st: st, key: Key{Tenant: tenant, Session: session, Thread: threadID}, rec: rec, inMode: true}
	}
	return true
}

// oneHourFirstThread reports whether the thread is in the mode on a route that is not off.
func (k *Keeper) oneHourFirstThread(key string, provider bschemas.ModelProvider, endpoint, route, model string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	st := k.oneHourRoutes[oneHourRoute(provider, endpoint, route, model)]
	return k.oneHourFirst[key] && (st == nil || !st.off)
}

// checkOneHourFirstDowngrade runs on every real request. A thread in the mode that sent 1-hour markers and
// WROTE tokens, and was billed at 5 minutes, was downgraded by the gateway: the mode stops for the route and
// model, and the threads go back to auto, with one WARN. A request that wrote nothing proves nothing.
func (k *Keeper) checkOneHourFirstDowngrade(key string, provider bschemas.ModelProvider, endpoint, route, model string, body []byte, u Usage, usageOK bool) {
	if !usageOK || u.CacheWrite <= 0 || !k.oneHourFirstThread(key, provider, endpoint, route, model) ||
		!apply.AllBreakpointsAskExtendedTTL(body) || BilledOneHour(u.CacheWrite, u.CacheWrite1h, true) {
		return
	}
	k.oneHourSwitchOff(oneHourRoute(provider, endpoint, route, model), provider, route, endpoint, model,
		"a request with 1-hour markers wrote tokens and was billed at 5 minutes (a silent downgrade)",
		"cache_write", u.CacheWrite, "cache_write_1h", u.CacheWrite1h)
}

// OneHourFirstFor is the apply hook of the 1-hour modes D and C (#1261), with the policy decision in
// the library. resolve returns the policy in force for the request: the account's with its stored
// strategy, so a manager's strategy that switches 1-hour-on-wait on counts, like for the pings. It
// is called only for a main-thread request that declares tools, so a host skips the policy chain for
// the rest. model is the model of the FINAL body apply hands over, the one Record keys the route
// state by too.
func (k *Keeper) OneHourFirstFor(resolve func() Policy, tenant, session, threadID string,
	provider bschemas.ModelProvider, endpoint, route, model string, toolsDeclared bool) bool {
	return k.OneHourFirstForStore(nil, resolve, tenant, session, threadID, provider, endpoint, route, model, toolsDeclared)
}

// OneHourFirstForStore is OneHourFirstFor with the tenant's store, for the state that survives a restart.
func (k *Keeper) OneHourFirstForStore(st store.Store, resolve func() Policy, tenant, session, threadID string,
	provider bschemas.ModelProvider, endpoint, route, model string, toolsDeclared bool) bool {
	if threadID != "" || !toolsDeclared || session == "" {
		return false // only the main thread is ever relabelled
	}
	pol := resolve()
	if !pol.OneHourOnWait && !pol.OneHourAlways {
		return false
	}
	return k.OneHourFirstStore(st, tenant, session, threadID, provider, endpoint, route, model, toolsDeclared,
		OneHourMode{Always: pol.OneHourAlways, RebuildTokens: int64(pol.OneHourRebuildTokens)})
}
