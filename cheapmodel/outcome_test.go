package cheapmodel

import (
	"context"
	"testing"
	"time"
)

// Outcome is the one rule a caller needs to decide whether a scope's call is worth a row: Result() when the
// scope billed something, else LastFailure() — never a silent row of zeros for a call that billed nothing
// and did not fail (#1892, mirroring deferUsageAs's own rule byte for byte).
func TestSinkOutcome(t *testing.T) {
	t.Run("billed newest call", func(t *testing.T) {
		ctx, s := WithDetachedSink(context.Background())
		NoteResultForTest(ctx, time.Unix(1, 0), CallResult{Status: 200})
		NoteResultForTest(ctx, time.Unix(2, 0), CallResult{Status: 529})
		res, ok := s.Outcome(true)
		if !ok || res.Status != 529 {
			t.Errorf("Outcome(true) = %+v, %v, want the newest call (529) and true", res, ok)
		}
	})

	t.Run("billed nothing with an earlier failure", func(t *testing.T) {
		ctx, s := WithDetachedSink(context.Background())
		NoteResultForTest(ctx, time.Unix(1, 0), CallResult{Status: 529})
		NoteResultForTest(ctx, time.Unix(2, 0), CallResult{Status: 200}) // retry billed nothing, succeeded
		res, ok := s.Outcome(false)
		if !ok || res.Status != 529 {
			t.Errorf("Outcome(false) = %+v, %v, want the earlier failure (529) and true", res, ok)
		}
	})

	t.Run("nothing at all", func(t *testing.T) {
		_, s := WithDetachedSink(context.Background())
		if res, ok := s.Outcome(false); ok || res != (CallResult{}) {
			t.Errorf("Outcome(false) = %+v, %v, want the zero value and false: no call was ever sent", res, ok)
		}
	})

	t.Run("nil sink", func(t *testing.T) {
		var s *Sink
		if res, ok := s.Outcome(true); ok || res != (CallResult{}) {
			t.Errorf("nil Outcome(true) = %+v, %v, want the zero value and false", res, ok)
		}
		if res, ok := s.Outcome(false); ok || res != (CallResult{}) {
			t.Errorf("nil Outcome(false) = %+v, %v, want the zero value and false", res, ok)
		}
	})
}
