package lifecycle

import (
	"reflect"

	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/hostcheck"
)

// preClass classifies every field of Pre (#1796, split from #1616). Required means every host
// that calls Prepare must set it; a missing one is not merely a skipped step — Pre's own doc
// says "a nil hook is skipped", but Pipe, Store, Apply, Arrive and Account are read or called
// unconditionally, so a nil one either panics (caught by Prepare's own recover, which then
// forwards the request unchanged for this one request) or silently drops a whole feature.
// hostcheck_test.go fails when a field here has no entry, or an entry here names no field.
var preClass = hostcheck.Registry{
	"Wire":     {Kind: hostcheck.Optional, Effect: "selects the default wire shape (Chat Completions/Messages)"},
	"Provider": {Kind: hostcheck.Optional, Effect: "Anthropic-only steps (the adjudication tool injection) are skipped"},
	"Mode":     {Kind: hostcheck.Optional, Effect: "runs as ModeSync, the default Enforcing reads"},
	"Bypassed": {Kind: hostcheck.Optional, Effect: "treated as not bypassed"},
	"Pipe": {Kind: hostcheck.Required,
		Effect: "FixedRestore, InjectTools and the effort gate have no pipeline to read; a nil Pipe panics on the first call, which Prepare's own recover turns into \"forward the original\" for this request"},
	"Store": {Kind: hostcheck.Required,
		Effect: "expand injection cannot ask whether the store persists; a nil Store panics on the call, caught by Prepare's recover, so this request forwards unchanged"},
	"Client": {Kind: hostcheck.Optional, Effect: "the effort offer step uses the generic client fallback rules"},
	"EffortStore": {Kind: hostcheck.Optional,
		Effect: "no refusal memory; the host retries a refused request on its own each time"},
	"InjectExpand":      {Kind: hostcheck.Optional, Effect: "defaults to expand.InjectAuto"},
	"InjectAdjudicate":  {Kind: hostcheck.Optional, Effect: "defaults to adjudicate.InjectAuto"},
	"EffortCanResend":   {Kind: hostcheck.Optional, Effect: "treated as yes, today's default behavior"},
	"EffortBodyApplied": {Kind: hostcheck.Optional, Effect: "treated as yes"},
	"Orig": {Kind: hostcheck.Required,
		Effect: "Prepare has nothing to forward when a step panics"},
	"MakeThreadOf": {Kind: hostcheck.Optional,
		Effect: "Apply gets no per-request thread resolver; a request not resolved by apply falls back to the primary thread"},
	"RepairExpand": {Kind: hostcheck.Optional,
		Effect: "runs no repair of a client's own error answer to the expand tool"},
	"Apply": {Kind: hostcheck.Required,
		Effect: "the pipeline never runs; a nil Pre.Apply panics on the call, caught by Prepare's recover, so every request forwards unchanged"},
	"Applied":  {Kind: hostcheck.Optional, Effect: "no note of latency and trace right after the pipeline"},
	"Observed": {Kind: hostcheck.Optional, Effect: "no note of the thread and savings record once the thread is known"},
	"Arrive": {Kind: hostcheck.Required,
		Effect: "the keep-alive and the predictor are never told a real request arrived on this thread; stale-candidate clearing and prediction degrade with no error"},
	"Settled":   {Kind: hostcheck.Optional, Effect: "no note runs after the stale keep-alive candidate is cleared"},
	"ToolDefer": {Kind: hostcheck.Optional, Effect: "no tool-deferral rewrite on the final tools array"},
	"Done":      {Kind: hostcheck.Optional, Effect: "no note of the body that goes upstream, before the effort offer step"},
	"Account": {Kind: hostcheck.Required,
		Effect: "the accountant record this request's cost and savings are read from is never opened"},
	"OnRepair": {Kind: hostcheck.Optional, Effect: "no log of repaired stray calls"},
	"OnStray":  {Kind: hostcheck.Optional, Effect: "no log of answered stray calls"},
}

// Check returns every Required field of p that is currently unset, each with its effect. Prepare
// calls it once per process and logs the result with hostcheck.Warn (#1796).
func (p Pre) Check() []string {
	return hostcheck.Check(reflect.ValueOf(p), preClass)
}

