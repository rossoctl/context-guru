// Package modelinfo resolves a model's context window (max input tokens) and per-token price,
// so context-guru's triggers can scale with the model rather than hard-coding thresholds. It does
// no I/O itself: Resolver, Pricer, Static, Table and Chain are pure lookups. The dynamic source —
// LiteLLM's community-maintained model_prices_and_context_window.json, fetched once and cached —
// is internal/modelinfo/litellm, a host-side sibling package: a host (proxy, cmd/) builds a
// litellm.LiteLLM and composes it into a Chain alongside this package's own Static fallback.
//
// Every lookup fails OPEN: an unknown model returns ok=false and callers fall back to absolute
// thresholds.
//
// READ THAT CAREFULLY, because an earlier version of this comment claimed more than the package
// delivers. "Any error just leaves the window unknown" is true of a single resolver in isolation
// and false of the chain it is normally used in: a Chain{litellm.LiteLLM, DefaultStatic()} answers
// an unreachable document from the embedded table, so a failed fetch does not produce "unknown",
// it produces a confident and possibly very wrong number. Callers that have been GIVEN an
// authoritative document — an explicit MODEL_INFO_URL — must not be silently answered from the
// fallback table; see modelWindows in cmd/context-guru-proxy, which probes such a URL at startup
// and refuses to run rather than guess past it.
package modelinfo

import (
	"context"
	"strings"
)

// Resolver returns a model's context window in tokens. ok=false means "unknown".
type Resolver interface {
	Window(ctx context.Context, model string) (tokens int, ok bool)
}

// ExactResolver is the optional capability a Resolver implements to say whether the window it
// returned is a MEASURED figure for that model or a GUESS — and it exists because the two are
// not interchangeable for every caller.
//
// DefaultStatic answers by substring with a `{"claude", 200000}` catch-all, so a 1M-window model
// it has no entry for comes back as 200,000 with ok=true. That is a fine floor for a caller that
// only wants "don't act on a tiny output" — a too-small window there merely raises a floor. It is
// NOT fine for a caller deciding "is this transcript 90% full", where a 5x-low window fires the
// decision five times too early. Such a caller must be able to tell the two apart, and ok=true
// cannot tell it.
//
// A Resolver that does NOT implement this is treated as inexact by Chain, deliberately: a new
// source has to say it is authoritative, because the failure of forgetting is silent and the
// failure of declaring wrongly is not.
type ExactResolver interface {
	WindowExact(ctx context.Context, model string) (tokens int, exact, ok bool)
}

// Exact reports a window plus whether it is measured rather than guessed, for any Resolver.
// A resolver without the capability answers exact=false.
func Exact(r Resolver, ctx context.Context, model string) (tokens int, exact, ok bool) {
	if r == nil {
		return 0, false, false
	}
	if er, hasCap := r.(ExactResolver); hasCap {
		return er.WindowExact(ctx, model)
	}
	w, found := r.Window(ctx, model)
	return w, false, found
}

// USD is the unit of every price that does not name one: the public map, the built-in table, and a
// price file without a currency key.
const USD = "USD"

// Price is a model's per-token rates, in the four tiers a prompt-caching provider bills. The rates
// are in Unit(): US dollars, unless the operator's price file names another unit. Zero rates mean "unknown" — a caller must treat a Price it did
// not get an ok=true for as "no pricing", never as free.
type Price struct {
	Input      float64 `json:"input"`       // fresh (uncached) input per token
	Output     float64 `json:"output"`      // completion per token
	CacheRead  float64 `json:"cache_read"`  // cache-hit input per token
	CacheWrite float64 `json:"cache_write"` // cache-creation input per token

	// The operator's multiples of Input for a tier the entry leaves blank. 0 means the operator
	// set none, so the model decides (see CacheReadFor). They are not part of the wire form.
	ReadFrac    float64 `json:"-"`
	WriteFrac   float64 `json:"-"`
	Write1hFrac float64 `json:"-"`
	// Currency is the unit of the rates, from the price file's currency key. Empty means USD (see
	// Unit). Not part of the wire form, so a price's JSON does not change.
	Currency string `json:"-"`

	// CacheReadFallback is set when Resolved filled the cache-read rate from a fallback rate: no
	// source stated it, the operator set no multiple, and the model is not a Claude model, so
	// CacheReadFracFor's Anthropic multiple is a guess (#1248). FallbackCost prices it. Not part
	// of the wire form.
	//
	// The read tier is the only one that can be a fallback. The 5-minute write multiple is a rule
	// per family that CacheWriteFracFor documents (1.25x where a premium is charged, else 1.0x, no
	// premium), and the operator Table applies the same rule. The 1-hour tier is billed only by
	// Claude models, which use their published multiples.
	CacheReadFallback bool `json:"-"`

	// Tiers hold the rates a request bills above a prompt size (see PriceTier and At). Empty means
	// one flat rate. A zero entry is unused. A fixed array, so Price stays comparable with ==.
	// Not part of the wire form, so a price's JSON does not change.
	Tiers [MaxTiers]PriceTier `json:"-"`
}

