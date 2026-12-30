package cgevents_test

import (
	"net/http"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/dispatch/dispatchtest"
	"github.com/rossoctl/context-guru/keepalive"
)

// kaTestBody is a minimal request body shaped like real traffic (a system breakpoint and one on
// the last message), the same shape keepalive's own tests use, just inlined here since this is a
// different package.
const kaTestBody = `{"model":"aws/claude-sonnet-5","max_tokens":32000,` +
	`"system":[{"type":"text","text":"you are claude code","cache_control":{"type":"ephemeral"}}],` +
	`"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`

func kaTestPolicy() keepalive.Policy {
	return keepalive.Policy{KeepAlive: true, Idle: 280 * time.Second, MaxPings: 2,
		MaxUSDPerPing: 0.25, MinPrefixTokens: 1}
}

// TestFillKeeperFactsHeldReachesCGKA is this package's own regression test for the KA-ordering
// concern buildCGEngineFacts/fillKeeperFacts's own doc comments describe: calling FillKeeperFacts
// strictly after keeper.Record has decided whether this thread's credential is held must produce
// cg.ka.held true for a thread the keeper actually holds. It drives a REAL keepalive.Keeper (no
// fake), the same construction keepalive's own tests use (keepalive.New + two real Record calls,
// a session's first request is never tracked).
func TestFillKeeperFactsHeldReachesCGKA(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := dispatchtest.NewFake(func(dispatch.Request) (dispatch.Response, error) {
		return dispatch.Response{Status: http.StatusOK}, nil
	})
	k := keepalive.New(keepalive.Options{Dispatcher: fake, Now: func() time.Time { return now }, Go: func(f func()) { f() }})
	t.Cleanup(k.Shutdown)

	key := keepalive.Key{Tenant: "t1", Session: "s1"}
	hdr := http.Header{"Authorization": {"Bearer sk-test"}}
	hold := func() dispatch.Ref { return dispatch.Ref("fake-ref") }
	pol := kaTestPolicy()

	// A session's first request is never tracked (the gate skips it); the second is the one the
	// keeper actually holds.
	k.Record(keepalive.Record{Key: key, StartedAt: now, Body: []byte(kaTestBody),
		Provider: bschemas.Anthropic, Endpoint: "http://up", Route: "/v1/messages", Status: http.StatusOK,
		Usage: keepalive.Usage{CacheRead: 48576}, UsageOK: true, Policy: pol, Header: hdr, Hold: hold})
	at := now.Add(time.Second)
	k.Record(keepalive.Record{Key: key, StartedAt: at, Body: []byte(kaTestBody),
		Provider: bschemas.Anthropic, Endpoint: "http://up", Route: "/v1/messages", Status: http.StatusOK,
		Usage: keepalive.Usage{CacheRead: 48576}, UsageOK: true, Policy: pol, Header: hdr, Hold: hold})

	if keys := k.LiveSessionKeys(); len(keys) != 1 {
		t.Fatalf("expected 1 live keep-alive entry, got %d (%v)", len(keys), keys)
	}

	cg := &events.CGEngineFacts{}
	cgevents.FillKeeperFacts(cg, k, cgevents.KAInput{
		Key: key, Identity: agent.Client{}, UsageOK: true, StartedAt: at,
	})

	if cg.KA == nil {
		t.Fatal("cg.KA is nil, want a real KeeperFacts")
	}
	if cg.KA.Held == nil || !*cg.KA.Held {
		t.Errorf("cg.KA.Held = %v, want true: the keeper holds this thread's credential", cg.KA.Held)
	}
	if cg.KA.PlannedPings == nil || *cg.KA.PlannedPings != pol.MaxPings {
		t.Errorf("cg.KA.PlannedPings = %v, want %d", cg.KA.PlannedPings, pol.MaxPings)
	}
}

