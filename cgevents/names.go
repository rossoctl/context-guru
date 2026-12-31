package cgevents

import (
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/cachecause"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/config"
)

// CallReasonValues is Names.Enums["call.reason"] (accountant/events §6.15): every components.Reason* value a
// model call of this engine can carry (components.ModelCall.Reason). The module adds the built-in "keepalive"
// itself (events.ReasonKeepAlive), so it is not listed here. A host that builds its own Names (Cortex's
// ContextGuruEventNames) uses this variable.
var CallReasonValues = []string{
	components.ReasonInline, components.ReasonDeferred, components.ReasonRetryAfterError, components.ReasonSubstitute,
}

// HostMissReasonValues is Names.Enums["cache.host_miss_reason"] (accountant/events §6.8): the
// dashboard-only miss labels the proxy may send on a cache miss (issue #1912). cachecause.Attribute
// can also return CacheHit ("hit"), but a hit is not a miss, so it is never sent and never listed
// here -- the caller (proxy/dashcapture.go) sends no attribute at all on a hit. The finer
// cachecause.MissCause set (model_changed, bypass_flip, concurrent, unexplained, ...) is a
// different, not-yet-wired enum; it is out of scope for this issue.
var HostMissReasonValues = []string{
	cachecause.CacheColdStart, cachecause.CacheTTLExpiry, cachecause.CachePrefixChange, cachecause.CacheUnknown,
}

// Names is the context-guru-sourced part of accountant/events.Names (accountant#150,
// docs/events/events.md §8): the component registry, the preset registry, and every operator this
// engine books, each with its host prefix (accwire.Operator) -- the same prefix a real
// acct.ops[].operator carries on the wire, so Names.Operators must hold the PREFIXED form, unlike
// Components, whose matching strips it.
//
// Unlike Cortex's own ContextGuruEventNames (core/plugins/all/eventnames_contextguru.go), which
// lives behind a build tag because core/accounting/eventsexport must not pull in context-guru's
// transitive dependencies on a binary that does not embed the engine at all, this proxy's own
// proxyapp/eventsexport package already depends on this engine directly (it IS the engine's own
// host), so there is no tag to gate this function behind: the caller (proxyapp/eventsexport.Start)
// may call it unconditionally.
func Names() events.Names {
	componentNames := components.Names()
	outside := accwire.OperatorsOutsideRegistry()
	operators := make([]string, 0, len(componentNames)+len(outside))
	for _, name := range componentNames {
		operators = append(operators, accwire.Operator(name))
	}
	for _, name := range outside {
		if name == accwire.OpKeeper {
			// Bare "keeper" (accountant.PingOperator): PingOps books it with NO host prefix
			// (accwire.OpKeeper is accountant.PingOperator itself, not one of this host's own
			// OperatorPrefix names), so it is listed as-is. Unlike Cortex's own
			// ContextGuruEventNames, which skips it here because Cortex's OWN core/accounting
			// already names it once for Cortex's own keep-alive spend, this proxy has no second
			// place that adds it: skipping it here would leave it off Names.Operators entirely.
			operators = append(operators, name)
			continue
		}
		operators = append(operators, accwire.Operator(name))
	}
	return events.Names{
		Operators:  operators,
		Components: componentNames,
		Presets:    config.PresetNames(),
		// The 5 cg.sweep.*/cg.defer.*/cg.ka.* enums (accountant/events §6.9.1, §6.9.3): each value
		// list is built in this package's own cgevents.go/keeper.go, right beside the code that
		// actually produces the runtime value, so the two can never drift apart.
		Enums: map[string][]string{
			"cg.sweep.warm_gate":              SweepWarmGateValues,
			"cg.defer.client_search_disabled": DeferClientSearchDisabledValues,
			"cg.defer.probe":                  DeferProbeValues,
			"cg.ka.strategy":                  KAStrategyValues,
			"cg.ka.skip_reason":               KASkipReasonValues,
			// call.reason (accountant/events §6.15): also the list of acct.ops[].call.reason.
			"call.reason": CallReasonValues,
			// cache.host_miss_reason (accountant/events §6.8, issue #1912): sent only when the
			// dashboard is on, see proxy/dashcapture.go.
			"cache.host_miss_reason": HostMissReasonValues,
		},
	}
}