// CacheReadFor is the cache-READ rate per token for a model. This is the ONE place the rule lives.
// In order: a rate the entry states, then the operator's ReadFrac, then CacheReadFracFor(model).
func (p Price) CacheReadFor(model string) float64 {
	if p.CacheRead > 0 {
		return p.CacheRead
	}
	if p.ReadFrac > 0 {
		return p.Input * p.ReadFrac
	}
	return p.Input * CacheReadFracFor(model)
}

// CacheWrite5mFor is the 5-minute cache-WRITE rate per token for a model. Same order as
// CacheReadFor: stated rate, then the operator's WriteFrac, then CacheWriteFracFor(model).
func (p Price) CacheWrite5mFor(model string) float64 {
	if p.CacheWrite > 0 {
		return p.CacheWrite
	}
	if p.WriteFrac > 0 {
		return p.Input * p.WriteFrac
	}
	return p.Input * CacheWriteFracFor(model)
}

// CacheWrite1hFor is the 1-hour cache-WRITE rate per token. No gateway states it, so it is always
// derived: the operator's Write1hFrac, else AnthropicCacheWrite1hFrac, times the fresh input rate.
// The operator's rate is never below the 5-minute rate, so every path that prices a 1-hour write
// gets the same number.
func (p Price) CacheWrite1hFor(model string) float64 {
	if p.Write1hFrac > 0 {
		return max(p.Input*p.Write1hFrac, p.CacheWrite5mFor(model))
	}
	return p.Input * AnthropicCacheWrite1hFrac
}

// Resolved returns the price with both cache tiers filled for the model and their multiples
// cleared. A price source calls it once the model is known. Callers then read the fields.
// Write1hFrac stays: no field states the 1-hour rate, so CacheWrite1h still needs it.
//
// It also marks a cache-read rate it filled from a fallback rate (see CacheReadFallback). A second
// call sees the filled rate as stated, so it keeps the mark of the first call and never clears it.
func (p Price) Resolved(model string) Price {
	p.CacheReadFallback = p.CacheReadFallback || (!IsClaude(model) && p.CacheRead <= 0 && p.ReadFrac <= 0)
	p.CacheRead, p.CacheWrite = p.CacheReadFor(model), p.CacheWrite5mFor(model)
	p.ReadFrac, p.WriteFrac = 0, 0
	return p
}

// FallbackCost is the part of Cost that a fallback rate priced: the cache reads, when Resolved
// marked that rate. It is 0 for a price with no mark, and never below 0 (a feed can state a
// negative rate, which litellm keeps as it is).
func (p Price) FallbackCost(cacheRead int64) float64 {
	if !p.CacheReadFallback || cacheRead <= 0 || p.CacheRead <= 0 {
		return 0
	}
	return float64(float64(cacheRead) * p.CacheRead) // rounded on its own, as in Cost
}

// Cost prices one request's four token tiers in USD.
func (p Price) Cost(fresh, cacheRead, cacheWrite, output int64) float64 {
	// Each product is rounded on its own (an explicit float64 conversion), so no platform fuses a
	// multiply and an add (FMA, as on arm64). Every platform then gives the same bits (#1128).
	return float64(float64(fresh)*p.Input) + float64(float64(cacheRead)*p.CacheRead) +
		float64(float64(cacheWrite)*p.CacheWrite) + float64(float64(output)*p.Output)
}

// CacheWrite1hPremium is what a token written at the 1-hour tier costs on top of the 5-minute
// write rate: CacheWrite1h minus CacheWrite, never below zero. It is the one place the premium is
// taken, so every figure that prices a 1-hour write adds the same amount.
func (p Price) CacheWrite1hPremium() float64 {
	if premium := p.CacheWrite1h() - p.CacheWrite; premium > 0 {
		return premium
	}
	return 0
}

