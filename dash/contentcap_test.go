package dash

import "testing"

// The --dashboard-content-cap help text and docs/reference/reference.md name 4,000 bytes as the
// real limit on rewritten-message text (#765). If apply.TraceTextCap changes, this fails: update
// both texts with it.
func TestEffectiveContentCapIsTheSmallerOfTheFlagAndApplysClip(t *testing.T) {
	cases := []struct {
		name    string
		flagCap int
		want    int
	}{
		{"unset falls back to apply's clip", 0, 4000},
		{"negative falls back to apply's clip", -1, 4000},
		{"a smaller flag binds", 1024, 1024},
		{"the default 16 KiB cannot raise it", 16 << 10, 4000},
		{"1 MiB cannot raise it", 1 << 20, 4000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := effectiveContentCap(c.flagCap); got != c.want {
				t.Fatalf("effectiveContentCap(%d) = %d, want %d", c.flagCap, got, c.want)
			}
		})
	}
}