// finClass classifies every field of Fin (#1796, split from #1616).
var finClass = hostcheck.Registry{
	"Store": {Kind: hostcheck.Required,
		Effect: "RecordBilledInput and RecordRatioThread write nothing; the next turn's fraction gate reads unknown"},
	"Shadow": {Kind: hostcheck.Optional, Effect: "observe mode's off-path shadow record is skipped"},
	"Mode":   {Kind: hostcheck.Optional, Effect: "runs as ModeSync's default; the shadow-record branch never runs"},
	// Session and ThreadID are Optional, not Required: "" is thread.Primary, the common and
	// correct value for a single-thread conversation, not a sign the host forgot to set it.
	"Session":  {Kind: hostcheck.Optional, Effect: "reads as the primary session (a content hash), the common case"},
	"ThreadID": {Kind: hostcheck.Optional, Effect: "reads as the primary thread (thread.Primary), the common case"},
	"UsageOK": {Kind: hostcheck.Optional,
		Effect: "this turn's billed input is not recorded; the previous turn's figure is kept, right when usage is genuinely unknown this turn"},
	"Billed":      {Kind: hostcheck.Optional, Effect: "0 billed tokens recorded for this turn"},
	"RatioTokens": {Kind: hostcheck.Optional, Effect: "the next turn's byte-to-token fallback uses the model's table, not the live ratio (#1533)"},
	"RatioBytes":  {Kind: hostcheck.Optional, Effect: "same fallback as RatioTokens"},
	"Forwarded": {Kind: hostcheck.Optional,
		Effect: "treated as not forwarded; the warm sweep's question does not run for this response, and each held cache-aware summary the host releases is recorded with the reason retry_after_error"},
	"CacheRead":      {Kind: hostcheck.Optional, Effect: "0 cache-read tokens recorded for the response"},
	"ObserveSession": {Kind: hostcheck.Optional, Effect: "the shadow record is skipped"},
	"ObserveThread":  {Kind: hostcheck.Optional, Effect: "the off-path run keeps Fin.ThreadID"},
	"Compaction": {Kind: hostcheck.Optional,
		Effect: "this request is not treated as the client's own compaction; no observation of the client's compaction point, and a held cache-aware summary is dispatched, not dropped"},
	"Learn":   {Kind: hostcheck.Optional, Effect: "the zero key means no observation key to learn under"},
	"Learner": {Kind: hostcheck.Optional, Effect: "the zero Learner silently ignores the observation (documented as valid)"},
	"Touch": {Kind: hostcheck.Required,
		Effect: "the finished request never reaches the keep-alive; pings and the thread's liveness clock are never refreshed from a real request"},
	"Ledger":   {Kind: hostcheck.Optional, Effect: "the tool-deferral ledger is never booked for this request"},
	"Counters": {Kind: hostcheck.Optional, Effect: "the host's SSE and usage counters do not run here"},
}

// Check returns every Required field of f that is currently unset, each with its effect. Finish
// calls it once per process and logs the result with hostcheck.Warn (#1796).
func (f Fin) Check() []string {
	return hostcheck.Check(reflect.ValueOf(f), finClass)
}

// borrowedClass is one registry entry whose class a registry here takes from apply.Opts.
type borrowedClass struct {
	reg  hostcheck.Registry
	name string
}

// borrowedFromApply names every field whose class modeInputClass or requestClass takes from
// apply.Opts, and unknownToApply names those apply does not know. Both are filled while the
// registries are built, so hostcheck_test.go checks the real entries and not a second list of names.
var (
	borrowedFromApply []borrowedClass
	unknownToApply    []string
)

// borrowOptsClasses sets reg[name] to the class apply.Opts gives the field of the same name.
// ModeInput and Request carry several Opts fields through to ModeOpts unchanged, so they read their class
// from apply and does not write the same text again. A name apply does not know gets Optional with
// no effect, so a request never fails on it (fail open), and the name goes in unknownToApply.
// TestModeInputBorrowedClassesAreKnownToApply fails on that, so a rename in apply cannot pass.
func borrowOptsClasses(reg hostcheck.Registry, names ...string) {
	for _, name := range names {
		borrowedFromApply = append(borrowedFromApply, borrowedClass{reg, name})
		c, ok := apply.OptsFieldClass(name)
		if !ok {
			unknownToApply = append(unknownToApply, name)
			c = hostcheck.Class{Kind: hostcheck.Optional}
		}
		reg[name] = c
	}
}

