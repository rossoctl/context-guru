package accrec

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
)

func sharedBody(msgs ...string) accountant.Body {
	var m [][]byte
	for _, s := range msgs {
		m = append(m, []byte(s))
	}
	return accountant.NewBody(nil, [][]byte{[]byte("sys")}, m)
}

func bpAt(sec accountant.Section, i int) []accountant.Breakpoint {
	return []accountant.Breakpoint{{Pos: accountant.Position{Section: sec, Index: i}, TTL: "5m"}}
}

func TestSharedWarm(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	ttl := 5 * time.Minute
	sys0 := accountant.Position{Section: accountant.SectionSystem, Index: 0}
	msg1 := accountant.Position{Section: accountant.SectionMessages, Index: 1}
	for _, tc := range []struct {
		name    string
		sibAt   time.Duration
		sibBody accountant.Body
		sibBPs  []accountant.Breakpoint
		sibID   string
		want    *accountant.Position
	}{
		{"a sibling shares the system block", time.Minute, sharedBody("x"), bpAt(accountant.SectionSystem, 0), "sub", &sys0},
		{"a sibling shares two messages", time.Minute, sharedBody("a", "b", "z"), bpAt(accountant.SectionMessages, 1), "sub", &msg1},
		// Issue #1079: a sibling with no breakpoint (automatic prefix caching) kept the whole shared
		// prefix warm, as the library's rule says (accountant design 5.1). It used to credit nothing.
		{"a sibling without breakpoints kept the shared prefix", time.Minute, sharedBody("a", "b", "z"), nil, "sub", &msg1},
		{"the sibling's mark is past the shared prefix", time.Minute, sharedBody("a", "z"), bpAt(accountant.SectionMessages, 1), "sub", nil},
		{"the sibling is older than the TTL", -time.Minute, sharedBody("a", "b"), bpAt(accountant.SectionMessages, 1), "sub", nil},
		{"the same thread is not a sibling", time.Minute, sharedBody("a", "b"), bpAt(accountant.SectionMessages, 1), "main", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSiblingStore()
			sibAt := t0.Add(tc.sibAt)
			if tc.sibAt < 0 {
				sibAt = t0.Add(-ttl - time.Minute)
			}
			_ = s.SharedWarm("s1", tc.sibID, sibAt, ttl, tc.sibBody, tc.sibBPs)
			at := t0.Add(2 * time.Minute)
			if tc.sibID == "main" {
				// the thread's own earlier request is replaced, not compared
				at = t0.Add(2 * time.Minute)
			}
			got := s.SharedWarm("s1", "main", at, ttl, sharedBody("a", "b", "c"), bpAt(accountant.SectionMessages, 2))
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("SharedWarm %+v, want nil", *got)
			case tc.want != nil && (got == nil || *got != *tc.want):
				t.Fatalf("SharedWarm %v, want %+v", got, *tc.want)
			}
		})
	}
}

// Another session's thread is never a sibling.
func TestSharedWarmIsPerSession(t *testing.T) {
	s := NewSiblingStore()
	t0 := time.Unix(1_700_000_000, 0)
	_ = s.SharedWarm("other", "sub", t0, 5*time.Minute, sharedBody("a"), bpAt(accountant.SectionSystem, 0))
	if got := s.SharedWarm("s1", "main", t0.Add(time.Minute), 5*time.Minute, sharedBody("a"), nil); got != nil {
		t.Fatalf("SharedWarm %+v across sessions", *got)
	}
}

// A session keeps at most siblingThreadsMax threads: the oldest goes first.
func TestSharedWarmBoundsThreadsPerSession(t *testing.T) {
	s := NewSiblingStore()
	t0 := time.Unix(1_700_000_000, 0)
	for i := 0; i < siblingThreadsMax+10; i++ {
		s.SharedWarm("s1", fmt.Sprintf("t%03d", i), t0.Add(time.Duration(i)*time.Second), time.Hour, sharedBody("a"), nil)
	}
	ss := s.session("s1")
	if n := len(ss.threads); n != siblingThreadsMax {
		t.Fatalf("threads = %d, want %d", n, siblingThreadsMax)
	}
	if _, ok := ss.threads["t000"]; ok {
		t.Fatal("the oldest thread was kept")
	}
	if _, ok := ss.threads[fmt.Sprintf("t%03d", siblingThreadsMax+9)]; !ok {
		t.Fatal("the newest thread was dropped")
	}
}

