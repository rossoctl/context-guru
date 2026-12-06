package h4cost

import (
	"math"

	"github.com/rossoctl/accountant"
)

type priceTable struct{ Input, CacheRead float64 }

type totals struct{ SavedUSD, ObservedUSD float64 }

func hits(tokens int, price priceTable, t totals, row accountant.Row, u accountant.USD, rate float64, n int) {
	_ = float64(tokens) * price.Input  // want `host code computes float64\(tokens\) \* price.Input; take the figure from the accountant`
	_ = float64(tokens) * rate         // want `host code computes float64\(tokens\) \* rate`
	_ = t.SavedUSD / t.ObservedUSD     // want `host code computes t.SavedUSD / t.ObservedUSD`
	_ = math.Max(t.SavedUSD, 0) / rate // want `host code computes math.Max\(t.SavedUSD, 0\) / rate`
	_ = float64(row.Tokens) * 2.5      // want `host code computes float64\(row.Tokens\) \* 2.5`
	_ = u * 3                          // want `host code computes u \* 3`
	_ = row.Figure() * 2               // want `host code computes row.Figure\(\) \* 2`
	x := t.SavedUSD
	x *= rate       // want `host code computes x \*= rate`
	x /= float64(n) // an average over a count with a neutral name: no money word
	_ = x
	var perMTokUSD float64
	_ = float64(tokens) / 1e6 * perMTokUSD // want `host code computes float64\(tokens\) / 1e6 \* perMTokUSD`
}

func nearMisses(tokens int, price priceTable, t totals, n, m int, ratio, share float64, width int) {
	_ = t.SavedUSD * 100                    // percent
	_ = 100 * t.SavedUSD / t.ObservedUSD    // percent
	_ = t.SavedUSD / t.ObservedUSD * 100    // percent
	_ = math.Round(t.SavedUSD*100) / 100    // rounding for display
	_ = math.Round(price.Input*1000) / 1000 // rounding for display
	_ = float64(n) / float64(m)             // two counts
	_ = float64(tokens) * ratio             // no money name
	_ = float64(width) * share              // no money name
	_ = tokens * n                          // integer, no money name
	_ = t.SavedUSD + price.Input            // not a product
	_ = t.SavedUSD - price.CacheRead        // not a product
	_ = float64(tokens) * 0.5               // no money name
	_ = price.Input                         // not arithmetic
	const pricePerToken = 2                 // a constant expression of constants only
	const doubled = 2 * 3
	_ = doubled
	_ = pricePerToken
	var cost int
	_ = cost * n // an integer is not float money
	var prices, rated, integrate float64
	_ = prices * 1    // want `host code computes prices \* 1`
	_ = rated * 2     // "rated" is not the word "rate"
	_ = integrate * 2 // no word "rate" inside "integrate"
}

func marked(tokens int, rate float64) {
	_ = float64(tokens) * rate //arch:ok h4 a unit conversion for display only
	//arch:ok h4 the line below is a debug figure
	_ = float64(tokens) / rate
}
