// Package accountant is a stand-in for rossoctl/accountant in the tests.
package accountant

// USD is an amount of money.
type USD float64

// Row is a row of the accountant.
type Row struct {
	Saved  float64
	Tokens int
}

// Figure returns a figure.
func (r Row) Figure() float64 { return 1 }
