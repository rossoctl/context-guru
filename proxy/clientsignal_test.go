package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/keepalive"
)

func sigPost(h *Handler, body string) int {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/signal", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	h.clientSignal(w, r)
	return w.Code
}

// A SessionEnd retires what is held for exactly that session, and the no-signal policy is unchanged
// when no event arrives.
func TestSessionEndRetiresTheHeldEntry(t *testing.T) {
	t.Setenv("CONTEXT_GURU_CLIENT_SIGNALS", "on")
	k, fs, clock := testKeeper(t, Limits{})
	pol := CachePolicy{KeepAlive: true, Idle: 280 * time.Second, MaxPings: 2, MinPrefixTokens: 20000}
	up := upstream{base: "http://up", path: "/v1/messages"}
	recordOne(t, k, pol, kaBody, clock.now(), up)
	if k.Stats().Live != 1 {
		t.Fatalf("setup: %d live, want 1", k.Stats().Live)
	}
	k.signal("t1", "sess-1", "SessionEnd", "prompt_input_exit", clock.now())
	if k.Stats().Live != 0 {
		t.Errorf("SessionEnd left %d entries held", k.Stats().Live)
	}
	clock.advance(290 * time.Second)
	k.Sweep(clock.now())
	if fs.n() != 0 {
		t.Errorf("%d pings after SessionEnd", fs.n())
	}
}

// A request that was in flight when the user left must not re-arm the hold; one that starts after
// the mark (a resumed session) is tracked normally.
func TestInFlightRequestDoesNotRearmButResumeDoes(t *testing.T) {
	t.Setenv("CONTEXT_GURU_CLIENT_SIGNALS", "on")
	k, _, clock := testKeeper(t, Limits{})
	pol := CachePolicy{KeepAlive: true, Idle: 280 * time.Second, MaxPings: 2, MinPrefixTokens: 20000}
	up := upstream{base: "http://up", path: "/v1/messages"}
	recordOne(t, k, pol, kaBody, clock.now(), up)
	end := clock.now()
	k.signal("t1", "sess-1", "SessionEnd", "other", end)
	recordTurn(t, k, pol, kaBody, end.Add(-time.Second), up) // started before the end
	if k.Stats().Live != 0 {
		t.Errorf("a request in flight at SessionEnd re-armed the hold")
	}
	recordTurn(t, k, pol, kaBody, end.Add(time.Minute), up) // resumed
	if k.Stats().Live != 1 {
		t.Errorf("a resumed session was not tracked")
	}
}

// SessionStart compact retires the old prefix but leaves no end mark: the session goes on, and a
// post-compaction request is tracked even if it started before the event arrived. Presence events
// (resume, clear, startup, fork) change nothing.
func TestCompactRetiresWithoutEndingAndPresenceIsRecordedOnly(t *testing.T) {
	t.Setenv("CONTEXT_GURU_CLIENT_SIGNALS", "on")
	k, fs, clock := testKeeper(t, Limits{})
	pol := CachePolicy{KeepAlive: true, Idle: 280 * time.Second, MaxPings: 2, MinPrefixTokens: 20000}
	up := upstream{base: "http://up", path: "/v1/messages"}
	recordOne(t, k, pol, kaBody, clock.now(), up)
	for _, kind := range []string{"resume", "clear", "startup", "fork"} {
		if applied, _ := k.signal("t1", "sess-1", "SessionStart", kind, clock.now()); applied || k.Stats().Live != 1 {
			t.Fatalf("SessionStart %s acted (live %d)", kind, k.Stats().Live)
		}
	}
	clock.advance(10 * time.Second) // the compaction response takes a while; the hook fires at its end
	at := clock.now()
	if applied, _ := k.signal("t1", "sess-1", "SessionStart", "compact", at); !applied || k.Stats().Live != 0 {
		t.Fatalf("SessionStart compact left %d entries held", k.Stats().Live)
	}
	recordTurn(t, k, pol, kaBody, at.Add(-time.Second), up)
	if k.Stats().Live != 1 {
		t.Errorf("compact left an end mark: the next request was not tracked")
	}
	clock.advance(290 * time.Second)
	k.Sweep(clock.now())
	if fs.n() != 1 {
		t.Errorf("%d pings, want 1 (the post-compaction entry only)", fs.n())
	}
}

