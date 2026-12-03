package acadapter

import (
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/record"
	"github.com/rossoctl/accountant/host/usage"

	"github.com/rossoctl/context-guru/providerusage"
)

// FromProviderUsage converts context-guru's providerusage.Tiers into host/usage.Tiers. The two
// structs carry the same five fields (FreshInput, CacheRead, CacheWrite, CacheWrite1h, Output), so
// this is a field-for-field copy. It exists so a future wiring step that replaces providerusage.Parse
// with usage.Parse (and usage.Merger for a stream) can cross the two types mechanically, and so the
// differential test can compare the two parsers' output on one block.
func FromProviderUsage(t providerusage.Tiers) usage.Tiers {
	return usage.Tiers{
		FreshInput:   t.FreshInput,
		CacheRead:    t.CacheRead,
		CacheWrite:   t.CacheWrite,
		CacheWrite1h: t.CacheWrite1h,
		Output:       t.Output,
	}
}

// ToProviderUsage is the reverse of FromProviderUsage: host/usage.Tiers into providerusage.Tiers.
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
