package modelinfo

import (
	"strings"
	"time"
)

// The GPT-5.6+ minimum is refreshed by a cache read. Keep-alive leaves two
// minutes for scheduling and upstream latency before that guarantee ends.
const (
	OpenAIMinimumCacheTTL      = 30 * time.Minute
	OpenAIDefaultKeepAliveIdle = OpenAIMinimumCacheTTL - 2*time.Minute
)

// The provider's cache lifetimes. They run from the START of the previous request. Every cap on a
// ping time reads these two. They are the SAME two values as AnthropicCacheTTL5m and AnthropicCacheTTL1h
// (cachelifetime.go), the one place they are written: these names only stay for the callers that read them
// as a cap on a ping time (#1350).
const (
	AnthropicCacheLifetime5m = AnthropicCacheTTL5m
	AnthropicCacheLifetime1h = AnthropicCacheTTL1h
)

// The Anthropic one-hour tier. This is the ONE place the one-hour ping time lives: 59 minutes
// after the previous request STARTED, one minute inside the lifetime, and one ping. Tune it here.
// The five-minute pair (240 s, 2 pings) stays in config.
const (
	AnthropicDefaultKeepAliveIdle1h     = 59 * time.Minute
	AnthropicDefaultKeepAliveMaxPings1h = 1
	// AnthropicMaxKeepAliveMaxPings1h caps K for a 1-hour thread. The credential hold is
	// (K+1) x 59 min, so 3 bounds it at 236 min; it matches the manager-strategy band.
	AnthropicMaxKeepAliveMaxPings1h = 3
)

// OpenAI30MinuteCache is the shared provider/model gate for the GPT-5.6+
// automatic-cache guarantee. Route-specific callers may impose further limits.
func OpenAI30MinuteCache(provider, model string) bool {
	return provider == "openai" && GPT56OrLater(model)
}

// CacheWriteFracFor is the cache-CREATION rate as a multiple of the fresh input rate,
// for a model whose price feed does not state one.
//
// It exists because a single fabricated multiple was applied to every model on earth.
// `1.25x input` applies to Anthropic and GPT-5.6 or later. Earlier OpenAI models and
// Gemini do not charge a per-token cache-write premium.
//
// Why that mattered even though those providers never report cache_write: Event.Price uses
// CacheWrite for cost_usd, where a zero cache_write count makes the rate irrelevant. The legacy
// per-component savings rule (Event.ComponentSavedUSD, removed in context-guru#1123) used it the
// other way, to price SAVED tokens whose count was our own and whose rate was applied regardless
// of what the request billed — so the fabricated premium reached the savings figure on traffic
// that could never have paid it. That caller is gone; this function's rate still prices cost_usd.
//
// Unknown families get 1.0 rather than 1.25: for a SAVINGS number the direction that does
// not invent value is the safe one. A feed that states a real rate never reaches this function.
func CacheWriteFracFor(model string) float64 {
	if chargesCacheWritePremium(model) {
		return AnthropicCacheWrite5mFrac
	}
	return 1.0
}

// The Anthropic family's published cache multiples of the fresh input rate. This is the ONE place
// they are written. kvcache, dash, components/offload, cheapmodel and proxy all read them.
const (
	// AnthropicCacheReadFrac is the standard cache-READ multiple. Four models have a lower one:
	// see CacheReadFracFor. Use that function when the model is known.
	AnthropicCacheReadFrac = 0.1
	// AnthropicCacheReadFracOpusSonnet55 is the cache-READ multiple of Claude Opus 5.5 and
	// Claude Sonnet 5.5.
	AnthropicCacheReadFracOpusSonnet55 = 0.05
	// AnthropicCacheReadFracFableMythos51 is the cache-READ multiple of Claude Fable 5.1 and
	// Claude Mythos 5.1.
	AnthropicCacheReadFracFableMythos51 = 0.025
	// AnthropicCacheWrite5mFrac is the 5-minute cache-WRITE multiple.
	AnthropicCacheWrite5mFrac = 1.25
	// AnthropicCacheWrite1hFrac is the 1-hour cache-WRITE multiple. It is taken from the fresh
	// input rate, not from the 5-minute write rate, because that is how the provider documents it.
	AnthropicCacheWrite1hFrac = 2.0
)