// TestFillKeeperFactsSkipReasonIsNormalized pins that an unheld thread's skip reason reaches
// cg.ka.skip_reason already normalized to the enum-value shape (kaSkipReasonNorm's own doc
// comment): the keeper's own Reason* consts are human phrases with spaces, which
// events.Names.validate rejects outright.
func TestFillKeeperFactsSkipReasonIsNormalized(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := dispatchtest.NewFake(func(dispatch.Request) (dispatch.Response, error) {
		return dispatch.Response{Status: http.StatusOK}, nil
	})
	k := keepalive.New(keepalive.Options{Dispatcher: fake, Now: func() time.Time { return now }, Go: func(f func()) { f() }})
	t.Cleanup(k.Shutdown)

	key := keepalive.Key{Tenant: "t1", Session: "s1"}
	hdr := http.Header{"Authorization": {"Bearer sk-test"}}
	hold := func() dispatch.Ref { return dispatch.Ref("fake-ref") }
	// KeepAlive is off, so the keeper never holds this thread: the first (and only) request
	// leaves it with a real skip reason instead ("not opted in").
	pol := keepalive.Policy{}
	k.Record(keepalive.Record{Key: key, StartedAt: now, Body: []byte(kaTestBody),
		Provider: bschemas.Anthropic, Endpoint: "http://up", Route: "/v1/messages", Status: http.StatusOK,
		Usage: keepalive.Usage{CacheRead: 48576}, UsageOK: true, Policy: pol, Header: hdr, Hold: hold})

	cg := &events.CGEngineFacts{}
	cgevents.FillKeeperFacts(cg, k, cgevents.KAInput{
		Key: key, Identity: agent.Client{}, UsageOK: true, StartedAt: now,
	})

	if cg.KA == nil {
		t.Fatal("cg.KA is nil, want a real KeeperFacts")
	}
	if cg.KA.Held == nil || *cg.KA.Held {
		t.Errorf("cg.KA.Held = %v, want false", cg.KA.Held)
	}
	if cg.KA.SkipReason != "not_opted_in" {
		t.Errorf("cg.KA.SkipReason = %q, want %q", cg.KA.SkipReason, "not_opted_in")
	}
}

// heldKeeper builds a real keepalive.Keeper whose session is held (the second request of a
// session, as TestFillKeeperFactsHeldReachesCGKA's own doc comment explains), optionally tagged
// with tag (the manager/campaign label Record.Tag carries). Shared by the cg.ka.strategy tests
// below (context-guru#1909), which differ only in Tag and the KAInput.Strategy FillKeeperFacts
// is handed.
func heldKeeper(t *testing.T, tag string) (*keepalive.Keeper, keepalive.Key, time.Time) {
	t.Helper()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := dispatchtest.NewFake(func(dispatch.Request) (dispatch.Response, error) {
		return dispatch.Response{Status: http.StatusOK}, nil
	})
	k := keepalive.New(keepalive.Options{Dispatcher: fake, Now: func() time.Time { return now }, Go: func(f func()) { f() }})
	t.Cleanup(k.Shutdown)

	key := keepalive.Key{Tenant: "t1", Session: "s1"}
	hdr := http.Header{"Authorization": {"Bearer sk-test"}}
	hold := func() dispatch.Ref { return dispatch.Ref("fake-ref") }
	pol := kaTestPolicy()

	k.Record(keepalive.Record{Key: key, StartedAt: now, Body: []byte(kaTestBody),
		Provider: bschemas.Anthropic, Endpoint: "http://up", Route: "/v1/messages", Status: http.StatusOK,
		Usage: keepalive.Usage{CacheRead: 48576}, UsageOK: true, Policy: pol, Header: hdr, Hold: hold})
	at := now.Add(time.Second)
	k.Record(keepalive.Record{Key: key, StartedAt: at, Body: []byte(kaTestBody),
		Provider: bschemas.Anthropic, Endpoint: "http://up", Route: "/v1/messages", Status: http.StatusOK,
		Usage: keepalive.Usage{CacheRead: 48576}, UsageOK: true, Policy: pol, Header: hdr, Hold: hold, Tag: tag})

	if keys := k.LiveSessionKeys(); len(keys) != 1 {
		t.Fatalf("expected 1 live keep-alive entry, got %d (%v)", len(keys), keys)
	}
	return k, key, at
}

// TestFillKeeperFactsStrategyTagWins pins that a manager/campaign tag (keepalive's own
// Record.Tag) wins over the host's own config strategy name: the tag is the strategy the keeper
// ACTUALLY resolved and acted on for this hold, where KAInput.Strategy is only what the account
// document asks for in general (cgevents#1909, FillKeeperFacts's own doc comment on ka.Strategy).
func TestFillKeeperFactsStrategyTagWins(t *testing.T) {
	k, key, at := heldKeeper(t, "campaign:launch")

	cg := &events.CGEngineFacts{}
	cgevents.FillKeeperFacts(cg, k, cgevents.KAInput{
		Key: key, Identity: agent.Client{}, UsageOK: true, StartedAt: at, Strategy: "auto",
	})

	if cg.KA == nil || cg.KA.Strategy != "campaign:launch" {
		t.Fatalf("cg.KA.Strategy = %+v, want %q (the tag, not the config name)", cg.KA, "campaign:launch")
	}
}

