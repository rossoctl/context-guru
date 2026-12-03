package compactionpoint

import (
	"sort"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// This file reads the HINT for Claude Code's server-set window (#1629, step 3 of the order).
// Every name here is a Claude Code signal, read from the Claude Code 2.1.334 bundle.
//
// WHAT THE CLIENT DOES (2.1.334, models with a native 1M window only). The effective window is
// W = min(model window, N). N is one of:
//
//   - the server flag tengu_glimmering_blanket: windows[<model>], else windows.default, accepted
//     only from 300,000 to 1,000,000. The client caches the flag in ~/.claude.json under
//     cachedGrowthBookFeatures. An empty object, or no "windows" key, means the server path gave
//     nothing.
//   - 400,000, hard-coded, when the client cannot use server flags: a provider other than
//     Anthropic's own (CLAUDE_CODE_USE_BEDROCK, _VERTEX, _FOUNDRY, _ANTHROPIC_AWS,
//     _ANTHROPIC_GOOGLE_CLOUD, _MANTLE, _GATEWAY), CLAUDE_CODE_DISABLE_FEATURE_FLAGS or
//     DISABLE_GROWTHBOOK.
//
// FALLBACK. No file, a file over 4 MiB, bad JSON, a value out of range or an unknown env: the hint
// says nothing about the flag, and N is 400,000 (the assumption). A hint never lowers a point
// below what the assumption gives, and it never replaces a setting the user made.
//
// THE ENV IS THE PROXY'S OWN. The host passes its own environment, not the environment of the
// Claude Code process. They match when the plugin starts the proxy from the user's shell. When
// they differ, N can be wrong. A session that grows past the assumed point raises it (raise.go).

const (
	// FlagName is the cached server flag (Claude Code 2.1.334 bundle).
	FlagName = "tengu_glimmering_blanket"
	// DefaultN is the client's hard-coded N without server flags.
	DefaultN = 400_000
	// minN and maxN bound an accepted flag value (the client's own bounds).
	minN = 300_000
	maxN = 1_000_000
	// maxFlagModels bounds the number of per-model entries kept.
	maxFlagModels = 16
)

// serverFlagsOffEnv are the env vars that stop the client from using server flags.
var serverFlagsOffEnv = []string{
	"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
	"CLAUDE_CODE_USE_ANTHROPIC_AWS", "CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD",
	"CLAUDE_CODE_USE_MANTLE", "CLAUDE_CODE_USE_GATEWAY",
	"CLAUDE_CODE_DISABLE_FEATURE_FLAGS", "DISABLE_GROWTHBOOK",
}

// noServerFlags is true when any of the env vars above is set to a true value.
func noServerFlags(getenv func(string) string) bool {
	for _, k := range serverFlagsOffEnv {
		if truthy(getenv(k)) {
			return true
		}
	}
	return false
}

// applyFlag keeps the valid per-model windows of the cached flag from ~/.claude.json.
func (c *ClaudeCode) applyFlag(b []byte) {
	ws := gjson.GetBytes(b, "cachedGrowthBookFeatures."+FlagName+".windows")
	if !ws.IsObject() {
		return
	}
	// At most maxFlagModels entries are kept: the first ones in key order, so the subset is the same on every run.
	all := map[string]int{}
	var keys []string
	ws.ForEach(func(k, v gjson.Result) bool {
		n := v.Int()
		if v.Type != gjson.Number || float64(n) != v.Float() || n < minN || n > maxN || len(k.String()) > 64 {
			return true
		}
		all[k.String()] = int(n)
		keys = append(keys, k.String())
		return true
	})
	sort.Strings(keys)
	got := map[string]int{}
	for _, k := range keys {
		if len(got) >= maxFlagModels {
			break
		}
		got[k] = all[k]
	}
	if len(got) > 0 {
		c.FlagWindows = got
	}
}

// Hint is what the cached flag and the env say about N for one model.
type Hint struct {
	// N is the window cap the client most likely uses, in tokens.
	N int
	// FromFlag is true when N is a valid value of the cached server flag. False means the
	// hard-coded 400,000 (no server flags, or the flag gave nothing for this model).
	FromFlag bool
	// NoServerFlags is true when an env var stops the client from using server flags.
	NoServerFlags bool
}

// Hint gives N for model. It never fails: with nothing to read it gives DefaultN.
func (c ClaudeCode) Hint(model string) Hint {
	if c.NoServerFlags {
		return Hint{N: DefaultN, NoServerFlags: true}
	}
	id := modelinfo.NormalizeID(model)
	best, bestLen := 0, 0
	for name, n := range c.FlagWindows {
		k := modelinfo.NormalizeID(name)
		if name != "default" && k != "" && len(k) > bestLen && strings.Contains(id, k) {
			best, bestLen = n, len(k)
		}
	}
	if best == 0 {
		best = c.FlagWindows["default"]
	}
	if best >= minN && best <= maxN {
		return Hint{N: best, FromFlag: true}
	}
	return Hint{N: DefaultN}
}
