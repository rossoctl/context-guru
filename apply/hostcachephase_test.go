package apply

import (
	"context"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/modes"
	"github.com/rossoctl/context-guru/store"
)

// These tests cover Trace.ColdCache/.ColdCacheKnown and HostCachePhase, the two things
// context-guru#1912 (PR A) added so a host can send cache.host_phase without recomputing
// IsCold itself: the proxy (proxy/eventsemit.go) reads c.trace.ColdCache/.ColdCacheKnown and
// maps them with HostCachePhase alone.

// hostPhaseRun sends one request over a shared Tracker, the same shape oneHourColdRun (see
// onehourcold_test.go) uses, so these tests exercise the real request path rather than
// reaching into apply's unexported state.
func hostPhaseRun(st store.Store, tr *modes.Tracker, provider bschemas.ModelProvider, body []byte, at time.Duration, bypass bool, cacheMode string) Result {
	pipe := components.NewPipeline(nil, nil)
	o := Opts{Provider: provider, Body: body, Tracker: tr, Tenant: "t",
		Now: oneHourColdBase.Add(at), Bypass: bypass, CacheMode: cacheMode}
	return BodyOpts(context.Background(), pipe, st, o)
}

func TestHostCachePhaseColdAfterTTL(t *testing.T) {
	st, tr := store.NewMemory(store.Options{}), modes.NewTracker(0)
	hostPhaseRun(st, tr, bschemas.Anthropic, oneHourColdBody, 0, false, "")
	res := hostPhaseRun(st, tr, bschemas.Anthropic, oneHourColdBody, 10*time.Minute, false, "") // past 5m TTL + margin
	if !res.Trace.ColdCacheKnown {
		t.Fatalf("ColdCacheKnown = false, want true (a previous touch is on record)")
	}
	if !res.Trace.ColdCache {
		t.Fatalf("ColdCache = false, want true (10 minutes is past the 5-minute TTL)")
	}
	if got := HostCachePhase(res.Trace.ColdCache, res.Trace.ColdCacheKnown); got != "cold" {
		t.Fatalf("HostCachePhase = %q, want %q", got, "cold")
	}
}

func TestHostCachePhaseHotWithinTTL(t *testing.T) {
	st, tr := store.NewMemory(store.Options{}), modes.NewTracker(0)
	hostPhaseRun(st, tr, bschemas.Anthropic, oneHourColdBody, 0, false, "")
	res := hostPhaseRun(st, tr, bschemas.Anthropic, oneHourColdBody, time.Minute, false, "") // well inside the 5m TTL
	if !res.Trace.ColdCacheKnown {
		t.Fatalf("ColdCacheKnown = false, want true (a previous touch is on record)")
	}
	if res.Trace.ColdCache {
		t.Fatalf("ColdCache = true, want false (1 minute is inside the 5-minute TTL)")
	}
	if got := HostCachePhase(res.Trace.ColdCache, res.Trace.ColdCacheKnown); got != "hot" {
		t.Fatalf("HostCachePhase = %q, want %q", got, "hot")
	}
}

// A new session has no previous touch to measure idle time from (prevAt == 0): the verdict
// cannot be trusted, so it must read unknown, never hot — calling a cold cache "hot" makes a
// component skip a safety gate that was protecting nothing; "unknown" is the honest answer.
func TestHostCachePhaseUnknownNewSession(t *testing.T) {
	st, tr := store.NewMemory(store.Options{}), modes.NewTracker(0)
	res := hostPhaseRun(st, tr, bschemas.Anthropic, oneHourColdBody, 0, false, "")
	if res.Trace.ColdCacheKnown {
		t.Fatalf("ColdCacheKnown = true, want false (no previous touch on record)")
	}
	if got := HostCachePhase(res.Trace.ColdCache, res.Trace.ColdCacheKnown); got != "unknown" {
		t.Fatalf("HostCachePhase = %q, want %q", got, "unknown")
	}
}

