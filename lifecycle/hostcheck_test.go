package lifecycle

import (
	"context"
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

// TestModeInputClassCoversEveryField is the same guard for ModeInput (#1850).
func TestModeInputClassCoversEveryField(t *testing.T) {
	if missing := hostcheck.Unclassified(reflect.TypeOf(ModeInput{}), modeInputClass); len(missing) > 0 {
		t.Errorf("ModeInput field(s) with no class in modeInputClass: %v", missing)
	}
	if stale := hostcheck.Stale(reflect.TypeOf(ModeInput{}), modeInputClass); len(stale) > 0 {
		t.Errorf("modeInputClass names field(s) ModeInput no longer has: %v", stale)
	}
}

// TestModeInputBorrowedClassesAreKnownToApply walks every entry of modeInputClass whose class comes
// from apply.Opts (borrowOptsClasses records them while the registry is built, so there is no second
// list of names here). It fails when apply has no such field (a rename or a typo), which
// borrowOptsClasses would hide as Optional. It also fails when ModeInput has no such field.
func TestModeInputBorrowedClassesAreKnownToApply(t *testing.T) {
	if len(borrowedFromApply) == 0 {
		t.Fatal("no entry of modeInputClass is borrowed from apply.Opts; the walk checks nothing")
	}
	if len(unknownToApply) > 0 {
		t.Errorf("modeInputClass borrows field(s) apply.Opts does not classify: %v", unknownToApply)
	}
	for _, name := range borrowedFromApply {
		c, ok := apply.OptsFieldClass(name)
		if !ok || c.Effect == "" {
			t.Errorf("apply.Opts has no classified field %q", name)
		}
		if modeInputClass[name] != c {
			t.Errorf("modeInputClass[%q] = %+v, want apply's %+v", name, modeInputClass[name], c)
		}
	}
	if stale := hostcheck.Stale(reflect.TypeOf(ModeInput{}), modeInputClass); len(stale) > 0 {
		t.Errorf("modeInputClass names field(s) ModeInput no longer has: %v", stale)
	}
}

// wiredModeInput is a ModeInput a correct full host builds: every Required field set.
func wiredModeInput() ModeInput {
	return ModeInput{
		Request:        Request{Provider: "anthropic", Body: []byte("{}"), Models: components.ModelSpec{}},
		Mode:           components.ModeSync,
		CanSweepAtPing: func(string, string) bool { return false },
		OneHourFirst:   func(string, string, string, bool) bool { return false },
	}
}

// TestModeInputCheckReportsEachForgottenHook drops one hook at a time from a wired input. Each drop
// of a Required hook must report that hook and no other. Each Optional hook (a nil that is a full
// answer) must report nothing, so a host that leaves it nil on purpose gets no false warning.
func TestModeInputCheckReportsEachForgottenHook(t *testing.T) {
	if got := wiredModeInput().Check(); len(got) != 0 {
		t.Fatalf("a fully wired ModeInput reported %v; want none", got)
	}
	// ResolveHeadTTL and PrefixAsk are nil in wiredModeInput: a host with no strategies and no
	// prefix question. They must not report.
	for _, name := range []string{"CanSweepAtPing", "OneHourFirst"} {
		in := wiredModeInput()
		reflect.ValueOf(&in).Elem().FieldByName(name).Set(reflect.Zero(reflect.ValueOf(in).FieldByName(name).Type()))
		got := in.Check()
		if len(got) != 1 || !strings.HasPrefix(got[0], name+" unset:") {
			t.Errorf("dropping %s: Check() = %v; want one line starting %q", name, got, name+" unset:")
		}
	}
	if got := (ModeInput{}).Check(); len(got) != 3 {
		t.Errorf("a zero ModeInput reported %v; want Request, CanSweepAtPing and OneHourFirst", got)
	}
}

// TestApplyModeWarnsOnceAndDoesNotChangeTheRequest drives ApplyMode itself, so a regression that
// drops the WARN call shows here. The result with a forgotten hook must equal the result with the
// hook set to the answer the fallback gives: the warning is the only difference.
func TestApplyModeWarnsOnceAndDoesNotChangeTheRequest(t *testing.T) {
	modeWarnOnce = sync.Once{}
	buf := captureLog(t)
	body := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`)
	mk := func(wired bool) ModeInput {
		in := wiredModeInput()
		in.Request.Body = body
		if !wired {
			in.CanSweepAtPing, in.OneHourFirst = nil, nil
		}
		return in
	}
	pipe := components.NewPipeline(nil, nil)
	want := ApplyMode(context.Background(), pipe, newStore(), mk(true))
	if s := buf.String(); strings.Contains(s, "lifecycle.ModeInput") {
		t.Fatalf("a fully wired ModeInput logged a WARN: %q", s)
	}

	modeWarnOnce = sync.Once{}
	got := ApplyMode(context.Background(), pipe, newStore(), mk(false))
	first := buf.String()
	if !strings.Contains(first, "lifecycle.ModeInput") || !strings.Contains(first, "CanSweepAtPing unset:") ||
		!strings.Contains(first, "OneHourFirst unset:") {
		t.Fatalf("ApplyMode did not WARN about the forgotten hooks; log = %q", first)
	}
	ApplyMode(context.Background(), pipe, newStore(), mk(false))
	if second := buf.String(); second != first {
		t.Errorf("a second ApplyMode call logged again: got %q, want no change from %q", second, first)
	}
	if string(got.Body) != string(want.Body) || got.Changed != want.Changed {
		t.Errorf("a forgotten hook changed the result: body %q changed %v, want body %q changed %v",
			got.Body, got.Changed, want.Body, want.Changed)
	}
}
