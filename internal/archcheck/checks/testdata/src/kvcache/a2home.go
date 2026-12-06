package kvcache

import "time"

// The owner of the simulator ping times 280 and 3360: no finding for them.
func owner(idle time.Duration) {
	_ = idle > 280*time.Second
	_ = idle > 3360*time.Second
	_ = idle > 240*time.Second // want `240 is a ping time next to a duration`
}
