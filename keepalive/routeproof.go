package keepalive

import (
	"log/slog"
	"strconv"
	"time"

	"github.com/rossoctl/context-guru/store"
)

// oneHourProofLife is how long a saved 1-hour proof stays valid (#1514). A provider's grant changes over
// time: config/strategy.go records a model that one gateway refused on one date and granted on a later one.
// A proof the keeper never checks again must not stand for ever. Seven days is long enough that a restart
// does not send a busy route back to probing, and short enough that a changed grant shows within a week.
// After it the route is unknown again and the next long wait probes it.
const oneHourProofLife = 7 * 24 * time.Hour

// routeProofEnded is the value written over a proof that ended. The store has no delete, so a record that
// failed later is overwritten with it. It reads as "no proof".
const routeProofEnded = "0"

// The saved proof is a fact about the ROUTE, not about a tenant, so it lives in Options.RouteStore, one store
// for the host, and not in the per-thread store of a request. The key is store.RouteProofPrefix + the route
// key. The value is the proof time in milliseconds. It holds no request content (metadata only).
//
// Every function here fails open: a nil store, a store that keeps nothing, an error or a panic leaves the
// in-memory behaviour of the keeper unchanged.

// routeProofStore is the store of saved proofs, or nil when the host gave none.
func (k *Keeper) routeProofStore() store.Store {
	if k == nil || !store.Keeps(k.o.RouteStore) {
		return nil
	}
	return k.o.RouteStore
}

// routeLookedMax bounds the set of routes already looked up in the store. A reset of the set costs one more
// store read for each route, nothing else.
const routeLookedMax = 4096

// loadRouteProof loads the saved proof of a route, once per route and process. A route with a valid saved
// proof starts as proven. It runs before the first read of the route's state (a claim, a pricing question, a
// block test). It reads the store outside k.mu.
//
// It inserts a state ONLY for a valid proof. A route with no proof gets no entry in oneHourRoutes: that map is
// bounded, and a reset loses the off and costly states, so traffic that only asks about a route (ReadSetsTTL runs
// for every recorded request) must not fill it. The routes already looked up are kept apart, in routeLooked, with
// their own bound, so a route with no proof does not reach the store on every request.
func (k *Keeper) loadRouteProof(rk string) {
	rs := k.routeProofStore()
	if rs == nil {
		return
	}
	k.mu.Lock()
	_, have := k.oneHourRoutes[rk]
	_, looked := k.routeLooked[rk]
	if have || looked {
		k.mu.Unlock()
		return
	}
	if len(k.routeLooked) >= routeLookedMax {
		k.routeLooked = map[string]struct{}{}
	}
	k.routeLooked[rk] = struct{}{}
	k.mu.Unlock()
	if !k.readRouteProof(rs, rk) {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	// Two cases return here. Another goroutine made the state: nothing to add. Or the map is full: the valid
	// proof is NOT inserted, and the route stays in routeLooked, so it is not read again in this process. The
	// first claim then makes an unknown state, and the route probes once. This is fail-safe (an extra probe, never
	// a wrong proof) and bounded (a full map holds oneHourRoutesMax routes, and a reset clears routeLooked too).
	if k.oneHourRoutes[rk] != nil || len(k.oneHourRoutes) >= oneHourRoutesMax {
		return // another goroutine made the state, or the map is full: the first claim handles it
	}
	k.oneHourRoutes[rk] = &oneHourRouteState{proven: true}
	slog.Info("context-guru: 1-hour keep-alive grant loaded from a saved proof", "route", rk)
}

// readRouteProof reports whether the store holds a proof of the route that is still valid.
func (k *Keeper) readRouteProof(rs store.Store, rk string) (valid bool) {
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("context-guru: reading a saved 1-hour proof failed; the route starts unknown", "route", rk, "panic", r)
			valid = false
		}
	}()
	// Get, not PeekValue: only Get reads the disk copy of a global key after a restart. The slide of the
	// entry's lifetime does no harm: validity comes from the time in the value.
	b, ok := rs.Get(store.RouteProofPrefix + rk)
	if !ok {
		return false
	}
	ms, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil || ms <= 0 {
		return false // the ended marker, or a value that cannot be read
	}
	age := k.now().Sub(time.UnixMilli(ms))
	return age >= 0 && age < oneHourProofLife
}

// saveRouteProof saves the proof of the route, dated now.
func (k *Keeper) saveRouteProof(rk string) {
	k.writeRouteProof(rk, strconv.FormatInt(k.now().UnixMilli(), 10))
}

// endRouteProof ends the saved proof of the route. Every path that switches the route off calls it.
func (k *Keeper) endRouteProof(rk string) {
	k.writeRouteProof(rk, routeProofEnded)
}

func (k *Keeper) writeRouteProof(rk, val string) {
	rs := k.routeProofStore()
	if rs == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("context-guru: writing a saved 1-hour proof failed; the in-memory state stands", "route", rk, "panic", r)
		}
	}()
	rs.Put(store.RouteProofPrefix+rk, []byte(val))
}
