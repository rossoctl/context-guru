package h8mid // want package:"h8direct -> proxy/h8host"

import "h8direct" // want `a library package reaches host package proxy/h8host through h8mid -> h8direct -> proxy/h8host`

var _ = h8direct.X

// Y is used by h8top.
var Y = 1
