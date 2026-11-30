package keepalive

import "testing"

// #1566: the keeper's share of a 5-minute question is the read plus the write that renewed the entry. A plain
// ping that found the entry gone would have written the prefix too.
func TestPingShareOfAFiveMinuteQuestion(t *testing.T) {
	const prefix = 50_000
	for _, tc := range []struct {
		name string
		u    Usage
		want Usage
	}{
		{"hit: the write is the question's text", Usage{CacheRead: 50_000, CacheWrite: 40, FreshInput: 600, Output: 300},
			Usage{CacheRead: 50_000}},
		{"full miss: the write renewed the entry", Usage{CacheWrite: 50_000, FreshInput: 600, Output: 300},
			Usage{CacheWrite: 50_000}},
		{"partial miss: the write up to the prefix", Usage{CacheRead: 100, CacheWrite: 50_040, FreshInput: 600, Output: 300},
			Usage{CacheRead: 100, CacheWrite: 49_900}},
		{"1-hour part of the write follows it", Usage{CacheWrite: 50_040, CacheWrite1h: 50_040},
			Usage{CacheWrite: 50_000, CacheWrite1h: 50_000}},
	} {
		if got := pingShare(false, prefix, tc.u); got != tc.want {
			t.Errorf("%s: ping share %+v, want %+v", tc.name, got, tc.want)
		}
	}
	// The 1-hour question keeps its #1565 rule: one read of the prefix, and the whole write.
	u := Usage{CacheRead: 90_000, CacheWrite: 30, CacheWrite1h: 30, FreshInput: 600, Output: 300}
	if got, want := pingShare(true, prefix, u), (Usage{CacheRead: 50_000, CacheWrite: 30, CacheWrite1h: 30}); got != want {
		t.Errorf("1-hour ping share %+v, want %+v", got, want)
	}
}