// Only the main agent compacts (/compact, auto-compact; since the thread fix the compaction call stays
// on the main thread): a compact signal retires the main thread's entry, and an idle subagent's held
// cache keeps its keep-alive. SessionEnd still retires every thread.
func TestCompactRetiresOnlyTheMainThread(t *testing.T) {
	k, _, clock := testKeeper(t, Limits{})
	pol := CachePolicy{KeepAlive: true, Idle: 280 * time.Second, MaxPings: 2, MinPrefixTokens: 20000}
	up := upstream{base: "http://up", path: "/v1/messages"}
	r := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(""))
	r.Header.Set("Authorization", "Bearer sk-caller-secret")
	hold := func(threadID string) {
		for i := 0; i < 2; i++ {
			k.record(&Tenancy{ID: "t1", Cache: pol}, "sess-1", threadID, clock.now().Add(time.Duration(i-1)*time.Second), []byte(kaBody), up, r,
				bschemas.Anthropic, "/v1/messages", http.StatusOK, Usage{CacheRead: 48576, CacheWrite: 1200}, true)
		}
	}
	held := func(threadID string) bool {
		_, ok := k.Entry(keepalive.Key{Tenant: "t1", Session: "sess-1", Thread: threadID})
		return ok
	}
	hold("")
	hold("a:sub1")
	clock.advance(30 * time.Second)
	k.signal("t1", "sess-1", "SessionStart", "compact", clock.now())
	if held("") || !held("a:sub1") {
		t.Errorf("compact: main held %v (want false), idle subagent held %v (want true)", held(""), held("a:sub1"))
	}
	k.signal("t1", "sess-1", "SessionEnd", "prompt_input_exit", clock.now())
	if held("a:sub1") {
		t.Errorf("SessionEnd left the subagent's entry held")
	}
}

// The backgrounded compact event can land after the first post-compaction request was recorded: that
// new entry stays, the old prefix's entry goes.
func TestLateCompactSignalKeepsThePostCompactionEntry(t *testing.T) {
	t.Setenv("CONTEXT_GURU_CLIENT_SIGNALS", "on")
	k, _, clock := testKeeper(t, Limits{})
	pol := CachePolicy{KeepAlive: true, Idle: 280 * time.Second, MaxPings: 2, MinPrefixTokens: 20000}
	up := upstream{base: "http://up", path: "/v1/messages"}
	recordOne(t, k, pol, kaBody, clock.now(), up) // the old prefix (the compaction call)
	clock.advance(30 * time.Second)
	r := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(""))
	r.Header.Set("Authorization", "Bearer sk-caller-secret")
	for _, at := range []time.Time{clock.now().Add(-time.Second), clock.now()} { // the post-compaction requests, already recorded
		k.record(&Tenancy{ID: "t1", Cache: pol}, "sess-1", "post", at, []byte(kaBody), up, r, bschemas.Anthropic, "/v1/messages",
			http.StatusOK, Usage{CacheRead: 48576, CacheWrite: 1200}, true)
	}
	if k.Stats().Live != 2 {
		t.Fatalf("setup: %d live, want 2", k.Stats().Live)
	}
	clock.advance(500 * time.Millisecond)
	k.signal("t1", "sess-1", "SessionStart", "compact", clock.now())
	_, oldHeld := k.Entry(keepalive.Key{Tenant: "t1", Session: "sess-1"})
	_, newHeld := k.Entry(keepalive.Key{Tenant: "t1", Session: "sess-1", Thread: "post"})
	if oldHeld || !newHeld {
		t.Errorf("late compact event: old prefix held %v (want false), post-compaction held %v (want true)", oldHeld, newHeld)
	}
}

