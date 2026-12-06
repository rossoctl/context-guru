package a3lib

import "a3tokens"

type body struct{ SizeBytes, count int }

const fourConst = 4

func hits(x string, bodyBytes int, b body) {
	_ = len(x) / 4                         // want `len\(x\) / 4 estimates tokens by a fixed divisor`
	_ = len(x) / 3                         // want `estimates tokens by a fixed divisor`
	_ = float64(len(x)) / 3.5              // want `estimates tokens by a fixed divisor`
	_ = float64(bodyBytes) / 4.0           // want `estimates tokens by a fixed divisor`
	_ = (bodyBytes + 3) / 4                // want `estimates tokens by a fixed divisor`
	_ = b.SizeBytes / 4                    // want `estimates tokens by a fixed divisor`
	_ = len(x) / (2 + 2)                   // want `estimates tokens by a fixed divisor`
	_ = len(x) / fourConst                 // want `estimates tokens by a fixed divisor`
	bodyBytes /= 4                         // want `bodyBytes /= 4 estimates tokens by a fixed divisor`
	_, _ = a3tokens.BilledDeltaFactor("m") // want `BilledDeltaFactor is not a token estimate source`
	f := a3tokens.BilledDeltaFactor        // want `BilledDeltaFactor is not a token estimate source`
	_ = f
}

func marked(x string) int {
	return len(x) / 4 //arch:ok a3 a quarter of a buffer, not a token count
}

func nearMisses(x string, n, count int, ratio float64) {
	_ = n / 4                   // the name does not say size
	_ = count / 4               // same
	_ = len(x) / 2 / 2          // chained: not seen
	_ = len(x) / 5              // not 3, 3.5 or 4
	_ = len(x) / 2              // same
	_ = len(x) * 4              // not a division
	_ = len(x) % 4              // not a division
	_ = float64(len(x)) / ratio // the divisor is not a constant
	_ = 100 / 4                 // no size
	const sizeConst = 64
	_ = sizeConst / 4 // a constant, not a measured size
}
