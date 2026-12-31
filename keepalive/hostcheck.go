package keepalive

import (
	"reflect"

	"github.com/rossoctl/context-guru/hostcheck"
)

// optionsClass classifies every field of Options (#1796, split from #1616). New builds a
// Keeper from Options once, at host start — the one host input here that is pure wiring, with
// no per-request data, so Check against it is meaningful before the first request ever arrives.
// hostcheck_test.go fails when a field here has no entry, or an entry here names no field.
var optionsClass = hostcheck.Registry{
	"Dispatcher": {Kind: hostcheck.Required, Effect: "no pings can be sent or priced; New panics on this one today"},
	"Spare": {Kind: hostcheck.Optional,
		Effect: "pings are not rate-limited against the tenant's spare rate/concurrency headroom"},
	"Now": {Kind: hostcheck.Optional, Effect: "uses time.Now()"},
	"Go":  {Kind: hostcheck.Optional, Effect: "runs each ping with a bare `go f()`"},
	"OnTick": {Kind: hostcheck.ProxyOnly,
		Effect: "the proxy's own start-of-sweep housekeeping hook; no keepalive behavior reads it"},
	"OpenTasks": {Kind: hostcheck.Optional,
		Effect: "the sweep's held wait-cause answer reads 0 background, 0 teammate tasks"},
	"TerminalTools": {Kind: hostcheck.Optional, Effect: "uses the shipped terminal-tool list (#857)"},
}

// Check returns every Required field of o that is currently unset, each with its effect. A host
// calls it once, in New or just before, and logs the result with hostcheck.Warn.
func (o Options) Check() []string {
	return hostcheck.Check(reflect.ValueOf(o), optionsClass)
}

// recordClass classifies every field of Record (#1796, split from #1616). Required means every
// host that calls Keeper.Record for a finished request must set it; Optional means the documented
// fallback applies; ProxyOnly means only the proxy has a reason to set it.
var recordClass = hostcheck.Registry{
	// Key is Optional, not Required: its zero value (Tenant, Session and Thread all "") is the
	// legitimate single-tenant, primary-thread key, not a sign the host forgot to set it.
	"Key":       {Kind: hostcheck.Optional, Effect: "files the ping under the single-tenant, primary-thread key"},
	"StartedAt": {Kind: hostcheck.Required, Effect: "idle and liveness clocks cannot be computed from this request"},
	"Body":      {Kind: hostcheck.Required, Effect: "the keeper has no masked copy of the transcript to ping with"},
	"TouchAlias": {Kind: hostcheck.Optional,
		Effect: "the touch derives its key from Body, right only when the host sends the transcript unchanged (tool deferral breaks it)"},
	"TouchAtMs": {Kind: hostcheck.Optional,
		Effect: "the confirm (apply.ConfirmRealTouch) is a no-op for this request; a stored 1-hour touch stays under the clock until its hour ends, with no error"},
	"TouchSeq": {Kind: hostcheck.Optional, Effect: "the confirm is not exact within one millisecond"},
	"Provider": {Kind: hostcheck.Required, Effect: "Dispatcher.Price has no provider to price the ping against"},
	"Endpoint": {Kind: hostcheck.Optional, Effect: "Dispatcher.Price sees no upstream host for the ping"},
	"Route":    {Kind: hostcheck.Optional, Effect: "the upstream path is not recorded; diagnostic only"},
	"Status":   {Kind: hostcheck.Required, Effect: "the response's status is unknown; the entry cannot tell a success from a failure"},
	"Usage":    {Kind: hostcheck.Required, Effect: "the response's token usage is unknown to the entry"},
	"Cred": {Kind: hostcheck.Optional,
		Effect: "reads as a server-held credential; never subject to the dead-credential mark"},
	"Client": {Kind: hostcheck.ProxyOnly,
		Effect: "the client-ended signal (MarkEnded, proxy/clientsignal.go) is proxy-only; no effect elsewhere"},
	"Identity": {Kind: hostcheck.Optional,
		Effect: "a wait for a person reads as human (waitcause.HumanFallback) on an end_turn with nothing open"},
	"ParentThread": {Kind: hostcheck.Optional,
		Effect: "a kept-alive ping of this entry carries no thread.parent (context-guru#1915), the correct reading for a request that has none"},
	"Project": {Kind: hostcheck.Optional,
		Effect: "a kept-alive ping of this entry carries no project_hash (context-guru#1915), the correct reading for a request that names none"},
	"UsageOK": {Kind: hostcheck.Optional,
		Effect: "reads as usage unconfirmed for this response, the correct reading when the upstream genuinely reported none"},
	"ToolUseNames": {Kind: hostcheck.Optional,
		Effect: "the wait-cause classification (waitcause.ClassifyWaitingFor) runs with no tool names"},
	"ToolUseIncomplete": {Kind: hostcheck.Optional,
		Effect: "the terminal-tool rule applies even on a spliced sniff window (#857)"},
	"OpenTasks": {Kind: hostcheck.Optional, Effect: "the tracker's own open-task counts decide, as before"},
	"Policy":    {Kind: hostcheck.Required, Effect: "the entry has no resolved policy to schedule pings against"},
	"Compaction": {Kind: hostcheck.Optional,
		Effect: "reads as not a client compaction: the request is tracked as a ping target, and a ping after a compaction renews a prefix no later request reads (#1843)"},
	"Tag": {Kind: hostcheck.ProxyOnly,
		Effect: "a dashboard label (the proxy's applied strategy id); no behavior depends on it"},
	"Preset": {Kind: hostcheck.ProxyOnly, Effect: "a dashboard label only"},
	"Header": {Kind: hostcheck.Optional, Effect: "PingHeaders' allow-list has nothing to read"},
	"Store": {Kind: hostcheck.Required,
		Effect: "a ping refreshes the provider's cache entry but writes nothing the request path reads; the next real request can measure idle from the wrong timestamp and read cold when the provider is still warm (#1616)"},
	"Emitter": {Kind: hostcheck.Optional, Effect: "defaults to components.NopEmitter{}"},
	"Hold": {Kind: hostcheck.Optional,
		Effect: "no credential ref is captured for a tracked entry, so none is released for it either"},
	"Plan": {Kind: hostcheck.Optional, Effect: "the host reads that no plan was built for this wait"}, //arch:ok c1 "Plan" is a Record field name used as a map key, not a client signal
}