// With the flag off nothing changes: the route is absent, so no end mark is made and the next
// request is held. (main also pinned that a mark made while the flag was on is ignored once it is
// off; package keepalive has no switch, so a mark it holds always applies. Marks are made only
// through signal, which the route gates, so that case needs the flag to flip mid-process.)
func TestSignalsAreInertWhenDisabled(t *testing.T) {
	t.Setenv("CONTEXT_GURU_CLIENT_SIGNALS", "off")
	k, _, clock := testKeeper(t, Limits{})
	h := &Handler{keeper: k, limiter: NewLimiter(Limits{})}
	h.static.Store(&Tenancy{ID: "t1"})
	if c := sigPost(h, `{"session":"sess-1","event":"SessionEnd"}`); c != http.StatusNotFound {
		t.Errorf("disabled route answered %d, want 404", c)
	}
	pol := CachePolicy{KeepAlive: true, Idle: 280 * time.Second, MaxPings: 2, MinPrefixTokens: 20000}
	recordOne(t, k, pol, kaBody, clock.now(), upstream{base: "http://up", path: "/v1/messages"})
	if k.Stats().Live != 1 {
		t.Errorf("a mark applied with the flag off")
	}
}

// Signals are on by default whenever the keep-alive runs, and off with it.
func TestSignalsDefaultFollowsTheKeepAlive(t *testing.T) {
	for _, c := range []struct {
		signals, keepalive string
		want               bool
	}{
		{"", "", true}, {"on", "", true}, {"off", "", false}, {"0", "", false},
		{"", "off", false}, {"on", "off", false},
	} {
		t.Setenv("CONTEXT_GURU_CLIENT_SIGNALS", c.signals)
		t.Setenv("CONTEXT_GURU_KEEPALIVE", c.keepalive)
		if got := clientSignalEnabled(); got != c.want {
			t.Errorf("signals=%q keepalive=%q: enabled %v, want %v", c.signals, c.keepalive, got, c.want)
		}
	}
}

// A caller that sends a session-id header but is not known as Codex keys by something else, and its
// hooks name the header's id: a SessionEnd for that id retires the entry and stops an in-flight
// request from re-arming it.
func TestSessionEndMatchesTheSessionIDHeaderOfANonCodexCaller(t *testing.T) {
	k, fs, clock := testKeeper(t, Limits{})
	pol := CachePolicy{KeepAlive: true, Idle: 280 * time.Second, MaxPings: 2, MinPrefixTokens: 20000}
	up := upstream{base: "http://up", path: "/v1/messages"}
	r := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(""))
	r.Header.Set("Authorization", "Bearer sk-caller-secret")
	r.Header.Set("session-id", "codex-thread-1")
	rec := func(at time.Time) {
		k.record(&Tenancy{ID: "t1", Cache: pol}, "t1:sha-of-content", "", at, []byte(kaBody), up, r, bschemas.Anthropic, "/v1/messages",
			http.StatusOK, Usage{CacheRead: 48576, CacheWrite: 1200}, true)
	}
	rec(clock.now().Add(-time.Minute))
	rec(clock.now())
	if k.Stats().Live != 1 {
		t.Fatalf("setup: %d live, want 1", k.Stats().Live)
	}
	end := clock.now()
	k.signal("t2", "t1:codex-thread-1", "SessionEnd", "other", end) // another tenant naming the same scoped id
	if k.Stats().Live != 1 {
		t.Fatalf("another tenant's signal retired this tenant's aliased entry")
	}
	k.signal("t1", "t1:codex-thread-1", "SessionEnd", "other", end)
	if k.Stats().Live != 0 {
		t.Errorf("SessionEnd for the header id left %d entries held", k.Stats().Live)
	}
	rec(end.Add(-time.Second)) // in flight at the end
	if k.Stats().Live != 0 {
		t.Errorf("an in-flight request re-armed the hold")
	}
	clock.advance(290 * time.Second)
	k.Sweep(clock.now())
	if fs.n() != 0 {
		t.Errorf("%d pings after SessionEnd", fs.n())
	}
}

