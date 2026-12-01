package accrec

import (
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/components"
)

// These tests pin how SiblingStore credits a shared prefix (accountant R54), with and without keep-alive
// pings. Two sub-agents, a and b, share an 1,800-token system prefix. Each has a 400-token turn of its own.
// A request is credited the shared prefix (2,200 tokens in all) unless a sibling kept it warm (400 tokens).

func sibBody(turn string) accountant.Body {
	return accountant.NewBody(nil, [][]byte{[]byte("the shared system prompt")}, [][]byte{[]byte(turn)})
}

func sibBPs() []accountant.Breakpoint {
	return []accountant.Breakpoint{
		{Pos: accountant.Position{Section: accountant.SectionSystem, Index: 0}, TTL: "5m"},
		{Pos: accountant.Position{Section: accountant.SectionMessages, Index: 0}, TTL: "5m"},
	}
}

// sibRequest ends one request of thread, which started at at, and returns the rescue tokens it is credited.
func sibRequest(s *SiblingStore, thread string, at time.Time) int {
	shared := s.SharedWarm("s1", thread, at, 5*time.Minute, sibBody("turn of "+thread), sibBPs())
	if shared != nil && shared.Section == accountant.SectionSystem {
		return 400
	}
	return 1800 + 400
}

func sibPing(t *testing.T, thread string, start time.Time) {
	t.Helper()
	const dur = 2 * time.Second
	r := components.KeepAliveReport{Session: "s1", Thread: thread, Model: "m", Route: "h", Status: 200,
		CacheRead: 2200, Output: 1, DurationMs: float64(dur.Milliseconds()), TS: start.Add(dur).UnixMilli(),
		Window: start.Add(-time.Minute)}
	if _, ok := PingSavings(r, NewPingStore(), PingCalls{}); !ok {
		t.Fatal("ping not converted")
	}
}

// Requests in sequence: the first pays the shared write, the second reads it. The pair is credited 2,600 tokens,
// in either order, with or without pings between the first requests and the second ones.
func TestSharedPrefixIsCreditedOnceForRequestsInSequence(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	for _, tc := range []struct {
		name         string
		first        string
		pings        bool
		wantA, wantB int
	}{
		{"a asks first", "a", false, 2200, 400},
		{"b asks first", "b", false, 400, 2200},
		// A keep-alive ping does not touch the sibling store: it changes neither result.
		{"a asks first, both pinged", "a", true, 2200, 400},
		{"b asks first, both pinged", "b", true, 400, 2200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSiblingStore()
			sibRequest(s, "a", t0)
			sibRequest(s, "b", t0.Add(time.Second))
			if tc.pings {
				sibPing(t, "a", t0.Add(4*time.Minute))
				sibPing(t, "b", t0.Add(4*time.Minute+time.Second))
			}
			got := map[string]int{}
			second := "b"
			if tc.first == "b" {
				second = "a"
			}
			got[tc.first] = sibRequest(s, tc.first, t0.Add(8*time.Minute))
			got[second] = sibRequest(s, second, t0.Add(8*time.Minute+time.Second))
			if got["a"] != tc.wantA || got["b"] != tc.wantB || got["a"]+got["b"] != 2600 {
				t.Fatalf("credits a=%d b=%d, want a=%d b=%d (total 2600)", got["a"], got["b"], tc.wantA, tc.wantB)
			}
		})
	}
}

// Requests in parallel: both are in flight, and the store records a request only when it ends, with its start
// time. A request that started before the other is not a sibling read for it. So neither sees the other, and
// both are credited the shared prefix: 4,400 tokens in all.
//
// This is correct. Without pings both requests would miss the cache, and both would pay the shared write: the
// provider does not merge two cache writes that are in flight together.
func TestSharedPrefixIsCreditedTwiceForRequestsInParallel(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	for _, pings := range []bool{false, true} {
		s := NewSiblingStore()
		sibRequest(s, "a", t0)
		sibRequest(s, "b", t0.Add(time.Second))
		if pings {
			sibPing(t, "a", t0.Add(4*time.Minute))
			sibPing(t, "b", t0.Add(4*time.Minute+time.Second))
		}
		// b starts first and a second. a ends first: it is recorded at its start, after b's.
		startB, startA := t0.Add(8*time.Minute), t0.Add(8*time.Minute+time.Second)
		ca := sibRequest(s, "a", startA)
		cb := sibRequest(s, "b", startB)
		if ca != 2200 || cb != 2200 {
			t.Fatalf("pings=%v: credits a=%d b=%d, want 2200 each (total 4400)", pings, ca, cb)
		}
	}
}
