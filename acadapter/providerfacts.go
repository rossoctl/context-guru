package acadapter

import (
	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/providerfacts"
	"github.com/rossoctl/accountant/host/wire"

	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// Provider classifies a bifrost ModelProvider into the wire dialect host/providerfacts keys its cache
// table by. This mapping is the context-guru-specific piece: the generic table knows only the
// dialect, not bifrost's provider type (providerfacts.go, "Classify stays with each host").
//
//   - A provider that honours cache_control breakpoints (Anthropic, Bedrock, BedrockMantle, Vertex,
//     per modelinfo.HonoursCacheControl) is the Anthropic dialect: explicit breakpoints, an exact TTL.
//   - OpenAI is the Chat/Responses dialect: a provider-managed cache with a documented minimum on
//     GPT-5.6+ and an unknown lifetime otherwise (host/providerfacts.For gates the model itself).
//   - Every other provider is Unknown.
//
// It uses modelinfo.HonoursCacheControl as the single source of truth for the breakpoint set, so it
// cannot drift from apply.CacheLifetime, which uses the same predicate.
func Provider(p bschemas.ModelProvider) providerfacts.Provider {
	switch {
	case modelinfo.HonoursCacheControl(p):
		return providerfacts.Anthropic
	case p == bschemas.OpenAI:
		return providerfacts.OpenAI
	default:
		return providerfacts.Unknown
	}
}

// For is host/providerfacts.For for a context-guru request: it classifies the bifrost provider and
// reads whether every raw cache_control mark of the forwarded body asks for the one-hour tier
// (wire.AllMarksAsk1h). It returns the TTL and Lifetime the entry's dialect promises, the base facts
// accrec.EntryFacts then folds a ping and the billed-tier correction into. It is the host/providerfacts
// replacement for the dialect part of apply.CacheLifetime.
//
// It does not apply a ping, a session floor or the billed-tier (BilledTTL) correction: those depend
// on context-guru's own stores and stay host-side, exactly as the generic table's doc requires.
func For(p bschemas.ModelProvider, model string, forwarded []byte) accountant.EntryFacts {
	return providerfacts.For(Provider(p), model, wire.AllMarksAsk1h(forwarded))
}
