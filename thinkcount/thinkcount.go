// Package thinkcount keeps the token count of each thinking block a model made, so the accountant can
// price a block at its own count when the client sends it back (accountant design D16, issue #1187).
//
// The code lives in the accountant's host/thinkcount, once for every host. These aliases keep the
// names the proxy uses. Data dependence: metadata only. The table holds a 64-bit hash of each
// signature and an integer; neither the signature nor any text is kept.
package thinkcount

import "github.com/rossoctl/accountant/host/thinkcount"

type (
	// Response is what one response says about its thinking blocks (thinkcount.Response).
	Response = thinkcount.Response
	// Table is a bounded map from a signature's key to a token count (thinkcount.Table).
	Table = thinkcount.Table
	// Collector reads a streamed response's thinking blocks (thinkcount.Collector).
	Collector = thinkcount.Collector
)

// DefaultMax is the number of blocks a Table keeps.
const DefaultMax = thinkcount.DefaultMax

// NewTable returns an empty Table (thinkcount.NewTable).
func NewTable(max int) *Table { return thinkcount.NewTable(max) }

// FromBody reads the thinking blocks of a response body (thinkcount.FromBody).
func FromBody(contentType string, body []byte) Response {
	return thinkcount.FromBody(contentType, body)
}

// FromJSON reads the thinking blocks of a JSON response (thinkcount.FromJSON).
func FromJSON(body []byte) Response { return thinkcount.FromJSON(body) }

// NewCollector returns a Collector for a response of this content type (thinkcount.NewCollector).
func NewCollector(contentType string) *Collector { return thinkcount.NewCollector(contentType) }
