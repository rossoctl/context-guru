package modelinfo

import "time"

// The owner of the cache price multiples and the cache lifetimes: no finding here.
func owner(price float64, tokens int, idle time.Duration) {
	_ = float64(tokens) * 1.25
	_ = float64(tokens) * 0.1
	_ = idle > 300*time.Second
	_ = idle > 3600*time.Second
	_ = idle > 240*time.Second // want `240 is a ping time next to a duration`
}