// Validation: closed event set, closed kind set, an unusable id, an oversize body; both wire shapes.
func TestSignalValidation(t *testing.T) {
	t.Setenv("CONTEXT_GURU_CLIENT_SIGNALS", "on")
	k, _, _ := testKeeper(t, Limits{})
	h := &Handler{keeper: k, limiter: NewLimiter(Limits{})}
	h.static.Store(&Tenancy{ID: "t1"})
	for body, want := range map[string]int{
		`{"session":"abc-1","event":"SessionEnd","kind":"logout"}`:                                                       http.StatusNoContent,
		`{"session":"abc-1","event":"SessionStart","kind":"compact"}`:                                                    http.StatusNoContent,
		`{"session":"abc-1","event":"SessionStart","kind":"resume"}`:                                                     http.StatusNoContent,
		`{"session":"abc-1","event":"SessionStart","kind":"bogus"}`:                                                      http.StatusBadRequest,
		`{"session":"abc-1","event":"PreToolUse"}`:                                                                       http.StatusBadRequest,
		`{"session":"abc-1","event":"SessionEnd","kind":"rm -rf"}`:                                                       http.StatusNoContent, // unknown reason -> "other"
		`{"session":"abc-1","event":"SessionEnd","prompt":"x"}`:                                                          http.StatusNoContent, // read fields only
		`{"session_id":"abc-1","hook_event_name":"SessionEnd","reason":"other","cwd":"/x","transcript_path":"/x.jsonl"}`: http.StatusNoContent,
		`{"session_id":"abc-1","hook_event_name":"SessionEnd","reason":"prompt_input_exit","source":""}`:                 http.StatusNoContent, // the hosted snippet
		`{"session_id":"abc-1","hook_event_name":"SessionStart","source":"compact","model":"m"}`:                         http.StatusNoContent,
		`{"session_id":"abc-1","hook_event_name":"PreToolUse","tool_input":{}}`:                                          http.StatusBadRequest,
		`{"session_id":"abc-1","hook_event_name":"SessionStart","source":"rm -rf"}`:                                      http.StatusBadRequest,
		`{"session_id":"../x","hook_event_name":"SessionEnd"}`:                                                           http.StatusBadRequest,
		`{"session":"../../x","event":"SessionEnd"}`:                                                                     http.StatusBadRequest,
		`{"session":"","event":"SessionEnd"}`:                                                                            http.StatusBadRequest,
		`{"session":"` + strings.Repeat("a", 2000) + `","event":"SessionEnd"}`:                                           http.StatusBadRequest,
		`{"session":"abc-1","event":"SessionEnd","cwd":"` + strings.Repeat("a", 5000) + `"}`:                             http.StatusBadRequest,
	} {
		if got := sigPost(h, body); got != want {
			t.Errorf("%.60s -> %d, want %d", body, got, want)
		}
	}
}

// Hosted: /signal needs the tenant's own token, and a tenant naming another tenant's session id
// only addresses a key inside its own namespace.
func TestSignalNeedsTheTenantsTokenAndCannotReachAnotherTenant(t *testing.T) {
	t.Setenv("CONTEXT_GURU_CLIENT_SIGNALS", "on")
	srv, reg := offloadTenancy(t)
	_, tok, err := reg.Register("laptop", "a@ibm.com")
	if err != nil {
		t.Fatal(err)
	}
	post := func(auth string) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/signal", strings.NewReader(`{"session":"s1","event":"SessionEnd"}`))
		req.Header.Set("Content-Type", "application/json")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := post(""); c != http.StatusUnauthorized {
		t.Errorf("no token: %d, want 401", c)
	}
	if c := post("Bearer cg_live_forged"); c != http.StatusUnauthorized {
		t.Errorf("forged token: %d, want 401", c)
	}
	if c := post("Bearer " + tok); c != http.StatusNoContent {
		t.Errorf("valid token: %d, want 204", c)
	}
	// The hosted setup snippet: the raw hook payload, authenticated by the x-context-guru-token header.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/signal",
		strings.NewReader(`{"session_id":"s1","transcript_path":"/h/t.jsonl","cwd":"/h","hook_event_name":"SessionEnd","reason":"other"}`))
	req.Header.Set(TokenHeader, tok)
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Errorf("hosted snippet: %v %v, want 204", err, resp)
	} else {
		resp.Body.Close()
	}

	k, _, clock := testKeeper(t, Limits{})
	pol := CachePolicy{KeepAlive: true, Idle: 280 * time.Second, MaxPings: 2, MinPrefixTokens: 20000}
	recordOne(t, k, pol, kaBody, clock.now(), upstream{base: "http://up", path: "/v1/messages"}) // tenant t1, sess-1
	k.signal("t2", "t2:sess-1", "SessionEnd", "other", clock.now())
	k.signal("t2", "t2:t1:sess-1", "SessionEnd", "other", clock.now())
	if k.Stats().Live != 1 {
		t.Errorf("another tenant's SessionEnd retired this tenant's entry")
	}
}

