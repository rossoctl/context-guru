package h7liba

// Req is a value that a step makes and a later step takes.
type Req struct{ N int }

// Parse is a first step.
func Parse(s string) Req { return Req{N: len(s)} }

// Do is a method step. The receiver is part of the link.
func (r Req) Do() int { return r.N }

// Note has no result.
func Note(int) {}

// Other is a second function of the same package.
func Other(r Req) Req { return r }

// Hook builds a callback. Building it does nothing: the callee runs it.
func Hook(n int) func(int) { return func(int) { _ = n } }
