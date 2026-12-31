package accrec

import (
	"testing"
	"time"
)

// TestTZOffsetMin (context-guru#1911): the function returns the offset only when local is true, and
// nil on a zero start, whatever local says.
func TestTZOffsetMin(t *testing.T) {
	positive := time.Date(2026, 7, 1, 12, 0, 0, 0, time.FixedZone("x", 330*60))
	negative := time.Date(2026, 7, 1, 12, 0, 0, 0, time.FixedZone("y", -5*3600))

	if got := TZOffsetMin(positive, true); got == nil || *got != 330 {
		t.Fatalf("local positive offset = %v, want 330", got)
	}
	if got := TZOffsetMin(negative, true); got == nil || *got != -300 {
		t.Fatalf("local negative offset = %v, want -300", got)
	}
	if got := TZOffsetMin(positive, false); got != nil {
		t.Fatalf("local=false = %v, want nil: a hosted host has no zone of its user", got)
	}
	if got := TZOffsetMin(time.Time{}, true); got != nil {
		t.Fatalf("zero start = %v, want nil", got)
	}
}
