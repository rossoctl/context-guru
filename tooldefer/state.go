package tooldefer

import (
	"database/sql"
	"time"

	"github.com/rossoctl/context-guru/store"
)

// StateOptions are the stores a deferral State is built from. A host resolves each from its own
// wiring (a dashboard database, this package's own File, or nothing) and calls NewState. Which
// database holds what, and when a file is opened, is the host's business; the build itself is not.
type StateOptions struct {
	// HistDB holds the tool history and the probe verdicts. nil keeps them in memory only.
	HistDB *sql.DB
	// SeedDB is the dashboard database a tenant's history is seeded from (Mem.SeedTenant). nil: no seed.
	SeedDB *sql.DB
	// Retention bounds a history row's age: the flush deletes sessions idle longer. <= 0 uses
	// store.DefaultDiskRetention.
	Retention time.Duration
}

// State is a built deferral state: the loaded history, the prober wired to persist its verdicts
// through that history, and the stop function that ends the history's background flush. Once built
// it never changes; every field is safe for concurrent use. The caller calls Stop at close.
type State struct {
	Hist   *Mem
	Prober *Prober
	Stop   func()
}

// NewState builds the deferral state from its stores: a Mem over opts.HistDB seeded from
// opts.SeedDB, a Prober whose verdicts persist through the history (so a thread decided before a
// restart keeps its set), and the started background flush. This is the generic
// construct-state-from-a-store sequence; the host keeps the wiring that decides which stores to
// pass (see the proxy's Handler.toolDeferLocked and the Cortex plugin).
func NewState(opts StateOptions) *State {
	hist := NewMem(opts.HistDB)
	hist.SeedDB = opts.SeedDB
	hist.Retention = opts.Retention
	if hist.Retention <= 0 {
		hist.Retention = store.DefaultDiskRetention
	}
	prober := NewProber()
	prober.Persist = hist.SaveVerdict
	return &State{Hist: hist, Prober: prober, Stop: hist.Open(0, prober)}
}
