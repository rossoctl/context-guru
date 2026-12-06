package h6pubuser

import (
	"internal/h6chain" // want `h6pubuser is reached by a public package and imports internal/h6chain, but the h6 index lists it as host-only: run "make archcheck-update"`
	"internal/h6pub"
)

const U = h6pub.P + h6chain.C
