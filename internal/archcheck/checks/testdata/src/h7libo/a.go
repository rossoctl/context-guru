package h7libo

// Tracker is built from options, like thread.Tracker.
type Tracker struct{ N int }

// Option sets one thing on a Tracker. Building an Option does nothing.
type Option func(*Tracker)

// WithHook is an option constructor.
func WithHook(f func(int)) Option { return func(t *Tracker) { t.N = 1 } }

// New builds a Tracker. It is a step.
func New(opts ...Option) *Tracker {
	t := &Tracker{}
	for _, o := range opts {
		o(t)
	}
	return t
}

// Bump is a method that a host may pass as a method value.
func (t *Tracker) Bump() int { t.N++; return t.N }

// Run calls f and returns its result. It is a step.
func Run(f func() int) int { return f() }

// Each calls f. It is a step.
func Each(f func(int)) { f(1) }
