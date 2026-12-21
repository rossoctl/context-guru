package accrec

import (
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/record"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/thread"
)

// ThreadID maps the primary thread to "main", the library's name for it.
func ThreadID(id string) string {
	if id == thread.Primary {
		return "main"
	}
	return id
}

// PingLookup reads the ping facts a thread's next request takes. A nil store has none.
type PingLookup interface {
	Peek(key string) (accountant.PingFacts, bool)
}

// BaseTTL and OneHourTTL are the two Anthropic lifetimes, from the one table (modelinfo). The proxy reads
// them here and writes no duration of its own (#1350).
const (
	BaseTTL    = modelinfo.AnthropicCacheTTL5m
	OneHourTTL = modelinfo.AnthropicCacheTTL1h
)

// EntryFacts builds the facts the library needs about the entry this request wrote. A keep-alive
// ping for the thread since its last request is read from pings (nil = none; the capture drops it
// once the request is priced) and supplies
// LastPing, PingWindow and the ping's usage. PingRead stays nil: the keeper replays the previous
// request's forwarded body, so the library derives the extent the ping read from its usage
// (accountant design §5.2).
//
// The Lifetime kind comes from apply.CacheLifetime, the same rule the cold gate uses: an exact expiry
// for a provider with explicit breakpoints, a minimum for OpenAI's 30-minute entries, else unknown.
// An unknown lifetime cannot prove an expiry, so the library would never rescue after a gap past
// the TTL (design §5.2). The TTL is 1h only when EVERY breakpoint of the forwarded body asks for it,
// as the keeper decides: a 1h head over a 5m tail leaves a tail that expires in five minutes. The
// keeper also needs the billed tier, which is known only after the response. These facts are written
// before it, so they hold the ASKED tier. BilledTTL corrects it once the usage arrives, before the
// library prices the request (context-guru#919).
func EntryFacts(provider bschemas.ModelProvider, model string, forwarded []byte, pings PingLookup,
	session string, t accountant.Thread) accountant.EntryFacts {
	facts := accountant.EntryFacts{TTL: BaseTTL, Lifetime: accountant.LifetimeUnknown}
	// The kind comes from the cold gate's rule. The duration is taken again with the keeper's tier
	// (every breakpoint asks 1h): apply.CacheLifetime lengthens it for a single 1h ask.
	switch ttl, kind := apply.CacheLifetime(provider, model, forwarded); kind {
	case apply.CacheLifetimeExact:
		facts.TTL, facts.Lifetime = apply.EntryLifetime(apply.CacheFacts{Provider: provider, Model: model,
			LastOneHour: apply.AllBreakpointsAskExtendedTTL(forwarded)}),
			accountant.LifetimeExact
	case apply.CacheLifetimeMinimum:
		facts.TTL, facts.Lifetime = ttl, accountant.LifetimeMinimum
	}
	if pings != nil {
		if pf, ok := pings.Peek(record.PingKey(session, t.ID)); ok {
			pf.Apply(&facts)
		}
	}
	return facts
}

// BilledTTL decides the entry TTL after the response, when a gateway billed a lower tier than the request asked for
// (1h). The rule is the accountant's (record.BilledTTL); this is its host name. It reports lower=true when the caller
// must set the facts' TTL to 5 minutes and lower the TTL of every 1h breakpoint with it. key is the thread's PingKey.
func BilledTTL(tiers *record.TierStore, key string, f accountant.EntryFacts, cacheWrite, cacheWrite1h int64, at time.Time) (lower bool) {
	return record.BilledTTL(tiers, key, f, cacheWrite, cacheWrite1h, at)
}
