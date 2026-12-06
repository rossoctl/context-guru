package h8blank // want package:"dash/h8host"

import (
	_ "dash/h8host"      // want `a library package imports host package dash/h8host \(h8blank -> dash/h8host\)`
	named "proxy/h8host" // want `a library package imports host package proxy/h8host \(h8blank -> proxy/h8host\)`
)

var _ = named.Host
