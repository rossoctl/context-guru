// Package components is a stub of the components package of this repo for the m1 testdata.
package components

// Register makes a component available by name.
func Register(name string, c func(raw []byte) (any, error)) {}