// TestFillKeeperFactsStrategyFromConfigWhenNoTag pins the gap context-guru#1909 reports: a hold
// with no manager/campaign tag (the common case) now fills cg.ka.strategy from the host's own
// config strategy name, reformatted to the enum-value shape ("1-ping" has a hyphen and a leading
// digit, both of which that shape rejects outright).
func TestFillKeeperFactsStrategyFromConfigWhenNoTag(t *testing.T) {
	k, key, at := heldKeeper(t, "")

	cg := &events.CGEngineFacts{}
	cgevents.FillKeeperFacts(cg, k, cgevents.KAInput{
		Key: key, Identity: agent.Client{}, UsageOK: true, StartedAt: at, Strategy: "1-ping",
	})

	if cg.KA == nil || cg.KA.Strategy != "strategy_1_ping" {
		t.Fatalf("cg.KA.Strategy = %+v, want %q", cg.KA, "strategy_1_ping")
	}
}

// TestFillKeeperFactsStrategyCanonicalizesAlias pins that an alias (config.StrategyAliases,
// "5-min-ping" -> "auto") reaches cg.ka.strategy already canonicalized, so a renamed strategy and
// its old alias never read as two different values on the wire.
func TestFillKeeperFactsStrategyCanonicalizesAlias(t *testing.T) {
	k, key, at := heldKeeper(t, "")

	cg := &events.CGEngineFacts{}
	cgevents.FillKeeperFacts(cg, k, cgevents.KAInput{
		Key: key, Identity: agent.Client{}, UsageOK: true, StartedAt: at, Strategy: "5-min-ping",
	})

	if cg.KA == nil || cg.KA.Strategy != "strategy_auto" {
		t.Fatalf("cg.KA.Strategy = %+v, want %q (the alias canonicalized)", cg.KA, "strategy_auto")
	}
}

// TestFillKeeperFactsStrategyAbsentWhenEmpty pins that an empty KAInput.Strategy and no tag
// leave cg.ka.strategy absent, not a guessed or fabricated value -- the same "absent, not other"
// rule entry.Tag's own empty case already followed before this field had a fallback.
func TestFillKeeperFactsStrategyAbsentWhenEmpty(t *testing.T) {
	k, key, at := heldKeeper(t, "")

	cg := &events.CGEngineFacts{}
	cgevents.FillKeeperFacts(cg, k, cgevents.KAInput{
		Key: key, Identity: agent.Client{}, UsageOK: true, StartedAt: at,
	})

	if cg.KA == nil {
		t.Fatal("cg.KA is nil, want a real KeeperFacts")
	}
	if cg.KA.Strategy != "" {
		t.Errorf("cg.KA.Strategy = %q, want \"\" (absent)", cg.KA.Strategy)
	}
}

// TestFillKeeperFactsStrategyAbsentWhenNotHeld pins that cg.ka.strategy applies only when held
// (the field's own doc comment, docs/events/events.md §6.9.3): an unheld thread leaves it absent
// even when KAInput.Strategy carries a real config name.
func TestFillKeeperFactsStrategyAbsentWhenNotHeld(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := dispatchtest.NewFake(func(dispatch.Request) (dispatch.Response, error) {
		return dispatch.Response{Status: http.StatusOK}, nil
	})
	k := keepalive.New(keepalive.Options{Dispatcher: fake, Now: func() time.Time { return now }, Go: func(f func()) { f() }})
	t.Cleanup(k.Shutdown)

	key := keepalive.Key{Tenant: "t1", Session: "s1"}
	hdr := http.Header{"Authorization": {"Bearer sk-test"}}
	hold := func() dispatch.Ref { return dispatch.Ref("fake-ref") }
	// KeepAlive is off, so the keeper never holds this thread (same setup
	// TestFillKeeperFactsSkipReasonIsNormalized uses).
	pol := keepalive.Policy{}
	k.Record(keepalive.Record{Key: key, StartedAt: now, Body: []byte(kaTestBody),
		Provider: bschemas.Anthropic, Endpoint: "http://up", Route: "/v1/messages", Status: http.StatusOK,
		Usage: keepalive.Usage{CacheRead: 48576}, UsageOK: true, Policy: pol, Header: hdr, Hold: hold})

	cg := &events.CGEngineFacts{}
	cgevents.FillKeeperFacts(cg, k, cgevents.KAInput{
		Key: key, Identity: agent.Client{}, UsageOK: true, StartedAt: now, Strategy: "auto",
	})

	if cg.KA == nil || cg.KA.Held == nil || *cg.KA.Held {
		t.Fatalf("cg.KA = %+v, want Held=false", cg.KA)
	}
	if cg.KA.Strategy != "" {
		t.Errorf("cg.KA.Strategy = %q, want \"\" (absent: cg.ka.strategy does not apply when cg.ka.held is false)", cg.KA.Strategy)
	}
}
