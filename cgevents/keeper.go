package cgevents

import (
	"time"

	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/agent"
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
	waitCause := keeper.WaitingFor(in.Key, in.Identity, in.ToolUseNames, in.ToolUseIncomplete,
		in.StopReason, in.UsageOK, in.OpenTasks)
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
	entry, held := keeper.Entry(in.Key)
	h := held
	ka.Held = &h
	if held {
		// Strategy only applies when held (events/keeper.go's own doc comment); Tag is "" for a
		// hold with no named manager strategy or campaign, which the Emitter already reads as
		// absent, not "other".
		if entry.Tag != "" {
			ka.Strategy = entry.Tag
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
		if plans := keeper.Plans(in.Key.Tenant, true, in.Key.Session); plans != nil {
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
	} else if reason := keeper.PingStates(in.Key.Tenant, true, in.Key.Session).For(in.Key.Thread).Reason; reason != "" {
		// kaSkipReasonNorm's own doc comment: the library's Reason* consts are human phrases
		// ("not opted in"), which the enum-value shape rejects outright, so the raw string is
		// never assigned here.
		if norm, ok := kaSkipReasonNorm[reason]; ok {
			ka.SkipReason = norm
		}
	}
	cg.KA = ka
}
