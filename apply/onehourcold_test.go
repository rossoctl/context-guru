package apply

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/modes"
	"github.com/rossoctl/context-guru/store"
	_ "modernc.org/sqlite"
)

// #1654. A request sent at 1 hour (OneHourFirst) must leave the 1-hour tier for the next request's cold test, once
// the host confirms it. Before, the next request read the tier of the body the client sent (5 minutes).

type verdict struct {
	cold bool
	ttl  time.Duration
}

type verdictSpy struct{ seen *[]verdict }

func (verdictSpy) Name() string                 { return "verdictspy" }
func (verdictSpy) Enabled(*components.Ctx) bool { return true }
func (s verdictSpy) Reformat(_ *bschemas.BifrostChatRequest, _ *components.Report, c *components.Ctx) error {
	*s.seen = append(*s.seen, verdict{c.ColdCache, time.Duration(c.CacheTTLMs) * time.Millisecond})
	return nil
}

var oneHourColdBody = []byte(`{"model":"claude-opus-5","messages":[` +
	`{"role":"user","content":[{"type":"text","text":"fix the failing test","cache_control":{"type":"ephemeral"}}]},` +
	`{"role":"user","content":"more"}]}`)

var oneHourColdBase = time.Unix(1_700_000_000, 0)

// oneHourColdRun sends one request. confirm=false plays a request the provider refused.
func oneHourColdRun(st store.Store, tr *modes.Tracker, seen *[]verdict, oneHour bool, at time.Duration, confirm bool) Result {
	pipe := components.NewPipeline([]components.Component{verdictSpy{seen}}, nil)
	o := Opts{Provider: bschemas.Anthropic, Body: oneHourColdBody, Tracker: tr, Tenant: "t", Now: oneHourColdBase.Add(at)}
	if oneHour {
		o.OneHourFirst = func(_, _, _ string, _ bool) bool { return true }
	}
	res := BodyOpts(context.Background(), pipe, st, o)
	if confirm {
		ConfirmRealTouch(st, res.Trace.TouchAlias, res.TouchAtMs, res.TouchSeq)
	}
	return res
}

func TestARelabelToOneHourIsWarmFor60MinutesAfterIt(t *testing.T) {
	m := time.Minute
	for _, tc := range []struct {
		name    string
		oneHour bool
		at      time.Duration
		cold    bool
		ttl     time.Duration
	}{
		{"1-hour relabel: warm at 8 minutes", true, 8 * m, false, time.Hour},
		{"1-hour relabel: warm at 59 minutes", true, 59 * m, false, time.Hour},
		{"1-hour relabel: cold at 66 minutes", true, 66 * m, true, time.Hour},
		{"no relabel (auto): cold at 8 minutes", false, 8 * m, true, 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen []verdict
			st, tr := store.NewMemory(store.Options{}), modes.NewTracker(0)
			oneHourColdRun(st, tr, &seen, tc.oneHour, 0, true)
			seen = nil
			oneHourColdRun(st, tr, &seen, tc.oneHour, tc.at, true)
			if len(seen) != 1 || seen[0].cold != tc.cold || seen[0].ttl != tc.ttl {
				t.Fatalf("got %+v, want cold=%v ttl=%v", seen, tc.cold, tc.ttl)
			}
		})
	}
}

// Request 3 comes 61 minutes after request 2, not after request 1: each accepted request renews the entry.
func TestTheOneHourClockRunsFromTheLatestRequest(t *testing.T) {
	var seen []verdict
	st, tr := store.NewMemory(store.Options{}), modes.NewTracker(0)
	oneHourColdRun(st, tr, &seen, true, 0, true)
	oneHourColdRun(st, tr, &seen, true, 40*time.Minute, true)
	seen = nil
	oneHourColdRun(st, tr, &seen, true, 80*time.Minute, true) // 40 minutes after request 2
	if len(seen) != 1 || seen[0].cold {
		t.Fatalf("40 minutes after the latest request: %+v, want warm", seen)
	}
	seen = nil
	oneHourColdRun(st, tr, &seen, true, 80*time.Minute+66*time.Minute, true)
	if len(seen) != 1 || !seen[0].cold {
		t.Fatalf("66 minutes after the latest request: %+v, want cold", seen)
	}
}

// A request the provider refused earned no 1-hour tier: the next request is judged as before.
func TestAFailedRelabelledRequestLeavesNoOneHourTier(t *testing.T) {
	var seen []verdict
	st, tr := store.NewMemory(store.Options{}), modes.NewTracker(0)
	oneHourColdRun(st, tr, &seen, false, 0, true)             // plain, accepted
	oneHourColdRun(st, tr, &seen, true, 2*time.Minute, false) // relabelled, never confirmed
	seen = nil
	oneHourColdRun(st, tr, &seen, true, 10*time.Minute, true)
	if len(seen) != 1 || !seen[0].cold || seen[0].ttl != 5*time.Minute {
		t.Fatalf("after a failed relabelled request: %+v, want cold with 5 minutes", seen)
	}
}

