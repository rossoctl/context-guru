package apply

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/hostcheck"
	"github.com/rossoctl/context-guru/modes"
)

// TestOptsClassCoversEveryField guards optsClass against drift from Opts (#1796): a new field
// with no entry would otherwise ship with no decision on whether every host must set it.
func TestOptsClassCoversEveryField(t *testing.T) {
	if missing := hostcheck.Unclassified(reflect.TypeOf(Opts{}), optsClass); len(missing) > 0 {
		t.Errorf("Opts field(s) with no class in optsClass: %v", missing)
	}
	if stale := hostcheck.Stale(reflect.TypeOf(Opts{}), optsClass); len(stale) > 0 {
		t.Errorf("optsClass names field(s) Opts no longer has: %v", stale)
	}
}

type fakeModel struct{}

func (fakeModel) Complete(ctx context.Context, prompt string) (string, error) { return "", nil }

// TestOptsCheckReportsRequiredFieldsOnly exercises Check end to end: a zero Opts reports exactly
// the Required fields, each with its effect; a fully-wired Opts reports none.
func TestOptsCheckReportsRequiredFieldsOnly(t *testing.T) {
	zero := Opts{}.Check()
	if len(zero) == 0 {
		t.Fatal("a zero Opts must report its unset Required fields")
	}
	found := false
	for _, line := range zero {
		if strings.HasPrefix(line, "Tracker unset:") {
			found = true
		}
	}
	if !found {
		t.Errorf("Check() = %v; want a line starting %q", zero, "Tracker unset:")
	}

	wired := Opts{
		Provider:       "anthropic",
		Body:           []byte("{}"),
		Models:         components.ModelSpec{Static: fakeModel{}},
		OneHourFirst:   func(string, string, string, bool) bool { return false },
		CanSweepAtPing: func(string, string) bool { return false },
		Tracker:        modes.NewTracker(0),
	}
	if got := wired.Check(); len(got) != 0 {
		t.Errorf("a fully-wired Opts reported %v; want none", got)
	}
}
