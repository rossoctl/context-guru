package cgevents

import (
	"time"

	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/waitcause"
)

// KAInput is the response-time facts FillKeeperFacts needs to decide cg.ka.* for one request's
// wait. Its fields are the same ones keepalive.Record carries for the same request (Key, Identity,
// ToolUseNames, ToolUseIncomplete, Usage.StopReason, UsageOK, OpenTasks) plus Subagent
// (keepalive.IsSubagentThread(threadID) in this proxy; pctx.Extensions.Inference.AgentRole in
// Cortex's pipeline) -- passed as its own struct, not a *keepalive.Record, because the host that
// calls FillKeeperFacts may not have built one yet at the point it already has every other value
// in scope (see FillKeeperFacts's own doc comment on the ordering this requires).
type KAInput struct {
	Key               keepalive.Key
	Identity          agent.Client
	ToolUseNames      []string
	ToolUseIncomplete bool
	StopReason        string
	UsageOK           bool
	OpenTasks         *keepalive.TaskCounts
	Subagent          bool
	// StartedAt is this request's own start time (the same instant keepalive.Record.StartedAt
	// carries), the t0 that cg.ka.wake_due_ms is measured from.
	StartedAt time.Time
	// Strategy is the host's own engine config strategy name in force for this request
	// (config.Cache.Strategy), exactly as the document wrote it -- an alias or the canonical
	// name, or "" when the document sets none. FillKeeperFacts canonicalizes it
	// (config.CanonicalStrategy) and reformats it to the enum-value shape (kaStrategyEnumValue),
	// so a host never has to do either. It fills cg.ka.strategy only when held and only when the
	// keeper itself names no manager/campaign tag (context-guru#1909): a tag still wins, because
	// it is the strategy the keeper ACTUALLY resolved and acted on, where the config name is
	// only what the account document asks for in general.
	Strategy string
}

