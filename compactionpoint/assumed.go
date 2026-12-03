package compactionpoint

import (
	"strings"

	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// This file is step 4 of the order in #1629: the ASSUMPTION. It runs after the user's own setting
// (ClaudeCode.Resolve) and after any learned value, and before the old table.
//
// THE RULE (Claude Code 2.1.334 bundle). For a model with a native 1M window, the client uses
// W = min(model window, N) and compacts at T(W) = (W - 20,000) - 13,000. With N = 400,000 that
// is 367,000. N comes from Hint. A 200k model is unchanged: its W is its own window.
//
// WHY ASSUME. A point set too high never fires the summarizer, and nobody sees it. A point set
// too low only fires earlier and claims less saving. So when the user changed nothing, the lower
// figure is the safe guess. A session that proves it wrong raises it (raise.go).
//
// FALLBACK. A local host needs a read that ran (ClaudeCode.Read), so the off switch (OffEnv) and a
// local host with no reader get the old table. A host with no client files at all (hosted) gets
// the 400,000 default through AssumeHosted. A model with a window under 1M, a model
// that is not a Claude model, a "[1m]" opt-in id and an unknown window get the old table.

// AssumeHosted is Assume for a host that has no reader and no client files (a hosted proxy). It sees
// no flag and no env, so N is the client's 400,000. The off switch (OffEnv) is a local env var and
// is not visible here: an operator turns the assumption off for a model by stating compaction_point
// for it, which wins. Only Claude Code (ClientClaude) is assumed; a raised session is handled by
// RaiseIfProvenWrong as for any host.
func AssumeHosted(client Client, model string, window int) (Point, bool) {
	if client != ClientClaude {
		return Point{}, false
	}
	return ClaudeCode{Read: true}.assume(model, window, true)
}

// nativeLongWindow is true for a Claude model with a native 1M window. A "[1m]" id is the opt-in
// 1M mode of a 200k model: the client does not cap it.
func nativeLongWindow(model string, window int) bool {
	return window >= maxWindow &&
		strings.Contains(modelinfo.NormalizeID(model), "claude") &&
		!strings.Contains(strings.ToLower(model), "[1m]")
}

// defaultWindow is the effective window the client uses when the user set no window: the model
// window, lowered to N for a native 1M model. Without a read it is the model window.
func (c ClaudeCode) defaultWindow(model string, window int) int {
	if !c.Read || !nativeLongWindow(model, window) {
		return window
	}
	return min(window, c.Hint(model).N)
}

// Assume is C for a Claude Code model when the user changed nothing. ok is false when the
// assumption does not apply (see above): the caller then uses the old table.
func (c ClaudeCode) Assume(model string, window int) (Point, bool) {
	return c.assume(model, window, false)
}

// assume is Assume. hosted only changes the note: a hosted host has no client files at all.
func (c ClaudeCode) assume(model string, window int, hosted bool) (Point, bool) {
	if !c.Read || !nativeLongWindow(model, window) {
		return Point{}, false
	}
	h := c.Hint(model)
	w := min(window, h.N)
	t := w - outputReserve - buffer
	abs := int(float64(t) * ClientToBilled)
	if abs <= 0 {
		return Point{}, false
	}
	why := "the client's hard-coded 400,000 (no server flags, or the cached flag gave nothing for this model)"
	switch {
	case hosted:
		why = "the client's hard-coded 400,000 (hosted: no client files to read)"
	case h.NoServerFlags:
		why = "the client's hard-coded 400,000 (an env var stops the client from using server flags)"
	case h.FromFlag:
		why = "the cached server flag " + FlagName + " in the client's own config file"
	}
	return Point{Frac: float64(abs) / float64(window), Abs: abs, Source: ClaudeAssumed,
		Note: "assumed, not observed: Claude Code 2.1.334 caps a native 1M window at N, here " + why +
			"; threshold = (min(window, N) - 20,000) - 13,000, taken as billed tokens by a factor of 1.0 that is NOT measured. " +
			"A session that grows past it raises it."}, true
}
