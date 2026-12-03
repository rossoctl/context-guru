package acadapter

import (
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/record"
	"github.com/rossoctl/accountant/host/usage"

	"github.com/rossoctl/context-guru/providerusage"
)

// FromProviderUsage converts context-guru's providerusage.Tiers into host/usage.Tiers. It copies the
// five counts (FreshInput, CacheRead, CacheWrite, CacheWrite1h, Output). It exists so a future wiring
// step that replaces providerusage.Parse with usage.Parse (and usage.Merger for a stream) can cross the
// two types mechanically, and so the differential test can compare the two parsers' output on one block.
//
// usage.Tiers also has Present, which names the fields the wire carried. providerusage.Tiers has no
// such record: it cannot tell a reported zero from a field that was not on the wire. So Present gets a
// bit only for a nonzero count, the one case that proves the field was on the wire. This is a lower
// bound of what usage.Parse sets for the same block, never more.
func FromProviderUsage(t providerusage.Tiers) usage.Tiers {
	return usage.Tiers{
		FreshInput:   t.FreshInput,
		CacheRead:    t.CacheRead,
		CacheWrite:   t.CacheWrite,
		CacheWrite1h: t.CacheWrite1h,
		Output:       t.Output,
		Present:      presentOf(t),
	}
}

// presentOf is the Present bits that a providerusage.Tiers proves: one for each nonzero count.
// CacheWrite1h is a subset of CacheWrite, so it rides on KindCacheWrite, as in usage.Parse.
func presentOf(t providerusage.Tiers) usage.Kind {
	var k usage.Kind
	if t.FreshInput != 0 {
		k |= usage.KindFreshInput
	}
	if t.CacheRead != 0 {
		k |= usage.KindCacheRead
	}
	if t.CacheWrite != 0 || t.CacheWrite1h != 0 {
		k |= usage.KindCacheWrite
	}
	if t.Output != 0 {
		k |= usage.KindOutput
	}
	return k
}

// ToProviderUsage is the reverse of FromProviderUsage: host/usage.Tiers into providerusage.Tiers.
// providerusage.Tiers has no Present field, so Present is dropped.
func ToProviderUsage(t usage.Tiers) providerusage.Tiers {
	return providerusage.Tiers{
		FreshInput:   t.FreshInput,
		CacheRead:    t.CacheRead,
		CacheWrite:   t.CacheWrite,
		CacheWrite1h: t.CacheWrite1h,
		Output:       t.Output,
	}
}

// RecordUsage is host/usage.Tiers as the host/record.Recorder's billed-usage type. record.Usage has
// no Output field, because accountant.Usage prices the prompt tiers only (output is priced on its own
// path). This is the conversion a future wiring step feeds into record.Recorder.Compute/Price.
func RecordUsage(t usage.Tiers) record.Usage {
	return record.Usage{
		FreshInput:   t.FreshInput,
		CacheRead:    t.CacheRead,
		CacheWrite:   t.CacheWrite,
		CacheWrite1h: t.CacheWrite1h,
	}
}

// Accountant converts host/usage.Tiers straight into accountant.Usage, the type Request.Compute
// takes. It is RecordUsage(t).Accountant(), the same result accrec.Usage.Accountant produces today
// from the same counts.
func Accountant(t usage.Tiers) accountant.Usage {
	return RecordUsage(t).Accountant()
}
