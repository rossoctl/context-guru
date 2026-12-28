package acadapter

import (
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/wire"

	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/adjudicate"
	"github.com/rossoctl/context-guru/expand"
)

// OperatorPrefix is the host prefix context-guru books on every operator ("context-guru."). The
// generic library may not name a host, so EnvelopeOps takes it as an argument. It is accwire's own
// constant, so the adapter and the current proxy name one prefix.
const OperatorPrefix = accwire.OperatorPrefix

// ChangeNamespace is context-guru's ChangeID namespace for the envelope operations ("cg:"). It is
// the prefix accwire.envelopeOp already uses ("cg:" + component + ":" + key). The one-hour relabel
// keeps its bare "headttl:" ChangeID whatever the namespace is, because the engine keys the 1h
// premium on that prefix (design §4.4); host/wire.EnvelopeOps handles that itself.
const ChangeNamespace = "cg:"

// Owner is the host/wire.Owner callback for context-guru: it names the operator component of a tool
// declaration one of context-guru's own injectors added. expand and adjudicate inject a declaration
// under a name only they use; the callback maps that name to the injector's component. It returns
// ok=false for every other name, so host/wire gives the default attribution (toolschema for a
// rewrite, toolfilter for a removal), exactly as accwire.envelopeOwner does today.
//
// This is the one piece of accwire's envelope logic that cannot move into the generic host package:
// it is the only place that imports context-guru's injector packages (expand, adjudicate), which a
// generic library must not name.
func Owner() wire.Owner {
	return func(name string) (string, bool) {
		switch name {
		case expand.ToolName:
			return accwire.OpExpand, true
		case adjudicate.ToolName:
			return accwire.OpAdjudicate, true
		}
		return "", false
	}
}

// EnvelopeOps lists the operations that explain the difference between the client body and the
// forwarded body in the tools array, the system section and the top-level cache_control TTL, with
// context-guru's prefix, namespace and injector Owner already applied. It is the host/wire
// replacement for accwire's own envelopeOps.
//
// A host does not call this function. It calls accrec.EnvelopeOpsFor, which calls this one, applies
// CG_FINGERPRINTS and the tool deferral attribution (#1865). host/wire has no fingerprint switch.
//
// Note: this is the pipeline-independent envelope diff only. context-guru's accwire also builds the
// tool-deferral message operations (accwire.messageOps) from the billed body; those stay host-side
// (they depend on the deferral's own names and the billed-body rule) and are not part of this
// function. A future wiring step appends them after EnvelopeOps, as accrec.Record does today.
func EnvelopeOps(client, forwarded []byte) []accountant.Operation {
	return wire.EnvelopeOps(client, forwarded, OperatorPrefix, ChangeNamespace, Owner())
}