// CacheReadFracFor is the cache-READ rate as a multiple of the fresh input rate, for a model
// whose price feed does not state one.
//
// Source: the official pricing page, https://platform.claude.com/docs/en/about-claude/pricing
// ("Prompt caching" table and footnotes), read 2026-11-02. A cache read costs 0.1x base input.
// Exceptions: 0.025x on Claude Fable 5.1 and Claude Mythos 5.1; 0.05x on Claude Opus 5.5 and
// Claude Sonnet 5.5. "All other models use the standard 0.1x multiplier." Fable 5, Mythos 5,
// Opus 5, Sonnet 5 and Haiku 5.5 stay at 0.1x. Cache WRITE multiples do not change by model.
//
// The match is on tier AND version. "claude-opus-5" is a prefix of "claude-opus-5-5", so a
// prefix test would give Opus 5 the Opus 5.5 rate. The version must be the whole "5-5" or "5.5",
// not the start of a longer number, so a date suffix such as "claude-opus-5-20260101" stays 0.1x.
// Vendor prefixes ("aws/", "us.anthropic.") and the "[1m]" suffix do not change the answer.
// Every other model, including every non-Anthropic one, gets AnthropicCacheReadFrac.
func CacheReadFracFor(model string) float64 {
	full, _ := Normalize(model)
	for _, t := range [...]struct {
		tier         string
		major, minor int
		frac         float64
	}{
		{"fable", 5, 1, AnthropicCacheReadFracFableMythos51},
		{"mythos", 5, 1, AnthropicCacheReadFracFableMythos51},
		{"opus", 5, 5, AnthropicCacheReadFracOpusSonnet55},
		{"sonnet", 5, 5, AnthropicCacheReadFracOpusSonnet55},
	} {
		if maj, min, ok := tierVersion(full, t.tier); ok && maj == t.major && min == t.minor {
			return t.frac
		}
	}
	return AnthropicCacheReadFrac
}

// IsTierVersion reports whether the model is the given tier at exactly major.minor, such as opus 5.5.
// The match is on the whole version, as CacheReadFracFor reads it: "claude-opus-5" is not 5.5, a
// date suffix does not change the answer, and vendor prefixes and "[1m]" are ignored. The
// separator may be '-', '.' or '_'.
func IsTierVersion(model, tier string, major, minor int) bool {
	full, _ := Normalize(model)
	maj, min, ok := tierVersion(full, tier)
	return ok && maj == major && min == minor
}

// tierVersion reads the "<major><sep><minor>" that follows a tier word in a normalized id.
// The separator is '-', '.' or '_'. It reports ok=false when the word is missing or no version
// follows. A missing minor reads as -1, so "claude-opus-5" is (5, -1), never (5, 5).
func tierVersion(full, tier string) (major, minor int, ok bool) {
	i := strings.LastIndex(full, tier)
	if i < 0 {
		return 0, 0, false
	}
	rest := full[i+len(tier):]
	if rest == "" || !isVersionSep(rest[0]) {
		return 0, 0, false
	}
	rest = rest[1:]
	major, rest, ok = leadingInt(rest)
	if !ok {
		return 0, 0, false
	}
	if rest == "" || !isVersionSep(rest[0]) {
		return major, -1, true
	}
	minor, _, ok = leadingInt(rest[1:])
	if !ok {
		return major, -1, true
	}
	return major, minor, true
}

func isVersionSep(c byte) bool { return c == '-' || c == '.' || c == '_' }

// leadingInt parses the run of digits at the start of s.
func leadingInt(s string) (n int, rest string, ok bool) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' && i < 9 {
		n = n*10 + int(s[i]-'0')
		i++
	}
	return n, s[i:], i > 0
}

// chargesCacheWritePremium reports whether this model bills a per-token surcharge
// to create a prompt-cache entry.
func chargesCacheWritePremium(model string) bool {
	// Bedrock and Vertex ids carry a vendor prefix ("aws/claude-opus-5",
	// "anthropic.claude-3-5-sonnet"), so IsClaude matches on the substring, not a prefix.
	return IsClaude(model) || GPT56OrLater(model)
}

// GPT56OrLater reports whether an OpenAI GPT model uses the GPT-5.6+ cache rules.
// Routed model IDs (for example, azure/gpt-5.6-luna) are supported.
func GPT56OrLater(model string) bool { return gptAtLeast(model, 6) }

// gptAtLeast reports whether an OpenAI GPT model is version 5.minMinor or later: a later major
// version always counts, and version 5 needs a minor number. The final "gpt-" token is the model
// the request selects, because a routing prefix may itself contain an older GPT name. This is the
// ONE parser of the GPT version.
func gptAtLeast(model string, minMinor int) bool {
	model = strings.ToLower(model)
	i := strings.LastIndex(model, "gpt-")
	if i < 0 {
		return false
	}
	major, rest, ok := leadingInt(model[i+4:])
	if !ok {
		return false
	}
	if major != 5 {
		return major > 5
	}
	if rest == "" || rest[0] != '.' {
		return false
	}
	minor, _, ok := leadingInt(rest[1:])
	return ok && minor >= minMinor
}
