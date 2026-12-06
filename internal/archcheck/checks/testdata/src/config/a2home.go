package config

import "time"

// The owner of the five-minute ping time 240: no finding for 240; any other value is judged.
func owner(idle time.Duration, price float64) {
	_ = idle > 240*time.Second
	_ = idle > 280*time.Second // want `280 is a ping time next to a duration`
	_ = price * 1.25           // want `1.25 is a cache price multiple next to a price`
}