// CacheWrite1h is the per-token rate of a ONE-HOUR cache write. No gateway publishes it, so it is
// always derived. See CacheWrite1hFor.
func (p Price) CacheWrite1h() float64 { return p.CacheWrite1hFor("") }

// Zero reports whether no rate at all is known (so a cost figure would be a lie).
func (p Price) Zero() bool {
	return p.Input == 0 && p.Output == 0 && p.CacheRead == 0 && p.CacheWrite == 0
}

// Pricer resolves a model's per-token rates. ok=false means "unknown"; callers
// must then report cost as unavailable rather than zero.
type Pricer interface {
	Price(ctx context.Context, model string) (Price, bool)
}

// SourcedPricer is the optional capability a Pricer implements to say where its rates came from —
// events.md §6.7's cost.provenance: "authoritative" (an operator-named document, e.g. an explicit
// MODEL_INFO_URL), "configured" (an operator's own price list, e.g. a Table loaded from
// MODEL_PRICES), "discovered" (the public LiteLLM community catalog, no operator override) or
// "bundled" (shipped with the binary — no Pricer answers this today; DefaultStatic only resolves
// windows, never prices). A Pricer without this capability answers "" (E4: absent is unknown, not
// a guess), the same shape as WindowExact/CompactionPoint below.
type SourcedPricer interface {
	PriceProvenance() string
}

// Provenance reports p's own cost.provenance value (see SourcedPricer), or "" when p has no
// opinion.
func Provenance(p Pricer) string {
	if sp, ok := p.(SourcedPricer); ok {
		return sp.PriceProvenance()
	}
	return ""
}

// PriceSourced is Price plus the provenance of whichever element actually answered: p's own
// Provenance when p answers directly, or the winning element's when p is a Chain (so a caller
// does not have to know or assert the concrete type of the host's own configured Pricer).
func PriceSourced(p Pricer, ctx context.Context, model string) (Price, string, bool) {
	if ch, ok := p.(Chain); ok {
		return ch.PriceSourced(ctx, model)
	}
	pr, found := p.Price(ctx, model)
	if !found {
		return Price{}, "", false
	}
	return pr, Provenance(p), true
}

// normalize lowercases a model id, strips a provider prefix, and strips a trailing bracketed
// variant suffix, so gateway route names (aws/claude-sonnet-5, anthropic/…, bedrock/…,
// us.anthropic.…, aws/claude-opus-5[1m]) match the keys LiteLLM uses. Returns the full normalized
// id and its last path segment.
//
// THE BRACKETED SUFFIX IS THE CONTEXT-LENGTH VARIANT, and not stripping it made every lookup for
// such an id miss the map entirely. The consequences ran in two directions, both bad:
//
//   - The chain fell through to DefaultStatic, whose answer is never exact. Trigger.FracResolvable
//     requires CtxWindowExact, and summarize ships min_request_frac: 0.9 — so on any id carrying a
//     suffix the fraction gate could never fire, silently, which looks exactly like a gate that is
//     working.
//   - DefaultStatic's substring table answered 200,000 for `claude-opus-5[1m]` against a real
//     1,000,000. exact=false keeps the trigger from acting on that, but OutputFloor, IsHuge and
//     extract_llm's fraction all read the non-exact Window(), where five times too low is only safe
//     in one direction.
//
// Found by a review, which then corrected itself twice about the reach: the gateway on the box it
// tested refuses these ids with a model-authorization error, and the client demonstrably works on
// that key with the un-suffixed name, so what the request body actually carries in `model` — the
// only field this reads — was never observed. So this is DEFENSIVE: the defect is real and the fix
// is right, with no demonstrated production impact. An operator can also work around it with a
// trailing `*` in a MODEL_PRICES entry.
//
// Stripped from BOTH return values, and only when the suffix closes at the very end: `[` inside a
// key would be part of the name rather than a variant marker, and a half-open bracket is a
// malformed id this must not silently rewrite.
// NormalizeID is normalize's exported half: the full normalized id, for a caller outside this
// package that needs to match a model against a table of its own and must not re-implement the
// prefix and variant-suffix rules. dash's per-model client-ceiling table is the caller.
//
// One implementation, because two would drift: this package already learned that the hard way when
// the bracketed `[1m]` suffix went unstripped and every lookup for such an id silently missed.
func NormalizeID(model string) string {
	full, _ := Normalize(model)
	return full
}

