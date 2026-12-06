package h6pub

import (
	"internal/h6deep"
	"internal/h6hostonly" // want `internal/h6pub is reached by a public package and imports internal/h6hostonly, but the h6 index lists it as host-only: run "make archcheck-update"`
)

// P is imported by a public package, and so reaches h6deep.
const P = h6deep.D + h6hostonly.H
