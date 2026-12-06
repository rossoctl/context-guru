package a2host

// A host package: H4 judges the arithmetic, so A2 reports only the literals here.
func host(price float64, tokens int) {
	_ = float64(tokens) * price // H4 reports this one; A2 does not
	_ = price * 1.25            // want `1.25 is a cache price multiple next to a price`
}
