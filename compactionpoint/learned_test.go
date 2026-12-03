package compactionpoint

import (
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/agent"
)

type memKV struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (k *memKV) Put(key string, b []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.m == nil {
		k.m = map[string][]byte{}
	}
	k.m[key] = b
}

func (k *memKV) Get(key string) ([]byte, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	b, ok := k.m[key]
	return b, ok
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newLearner() (Learner, *clock) {
	c := &clock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)}
	return Learner{Now: c.now}, c
}

var testKey = LearnKey{Client: ClientClaude, Model: "claude-opus-5", Route: "anthropic:messages", Version: "2.1.334"}

func TestLearnedNeedsThreeObservationsAndUsesTheMedian(t *testing.T) {
	l, c := newLearner()
	kv := &memKV{}
	l.Observe(kv, testKey, 367_000)
	l.Observe(kv, testKey, 366_000)
	if _, ok := l.Point(kv, testKey, 1_000_000); ok {
		t.Fatal("2 observations must not give a point")
	}
	c.t = c.t.Add(time.Hour)
	l.Observe(kv, testKey, 369_000)
	p, ok := l.Point(kv, testKey, 1_000_000)
	if !ok || p.Abs != 367_000 || p.Source != Learned || p.Kind() != KindAbsolute {
		t.Fatalf("got %+v ok=%v", p, ok)
	}
	if p.Frac < 0.366 || p.Frac > 0.368 {
		t.Errorf("frac %v", p.Frac)
	}
}

func TestLearnedExpiresOnAVersionChange(t *testing.T) {
	l, _ := newLearner()
	kv := &memKV{}
	for _, n := range []int{367_000, 367_100, 366_900} {
		l.Observe(kv, testKey, n)
	}
	newer := testKey
	newer.Version = "2.1.400"
	if _, ok := l.Point(kv, newer, 0); ok {
		t.Error("a version change must drop the value")
	}
	// An observation under the new version starts a new record.
	l.Observe(kv, newer, 400_000)
	if _, ok := l.Point(kv, testKey, 0); ok {
		t.Error("the old version has no record any more")
	}
}

func TestLearnedSevenDayExpiry(t *testing.T) {
	l, c := newLearner()
	kv := &memKV{}
	for _, n := range []int{367_000, 367_100, 366_900} {
		l.Observe(kv, testKey, n)
	}
	c.t = c.t.Add(LearnedTTL - time.Minute)
	if _, ok := l.Point(kv, testKey, 0); !ok {
		t.Fatal("just under 7 days must still count")
	}
	c.t = c.t.Add(2 * time.Minute)
	if _, ok := l.Point(kv, testKey, 0); ok {
		t.Fatal("over 7 days must expire")
	}
}

func TestLearnedClockGoingBackDropsTheObservation(t *testing.T) {
	l, c := newLearner()
	kv := &memKV{}
	for _, n := range []int{367_000, 367_100, 366_900} {
		l.Observe(kv, testKey, n)
	}
	c.t = c.t.Add(-time.Hour)
	if _, ok := l.Point(kv, testKey, 0); ok {
		t.Fatal("an observation from the future must not count")
	}
}

func TestLearnedTwoClustersTakeTheNewestOne(t *testing.T) {
	l, c := newLearner()
	kv := &memKV{}
	for _, n := range []int{967_000, 966_000, 968_000, 367_000, 368_000, 366_000} {
		l.Observe(kv, testKey, n)
		c.t = c.t.Add(time.Minute)
	}
	p, ok := l.Point(kv, testKey, 1_000_000)
	if !ok || p.Abs != 367_000 {
		t.Fatalf("newest cluster is about 367k: %+v %v", p, ok)
	}
	// A new 1M observation makes the 967k cluster newest, but it has 4 members now.
	l.Observe(kv, testKey, 965_000)
	p, ok = l.Point(kv, testKey, 1_000_000)
	if !ok || p.Abs < 960_000 {
		t.Fatalf("newest cluster is about 967k: %+v %v", p, ok)
	}
	// A newest cluster with fewer than 3 members gives no point.
	kv2 := &memKV{}
	for _, n := range []int{367_000, 368_000, 366_000, 967_000, 966_000} {
		l.Observe(kv2, testKey, n)
		c.t = c.t.Add(time.Minute)
	}
	if _, ok := l.Point(kv2, testKey, 1_000_000); ok {
		t.Error("a 2-member newest cluster must not learn")
	}
}

