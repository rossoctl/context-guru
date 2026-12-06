package h7libc

// Record is a third step.
func Record(ok bool) string {
	if ok {
		return "y"
	}
	return "n"
}

// Count takes nothing from an earlier step.
func Count() int { return 2 }

// Both takes two results.
func Both(a, b bool) string { return Record(a && b) }
