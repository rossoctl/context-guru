package proxy

// DefaultMax mirrors keepalive's constant. // want `comment uses "mirrors"`
const DefaultMax = 1

// Keep in sync with config.Default. // want `"keep in sync"`
var a = 1

// This is kept in step by hand. // want `"kept in step"`
var b = 2

// The reply is the same as captureContentFor gives. // want `"same as"`
var c = 3

// The reply is the same as `captureContentFor`. // want `"same as"`
var d = 3

// Same as in fillStrategyMeta. // want `"same as"`
var e = 3

// The behavior is the same as before. Plain English is not a finding.
var f = 4

// This is not the same as SavedUnique. A negation is not a copy.
var g = 5

// The route works the same as /api/sessions. A route is not code.
var h = 6

// This mirrors the library value.
//
//arch:ok h5 the twin is pinned by a test
var i = 7

// This mirrors the library value too. //arch:ok h5 not a marker, it is inside the text // want `"mirrors"`
var j = 8

// This mirrors a value, and the marker has no reason. // want `"mirrors"`
//
//arch:ok h5
var k = 9

// This mirrors a value, and the marker names another check. // want `"mirrors"`
//
//arch:ok c1 wrong check id
var l = 10

/* A block comment that mirrors the library. */ // want `call the other code`
var m = 11
