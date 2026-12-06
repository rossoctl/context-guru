package h7libg

// Report is a record that a host fills in. Its methods are generic helpers in the test.
type Report struct{ Label string }

// Gate sets a label.
func (r *Report) Gate(l string) { r.Label = l }

// Label is a generic function of the whole package (the test lists the package).
func Pass(n int) int { return n }
