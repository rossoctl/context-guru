package keepalive

import (
	"sync"

	"github.com/rossoctl/context-guru/store"
)

// storeOf gives each test keeper its own store, as the proxy always has one for a request.
var testStores sync.Map // *Keeper -> store.Store

func storeOf(k *Keeper) store.Store {
	st, _ := testStores.LoadOrStore(k, store.NewMemory(store.Options{}))
	return st.(store.Store)
}
