package keepalive

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/hostcheck"
	"github.com/rossoctl/context-guru/store"
)

// TestOptionsClassCoversEveryField guards optionsClass against drift from Options (#1796): a new
// field with no entry would otherwise ship with no decision on whether every host must set it.
func TestOptionsClassCoversEveryField(t *testing.T) {
	if missing := hostcheck.Unclassified(reflect.TypeOf(Options{}), optionsClass); len(missing) > 0 {
		t.Errorf("Options field(s) with no class in optionsClass: %v", missing)
	}
	if stale := hostcheck.Stale(reflect.TypeOf(Options{}), optionsClass); len(stale) > 0 {
		t.Errorf("optionsClass names field(s) Options no longer has: %v", stale)
	}
}

// TestRecordClassCoversEveryField is the same guard for Record.
func TestRecordClassCoversEveryField(t *testing.T) {
	if missing := hostcheck.Unclassified(reflect.TypeOf(Record{}), recordClass); len(missing) > 0 {
		t.Errorf("Record field(s) with no class in recordClass: %v", missing)
	}
	if stale := hostcheck.Stale(reflect.TypeOf(Record{}), recordClass); len(stale) > 0 {
		t.Errorf("recordClass names field(s) Record no longer has: %v", stale)
	}
}

func TestOptionsCheckReportsRequiredFieldsOnly(t *testing.T) {
	zero := Options{}.Check()
	if len(zero) != 1 || !strings.HasPrefix(zero[0], "Dispatcher unset:") {
		t.Errorf("Check() = %v; want exactly one line, starting %q", zero, "Dispatcher unset:")
	}
	wired := Options{Dispatcher: &fakeDispatcher{}}
	if got := wired.Check(); len(got) != 0 {
		t.Errorf("a fully-wired Options reported %v; want none", got)
	}
}

func TestRecordCheckReportsRequiredFieldsOnly(t *testing.T) {
	zero := Record{}.Check()
	if len(zero) == 0 {
		t.Fatal("a zero Record must report its unset Required fields")
	}
	found := false
	for _, line := range zero {
		if strings.HasPrefix(line, "Store unset:") {
			found = true
		}
	}
	if !found {
		t.Errorf("Check() = %v; want a line starting %q", zero, "Store unset:")
	}

	wired := Record{
		Key:       Key{Session: "s"},
		StartedAt: time.Now(),
		Body:      []byte("{}"),
		Provider:  "anthropic",
		Status:    200,
		Usage:     Usage{FreshInput: 1},
		UsageOK:   true,
		Policy:    Policy{MaxPings: 1},
		Store:     store.NewMemory(store.Options{}),
	}
	if got := wired.Check(); len(got) != 0 {
		t.Errorf("a fully-wired Record reported %v; want none", got)
	}
}
