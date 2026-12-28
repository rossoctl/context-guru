package lifecycle

import (
	"context"
	"sync"

	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/hostcheck"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

// ModeInput is what ApplyMode needs for the enforced path of one request: the shared request facts,
// the account's cache policy, and the hooks that need the host's own state.
type ModeInput struct {
	// Request is the shared option build (Request.Opts). Check reports a zero Request, and a Request
	// with no Tracker (#1864); the other fields are facts of one request.
	Request Request
	// Bypass, SelfRates, RatesFor, ThreadOf and Mode are ModeOpts' arguments of the same names.
	Bypass    bool
	SelfRates components.TokenRates
	RatesFor  func(model string) components.TokenRates
	ThreadOf  func(session string) thread.Result
	Mode      components.Mode
	// Cache is the account's own cache policy. Its head-TTL switch and size gate
	// (Policy.HeadTTL1h, Policy.HeadTTLGateBytes) are the fallback of the head-TTL choice.
	Cache keepalive.Policy
	// ResolveHeadTTL is the host's head-TTL choice: it takes the account's fallback pair and returns the
	// pair to use. A host with manager strategies reads them here (keepalive.ResolveHeadTTL). Nil gives
	// the account's own pair.
	ResolveHeadTTL func(accountHeadTTL1h bool, accountHeadTTLMinBytes int) (bool, int)
	// PrefixAsk, CanSweepAtPing and OneHourFirst are ModeOpts' hooks. Nil is valid for each, and means
	// a fallback: no prefix question, no sweep at a ping, no 1-hour relabel. ModeInput.Check reports
	// a nil CanSweepAtPing, OneHourFirst or Request.Tracker (hostcheck.go).
	PrefixAsk      components.PrefixAsker
	CanSweepAtPing func(session, thread string) bool
	OneHourFirst   func(session, threadID, model string, toolsDeclared bool) bool
}

// modeWarnOnce logs ModeInput.Check() at most once per process (#1850): see preWarnOnce in
// prepare.go. A host's wiring of the hooks does not change request to request.
var modeWarnOnce sync.Once

// ApplyMode runs the pipeline on the enforced path in one fixed order: it reads the account's head-TTL
// gate, resolves the head-TTL pair, assembles the options (ModeOpts) and runs apply.BodyOpts. The
// host calls it once, so a second host gets the same order. It does not handle observe mode: the host
// decides that first (Observing) and never calls this function then. It logs one WARN per process
// when a Required hook of ModeInput is unset (ModeInput.Check); the request is not changed.
func ApplyMode(ctx context.Context, pipe *components.Pipeline, st store.Store, in ModeInput) apply.Result {
	modeWarnOnce.Do(func() { hostcheck.Warn("lifecycle.ModeInput", in.Check()) })
	return apply.BodyOpts(ctx, pipe, st, in.opts())
}

// opts is the option assembly of ApplyMode: the gate, then the head-TTL choice, then ModeOpts.
func (in ModeInput) opts() apply.Opts {
	headTTL1h, headTTLMinBytes := in.Cache.HeadTTL1h, in.Cache.HeadTTLGateBytes()
	if in.ResolveHeadTTL != nil {
		headTTL1h, headTTLMinBytes = in.ResolveHeadTTL(headTTL1h, headTTLMinBytes)
	}
	return ModeOpts(in.Request.Opts(), in.Bypass, in.SelfRates, in.RatesFor, in.ThreadOf,
		headTTL1h, headTTLMinBytes, in.Mode, in.PrefixAsk, in.CanSweepAtPing, in.OneHourFirst)
}