// Normalize lowercases a model id, strips a provider prefix for the tail form, and strips a
// trailing bracketed variant suffix (see stripVariant), returning both the full normalized id and
// its last path segment. Exported for internal/modelinfo/litellm, which matches against both the
// same way this package's own LiteLLM resolver used to.
func Normalize(model string) (full, tail string) {
	full = stripVariant(strings.ToLower(strings.TrimSpace(model)))
	tail = full
	if i := strings.LastIndexAny(tail, "/"); i >= 0 {
		tail = tail[i+1:]
	}
	return full, tail
}

// stripVariant removes a single trailing "[...]" suffix, e.g. claude-opus-5[1m] -> claude-opus-5.
// Leaves anything else untouched, including an id with no suffix, an unterminated bracket, and an
// id that is nothing but a bracketed group.
func stripVariant(id string) string {
	if !strings.HasSuffix(id, "]") {
		return id
	}
	i := strings.LastIndexByte(id, '[')
	if i <= 0 { // no opener, or the whole id is the group — not a variant suffix
		return id
	}
	return id[:i]
}

// Static is a tiny last-resort table keyed by substring. Used only when a dynamic
// source is unavailable. Deliberately small — it is a floor, not a registry.
type Static struct{ table []staticEntry }

type staticEntry struct {
	substr string
	window int
}

// DefaultStatic covers the common families with conservative windows.
//
// THE 1M CLAUDE FAMILIES ARE LISTED EXPLICITLY, and they had to be. The table used to carry
// `{"claude-sonnet-5", 1000000}, {"claude-opus-4", 200000}, {"claude", 200000}` — so every Opus 4.6
// and newer, Fable 5.1, Sonnet 4.6 and Opus 5 fell through to the 200,000 catch-all against a
// published 1,000,000. Five times low, with ok=true, so no caller ever saw "unknown"; they saw a
// confident wrong number. That is issue #233, and its live consumer was ExtractLLM.inputLimit, which
// reads this table directly when `model.model` is pinned in config: a 5x-low budget means large tool
// outputs are judged not to fit and are silently skipped, on exactly the long-context models the
// component exists for.
//
// The windows here follow what LiteLLM publishes, which is also the resolver that answers ahead of
// this table whenever the map is reachable. This is the floor for when it is not.
//
// IT IS STILL NEVER EXACT — see WindowExact. A caller deciding "is this transcript 90% full" must
// refuse a figure from this table however right it looks, because being right about today's model
// list is not the same as being authoritative about tomorrow's.
func DefaultStatic() Static {
	return Static{table: []staticEntry{
		// The 1M Claude families, most specific first for readability — though the lookup no longer
		// depends on order, see Window.
		{"claude-opus-5", 1000000},
		{"claude-sonnet-5", 1000000},
		{"claude-fable-5", 1000000},
		{"claude-opus-4-8", 1000000},
		{"claude-opus-4-7", 1000000},
		{"claude-opus-4-6", 1000000},
		{"claude-sonnet-4-6", 1000000},
		// 200K Claude families. haiku-4-5 is stated rather than left to the catch-all so that the
		// test which pins every shipped id has something to point at, and so a future haiku with a
		// different window fails that test instead of inheriting this one.
		{"claude-haiku-4-5", 200000},
		{"claude-opus-4", 200000},
		{"claude-sonnet-4", 200000},
		{"claude", 200000},
		{"gpt-5", 400000}, {"gpt-4o", 128000}, {"gpt-4", 128000}, {"o1", 200000}, {"o3", 200000},
		{"gemini-2", 1000000}, {"gemini", 1000000}, {"llama", 128000}, {"mistral", 32000},
	}}
}

// WindowExact: NEVER exact, and adding correct entries for today's models does not change that.
// Every answer here is a substring match against a deliberately tiny table ending in a
// `{"claude", 200000}` catch-all, so a model with no entry of its own still gets its family's floor
// rather than its own window. A floor is what this table is for; a fill percentage is not something
// it can answer, and the difference between "right about the models I listed" and "authoritative"
// is exactly what exact=false encodes.
func (s Static) WindowExact(ctx context.Context, model string) (int, bool, bool) {
	w, ok := s.Window(ctx, model)
	return w, false, ok
}