// The store keeps at most siblingsMax sessions and drops the least recently used.
func TestSharedWarmBoundsSessions(t *testing.T) {
	s := NewSiblingStore()
	t0 := time.Unix(1_700_000_000, 0)
	for i := 0; i < siblingsMax; i++ {
		s.SharedWarm(fmt.Sprintf("s%d", i), "main", t0, time.Hour, sharedBody("a"), nil)
	}
	s.SharedWarm("s0", "main", t0, time.Hour, sharedBody("a"), nil) // s0 is now the most recent
	s.SharedWarm("new", "main", t0, time.Hour, sharedBody("a"), nil)
	if len(s.m) != siblingsMax {
		t.Fatalf("sessions = %d, want %d", len(s.m), siblingsMax)
	}
	if _, ok := s.m["s0"]; !ok {
		t.Fatal("the recently used session was dropped")
	}
	if _, ok := s.m["s1"]; ok {
		t.Fatal("the least recently used session was kept")
	}
}

// A sibling's 1-hour ask is confirmed by its usage: when the gateway billed no 1-hour write, the entry lives 5 minutes
// (LowerOneHour), and a reader 8 minutes later no longer counts it.
func TestSharedWarmSiblingBilledAtFiveMinutes(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	oneHour := []accountant.Breakpoint{{Pos: accountant.Position{Section: accountant.SectionSystem, Index: 0}, TTL: "1h"}}
	for _, lower := range []bool{false, true} {
		s := NewSiblingStore()
		_, ref := s.Enter("s1", "sub", t0, time.Hour, sharedBody("x"), oneHour)
		if lower {
			s.LowerOneHour(ref)
		}
		got := s.SharedWarm("s1", "main", t0.Add(8*time.Minute), 5*time.Minute, sharedBody("x"), nil)
		if lower == (got != nil) {
			t.Fatalf("lowered=%v: SharedWarm %v", lower, got)
		}
	}
}

// A breakpoint that asks for 5 minutes lives exactly 5 minutes, even when its entry's own ttl is
// longer (1 hour): a reader 8 minutes later gets no credit for it. bpLife used to special-case only
// "1h" and fall back to the entry's own ttl for everything else, so a "5m" breakpoint on a 1-hour
// entry rode the full hour instead of expiring at 5 minutes (context-guru#1715).
func TestSharedWarmFiveMinuteBreakpointExpiresAtFiveMinutes(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	fiveMin := []accountant.Breakpoint{{Pos: accountant.Position{Section: accountant.SectionSystem, Index: 0}, TTL: "5m"}}
	s := NewSiblingStore()
	s.Enter("s1", "sub", t0, time.Hour, sharedBody("x"), fiveMin)
	if got := s.SharedWarm("s1", "main", t0.Add(8*time.Minute), time.Hour, sharedBody("x"), nil); got != nil {
		t.Fatalf("SharedWarm %v at 8m past a 5m breakpoint, want nil", *got)
	}
}

// The state file keeps the store: an exported store, imported into a new one, gives the same answer. The import keeps
// the bounds of the live store.
func TestSiblingStoreExportImport(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	s := NewSiblingStore()
	s.SharedWarm("s1", "sub", t0, 5*time.Minute, sharedBody("a"), bpAt(accountant.SectionSystem, 0))
	for i := 0; i < siblingThreadsMax+5; i++ {
		s.SharedWarm("s2", fmt.Sprintf("t%03d", i), t0.Add(time.Duration(i)*time.Second), time.Hour, sharedBody("a"), nil)
	}
	b, err := json.Marshal(s.Export())
	if err != nil {
		t.Fatal(err)
	}
	var in map[string]map[string]siblingWire
	if err := json.Unmarshal(b, &in); err != nil {
		t.Fatal(err)
	}
	n := NewSiblingStore()
	n.Import(in)
	if got := n.SharedWarm("s1", "main", t0.Add(time.Minute), 5*time.Minute, sharedBody("a"), nil); got == nil {
		t.Fatal("the restored store lost the sibling")
	}
	if got := len(n.session("s2").threads); got != siblingThreadsMax {
		t.Fatalf("threads after import = %d, want %d", got, siblingThreadsMax)
	}
}