// The limiter applies: a tenant over its request rate gets 429, not a retire.
func TestSignalIsMetered(t *testing.T) {
	t.Setenv("CONTEXT_GURU_CLIENT_SIGNALS", "on")
	k, _, _ := testKeeper(t, Limits{})
	h := &Handler{keeper: k, limiter: pinned(NewLimiter(Limits{RequestsPerMinute: 1}))}
	h.static.Store(&Tenancy{ID: "t1"})
	body := `{"session":"abc-1","event":"SessionEnd"}`
	if c := sigPost(h, body); c != http.StatusNoContent {
		t.Fatalf("first = %d", c)
	}
	if c := sigPost(h, body); c != http.StatusTooManyRequests {
		t.Errorf("second = %d, want 429", c)
	}
}

// A cross-origin page can POST text/plain to a loopback proxy without a preflight: only JSON is taken.
func TestSignalTakesJSONOnly(t *testing.T) {
	t.Setenv("CONTEXT_GURU_CLIENT_SIGNALS", "on")
	k, _, _ := testKeeper(t, Limits{})
	h := &Handler{keeper: k, limiter: NewLimiter(Limits{})}
	h.static.Store(&Tenancy{ID: "t1"})
	for ct, want := range map[string]int{"application/json": http.StatusNoContent, "application/json; charset=utf-8": http.StatusNoContent,
		"text/plain": http.StatusUnsupportedMediaType, "": http.StatusUnsupportedMediaType, "application/x-www-form-urlencoded": http.StatusUnsupportedMediaType} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/signal", strings.NewReader(`{"session":"abc-1","event":"SessionEnd","kind":"other"}`))
		if ct != "" {
			r.Header.Set("Content-Type", ct)
		}
		h.clientSignal(w, r)
		if w.Code != want {
			t.Errorf("Content-Type %q: %d, want %d", ct, w.Code, want)
		}
	}
}

// The raw hook payload and the Codex session-id alias reach the same retire as the plugin shape: a
// compact retires the main thread only (an idle subagent keeps its keep-alive), a SessionEnd every
// thread.
func TestRawPayloadAndCodexAliasKeepSubagentsOnCompact(t *testing.T) {
	t.Setenv("CONTEXT_GURU_CLIENT_SIGNALS", "")
	k, _, clock := testKeeper(t, Limits{})
	h := &Handler{keeper: k, limiter: NewLimiter(Limits{})}
	h.static.Store(&Tenancy{ID: "t1"})
	pol := CachePolicy{KeepAlive: true, Idle: 280 * time.Second, MaxPings: 2, MinPrefixTokens: 20000}
	up := upstream{base: "http://up", path: "/v1/messages"}
	r := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(""))
	r.Header.Set("Authorization", "Bearer sk-caller-secret")
	r.Header.Set("session-id", "codex-thread-9")
	hold := func(threadID string) {
		for i := 0; i < 2; i++ {
			k.record(&Tenancy{ID: "t1", Cache: pol}, "t1:sha-of-content", threadID, clock.now().Add(time.Duration(i-1)*time.Second), []byte(kaBody),
				up, r, bschemas.Anthropic, "/v1/messages", http.StatusOK, Usage{CacheRead: 48576, CacheWrite: 1200}, true)
		}
	}
	held := func(threadID string) bool {
		_, ok := k.Entry(keepalive.Key{Tenant: "t1", Session: "t1:sha-of-content", Thread: threadID})
		return ok
	}
	hold("")
	hold("a:sub1")
	clock.advance(30 * time.Second)
	if c := sigPost(h, `{"session_id":"codex-thread-9","hook_event_name":"SessionStart","source":"compact","cwd":"/x"}`); c != http.StatusNoContent {
		t.Fatalf("raw compact: %d", c)
	}
	if held("") || !held("a:sub1") {
		t.Errorf("raw compact via the alias: main held %v (want false), subagent held %v (want true)", held(""), held("a:sub1"))
	}
	if c := sigPost(h, `{"session_id":"codex-thread-9","hook_event_name":"SessionEnd","reason":"other"}`); c != http.StatusNoContent {
		t.Fatalf("raw end: %d", c)
	}
	if held("a:sub1") {
		t.Errorf("raw SessionEnd via the alias left the subagent held")
	}
}

