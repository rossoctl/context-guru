package a3tokens

// BilledDeltaFactor is defined here, so the defining package may use it.
func BilledDeltaFactor(model string) (float64, bool) { return 1, true }

func Legacy(model string) (float64, bool) { return BilledDeltaFactor(model) }
