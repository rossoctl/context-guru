package lifecycle

import (
	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/modes"
	"github.com/rossoctl/context-guru/thread"
)

// Request is what every call of the pipeline needs, however the host reaches it: the enforced
// request path, the off-path observation, and the /compact endpoint. One build of these fields
// keeps the three from drifting (they did once: /compact hard-coded the window as unknown).
type Request struct {
	Provider bschemas.ModelProvider
	API      string
	Body     []byte
	// Session is the host-supplied session id ("" means a content hash).
	Session string
	// RequestID is the host's id for the request ("" when it has none): apply.Opts.RequestID.
	RequestID string
	Tenant    string
	// Client is agent.Identify(headers), found once per request. A host with no headers passes the zero
	// Client, which gets the rules every client falls back to.
	Client agent.Client
	Models components.ModelSpec
	// Window and WindowExact are ResolveWindow's answer. CompactionPoint and
	// CompactionPointSource are ResolveCompactionPoint's, as Point.Tokens and Point.Source.
	Window                int
	WindowExact           bool
	CompactionPoint       int
	CompactionPointSource string
	// CompactionPointKind is Point.Kind().
	CompactionPointKind compactionpoint.Kind
	// CacheMode is "auto" | "on" | "off".
	CacheMode string
	Tracker   *modes.Tracker
}

// Opts is the part of apply.Opts all three callers share. A caller sets what is its own on the
// result: the bypass flag, the rate card, ThreadOf, the cache and keep-alive hooks, the mode.
func (q Request) Opts() apply.Opts {
	return apply.Opts{
		Provider: q.Provider, API: q.API, Body: q.Body, Session: q.Session, RequestID: q.RequestID, Tenant: q.Tenant, Client: q.Client,
		Models: q.Models, Window: q.Window, WindowExact: q.WindowExact, CacheMode: q.CacheMode,
		CompactionPoint: q.CompactionPoint, CompactionPointSource: q.CompactionPointSource,
		CompactionPointKind: q.CompactionPointKind,
		Tracker:             q.Tracker,
	}
}

// ModeOpts adds the fields applyMode's enforced path sets on top of Request.Opts: the bypass flag,
// the rate card, ThreadOf, the resolved head-TTL pair, the operating mode, and the PrefixAsk,
// CanSweepAtPing and OneHourFirst hooks. base is normally Request.Opts()'s result; headTTL1h and
// headTTLMinBytes are the host's own resolution (for context-guru, keeper.resolveHeadTTL) and are
// taken as already-resolved values because that resolution needs host state this package does not
// have. Pure: it only assigns fields, so a second host gets the same apply.Opts for the same
// inputs without copying the assembly by hand.
func ModeOpts(base apply.Opts, bypass bool, selfRates components.TokenRates,
	ratesFor func(model string) components.TokenRates, threadOf func(session string) thread.Result,
	headTTL1h bool, headTTLMinBytes int, mode components.Mode, prefixAsk components.PrefixAsker,
	canSweepAtPing func(session, thread string) bool,
	oneHourFirst func(session, threadID, model string, toolsDeclared bool) bool) apply.Opts {
	o := base
	o.Bypass, o.SelfRates, o.RatesFor, o.ThreadOf = bypass, selfRates, ratesFor, threadOf
	o.HeadTTL1h, o.HeadTTLMinBytes, o.Mode = headTTL1h, headTTLMinBytes, mode
	o.PrefixAsk = prefixAsk
	o.CanSweepAtPing = canSweepAtPing
	o.OneHourFirst = oneHourFirst
	return o
}