// Check returns every Required field of r that is currently unset, each with its effect. A host
// calls it once per distinct wiring (Record is built fresh per finished request, but the set of
// fields a given host always fills is fixed), and logs the result with hostcheck.Warn.
func (r Record) Check() []string {
	return hostcheck.Check(reflect.ValueOf(r), recordClass)
}

// touchInputClass classifies every field of TouchInput (#1818, the same #1796 pattern as
// optionsClass and recordClass): TouchInput is Touch's own host-input type, a second entry point
// to the same silent-gap risk recordClass already guards, so a field TouchInput adds beyond
// Record's own (Account, Ended, MayHold, ManualHoldRequested and the hook fields) needs the same
// decision Record's fields already have. hostcheck_test.go fails when a field here has no entry,
// or an entry here names no field.
//
// A field TouchInput shares with Record (StartedAt, Body, Provider, Status, Usage, Store, and the
// rest) keeps Record's own class and Effect text, so the two registries cannot silently drift
// apart on one field's meaning.
var touchInputClass = hostcheck.Registry{
	"Key":               recordClass["Key"],
	"StartedAt":         recordClass["StartedAt"],
	"Body":              recordClass["Body"],
	"TouchAlias":        recordClass["TouchAlias"],
	"TouchAtMs":         recordClass["TouchAtMs"],
	"TouchSeq":          recordClass["TouchSeq"],
	"Provider":          recordClass["Provider"],
	"Endpoint":          recordClass["Endpoint"],
	"Route":             recordClass["Route"],
	"Status":            recordClass["Status"],
	"Usage":             recordClass["Usage"],
	"UsageOK":           recordClass["UsageOK"],
	"ToolUseNames":      recordClass["ToolUseNames"],
	"ToolUseIncomplete": recordClass["ToolUseIncomplete"],
	"Open":              {Kind: hostcheck.Optional, Effect: "the tracker's own open-task counts decide, as before"},
	"Account": {Kind: hostcheck.Required,
		Effect: "resolves as the account's keep-alive off; only a strategy, campaign or override a host's Resolve hook layers on top can still turn a ping on for this entry"},
	"Identity":     recordClass["Identity"],
	"ParentThread": recordClass["ParentThread"],
	"Project":      recordClass["Project"],
	"Client":       recordClass["Client"],
	"Preset":       recordClass["Preset"],
	"Header":       recordClass["Header"],
	"Store":        recordClass["Store"],
	"Emitter":      recordClass["Emitter"],
	"Ended": {Kind: hostcheck.Optional,
		Effect: "reads as not yet ended, the correct default for a request whose host runs no client-lifecycle signal"},
	"MayHold": {Kind: hostcheck.Optional,
		Effect: "treated as no audit sink and a multi-tenant host: no credential is ever captured, so no ping is ever sent for any request. A hosted, no-audit-sink deployment sets this false on purpose (#1457), the same reason Pre.Bypassed and Fin.UsageOK are Optional bools, not Required"},
	"ManualHoldRequested": {Kind: hostcheck.Optional,
		Effect: "reads as this request did not ask for the Ping button's opt-in"},
	"Compaction": recordClass["Compaction"],
	"Campaign":   {Kind: hostcheck.Optional, Effect: "no learned campaign is scored for this response"},
	"CauseOf": {Kind: hostcheck.Required,
		Effect: "ResolveWithWindows calls it once a tracked request's account policy has WaitPlan on; a nil hook panics on that request instead of degrading"},
	"OneHourTier": {Kind: hostcheck.Required,
		Effect: "ResolveWithWindows calls it once a tracked request's account policy has WaitPlan on and the open counts are known; a nil hook panics on that request instead of degrading"},
	"Resolve": {Kind: hostcheck.Required,
		Effect: "ResolveWithWindows calls it unconditionally for every request that passes the ended and MayHold gates, tracked or not; a nil hook panics rather than returning a policy"},
	"Cred": {Kind: hostcheck.Optional, Effect: "a tracked, held entry's credential id reads as \"\" (a server-held key)"},
	"Hold": recordClass["Hold"],
	"MarkRecording": {Kind: hostcheck.Optional,
		Effect: "a host with its own depart-on-panic discipline (like the proxy's) never learns whether the hand-off to Record happened"},
}

