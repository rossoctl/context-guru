package h8top // want package:"h8mid -> h8direct -> proxy/h8host"

import "h8mid" // want `a library package reaches host package proxy/h8host through h8top -> h8mid -> h8direct -> proxy/h8host`

var _ = h8mid.Y