// A failed relabelled request over a standing 1-hour ping keeps the ping's hour (the carry).
func TestAFailedRelabelledRequestKeepsAPingsHour(t *testing.T) {
	var seen []verdict
	st, tr := store.NewMemory(store.Options{}), modes.NewTracker(0)
	oneHourColdRun(st, tr, &seen, false, 0, true)
	RecordCacheTouchTier(st, "t", oneHourColdBody, bschemas.Anthropic, oneHourColdBase.Add(4*time.Minute).UnixMilli(), true)
	oneHourColdRun(st, tr, &seen, true, 6*time.Minute, false)
	seen = nil
	oneHourColdRun(st, tr, &seen, true, 20*time.Minute, true)
	if len(seen) != 1 || seen[0].cold || seen[0].ttl != time.Hour {
		t.Fatalf("got %+v, want warm with 1 hour", seen)
	}
}

func TestThePendingMarkReadsAsNoTierUntilConfirmed(t *testing.T) {
	st := store.NewMemory(store.Options{})
	get := func() string { b, _ := st.Get(store.SeenPrefix + "a"); return string(b) }
	_, seq := aliasSeenWrite(st, "a", 3000)
	markOneHourPending(st, "a", 3000, seq)
	v := parseSeenState([]byte(get()))
	if !v.pendingOneHour || v.oneHour || v.at != 3000 || v.seq != seq {
		t.Fatalf("pending value %q parsed as %+v", get(), v)
	}
	ConfirmRealTouch(st, "a", 3000, seq+1) // another request's confirm
	if get() == "3000:1h" {
		t.Fatal("a confirm of another request promoted the mark")
	}
	ConfirmRealTouch(st, "a", 3000, seq)
	if got := get(); got != "3000:1h" {
		t.Fatalf("after the confirm: %q, want 3000:1h", got)
	}
	// Over a standing ping, the carry stays in the pending value.
	RecordCacheTouchAliasTier(st, "b", 2000, true)
	_, seq = aliasSeenWrite(st, "b", 3000)
	markOneHourPending(st, "b", 3000, seq)
	b, _ := st.Get(store.SeenPrefix + "b")
	if v := parseSeenState(b); !v.pendingOneHour || v.carriedAt != 2000 || v.seq != seq || v.at != 3000 {
		t.Fatalf("pending over a carry %q parsed as %+v", b, v)
	}
}

// The mark lives in cg:seen:, a persisted record: it survives a restart like the other clocks.
func TestTheOneHourMarkSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	open := func() (*store.Memory, *store.Disk) {
		db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		d, err := store.OpenDisk(db, store.DiskOptions{LoadTimeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		m := store.NewMemory(store.Options{StateTTLSeconds: 86400})
		m.AttachDisk(d)
		return m, d
	}
	var seen []verdict
	m1, d1 := open()
	oneHourColdRun(m1, modes.NewTracker(0), &seen, true, 0, true)
	d1.Close()
	m2, d2 := open()
	defer d2.Close()
	seen = nil
	oneHourColdRun(m2, modes.NewTracker(0), &seen, true, 8*time.Minute, true)
	if len(seen) != 1 || seen[0].cold || seen[0].ttl != time.Hour {
		t.Fatalf("after a restart: %+v, want warm with 1 hour", seen)
	}
}

// A relabelled request over a standing 1-hour ping, confirmed, leaves the plain 1-hour tier and no carry.
func TestAConfirmedRelabelOverAPingLeavesThePlainOneHourTier(t *testing.T) {
	var seen []verdict
	st, tr := store.NewMemory(store.Options{}), modes.NewTracker(0)
	oneHourColdRun(st, tr, &seen, false, 0, true)
	RecordCacheTouchTier(st, "t", oneHourColdBody, bschemas.Anthropic, oneHourColdBase.Add(4*time.Minute).UnixMilli(), true)
	res := oneHourColdRun(st, tr, &seen, true, 6*time.Minute, true)
	b, _ := st.Get(store.SeenPrefix + res.Trace.TouchAlias)
	want := strconv.FormatInt(oneHourColdBase.Add(6*time.Minute).UnixMilli(), 10) + ":1h"
	if string(b) != want {
		t.Fatalf("stored %q, want %q", b, want)
	}
	seen = nil
	oneHourColdRun(st, tr, &seen, true, 14*time.Minute, true)
	if len(seen) != 1 || seen[0].cold || seen[0].ttl != time.Hour {
		t.Fatalf("got %+v, want warm with 1 hour", seen)
	}
}
