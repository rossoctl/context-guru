package lifecycle

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/hostcheck"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

// TestPreClassCoversEveryField guards preClass against drift from Pre (#1796): a new field with
// no entry would otherwise ship with no decision on whether every host must set it.
func TestPreClassCoversEveryField(t *testing.T) {
	if missing := hostcheck.Unclassified(reflect.TypeOf(Pre{}), preClass); len(missing) > 0 {
		t.Errorf("Pre field(s) with no class in preClass: %v", missing)
	}
	if stale := hostcheck.Stale(reflect.TypeOf(Pre{}), preClass); len(stale) > 0 {
		t.Errorf("preClass names field(s) Pre no longer has: %v", stale)
	}
}

// TestFinClassCoversEveryField is the same guard for Fin.
func TestFinClassCoversEveryField(t *testing.T) {
	if missing := hostcheck.Unclassified(reflect.TypeOf(Fin{}), finClass); len(missing) > 0 {
		t.Errorf("Fin field(s) with no class in finClass: %v", missing)
	}
	if stale := hostcheck.Stale(reflect.TypeOf(Fin{}), finClass); len(stale) > 0 {
		t.Errorf("finClass names field(s) Fin no longer has: %v", stale)
	}
}

func TestPreCheckReportsRequiredFieldsOnly(t *testing.T) {
	zero := Pre{}.Check()
	if len(zero) == 0 {
		t.Fatal("a zero Pre must report its unset Required fields")
	}
	found := false
	for _, line := range zero {
		if strings.HasPrefix(line, "Arrive unset:") {
			found = true
		}
	}
	if !found {
		t.Errorf("Check() = %v; want a line starting %q", zero, "Arrive unset:")
	}

	wired := Pre{
		Pipe:  components.NewPipeline(nil, nil),
		Store: &storePersists{},
		Orig:  []byte("{}"),
		Apply: func(body []byte, threadOf func(string) thread.Result) ([]byte, time.Duration, apply.Trace) {
			return body, 0, apply.Trace{}
		},
		Arrive: func(session, threadID string) {},
		Account: func(th thread.Result, body []byte, tr apply.Trace, client func() []byte, adjust func([]byte) []byte) {
		},
	}
	if got := wired.Check(); len(got) != 0 {
		t.Errorf("a fully-wired Pre reported %v; want none", got)
	}
}

type storePersists struct{}

func (storePersists) Persists() bool { return false }

func TestFinCheckReportsRequiredFieldsOnly(t *testing.T) {
	zero := Fin{}.Check()
	if len(zero) == 0 {
		t.Fatal("a zero Fin must report its unset Required fields")
	}
	found := false
	for _, line := range zero {
		if strings.HasPrefix(line, "Touch unset:") {
			found = true
		}
	}
	if !found {
		t.Errorf("Check() = %v; want a line starting %q", zero, "Touch unset:")
	}

	wired := Fin{
		Store:    store.NewMemory(store.Options{}),
		Session:  "s",
		ThreadID: thread.Primary,
		Touch:    func() {},
	}
	if got := wired.Check(); len(got) != 0 {
		t.Errorf("a fully-wired Fin reported %v; want none", got)
	}
}
