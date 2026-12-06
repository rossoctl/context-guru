package h2case

import (
	"flag"
	"net/http"
	"os"
	"time"
)

// The fake index of the test lists: keepalive MaxSessions int 50000.

// True hits.
const rowFloor = 80000 // want `the number 80000 looks calibrated: move this threshold to a library package and reference it`

var cfScale = 0.948 // want `the number 0.948 looks calibrated`

const missRate, hitRate = 0.37, 0.63 // want `the number 0.37 looks calibrated` `the number 0.63 looks calibrated`

var pingWait = 240 * time.Second // want `the number 240 looks calibrated`

func hits(n int, f float64) bool {
	if n > 300 { // want `the number 300 looks calibrated`
		return true
	}
	return f > 0.85 // want `the number 0.85 looks calibrated`
}

// One finding for each literal, also in a list.
var sizes = []int{250, 350} // want `the number 250 looks calibrated` `the number 350 looks calibrated`

// A named const that H1 covers has no second finding.
const maxSessionsCopy = 50000

// A value that differs from the library value is a hit.
const maxSessionsNear = 51000 // want `the number 51000 looks calibrated`

// A marker hides the hit.
const markedFloor = 90000 //arch:ok h2 a limit of the wire format, not a tuning value

// Near misses. None of these is a finding.

const (
	zero    = 0
	half    = 0.5
	one     = 1.0
	two     = 2.0
	percent = 100.0
	small   = 42
	smallf  = 3
)

var negHalf = -0.5

// Units and scales.
var (
	perMille = 1000
	perMega  = 1e6
	rounding = 1e5
	epsilon  = 1e-10
	milli    = 0.001
	million  = 1_000_000
)

// Powers of 2, bit patterns and file modes.
var (
	buf      = 4096
	bigBuf   = 1 << 20
	megaBuf  = 10 << 20
	mask     = 0xFFFF
	bits     = 0b101010101
	mode     = os.FileMode(0o644)
	oldMode  = os.FileMode(0755)
	tenMeg   = 10 * 1024 * 1024
	capacity = make([]byte, 0, 500)
	fixed    [300]byte
)

// HTTP status codes in a status context.
func status(w http.ResponseWriter, code int, resp *http.Response) {
	w.WriteHeader(404)
	http.Error(w, "gone", 503)
	if resp.StatusCode == 429 {
		return
	}
	switch {
	case code >= 500:
		return
	case code >= 400 && code < 500:
		return
	}
	switch code {
	case 301, 302:
		return
	}
}

func statusReturn() int {
	return 200
}

func statusCodeFor() int { return 404 }

// A number that is not a status code, with no status word around it, is still a hit.
func later() bool {
	return time.Now().Unix() > 404 // want `the number 404 looks calibrated`
}

// A port.
var listenPort = 8080
var cfg = struct {
	Addr string
	Port int
}{"x", 9090}

// Time units: a product up to one minute is a transport wait.
var (
	short  = 250 * time.Millisecond
	minute = 60 * time.Second
	longer = 120 * time.Second // want `the number 120 looks calibrated`
)

// A flag default is process wiring.
func flags(fs *flag.FlagSet) {
	_ = flag.Int("port", 8123, "port")
	_ = fs.Duration("idle", 300*time.Second, "idle")
	_ = fs.Float64("rate", 0.37, "rate")
	var n int
	flag.IntVar(&n, "n", 777, "n")
}

// A timeout is transport wiring.
func timeouts() *http.Server {
	return &http.Server{IdleTimeout: 120 * time.Second, ReadHeaderTimeout: 90 * time.Second}
}

// Time unit conversions in arithmetic.
func units(ms int64, v float64) (int64, string) {
	d := ms / 86400000
	days := ms * 24 * 3600 * 1000
	if v >= 3600 {
		return days + d, "h"
	}
	return d + int64(v)*86400e3, "m"
}

// Display bins and percentiles.
var gapEdges = []float64{0, 300, 580, 600}
var delayBuckets = []float64{0.05, 0.1, 0.25}
var survivalLadder = []float64{0, 7200, 21600}

func percentiles(v []float64) (float64, float64) {
	return pctlF(v, 0.10), percentileOf(v, 0.95)
}

func pctlF(v []float64, q float64) float64        { return q }
func percentileOf(v []float64, q float64) float64 { return q }

// A date.
var epoch = time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)

// A bound with a marker on the line above.
//
//arch:ok h2 the wire format caps the field at this size
var wireCap = 65000

// A literal in a string is not a number.
var text = "0.948 and 80000"

// A comparison with == or != is a unit too, and so is a week in milliseconds.
func unitCompare(ms, sec int64) bool {
	return ms%604800000 == 0 || sec == 86400 || sec != 3600 || ms/604800000 > 2
}

// A power of ten with an exponent is exempt. gofmt writes the exponent in lowercase, so this
// literal is 1e5. TestH2Floats covers the uppercase form 1E5.
var upperExp = 1e5

// A return in an http handler literal is a status code.
var handler = func(w http.ResponseWriter, r *http.Request) int { return 200 }

// A return in a literal with no handler signature and no status word is a hit.
var plain = func() int { return 200 } // want `the number 200 looks calibrated`

// The init clause of an if names the port.
func initPort(x int) bool {
	if port := 8080; port > x {
		return true
	}
	return false
}
