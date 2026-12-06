package a2lib

import (
	"context"
	"time"

	"github.com/rossoctl/accountant"
)

type priceTable struct{ In, Out float64 }

func arithmetic(tokens int, price priceTable, row accountant.Row, savedUSD, total float64, n int) {
	_ = float64(tokens) * price.In // want `a cost formula outside the accountant: float64\(tokens\) \* price.In`
	_ = savedUSD / total           // want `a cost formula outside the accountant: savedUSD / total`
	_ = row.Figure() * 2           // want `a cost formula outside the accountant: row.Figure\(\) \* 2`
	_ = savedUSD * 100             // percent
	_ = float64(n) / float64(len("ab"))
	_ = total * 2 // no money word
}

const cacheTTL = 300 * time.Second // want `300 is a cache lifetime next to a duration: 300 \* time.Second`

func literals(ctx context.Context, tokens int, tokenPrice, price float64, ttl, idle time.Duration, secs, status int, hit float64, d time.Duration) {
	_ = price * 1.25                           // want `1.25 is a cache price multiple next to a price`
	_ = 0.1 * price                            // want `0.1 is a cache price multiple next to a price`
	_ = float64(tokens) * 2.0                  // want `2.0 is a cache price multiple next to a token count`
	_ = tokenPrice * 2.0                       // want `2.0 is a cache price multiple next to a price`
	_ = ttl > 3600*time.Second                 // want `3600 is a cache lifetime next to a duration`
	_ = idle >= time.Duration(280)*time.Second // want `280 is a ping time next to a duration`
	_ = secs > 240                             // want `240 is a ping time next to a duration`
	_ = secs == 3360                           // want `3360 is a ping time next to a duration`
	_ = float64(tokens) / 1e6                  // not a literal of the list
	_ = tokens > 300                           // want `300 is a cache lifetime next to a token count`

	_ = status >= 300                                         // an HTTP status: not a token count, a price or a duration
	_ = hit * 2.0                                             // no money word, not a token, not a duration
	_ = hit > 0.1                                             // same
	_ = tokens * 2                                            // the int 2 is not the float 2.0
	_ = float64(secs) / 3600.0                                // seconds to hours: a unit conversion, the literal is the divisor
	_ = hit * 1.5                                             // not in the list
	_ = idle > 5*time.Minute                                  // not a literal of the list
	_ = price * 0.5                                           // want `a cost formula outside the accountant: price \* 0.5`
	ctx2, cancel := context.WithTimeout(ctx, 300*time.Second) // a call timeout, not a cache lifetime
	_, _ = ctx2, cancel
	callTimeout := 300 * time.Second // a timeout by its name
	_ = callTimeout
	_ = struct{ Budget time.Duration }{Budget: 3600 * time.Second} // a budget by its key
}

func marked(price float64) {
	_ = price * 1.25 //arch:ok a2 the provider's published cache write multiple, quoted in a test fixture
	//arch:ok a2 the line below is a fixture
	_ = price * 0.1
}