func TestLearnedIgnoresSmallObservationsAndBoundsTheRecord(t *testing.T) {
	l, c := newLearner()
	kv := &memKV{}
	for i := 0; i < 5; i++ {
		l.Observe(kv, testKey, 40_000) // a manual /compact on a small context
	}
	if len(kv.m) != 0 {
		t.Fatal("a small observation must write nothing")
	}
	for i := 0; i < 40; i++ {
		l.Observe(kv, testKey, 367_000+i)
		c.t = c.t.Add(time.Second)
	}
	rec := load(kv, testKey.storeKey())
	if len(rec.Obs) != maxObserved {
		t.Fatalf("record holds %d", len(rec.Obs))
	}
}

func TestLearnedNeedsAKnownClientModelAndVersion(t *testing.T) {
	l, _ := newLearner()
	kv := &memKV{}
	for _, k := range []LearnKey{
		{}, {Client: ClientClaude, Model: "m"}, {Client: ClientClaude, Version: "1"}, {Model: "m", Version: "1"},
	} {
		for i := 0; i < 4; i++ {
			l.Observe(kv, k, 367_000)
		}
		if _, ok := l.Point(kv, k, 0); ok {
			t.Errorf("key %+v must not learn", k)
		}
	}
	if len(kv.m) != 0 {
		t.Error("nothing may be written")
	}
	l.Observe(nil, testKey, 367_000) // no store: no panic
	if _, ok := l.Point(nil, testKey, 0); ok {
		t.Error("no store, no point")
	}
}

func TestLearnedKeysAreSeparate(t *testing.T) {
	l, _ := newLearner()
	kv := &memKV{}
	other := testKey
	other.Route = "bedrock:messages"
	for i := 0; i < 3; i++ {
		l.Observe(kv, testKey, 367_000)
	}
	if _, ok := l.Point(kv, other, 0); ok {
		t.Error("another route must not read this record")
	}
	other = testKey
	other.Model = "claude-haiku-4-5"
	if _, ok := l.Point(kv, other, 0); ok {
		t.Error("another model must not read this record")
	}
}

func TestLearnKeyForIsClaudeCodeOnly(t *testing.T) {
	cc := agent.IdentifyUserAgent("claude-cli/2.1.334 (external, cli)")
	if k := LearnKeyFor(cc, "claude-opus-5", "r"); k.Client != ClientClaude || k.Version != "2.1.334" {
		t.Errorf("claude: %+v", k)
	}
	for _, ua := range []string{"codex_cli_rs/0.160.0", "curl/8", "bobshell/1.0", ""} {
		if k := LearnKeyFor(agent.IdentifyUserAgent(ua), "m", "r"); k.ok() {
			t.Errorf("%q must not learn: %+v", ua, k)
		}
	}
	if k := LearnKeyFor(agent.IdentifyUserAgent("claude-cli/ (x)"), "m", "r"); k.ok() {
		t.Error("no version, no learning")
	}
}

func TestLearnedDisagreementIsCountedAndTheSettingStays(t *testing.T) {
	l, _ := newLearner()
	kv := &memKV{}
	for i := 0; i < 3; i++ {
		l.Observe(kv, testKey, 367_000)
	}
	before := LearnedDisagreements()
	l.NoteDisagreement(kv, testKey, Point{Abs: 360_000, Source: Configured}) // 2% off
	if LearnedDisagreements() != before {
		t.Error("a close value is not a disagreement")
	}
	l.NoteDisagreement(kv, testKey, Point{Abs: 1_000_000, Source: Configured})
	if LearnedDisagreements() != before+1 {
		t.Error("1M against 367k must count")
	}
	l.NoteDisagreement(kv, testKey, Point{Frac: 0.5, Source: Configured}) // not absolute: skipped
	if LearnedDisagreements() != before+1 {
		t.Error("a fraction is not compared")
	}
}

func TestLearnedRecordedRoundTrip(t *testing.T) {
	p := Recorded("claude-opus-5", 367_000, string(Learned))
	if p.Source != Learned || p.Abs != 367_000 || !p.FromClient() {
		t.Errorf("%+v", p)
	}
}
