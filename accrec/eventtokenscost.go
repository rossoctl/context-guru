package accrec

import "github.com/rossoctl/accountant/host/thinkcount"

// BuildTokensCost fills §6.7's two H-sourced token counts, tokens.output and tokens.reasoning
// (events.md §6.7; events.CostFacts.Output/.Reasoning). The provider's own token tiers
// (tokens.input/.cache_read/.cache_write_5m/.cache_write_1h) are A-sourced and ride straight off
// accountant.Usage, already wired since Sub-plan C2 — this fills only the two fields the provider
// does not split apart in Usage itself.
//
// output is tokens.output: always filled (0 is a real 0, e.g. a response that produced no text).
// reasoning is tokens.reasoning, from proxy.Usage.Thinking (thinkcount.Response): nil (E4: absent
// is unknown, not zero) unless the provider reported a thinking-token count at all (HasTokens) —
// most providers never do, so this is nil far more often than not, which is the honest answer,
// not an estimate rounded to 0.
//
// Both are meaningful only when the caller already knows the response billed usage: the events
// module emits the whole tokens.* group, including tokens.output/.reasoning, only when
// usagePresent is true (unlike cost.*'s money fields, which encodeTokensCost emits regardless of
// usagePresent), so the caller gates this call the same way it already gates
// req.Usage/req.UsagePresent.
func BuildTokensCost(output int64, thinking thinkcount.Response) (outputTokens *int, reasoning *int) {
	o := int(output)
	outputTokens = &o
	if thinking.HasTokens {
		r := thinking.Tokens
		reasoning = &r
	}
	return outputTokens, reasoning
}
