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

// loadRouteProof gives the route a state. A route with a valid saved proof starts as proven. It runs before the
// first read of the route's state (a claim, a pricing question, a block test). It reads the store outside k.mu,
// and only once per route and process: a route with no proof gets an empty (unknown) state, which is what the
// first claim would make anyway.
func (k *Keeper) loadRouteProof(rk string) {
	rs := k.routeProofStore()
	if rs == nil {
		return
	}
	k.mu.Lock()
	_, have := k.oneHourRoutes[rk]
	k.mu.Unlock()
	if have {
		return
	}
	proven := k.readRouteProof(rs, rk)
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.oneHourRoutes[rk] != nil {
		return
	}
	if len(k.oneHourRoutes) >= oneHourRoutesMax {
		k.oneHourRoutes = map[string]*oneHourRouteState{}
	}
	k.oneHourRoutes[rk] = &oneHourRouteState{proven: proven}
	if proven {
		slog.Info("context-guru: 1-hour keep-alive grant loaded from a saved proof", "route", rk)
	}
}

// readRouteProof reports whether the store holds a proof of the route that is still valid.
func (k *Keeper) readRouteProof(rs store.Store, rk string) (valid bool) {
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("context-guru: reading a saved 1-hour proof failed; the route starts unknown", "route", rk, "panic", r)
			valid = false
		}
	}()
	// PeekValue: asking is not a touch. The caller refreshes the record by saving a new proof.
	b, ok := store.PeekValue(rs, store.RouteProofPrefix+rk)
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