// FillKeeperFacts sets cg.ka.* on cg (normally the same *events.CGEngineFacts BuildEngineFacts
// already returned for this request), reading keeper's view of the wait that starts now.
//
// It MUST be called strictly after keeper.Record has run for this request (the call that decides
// whether the keeper holds the thread's credential for the gap starting now): in.Key's hold/
// skip-reason state is undefined before that. Cortex needed a cross-plugin fix for this
// (rossoctl/cortex#2549 round 2): inferenceparser's own OnFinish used to build and emit the whole
// accountant.request record SYNCHRONOUSLY on the response pass, before context-guru's own OnFinish
// (and so keepalive.Keeper.Record) had run at all, so cg.ka.* was always absent on the wire; the
// fix deferred the emit to run after context-guru's OnFinish, relying on pipeline.RunFinish's LIFO
// dispatch order.
//
// THIS proxy's own lifecycle has no equivalent bug to fix: lifecycle.Finish (lifecycle/finish.go)
// runs its Touch step -- the host's own closure that calls keepalive.Keeper.Record via
// recordTouch -- FIRST, synchronously, in the SAME terminal defer that goes on to call
// capture.finish (which emits the accountant.request record, on the same goroutine when the
// dashboard is on, or on a NEW goroutine spawned only after Touch has already returned when it is
// off). So the call site that invokes FillKeeperFacts (proxy/proxy.go's Touch closure, right after
// h.keeper.recordTouch returns) is already correctly ordered by construction; this doc comment
// records that this was verified, not assumed, for this engine's own host.
func FillKeeperFacts(cg *events.CGEngineFacts, keeper *keepalive.Keeper, in KAInput) {
	if cg == nil || keeper == nil {
		return
	}
	ka := &events.KeeperFacts{}
	entry, held := keeper.Entry(in.Key)
	// waitCause MUST agree with the cause the keeper itself recorded this wait on, when there is
	// one to agree with. keeper.WaitingFor(in.OpenTasks) alone is only an APPROXIMATION of that:
	// Record resolves its own open-task counts through keepalive.ResolveWithWindows first (the
	// per-wait plan's windows reading against the wide one, proxy/keepalive.go's recordTouch),
	// and ResolveWithWindows can widen, narrow, or nil out the counts it hands to Record relative
	// to in.OpenTasks -- the raw counts this host read straight off the turn's body. On a
	// WaitPlan-strategy tenant whose two window readings differ, recomputing from in.OpenTasks
	// here can name a cause (and so a PlannedPings/CfgMinPrefixTokens) the keeper did not actually
	// use. entry.Wait (keepalive.EntryView.Wait, kaEntry.wait) is the keeper's own answer, read
	// off the SAME held entry Record just built, so it is used whenever there is one. A held
	// entry with no classified wait (entry.Wait == "", e.g. a manual-only hold) and a thread that
	// is not held at all (held == false, so there was no Record decision to agree with) both fall
	// back to the approximation, which is the best either case has.
	waitCause := entry.Wait
	if waitCause == "" {
		waitCause = keeper.WaitingFor(in.Key, in.Identity, in.ToolUseNames, in.ToolUseIncomplete,
			in.StopReason, in.UsageOK, in.OpenTasks)
	}
	switch waitCause {
	case waitcause.WaitingOwnTool, waitcause.WaitingHuman, waitcause.WaitingBackground,
		waitcause.WaitingTeammate, waitcause.WaitingDone:
		ka.WaitCause = waitCause
		// waitcause.WaitingRetry and WaitingUnknown have no match in the schema's own 6-value list
		// (own_tool|background|human|teammate|done|none), and no value in this engine ever reads
		// as the literal "none" either. Left absent rather than guessing which of the two this
		// host means by "none".
	}
	if in.OpenTasks != nil {
		bg, tm := in.OpenTasks.Background, in.OpenTasks.Teammate
		ka.OpenBackground, ka.OpenTeammate = &bg, &tm
	}
	h := held
	ka.Held = &h
	if held {
		// Strategy only applies when held (events/keeper.go's own doc comment). entry.Tag is the
		// keeper's own resolved manager-strategy or campaign tag, which wins whenever it is set,
		// since it is the strategy the keeper ACTUALLY acted on for this hold. Tag is "" for a
		// hold with neither (the common case, context-guru#1909): in.Strategy, the host's own
		// engine config name, fills the gap instead, canonicalized so "5-min-ping" and "auto"
		// read as the same value. Both empty leaves the field absent, which the Emitter already
		// reads as absent, not "other".
		switch {
		case entry.Tag != "":
			ka.Strategy = entry.Tag
		case in.Strategy != "":
			ka.Strategy = kaStrategyEnumValue(config.CanonicalStrategy(in.Strategy))
		}
		ttl := 300
		if entry.TTL1h {
			ttl = 3600
		}
		ka.GrantedTTLS = &ttl
		// entry.Policy is the resolved Policy this live entry actually holds (keepalive.Resolve
		// already ran for it), so WaitPings/WaitMinPrefix/BodyLimit read the policy IN FORCE for
		// this wait, not a freshly re-resolved one that could disagree with it.
		planned := entry.Policy.WaitPings(waitCause, in.Subagent)
		ka.PlannedPings = &planned
		minPrefix := entry.Policy.WaitMinPrefix(waitCause, in.Subagent)
		ka.CfgMinPrefixTokens = &minPrefix
		maxPings := planned
		ka.CfgMaxPings = &maxPings
		maxBody := entry.Policy.BodyLimit()
		ka.CfgMaxBodyBytes = &maxBody
		// all=false: in.Key already carries this request's own tenant, so this reads only the
		// entries this request's own keeper call created, matching proxy/manualping.go's own
		// manual-ping path (which also passes false for the same reason). all=true would drop the
		// tenant filter entirely and let a same-session-id entry under a DIFFERENT tenant answer
		// for this request (keepalive/types.go: the live map key includes the tenant).
		if plans := keeper.Plans(in.Key.Tenant, false, in.Key.Session); plans != nil {
			if pl, ok := plans[in.Key.Thread]; ok {
				ms := int(pl.NextPing.Sub(in.StartedAt).Milliseconds())
				ka.WakeDueMs = &ms
				// The keeper only ever commits to its NEXT ping (Plan has no multi-ping
				// schedule), so this is a one-element plan, not a synthesized series of future
				// pings this package has no evidence for.
				if pl.PingsLeft > 0 {
					ka.PlannedOffsetsMs = []int{int(pl.Idle.Milliseconds())}
				}
				ka.PlannedOffsetsSet = true
			}
		}
		// all=false, for the same tenant-scoping reason as the Plans call above.
	} else if reason := keeper.PingStates(in.Key.Tenant, false, in.Key.Session).For(in.Key.Thread).Reason; reason != "" {
		// kaSkipReasonNorm's own doc comment: the library's Reason* consts are human phrases
		// ("not opted in"), which the enum-value shape rejects outright, so the raw string is
		// never assigned here.
		if norm, ok := kaSkipReasonNorm[reason]; ok {
			ka.SkipReason = norm
		}
	}
	cg.KA = ka
}
