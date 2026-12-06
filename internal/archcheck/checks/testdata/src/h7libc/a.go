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
