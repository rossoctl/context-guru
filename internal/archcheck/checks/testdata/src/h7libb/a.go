package h7libb

// Decide is a second step.
func Decide(n int) bool { return n > 0 }

// Count takes nothing from an earlier step.
func Count() int { return 1 }

// Decide2 is a second function that takes the same input as Decide.
func Decide2(n int) bool { return n > 1 }