// Check returns every Required field of in that is currently unset, each with its effect. A host
// calls it once per distinct wiring (TouchInput is built fresh per finished request, but the set
// of fields a given host always fills is fixed), and logs the result with hostcheck.Warn.
func (in TouchInput) Check() []string {
	return hostcheck.Check(reflect.ValueOf(in), touchInputClass)
}

// sweepAtPingClass classifies every field of SweepAtPingInput (#1850, the same #1796 pattern).
// Four of its five fields are facts, not hooks: false, "" and the zero Policy are real answers
// ("the switch is off", "no session", "keep-alive is off for this account"), so they are Optional.
// ToolSeen is the one hook. CanKeepAlive calls it when the policy's per-wait plan is on, and a nil
// hook then panics, so it is Required, like TouchInput's CauseOf and OneHourTier.
// hostcheck_test.go fails when a field here has no entry, or an entry here names no field.
var sweepAtPingClass = hostcheck.Registry{
	"KillSwitchOn": {Kind: hostcheck.Optional, Effect: "the kill switch reads as off, the normal case"},
	"OpenAI":       {Kind: hostcheck.Optional, Effect: "the provider reads as not OpenAI, the normal case"},
	"Session":      {Kind: hostcheck.Optional, Effect: "an empty session has no sweep; the gate answers no"},
	"Policy":       {Kind: hostcheck.Optional, Effect: "the zero policy is keep-alive off; the gate answers no"},
	"ToolSeen": {Kind: hostcheck.Required,
		Effect: "CanKeepAlive calls it when the policy's per-wait plan is on; a nil hook panics on that request instead of answering"},
}

// Check returns every Required field of in that is currently unset, each with its effect.
// CanSweepAtPing calls it once per process, on the first call that passes its cheap gates, and
// logs the result with hostcheck.Warn (#1850).
func (in SweepAtPingInput) Check() []string {
	return hostcheck.Check(reflect.ValueOf(in), sweepAtPingClass)
}
