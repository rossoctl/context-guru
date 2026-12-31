package keepalive

import (
	"net/http"
	"sync"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/hostcheck"
	"github.com/rossoctl/context-guru/store"
)

// touchWarnOnce logs TouchInput.Check() at most once per process (#1796, #1818): TouchInput is
// rebuilt fresh for every finished request, but a host's own wiring of it does not change request
// to request, so one WARN per process is enough to tell a host it left a Required field unset.
var touchWarnOnce sync.Once

// Tracked reports whether a finished response is one the keeper would consider for a hold: a
// real session, a body, a known start time, and a successful status. Record applies the same
// rule to its own fields; Touch and a host's own gates (for example the client-ended check,
// which must not score a request Record would ignore anyway) read it from here so neither
// repeats the formula.
func Tracked(session string, body []byte, startedAt time.Time, status int) bool {
	return session != "" && len(body) > 0 && !startedAt.IsZero() && status >= 200 && status < 300
}

// TouchInput is what Touch needs to record one finished request and build its next ping plan.
// The host fills in every host-owned decision (credential custody, the audit-sink rule, the
// client-ended check, the manual-hold header, the credential id, the Hold dispatch) as a plain
// value or a small hook; Touch owns the ORDER those pieces run in and the Record it builds from
// them -- the step order #1818 moves out of proxy/keepalive.go so a second host never has to
// copy it.
type TouchInput struct {
	Key        Key
	StartedAt  time.Time // the upstream request's START, per the provider's lifetime rule
	Body       []byte    // the exact bytes sent upstream
	TouchAlias string
	TouchAtMs  int64
	TouchSeq   int64
	Provider   bschemas.ModelProvider
	Endpoint   string
	Route      string
	Status     int
	Usage      Usage
	UsageOK    bool

	ToolUseNames      []string
	ToolUseIncomplete bool
	// Open are the thread's own open-task counts, read from this turn's body (the early scan),
	// or nil when the host has none. ResolveWithWindows may return a different value (or nil);
	// Touch passes that one, not this one, to the Record it builds.
	Open *TaskCounts

	// Account is the tenant's own cache policy, before any strategy, campaign or override layers
	// over it.
	Account Policy

	Identity agent.Client // the agent.Identify result for this request
	Client   string       // the client's own session alias (clientSessionAlias), "" when none
	// ParentThread is Record.ParentThread: this request's own thread.parent, "" when it has none.
	// Touch passes it through unchanged (context-guru#1915).
	ParentThread string
	// Project is Record.Project: the raw project of this request, "" when it names none. Touch
	// passes it through unchanged (context-guru#1915).
	Project string
	Preset  string
	Header  http.Header
	Store   store.Store
	Emitter components.Emitter

	// Ended is true when a client lifecycle signal already reported this session (or its Client
	// alias) ended, as of StartedAt. The host owns the client-signal mechanism (clientsignal.go);
	// Touch only applies the gate.
	Ended bool
	// MayHold is the host's credential-custody decision: an audit sink exists, or the host is
	// single-tenant. The host owns that rule (mayHold, #1457); Touch only applies the gate.
	MayHold bool
	// ManualHoldRequested is true when this very request's own header asked to be held (the Ping
	// button's opt-in, manualping.go). Touch still gates it by Tracked, the kill switch and
	// OpenAI, so the header can never widen what those refuse.
	ManualHoldRequested bool

	// Compaction is Record.Compaction: the request is the client's own compaction (agent.IsClientCompaction).
	// Touch passes it through; Record does not track the request as a ping target (#1843).
	Compaction bool

	// Campaign scores a learned campaign for this response (predictive.go) against the host's own
	// per-tenant state, and reports (through the host's own closure, not a return value here)
	// whatever its Resolve hook below needs. Touch calls it only when the response is tracked, the
	// kill switch is off, the provider is not OpenAI and usage parsed OK -- after the ended check,
	// MayHold and the kill switch, exactly as the order was before #1818. nil: never scored.
	Campaign func()
	// CauseOf, OneHourTier and Resolve are ResolveWithWindows' own hooks (waitwindows.go); Touch
	// passes them through unchanged, after Campaign has had its chance to run.
	CauseOf     func(*TaskCounts) string
	OneHourTier func() bool
	Resolve     func(pol Policy, ignoreWindows bool) (Policy, string)

	// Cred returns the host's opaque credential id for this request's provider key (credKey).
	// Touch calls it only when the record ends up tracked AND held (pol.On() or ManualHold): a
	// request nothing will hold never pays for computing one. nil: "" (a server-held key).
	Cred func() string
	// Hold is Record.Hold: called once, under the keeper's own lock, only if the entry is
	// tracked. The host captures the request's credential through it.
	Hold func() dispatch.Ref

	// MarkRecording, when non-nil, is called exactly once, immediately before Touch hands off to
	// (*Keeper).Record -- the same instant the pre-#1818 host code flipped its own "recorded"
	// flag. A host that departs the thread on a panic (proxy's recordTouch defer) calls this to
	// know whether the hand-off happened, so it does not depart a second time on top of Record's
	// own every-return-path depart.
	MarkRecording func()
}

