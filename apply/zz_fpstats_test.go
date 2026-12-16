package apply_test

import (
	"testing"

	"github.com/rossoctl/context-guru/accwire"
)

// Runs last in the package (file order). It logs how often the fingerprint lists and chains were sent by the tests
// that ran before it. Counts only.
func TestZZFingerprintStats(t *testing.T) {
	s := &accwire.FingerprintStats
	t.Logf("splices with lists %d, without %d; chains with hashes %d, without %d",
		s.SpliceListed.Load(), s.SpliceBare.Load(), s.ChainHashed.Load(), s.ChainBare.Load())
}
