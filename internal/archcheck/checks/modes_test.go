package checks

import (
	"testing"

	"github.com/rossoctl/context-guru/internal/archcheck"
)

// shippedModes holds the mode that each registered check ships with. A new check must be added
// here on purpose. A mode change must change this map in the same commit.
var shippedModes = map[string]archcheck.Mode{
	"a2":      archcheck.Block,
	"a3":      archcheck.Block,
	"c1":      archcheck.Block,
	"c2":      archcheck.Block,
	"c3":      archcheck.Block,
	"h1":      archcheck.Block,
	"h2":      archcheck.Block,
	"h3":      archcheck.Block,
	"h4":      archcheck.Block,
	"h5":      archcheck.Block,
	"h6":      archcheck.Block,
	"h6index": archcheck.Block,
	"h7":      archcheck.Report,
	"h8":      archcheck.Block,
	"m1":      archcheck.Block,
}

// TestShippedModes pins the mode of every registered check. It reads the registration, not a test
// override. It fails for a mode that differs, for a registered check that is not in the map, and
// for a map entry that is not registered.
func TestShippedModes(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range archcheck.Checks() {
		seen[c.ID] = true
		want, ok := shippedModes[c.ID]
		if !ok {
			t.Errorf("%s is registered but not in shippedModes: add it", c.ID)
			continue
		}
		if c.Mode != want {
			t.Errorf("%s mode = %v, want %v", c.ID, c.Mode, want)
		}
	}
	for id := range shippedModes {
		if !seen[id] {
			t.Errorf("%s is in shippedModes but not registered", id)
		}
	}
}