// Touch records one finished upstream request and returns the ping plan it built for the wait
// this response starts, or nil when none was built (the keep-alive is off for the request, or a
// gate refused it first).
//
// It owns the step order around a request's end, which used to live inline in
// proxy/keepalive.go's recordTouch (#1818): the client-ended gate, then MayHold, then the kill
// switch, a learned campaign's score, the wait-cause windows (ResolveWithWindows), the
// manual-hold opt-in, the credential id, and finally the Record call. A host supplies only the
// pieces that are genuinely its own: credential custody, the audit-sink rule, the client-ended
// check, the credential id and the Hold dispatch.
func (k *Keeper) Touch(in TouchInput) *PlanInForce {
	tracked := Tracked(in.Key.Session, in.Body, in.StartedAt, in.Status)
	// The live WARN samples one TouchInput per process, so it must be one a correctly-wired host
	// fills in full: a request the ended check, the kill switch or a provider refusal would have
	// skipped anyway is not evidence of a missing field, only of a request shape Required never
	// claimed to cover (#1818 round 2). Tracked && UsageOK is the same gate the campaign score
	// already uses for exactly this reason.
	if tracked && in.UsageOK {
		touchWarnOnce.Do(func() { hostcheck.Warn("keepalive.TouchInput", in.Check()) })
	}
	pol := in.Account
	applied := ""
	open := in.Open
	if in.Ended || !in.MayHold {
		pol = Policy{}
	} else {
		// A learned campaign scores every finished response of its tenant, in shadow or active
		// mode. It runs only on a request Record would consider (2xx, a body, a start time),
		// after the kill switch and the no-audit-sink refusal, so a switched-off or unaudited
		// keep-alive retains and tracks nothing for it, and a failure inside it is the host's own
		// to contain.
		if tracked && !Disabled() && in.Provider != bschemas.OpenAI && in.UsageOK && in.Campaign != nil {
			in.Campaign()
		}
		// The wait-cause windows, today's reading against the wide one.
		pol, applied, open = ResolveWithWindows(WindowsInput{
			Account: pol, Tracked: tracked, OpenAI: in.Provider == bschemas.OpenAI,
			Subagent: IsSubagentThread(in.Key.Thread), Open: open,
			Prefix:      in.Usage.CacheRead + in.Usage.CacheWrite,
			CauseOf:     in.CauseOf,
			OneHourTier: in.OneHourTier,
			Resolve:     in.Resolve,
		})
		// The Ping button's opt-in: this REQUEST asked to be held for it. Set only here, on the
		// path that already passed the no-audit-sink rule, the client-ended check and the kill
		// switch, so the header can never widen what those refuse. It does not turn the schedule
		// on.
		pol.ManualHold = tracked && !Disabled() && in.Provider != bschemas.OpenAI && in.ManualHoldRequested
	}
	// The credential id only matters for a hold the core may keep, so it is not computed for any
	// other request.
	cred := ""
	if tracked && (pol.On() || pol.ManualHold) && in.Cred != nil {
		cred = in.Cred()
	}
	rec := Record{
		Key: in.Key, StartedAt: in.StartedAt, Body: in.Body,
		TouchAlias: in.TouchAlias, TouchAtMs: in.TouchAtMs, TouchSeq: in.TouchSeq,
		Cred: cred, Client: in.Client,
		Provider: in.Provider, Endpoint: in.Endpoint, Route: in.Route, Status: in.Status,
		Usage: in.Usage, UsageOK: in.UsageOK, ToolUseNames: in.ToolUseNames,
		ToolUseIncomplete: in.ToolUseIncomplete, OpenTasks: open, Policy: pol, Tag: applied,
		Identity: in.Identity, ParentThread: in.ParentThread, Project: in.Project,
		Compaction: in.Compaction, Preset: in.Preset, Header: in.Header, Store: in.Store,
		Emitter: in.Emitter, Hold: in.Hold,
	}
	plan := &PlanInForce{}
	rec.Plan = plan
	if in.MarkRecording != nil {
		in.MarkRecording()
	}
	k.Record(rec)
	if !plan.Built {
		return nil
	}
	return plan
}
