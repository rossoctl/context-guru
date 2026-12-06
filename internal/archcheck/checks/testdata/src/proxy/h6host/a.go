package h6host

import (
	"h6libok"
	"internal/h6deep"
	"internal/h6exempt"
	"internal/h6hostonly" // want `host package imports internal/h6hostonly, which no public library uses; Cortex cannot reach this logic. Move it to a public package, or say why it is host-only`
	"internal/h6pub"
)

var _ = h6libok.L + h6deep.D + h6exempt.E + h6hostonly.H + h6pub.P
