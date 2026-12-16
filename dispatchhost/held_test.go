package dispatchhost

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/credmask"
	"github.com/rossoctl/context-guru/dispatch"
)

const testTTL = 2 * time.Hour

type testTarget struct{ base string }

// clockTable is a HeldTable on a clock the test moves.
func clockTable(t *testing.T) (*HeldTable[testTarget], *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	return NewHeldTable[testTarget]("r", testTTL, func() time.Time { return now }), &now
}

func masked(v string) []credmask.HeldHeader {
	return credmask.MaskHeaders(http.Header{"Authorization": {v}})
}

// heldAuth is the held (not cloned) credential of ref, so a test can see it zeroed.
func heldAuth(h *HeldTable[testTarget], ref dispatch.Ref) []credmask.HeldHeader {
	var out []credmask.HeldHeader
	h.Range(func(r dispatch.Ref, _ testTarget, auth []credmask.HeldHeader) bool {
		if r == ref {
			out = auth
			return false
		}
		return true
	})
	return out
}

func allZero(hs []credmask.HeldHeader) bool {
	for _, a := range hs {
		for _, b := range a.Val {
			if b != 0 {
				return false
			}
		}
	}
	return true
}

func plain(a credmask.HeldHeader) string {
	v := append([]byte(nil), a.Val...)
	credmask.Mask(v)
	return string(v)
}

func incomingFor(h *HeldTable[testTarget], key, cred string, issued *int) dispatch.Ref {
	return h.Incoming(key, func() (testTarget, []credmask.HeldHeader) {
		if issued != nil {
			*issued++
		}
		return testTarget{base: "http://up"}, masked(cred)
	})
}

// Hold keeps a target until Release. Lookup returns a clone, so zeroing it leaves the held copy
// intact; Release zeroes the held copy.
func TestHeldTableHoldLookupRelease(t *testing.T) {
	h, _ := clockTable(t)
	ref := h.Hold(testTarget{base: "http://up"}, masked("Bearer k"))
	if !strings.HasPrefix(string(ref), "r") {
		t.Fatalf("ref %q does not carry the prefix", ref)
	}
	tg, auth, ok := h.Lookup(ref)
	if !ok || tg.base != "http://up" || len(auth) != 1 || plain(auth[0]) != "Bearer k" {
		t.Fatalf("Lookup = %+v, %d auth, %v", tg, len(auth), ok)
	}
	credmask.ZeroHeaders(auth)
	held := heldAuth(h, ref)
	if allZero(held) {
		t.Fatal("zeroing the Lookup copy zeroed the held credential")
	}
	h.Release(ref)
	if !allZero(held) {
		t.Fatal("Release did not zero the held credential")
	}
	if _, auth, ok := h.Lookup(ref); ok || auth != nil {
		t.Fatal("a released ref still resolves")
	}
	h.Release("unknown") // safe on an unknown Ref
}

// Incoming dedups by key: the second call returns the same ref and does not issue again.
func TestHeldTableIncomingDedups(t *testing.T) {
	h, _ := clockTable(t)
	var issued int
	a := incomingFor(h, "k1", "Bearer a", &issued)
	b := incomingFor(h, "k1", "Bearer a", &issued)
	c := incomingFor(h, "k2", "Bearer b", &issued)
	if a != b || a == c || issued != 2 || h.Len() != 2 {
		t.Fatalf("refs %q %q %q, issued %d, len %d", a, b, c, issued, h.Len())
	}
}

// Both Incoming and Lookup count as use: a ref last used inside the TTL survives a sweep past the
// TTL since it was issued.
func TestHeldTableIncomingAndLookupRefreshTheTTL(t *testing.T) {
	for name, use := range map[string]func(h *HeldTable[testTarget], ref dispatch.Ref){
		"Incoming": func(h *HeldTable[testTarget], _ dispatch.Ref) { incomingFor(h, "k", "Bearer k", nil) },
		"Lookup": func(h *HeldTable[testTarget], ref dispatch.Ref) {
			_, auth, _ := h.Lookup(ref)
			credmask.ZeroHeaders(auth)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, now := clockTable(t)
			t0 := *now
			ref := incomingFor(h, "k", "Bearer k", nil)
			*now = t0.Add(testTTL - time.Minute)
			use(h, ref)
			*now = t0.Add(testTTL + time.Minute)
			h.Sweep(*now)
			if _, _, ok := h.Lookup(ref); !ok {
				t.Fatalf("a ref used by %s inside the TTL was dropped", name)
			}
		})
	}
}

// An incoming ref idle past the TTL is released, its credential zeroed: by Lookup, by Sweep, and
// by Incoming, which then issues a new ref.
func TestHeldTableExpiryZeroes(t *testing.T) {
	for name, expire := range map[string]func(h *HeldTable[testTarget], ref dispatch.Ref, now time.Time){
		"Lookup": func(h *HeldTable[testTarget], ref dispatch.Ref, _ time.Time) {
			if _, auth, ok := h.Lookup(ref); ok || auth != nil {
				t.Fatal("Lookup resolved an expired ref")
			}
		},
		"Sweep": func(h *HeldTable[testTarget], _ dispatch.Ref, now time.Time) { h.Sweep(now) },
		"Incoming": func(h *HeldTable[testTarget], ref dispatch.Ref, _ time.Time) {
			if again := incomingFor(h, "k", "Bearer k", nil); again == ref {
				t.Fatal("Incoming returned an expired ref")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, now := clockTable(t)
			ref := incomingFor(h, "k", "Bearer k", nil)
			held := heldAuth(h, ref)
			*now = now.Add(testTTL + time.Second)
			expire(h, ref, *now)
			if !allZero(held) {
				t.Fatal("the expired ref's credential was not zeroed")
			}
			if heldAuth(h, ref) != nil {
				t.Fatal("the expired ref is still held")
			}
		})
	}
}

// Exactly the TTL is still live: the expiry rule is "idle past the TTL".
func TestHeldTableTTLBoundaryIsLive(t *testing.T) {
	h, now := clockTable(t)
	ref := incomingFor(h, "k", "Bearer k", nil)
	*now = now.Add(testTTL)
	if _, _, ok := h.Lookup(ref); !ok {
		t.Fatal("a ref idle exactly the TTL expired")
	}
}

// Sweep and ReleaseIncoming touch only incoming refs; a Hold ref is the host's to release.
// ReleaseIncoming releases incoming refs live or not, and the next Incoming issues a new ref.
func TestHeldTableSweepAndReleaseIncomingLeaveHolds(t *testing.T) {
	h, now := clockTable(t)
	hold := h.Hold(testTarget{}, masked("Bearer hold"))
	inc := incomingFor(h, "k", "Bearer k", nil)
	h.Sweep(now.Add(10 * testTTL))
	if _, _, ok := h.Lookup(hold); !ok {
		t.Fatal("Sweep dropped a Hold ref")
	}
	inc = incomingFor(h, "k", "Bearer k", nil)
	held := heldAuth(h, inc)
	h.ReleaseIncoming()
	if !allZero(held) {
		t.Fatal("ReleaseIncoming did not zero a live incoming credential")
	}
	if _, _, ok := h.Lookup(hold); !ok {
		t.Fatal("ReleaseIncoming dropped a Hold ref")
	}
	if h.Len() != 1 {
		t.Fatalf("len %d after ReleaseIncoming, want 1", h.Len())
	}
	if again := incomingFor(h, "k", "Bearer k", nil); again == inc {
		t.Fatal("Incoming after ReleaseIncoming returned the released ref")
	}
}