// modeInputClass classifies every field of ModeInput (#1850, the same #1796 pattern as preClass
// and finClass). ModeInput is built fresh for every request, but the set of hooks a given host
// fills does not change, so ApplyMode checks one per process.
//
// A hook that is nil on purpose, per request, is Optional. PrefixAsk is that: the proxy gives nil
// on a route with no incoming client or no prefix question. ResolveHeadTTL is Optional too: nil is
// a full answer (the account's own pair), right for a host with no manager strategies. OneHourFirst
// and CanSweepAtPing are Required, as they are in apply.Opts: no host that runs the pipeline in
// enforce mode has a reason to leave them nil.
// hostcheck_test.go fails when a field here has no entry, or an entry here names no field.
var modeInputClass = func() hostcheck.Registry {
	reg := hostcheck.Registry{
		"Request": {Kind: hostcheck.Required,
			Effect: "apply has no provider, body or model spec to read; the request forwards unchanged"},
		"Cache": {Kind: hostcheck.Optional,
			Effect: "the zero policy: the account's keep-alive and 1-hour head gate are off"},
		"ResolveHeadTTL": {Kind: hostcheck.Optional,
			Effect: "the account's own head-TTL pair (Cache) is used; right for a host with no manager strategies, and a host with them must set it or its strategy never reaches the request that creates the entry"},
	}
	// These keep apply.Opts' class and text. A name here is also the ModeInput field name.
	borrowOptsClasses(reg, "Bypass", "SelfRates", "RatesFor", "ThreadOf", "Mode",
		"PrefixAsk", "CanSweepAtPing", "OneHourFirst")
	return reg
}()

// requestClass classifies every field of Request (#1864). Request is one field of ModeInput, and
// modeInputClass checks it whole: a Request with every field zero is reported as "Request unset".
// A Request with some field set passes that check, so requestClass looks at the fields on their
// own. Only host wiring is Required here. The rest are facts of one request, which a normal request
// can leave empty, so a zero value is no sign of a forgotten hook.
//
// Tracker is the one host-wide hook. It keeps apply.Opts' class and text. Provider, Body and
// Models are Required in apply.Opts but Optional here: the host reads them from each request, and
// Models is "resolved per request, nil when unavailable" (components.ModelSpec), so a request with
// no incoming client and no static model leaves it zero. A whole-Request check already reports a
// Request that has none of them.
// hostcheck_test.go fails when a field here has no entry, or an entry here names no field.
var requestClass = func() hostcheck.Registry {
	reg := hostcheck.Registry{
		"Provider": {Kind: hostcheck.Optional,
			Effect: "a fact of this request, read from its route; a zero Request is reported as a whole"},
		"Body": {Kind: hostcheck.Optional,
			Effect: "a fact of this request, its wire body; a zero Request is reported as a whole"},
		"Models": {Kind: hostcheck.Optional,
			Effect: "resolved per request: with no incoming client and no static model it is zero, and a component that needs a model degrades by itself"},
	}
	borrowOptsClasses(reg, "API", "Session", "RequestID", "Tenant", "Client", "Window", "WindowExact",
		"CompactionPoint", "CompactionPointSource", "CompactionPointKind", "CacheMode", "Tracker")
	return reg
}()

// Check returns every Required field of in that is currently unset, each with its effect. It also
// checks the host wiring inside Request, as "Request.<field> unset: ..." (#1864), unless Request is
// zero as a whole, which modeInputClass already reports. ApplyMode calls it once per process and
// logs the result with hostcheck.Warn (#1850).
func (in ModeInput) Check() []string {
	out := hostcheck.Check(reflect.ValueOf(in), modeInputClass)
	if !reflect.ValueOf(in.Request).IsZero() {
		for _, line := range hostcheck.Check(reflect.ValueOf(in.Request), requestClass) {
			out = append(out, "Request."+line)
		}
	}
	return out
}