// Window resolves by LONGEST matching substring, not by first match.
//
// It used to be first-match-wins with a comment asking the reader to keep the table "most-specific
// first". That made correctness depend on nobody ever appending in the wrong place — and a table
// whose invariant is a comment is a table that gets appended to in the wrong place. Adding
// `{"claude-opus-5", 1000000}` after the `{"claude", 200000}` catch-all would have been a one-line
// change that silently did nothing.
//
// Longest-match makes the order cosmetic: `claude-opus-4-8` beats `claude-opus-4` beats `claude`
// because it is longer, wherever each sits in the slice.
func (s Static) Window(_ context.Context, model string) (int, bool) {
	m := strings.ToLower(model)
	best, longest := 0, 0
	for _, e := range s.table {
		if len(e.substr) > longest && strings.Contains(m, e.substr) {
			best, longest = e.window, len(e.substr)
		}
	}
	if longest == 0 {
		return 0, false
	}
	return best, true
}

// Chain tries each resolver in order; the first ok wins.
type Chain []Resolver

// Unresolved forwards the question to whichever element can answer it, so a caller holding a Chain —
// which is what the proxy is given — can still find out that the operator's document never loaded. A
// Chain whose live resolver is failing still ANSWERS every window lookup, from the fallback table
// behind it, which is exactly why this has to be askable through the Chain and not only on the element.
func (c Chain) Unresolved() (error, int) {
	for _, r := range c {
		if u, ok := r.(interface{ Unresolved() (error, int) }); ok {
			if err, n := u.Unresolved(); n > 0 {
				return err, n
			}
		}
	}
	return nil, 0
}

func (c Chain) Window(ctx context.Context, model string) (int, bool) {
	for _, r := range c {
		if w, ok := r.Window(ctx, model); ok {
			return w, true
		}
	}
	return 0, false
}

// WindowExact resolves as Window does and reports whether the link that ANSWERED considers its
// figure measured. First ok still wins — the exactness of a later link is irrelevant, because a
// later link was never consulted.
func (c Chain) WindowExact(ctx context.Context, model string) (int, bool, bool) {
	for _, r := range c {
		if w, exact, ok := Exact(r, ctx, model); ok {
			return w, exact, true
		}
	}
	return 0, false, false
}

// CompactionPoint resolves an operator-stated compaction point (billed input tokens). The first link that
// states one wins. Links that cannot state one are skipped.
func (c Chain) CompactionPoint(ctx context.Context, model string) (int, bool) {
	for _, r := range c {
		if cp, ok := r.(interface {
			CompactionPoint(context.Context, string) (int, bool)
		}); ok {
			if n, found := cp.CompactionPoint(ctx, model); found {
				return n, true
			}
		}
	}
	return 0, false
}

// OperatorCompactionPoint asks a resolver for the operator's stated compaction point (billed input tokens).
// ok=false when the resolver cannot state one or states none. The capability is optional, as WindowExact is.
func OperatorCompactionPoint(r Resolver, ctx context.Context, model string) (int, bool) {
	cp, has := r.(interface {
		CompactionPoint(context.Context, string) (int, bool)
	})
	if !has {
		return 0, false
	}
	return cp.CompactionPoint(ctx, model)
}

// Price tries each element that can price a model; the first ok wins. Elements
// that only resolve windows are skipped, so a Chain{LiteLLM, Static} prices from
// LiteLLM and reports unknown when it has not loaded.
func (c Chain) Price(ctx context.Context, model string) (Price, bool) {
	for _, r := range c {
		if p, ok := r.(Pricer); ok {
			if pr, found := p.Price(ctx, model); found {
				return pr, true
			}
		}
	}
	return Price{}, false
}

// PriceSourced is Price plus the answering element's own Provenance, so a caller does not have to
// re-run the lookup against each element separately to learn which one answered.
func (c Chain) PriceSourced(ctx context.Context, model string) (Price, string, bool) {
	for _, r := range c {
		if p, ok := r.(Pricer); ok {
			if pr, found := p.Price(ctx, model); found {
				return pr, Provenance(p), true
			}
		}
	}
	return Price{}, "", false
}

// Unit is the currency of the price's rates. A Price that names none is in US dollars.
func (p Price) Unit() string {
	if p.Currency == "" {
		return USD
	}
	return p.Currency
}
