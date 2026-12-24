package lifecycle

import (
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

// Gate values CompactionGate reports.
const (
	GateDetected       = "detected"
	GateOversizeBypass = "oversize_bypass"
)

// OversizeCompactionLimit is the body size, in bytes, above which an agent compaction request
// bypasses the pipeline (32 MiB). The pipeline costs about 0.35 s and 140 MiB of allocation per MiB
// on the request path, and a transcript that large would not keep a warm cache anyway.
// A host passes it as the limit of CompactionGate. A host may use the same value as its inbound
// body cap, but the bypass rule is this one.
const OversizeCompactionLimit int64 = 32 << 20

// CompactionGate decides what the agent's own compaction request does to the bypass flag.
//
// Only the bypass header (headerBypass) bypasses. The agent's compaction request goes through the
// pipeline like any other request, so the provider cache stays warm. The one exception is size: a
// compaction body longer than limit bytes is bypassed.
//
// gate is "" when the request is not a compaction, or when headerBypass already bypassed it.
// Otherwise it is GateDetected or GateOversizeBypass, and the host reports it.
func CompactionGate(headerBypass, agentCompaction bool, bodyLen int, limit int64) (bypassed bool, gate string) {
	bypassed = headerBypass
	if bypassed || !agentCompaction {
		return bypassed, ""
	}
	if int64(bodyLen) > limit {
		return true, GateOversizeBypass
	}
	return false, GateDetected
}

// Observing reports whether this request is in observe mode: the pipeline runs off-path on a copy,
// and the forwarded body is the original. A bypassed request is never observed.
func Observing(mode components.Mode, bypassed bool) bool {
	return mode == components.ModeObserve && !bypassed
}

// Enforcing reports whether the host rewrites this request at all. It is the gate of expand
// repair, the fixed-restore anchor and every tool injection.
func Enforcing(mode components.Mode, bypassed bool) bool {
	return mode != components.ModeObserve && !bypassed
}

// BilledTokens is the provider-billed input of one response: fresh input, cache read and cache
// write. Output is excluded, because Fin.Billed (and the accountant figures it feeds) prices what
// the provider charged to READ this turn's prompt, not what it charged to write the reply. It is
// modelinfo.PromptTokens under its own name, for a caller of lifecycle that has no reason to know
// a price-tier package exists; dash's own prefix-token reads (FactsOf, loadLast) call it too.
func BilledTokens(freshInput, cacheRead, cacheWrite int64) int64 {
	return modelinfo.PromptTokens(freshInput, cacheRead, cacheWrite)
}
