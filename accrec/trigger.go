package accrec

import (
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/eventfacts"
	"github.com/rossoctl/context-guru/waitcause"
)

// TriggerState/TriggerInput/NewTriggerState/BuildTriggerInput are eventfacts.BuildTriggerInput and
// its own types (accountant#85/#150's shared-implementation move, github.com/rossoctl/
// context-guru/eventfacts/trigger.go), moved out of this package for the same reason
// BuildMessageShape was before them (eventshape.go): so Cortex can call the same, real
// implementation this host's own proxy uses for §6.5.1 Trigger, instead of a second,
// independently maintained copy -- or, before this move, no copy at all (context-guru#1833).
//
// ThreadTriggerKey stays here, not in eventfacts: it is exactly waitcause.Key's own
// tenant+session+thread triple, and this package is already engine-coupled (it wraps the
// Recorder), so importing waitcause here costs nothing eventfacts' own dependency-light boundary
// test would catch. A caller with no reason to match waitcause's own key format, such as Cortex,
// does not need this helper at all -- any per-thread key that stays the same across a thread's
// requests works with TriggerState.Classify.
type (
	TriggerState = eventfacts.TriggerState
	TriggerInput = eventfacts.TriggerInput
)

// NewTriggerState returns a usable, empty TriggerState. See eventfacts.NewTriggerState.
func NewTriggerState() *TriggerState { return eventfacts.NewTriggerState() }

// BuildTriggerInput derives everything TriggerState.Classify needs from one request. See
// eventfacts.BuildTriggerInput.
func BuildTriggerInput(wire string, raw []byte, hasParent, compaction bool, retryCount int, bodyHash uint64, hasBodyHash bool, cl agent.Client) TriggerInput {
	return eventfacts.BuildTriggerInput(wire, raw, hasParent, compaction, retryCount, bodyHash, hasBodyHash, cl)
}

// ThreadTriggerKey is the thread key TriggerState keys its state by. It is exactly
// waitcause.Key's own tenant+session+thread triple -- the two packages' per-thread state are
// unrelated to each other, but there is no reason for this one to format a key differently.
func ThreadTriggerKey(tenant, session, threadID string) string {
	return waitcause.Key(tenant, session, threadID)
}
