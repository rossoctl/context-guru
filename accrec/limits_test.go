package accrec

import "testing"

func TestClientLimits(t *testing.T) {
	for _, c := range []struct {
		name          string
		window        int
		exact         bool
		point         int
		wantW, wantCP int
	}{
		{"client point below the window", 200000, true, 199200, 200000, 199200},
		{"bob about half", 1000000, true, 500000, 1000000, 500000},
		{"auto-compact off: point equals window", 1000000, true, 1000000, 1000000, 0},
		{"default 1.00 x window", 1000000, true, 1000000, 1000000, 0},
		{"unknown model, guessed window", 200000, false, 200000, 0, 0},
		{"nothing resolved", 0, false, 0, 0, 0},
		{"absolute point, window unknown", 0, false, 150000, 0, 150000},
	} {
		w, cp := ClientLimits(c.window, c.exact, c.point)
		if w != c.wantW || cp != c.wantCP {
			t.Errorf("%s: got (%d,%d), want (%d,%d)", c.name, w, cp, c.wantW, c.wantCP)
		}
	}
}
