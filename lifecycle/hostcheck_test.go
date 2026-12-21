package lifecycle

import (
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/hostcheck"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

// logBuf captures what slog writes while a test runs. It restores the old logger in the cleanup.
// (Same pattern as keepalive/onehour_test.go's captureLog; lifecycle has no helper of its own yet.)
type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureLog(t *testing.T) *logBuf {
	t.Helper()
	buf := &logBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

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

// TestPrepareWarnsOnceWhenARequiredFieldIsMissing drives Prepare itself, not just Pre.Check(), so
// a regression that drops the hostcheck.Warn call from Prepare (or breaks its wiring) shows here.
// preWarnOnce is reset first: Prepare may already have run, in an earlier test of this package,
// before this one starts, which would otherwise make the Once look already "spent".
func TestPrepareWarnsOnceWhenARequiredFieldIsMissing(t *testing.T) {
	preWarnOnce = sync.Once{}
	buf := captureLog(t)

	Prepare(Pre{}) // every Required field unset: Pipe, Store, Orig, Apply, Arrive, Account
	first := buf.String()
	if !strings.Contains(first, "lifecycle.Pre") || !strings.Contains(first, "Arrive unset:") {
		t.Fatalf("Prepare did not WARN about its missing Required fields; log = %q", first)
	}

	Prepare(Pre{}) // a second call must not log a second WARN: the sync.Once already fired
	if second := buf.String(); second != first {
		t.Errorf("a second Prepare call logged again: got %q, want no change from %q", second, first)
	}
}

// TestFinishWarnsOnceWhenARequiredFieldIsMissing is TestPrepareWarnsOnceWhenARequiredFieldIsMissing
// for Finish/Fin.
func TestFinishWarnsOnceWhenARequiredFieldIsMissing(t *testing.T) {
	finWarnOnce = sync.Once{}
	buf := captureLog(t)

	Finish(Fin{}) // every Required field unset: Store, Touch
	first := buf.String()
	if !strings.Contains(first, "lifecycle.Fin") || !strings.Contains(first, "Touch unset:") {
		t.Fatalf("Finish did not WARN about its missing Required fields; log = %q", first)
	}

	Finish(Fin{}) // a second call must not log a second WARN: the sync.Once already fired
	if second := buf.String(); second != first {
		t.Errorf("a second Finish call logged again: got %q, want no change from %q", second, first)
	}
}