// Sub-plan C3 of the events integration: /signal emits one accountant.signal record with
// signal.effect "retired" when the keeper actually dropped entries, "recorded" otherwise.
func TestSignalEmitsAnEventWithEffect(t *testing.T) {
	t.Setenv("CONTEXT_GURU_CLIENT_SIGNALS", "on")
	k, _, clock := testKeeper(t, Limits{})
	pol := CachePolicy{KeepAlive: true, Idle: 280 * time.Second, MaxPings: 2, MinPrefixTokens: 20000}
	// scopedClientID prefixes a plain session with "tenant:" (clientsignal.go), so the held entry
	// must be recorded under "t1:sess-1" to match what /signal actually targets for session "sess-1".
	tn := &Tenancy{ID: "t1", Cache: pol}
	rec := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(""))
	rec.Header.Set("Authorization", "Bearer sk-caller-secret")
	up := upstream{base: "http://up", path: "/v1/messages"}
	k.record(tn, "t1:sess-1", "", clock.now().Add(-time.Second), []byte(kaBody), up, rec, bschemas.Anthropic, "/v1/messages", http.StatusOK, Usage{CacheRead: 48576, CacheWrite: 1200}, true)
	k.record(tn, "t1:sess-1", "", clock.now(), []byte(kaBody), up, rec, bschemas.Anthropic, "/v1/messages", http.StatusOK, Usage{CacheRead: 48576, CacheWrite: 1200}, true)
	if k.Stats().Live != 1 {
		t.Fatalf("setup: %d live, want 1", k.Stats().Live)
	}

	em, logger := newTestEmitter(t)
	h := &Handler{keeper: k, limiter: NewLimiter(Limits{}), opts: Options{Events: em}}
	h.static.Store(&Tenancy{ID: "t1"})

	// A presence event (SessionStart resume) is not applied: nothing to retire.
	if c := sigPost(h, `{"session":"sess-1","event":"SessionStart","kind":"resume"}`); c != http.StatusNoContent {
		t.Fatalf("SessionStart resume: %d, want 204", c)
	}
	// SessionEnd retires the held entry: signal.effect must be "retired".
	if c := sigPost(h, `{"session":"sess-1","event":"SessionEnd","kind":"other"}`); c != http.StatusNoContent {
		t.Fatalf("SessionEnd: %d, want 204", c)
	}

	recs := logger.all()
	if len(recs) != 2 {
		t.Fatalf("got %d emitted signal records, want 2", len(recs))
	}
	if got, ok := attr(recs[0], "signal.effect"); !ok || got.AsString() != "recorded" {
		t.Errorf("resume: signal.effect = %v (ok=%v), want \"recorded\" (nothing to retire)", got, ok)
	}
	if got, ok := attr(recs[0], "signal.event"); !ok || got.AsString() != "session_start" {
		t.Errorf("resume: signal.event = %v (ok=%v), want \"session_start\" (round-1 review finding: the wire name \"SessionStart\" must not reach the record verbatim)", got, ok)
	}
	if got, ok := attr(recs[0], "signal.kind"); !ok || got.AsString() != "resume" {
		t.Errorf("resume: signal.kind = %v (ok=%v), want \"resume\"", got, ok)
	}
	if got, ok := attr(recs[1], "signal.effect"); !ok || got.AsString() != "retired" {
		t.Errorf("SessionEnd: signal.effect = %v (ok=%v), want \"retired\"", got, ok)
	}
	if got, ok := attr(recs[1], "signal.event"); !ok || got.AsString() != "session_end" {
		t.Errorf("SessionEnd: signal.event = %v (ok=%v), want \"session_end\"", got, ok)
	}
	if got, ok := attr(recs[1], "signal.kind"); !ok || got.AsString() != "other" {
		t.Errorf("SessionEnd: signal.kind = %v (ok=%v), want \"other\"", got, ok)
	}
}
