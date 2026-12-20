package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/internal/testutil"
	"github.com/rossoctl/context-guru/metrics"
	"github.com/rossoctl/context-guru/store"
)

// TestCGEventsWiredThroughARealRequest is the proxy-level regression guard finding #6 of PR
// #1780's review asked for: every existing cgevents test (cgevents_test.go) is a unit test of the
// builder functions (BuildEngineFacts, DeferFactsFor, FillKeeperFacts) called directly with
// hand-built inputs. None of them drives an actual request through this proxy's own hook order --
// Applied (proxy.go) builds cg.* and calls noteCGEngineFacts, ToolDefer (tooldefer.go) adds
// cg.defer.* via noteCGDeferResponse, Touch (proxy.go, inside lifecycle.Finish, before Ledger)
// adds cg.ka.* via noteCGKeeperFacts, and emitEvent (eventsemit.go) reads capture.cg only after
// both have run -- so a regression that reorders or drops one of those calls would silently empty
// or mis-scope the whole cg.* group with nothing in this package failing.
//
// This test posts two real requests of the same session, with keep-alive on and a warm cache
// read in the upstream's usage, through the real Handler.Mux(), and asserts the SECOND request's
// emitted OTel record carries cg.mode, cg.applied and cg.ka.held -- the one group each of the
// three hooks above is responsible for. Two requests, not one: keepalive/keeper.go's own
// pingable() refuses turn 0 outright (a session's entry is not "pingable" at all until its
// second request -- see proxy/cache_aware_keepalive_integration_test.go's own comment on the
// same rule), so only the second request's entry is actually held (stored in k.live) rather than
// cleared right after Record decides it is not yet due for a schedule.
func TestCGEventsWiredThroughARealRequest(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// cache_read_input_tokens nonzero: the keeper retires an entry outright, never
		// tracking it for a ping at all, when a request's usage reports both cache tiers as
		// zero (proxy/keepalive.go's own "nothing to protect" guard). This is what makes the
		// thread actually held, not merely eligible.
		w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"aws/claude-sonnet-5",` +
			`"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",` +
			`"usage":{"input_tokens":5,"output_tokens":8,` +
			`"cache_read_input_tokens":100,"cache_creation_input_tokens":0}}`))
	}))
	defer up.Close()

	em, logger := newTestEmitter(t)
	cfg, err := config.LoadBytes([]byte("preset: conservative\n"))
	if err != nil {
		t.Fatal(err)
	}
	agg := metrics.NewAggregator()
	pipe, err := cfg.Build(agg)
	if err != nil {
		t.Fatal(err)
	}
	h := New(pipe, store.NewMemory(store.Options{}), agg, Options{
		AnthropicUpstream: up.URL,
		Events:            em,
		Prices:            fixedPricer{},
		// Single-tenant (Tenants nil): keepalive.MayHoldCredentials needs no audit sink here
		// (proxy/keepalive.go's own keeper.mayHold), so no Dashboard is required to hold.
		Cache: CachePolicy{KeepAlive: true, Idle: 2 * time.Second, MaxPings: 1,
			MaxUSDPerPing: 1, MinPrefixTokens: 0},
	})
	t.Cleanup(h.Close)

	srv := httptest.NewServer(h.Mux())
	defer srv.Close()

	post := func() *http.Response {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages",
			strings.NewReader(string(anthropicRequest("aws/claude-sonnet-5"))))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-context-guru-session", "sess-cgevents-wiring")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp := post()
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy returned %d, want 200", resp.StatusCode)
	}
	resp = post()
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy returned %d, want 200", resp.StatusCode)
	}

	testutil.WaitForState(t, "two accountant.request records",
		func() bool { return len(logger.all()) >= 2 },
		func() string { return "waiting for the second request's emitEvent" })
	records := logger.all()
	r := records[1]
	if v, ok := attr(r, "cg.mode"); !ok || v.AsString() != "enforce" {
		t.Errorf(`cg.mode = %v (present %v), want "enforce": the Applied hook's own noteCGEngineFacts call never reached the record`, v, ok)
	}
	if _, ok := attr(r, "cg.applied"); !ok {
		t.Error(`"cg.applied" is missing: the Applied hook's own noteCGEngineFacts call never reached the record`)
	}
	if v, ok := attr(r, "cg.ka.held"); !ok || !v.AsBool() {
		t.Errorf(`cg.ka.held = %v (present %v), want true: the Touch hook's own noteCGKeeperFacts call never reached the record, or the thread was never actually held`, v, ok)
	}
}
