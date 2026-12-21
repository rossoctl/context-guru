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
