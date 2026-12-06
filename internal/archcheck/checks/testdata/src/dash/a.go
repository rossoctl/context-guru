package dash

import "time"

// The fake index of the test lists these library constants:
//   keepalive MaxSessions int 50000
//   keepalive DefaultMaxUSDPerPing float 0.5 (untyped)
//   keepalive MaxOverrideIdle time.Duration 290s
//   keepalive ManualPingMinGap time.Duration 30s
//   components ModeObserve string "observe"
//   components PageRows int 1234

// True hits.
const maxSessionsCopy = 50000 // want `maxSessionsCopy = 50000 copies keepalive.MaxSessions; use the library constant`

const DefaultMaxUSDPerPing = 0.25 // want `DefaultMaxUSDPerPing = .* copies keepalive.DefaultMaxUSDPerPing`

const maxOverrideIdle = 100 * time.Second // want `maxOverrideIdle = 100000000000 \(time.Duration\) copies keepalive.MaxOverrideIdle`

const (
	mode     = "observe" // want `mode = "observe" copies components.ModeObserve`
	other    = 1234      // a number with no shared word is a chance match
	pageRows = 1234      // want `pageRows = 1234 copies components.PageRows`
	quiet    = 42
	second   = 290 * time.Second
)

// A var with a constant value counts.
var pageRowsVar = 1234 // want `pageRowsVar = 1234 copies components.PageRows`

// A var with a value that is not a constant does not count.
var notConst = time.Now().Unix() + 1234

// Near misses.

// A round duration with no shared word is a chance match.
const dashTTL = 30 * time.Second

// A trivial value never counts.
const small = 5
const status = 404
const flag = true

// A string of two letters is too short.
const tiny = "ab"

// A different value with a different name is no twin.
const maxSessionsOther = 49999

// A typed value of another type is no twin.
const asString = "50000"

// A local constant is not read.
func f() int {
	const maxSessionsLocal = 50000
	return maxSessionsLocal
}

// The same name with a Default/Max/Min prefix hits at any value.
const MaxSessions = 7 // want `MaxSessions = 7 copies keepalive.MaxSessions`

// A name that is not Default/Max/Min does not hit by name.
const Sessions = 7

// A marker exempts a hit.
//
//arch:ok h1 the twin is pinned by a test
const markedSessions = 50000

const sameLinePageRows = 1234 //arch:ok h1 the value is a coincidence

// A marker for another check exempts nothing.
//
//arch:ok h5 not this check
const wrongMarkerSessions = 50000 // want `wrongMarkerSessions = 50000 copies keepalive.MaxSessions`

// The shared word makes a duration a hit: manual ping min gap.
const manualPingGap = 30 * time.Second // want `manualPingGap = 30000000000 \(time.Duration\) copies keepalive.ManualPingMinGap`

// An alias of a library constant cannot drift. It is not a copy, with or without a conversion.
const pingAliasHour = time.Hour
const pingAliasHourConv = time.Duration(time.Hour)
const pingAliasHourParen = (time.Hour)

// The same value as a literal is a copy.
const pingAliasHourLit = 3600 * time.Second // want `pingAliasHourLit = 3600000000000 \(time.Duration\) copies keepalive.PingAliasHour`

// A const group repeats the value expression of the spec before it. A group of aliases is no copy.
const (
	groupAliasA = time.Hour
	groupAliasB
)

// A group of literals still hits on the first name. The inherited name repeats the literal.
const (
	groupMaxSessions  = 50000 // want `groupMaxSessions = 50000 copies keepalive.MaxSessions`
	groupMaxSessionsB         // want `groupMaxSessionsB = 50000 copies keepalive.MaxSessions`
)
