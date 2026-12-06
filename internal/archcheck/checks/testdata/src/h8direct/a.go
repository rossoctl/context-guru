package h8direct // want package:"proxy/h8host"

import (
	"net/http"

	"proxy/h8host" // want `a library package imports host package proxy/h8host \(h8direct -> proxy/h8host\)`
)

var _ = h8host.Host
var _ http.Header

// X is used by h8mid.
var X = 1