// OpenAI's 30-minute retention is a guaranteed MINIMUM, never proof of expiry (apply/cachelifetime.go):
// the cold check never runs for it (lifetimeKind stays CacheLifetimeMinimum), so the verdict
// must read unknown even across a long idle gap, not cold.
func TestHostCachePhaseUnknownForMinimumOnlyLifetime(t *testing.T) {
	body := []byte(`{"model":"azure/gpt-5.6-luna","messages":[{"role":"user","content":"hi"}]}`)
	st, tr := store.NewMemory(store.Options{}), modes.NewTracker(0)
	hostPhaseRun(st, tr, bschemas.OpenAI, body, 0, false, "")
	res := hostPhaseRun(st, tr, bschemas.OpenAI, body, time.Hour, false, "") // long past any 5m/1h Anthropic tier
	if res.Trace.ColdCacheKnown {
		t.Fatalf("ColdCacheKnown = true, want false (OpenAI's lifetime is only a guaranteed minimum)")
	}
	if got := HostCachePhase(res.Trace.ColdCache, res.Trace.ColdCacheKnown); got != "unknown" {
		t.Fatalf("HostCachePhase = %q, want %q", got, "unknown")
	}
}

// cache_mode: off turns cacheAware off, so the cold check never runs at all.
func TestHostCachePhaseUnknownWhenNotCacheAware(t *testing.T) {
	st, tr := store.NewMemory(store.Options{}), modes.NewTracker(0)
	hostPhaseRun(st, tr, bschemas.Anthropic, oneHourColdBody, 0, false, "off")
	res := hostPhaseRun(st, tr, bschemas.Anthropic, oneHourColdBody, 10*time.Minute, false, "off")
	if res.Trace.ColdCacheKnown {
		t.Fatalf("ColdCacheKnown = true, want false (cache_mode: off never runs the cold check)")
	}
	if got := HostCachePhase(res.Trace.ColdCache, res.Trace.ColdCacheKnown); got != "unknown" {
		t.Fatalf("HostCachePhase = %q, want %q", got, "unknown")
	}
}

// A bypassed request is forwarded as-is; the cold check does not run on it either.
func TestHostCachePhaseUnknownWhenBypassed(t *testing.T) {
	st, tr := store.NewMemory(store.Options{}), modes.NewTracker(0)
	hostPhaseRun(st, tr, bschemas.Anthropic, oneHourColdBody, 0, false, "")
	res := hostPhaseRun(st, tr, bschemas.Anthropic, oneHourColdBody, 10*time.Minute, true, "")
	if res.Trace.ColdCacheKnown {
		t.Fatalf("ColdCacheKnown = true, want false (a bypassed request never runs the cold check)")
	}
	if got := HostCachePhase(res.Trace.ColdCache, res.Trace.ColdCacheKnown); got != "unknown" {
		t.Fatalf("HostCachePhase = %q, want %q", got, "unknown")
	}
}

// apply's legacy no-Tracker path (every library consumer of BodyFull/BodyOpts without a
// modes.Tracker) never computes the verdict either — see components/cachephase.go's own note
// on this path.
func TestHostCachePhaseUnknownWithoutTracker(t *testing.T) {
	st := store.NewMemory(store.Options{})
	pipe := components.NewPipeline(nil, nil)
	o := Opts{Provider: bschemas.Anthropic, Body: oneHourColdBody, Tenant: "t", Now: oneHourColdBase}
	res := BodyOpts(context.Background(), pipe, st, o)
	if res.Trace.ColdCacheKnown {
		t.Fatalf("ColdCacheKnown = true, want false (no Tracker: the legacy path never runs the cold check)")
	}
	if got := HostCachePhase(res.Trace.ColdCache, res.Trace.ColdCacheKnown); got != "unknown" {
		t.Fatalf("HostCachePhase = %q, want %q", got, "unknown")
	}
}
