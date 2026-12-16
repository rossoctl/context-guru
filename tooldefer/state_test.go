package tooldefer

import (
	"testing"
	"time"

	"github.com/rossoctl/context-guru/store"
)

// TestNewStateBuildsTheGenericSequence pins the construct-state-from-a-store sequence moved out of
// the proxy: a history, a prober whose verdicts persist through that history, a started flush, and
// the retention default.
func TestNewStateBuildsTheGenericSequence(t *testing.T) {
	st := NewState(StateOptions{}) // memory only, zero retention
	if st.Hist == nil || st.Prober == nil || st.Stop == nil {
		t.Fatalf("NewState returned an incomplete state: %+v", st)
	}
	defer st.Stop()
	if st.Hist.Retention != store.DefaultDiskRetention {
		t.Errorf("Retention = %v, want default %v", st.Hist.Retention, store.DefaultDiskRetention)
	}
	if st.Prober.Persist == nil {
		t.Error("Prober.Persist is not wired to the history's SaveVerdict")
	}
}

// TestNewStateKeepsANonDefaultRetention confirms a positive retention is not overwritten.
func TestNewStateKeepsANonDefaultRetention(t *testing.T) {
	st := NewState(StateOptions{Retention: time.Hour})
	defer st.Stop()
	if st.Hist.Retention != time.Hour {
		t.Errorf("Retention = %v, want %v", st.Hist.Retention, time.Hour)
	}
}
