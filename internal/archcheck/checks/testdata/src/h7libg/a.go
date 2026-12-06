package h7libg

// Report is a record that a host fills in. Its methods are generic helpers in the test.
type Report struct{ Label string }

// Gate sets a label.
func (r *Report) Gate(l string) { r.Label = l }

// Pass is a generic function: the test lists "h7libg.Pass".
func Pass(n int) int { return n }
