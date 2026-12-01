package proxy

import (
	"net/http"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/tenant"
)

// The resolution chain applyStrategy generalizes overrideFor into: account config, then
// the highest-priority matching ACTIVE strategy, then (elsewhere, in record) a session
// override on top. These tests are about the middle link and its precedence rule.

func TestApplyStrategyNoMatchLeavesPolicyUnchanged(t *testing.T) {
	k, _, clock := testKeeper(t, Limits{})
	account := CachePolicy{KeepAlive: false, Idle: 280 * time.Second, MaxPings: 2}
	got, applied := k.applyStrategy("t1", account, clock.now())
	if applied != "" {
		t.Errorf("applied = %q, want \"\" (no strategies at all)", applied)
	}
	if got != account {
		t.Errorf("policy changed with no strategy loaded: %+v", got)
	}
}

// A list-target strategy beats an all-target one, even when the all-target one is
// "more recent" — specificity is checked first and breaks the tie outright.
func TestApplyStrategyListBeatsAll(t *testing.T) {
	k, _, clock := testKeeper(t, Limits{})
	now := clock.now()
	// "00:00".."23:59" is all day, and it now genuinely is: Window.contains treats both ends as
	// inclusive, so this covers 23:59 too. It did not before, which made this test fail for one
	// minute in 1440 — whenever CI ran at 23:59 in DefaultStrategyTZ. The boundary itself is
	// pinned at a fixed instant in tenant/keepalivewindow_test.go; this test still uses the real
	// clock because what it is about is the live control plane, not the calendar.
	window := []tenant.Window{{Start: "00:00", End: "24:00", Days: nil}}
	allTarget := tenant.Strategy{
		ID: "all", Active: true, Windows: window, Target: tenant.Target{Mode: tenant.TargetAll},
		IdleSeconds: 100, MaxPings: 1, UpdatedAt: now, // newer
	}
	listTarget := tenant.Strategy{
		ID: "list", Active: true, Windows: window,
		Target:      tenant.Target{Mode: tenant.TargetList, TenantIDs: []string{"t1"}},
		IdleSeconds: 200, MaxPings: 5, UpdatedAt: now.Add(-time.Hour), // older
	}
	k.setStrategies([]tenant.Strategy{allTarget, listTarget})

	account := CachePolicy{}
	got, applied := k.applyStrategy("t1", account, now)
	if applied != "list" {
		t.Fatalf("applied = %q, want %q (list-target beats all-target regardless of recency)", applied, "list")
	}
	if got.Idle != 200*time.Second || got.MaxPings != 5 {
		t.Errorf("policy did not come from the list-target strategy: %+v", got)
	}
	if !got.KeepAlive {
		t.Error("a matching strategy did not force KeepAlive on")
	}
}

// Among two equally-specific matches, the most recently UPDATED one wins — not the one
// that happens to sort first, and not the one that was created first.
func TestApplyStrategyRecencyBreaksTiesAmongEquallySpecificMatches(t *testing.T) {
	k, _, clock := testKeeper(t, Limits{})
	now := clock.now()
	window := []tenant.Window{{Start: "00:00", End: "24:00"}}
	older := tenant.Strategy{
		ID: "older", Active: true, Windows: window, Target: tenant.Target{Mode: tenant.TargetAll},
		IdleSeconds: 100, MaxPings: 1, UpdatedAt: now.Add(-time.Hour),
	}
	newer := tenant.Strategy{
		ID: "newer", Active: true, Windows: window, Target: tenant.Target{Mode: tenant.TargetAll},
		IdleSeconds: 200, MaxPings: 2, UpdatedAt: now,
	}
	// Order in the slice must not matter: put the newer one first here and the older one
	// first in the sibling case below.
	k.setStrategies([]tenant.Strategy{newer, older})
	_, applied := k.applyStrategy("t1", CachePolicy{}, now)
	if applied != "newer" {
		t.Errorf("applied = %q, want %q", applied, "newer")
	}

	k.setStrategies([]tenant.Strategy{older, newer})
	_, applied = k.applyStrategy("t1", CachePolicy{}, now)
	if applied != "newer" {
		t.Errorf("applied = %q, want %q (order in the slice must not change the winner)", applied, "newer")
	}
}

// An inactive strategy, or one whose target excludes this tenant, or one whose window
// does not cover `now`, must not match — each checked independently.
func TestApplyStrategyRequiresActiveTargetAndWindow(t *testing.T) {
	k, _, clock := testKeeper(t, Limits{})
	now := clock.now()
	base := tenant.Strategy{
		ID: "s", Active: true, IdleSeconds: 100, MaxPings: 1,
		Windows: []tenant.Window{{Start: "00:00", End: "24:00"}},
		Target:  tenant.Target{Mode: tenant.TargetAll}, UpdatedAt: now,
	}

	inactive := base
	inactive.Active = false
	k.setStrategies([]tenant.Strategy{inactive})
	if _, applied := k.applyStrategy("t1", CachePolicy{}, now); applied != "" {
		t.Errorf("an inactive strategy matched: %q", applied)
	}

	wrongTenant := base
	wrongTenant.Target = tenant.Target{Mode: tenant.TargetList, TenantIDs: []string{"other"}}
	k.setStrategies([]tenant.Strategy{wrongTenant})
	if _, applied := k.applyStrategy("t1", CachePolicy{}, now); applied != "" {
		t.Errorf("a strategy targeting another tenant matched: %q", applied)
	}

	outsideWindow := base
	outsideWindow.Windows = []tenant.Window{{Start: "00:00", End: "00:01"}}
	k.setStrategies([]tenant.Strategy{outsideWindow})
	if _, applied := k.applyStrategy("t1", CachePolicy{}, now); applied != "" {
		t.Errorf("a strategy outside its window matched: %q", applied)
	}
}

// The resolution chain's top rule: a strategy sits ABOVE account config and BELOW a
// session override. The override still wins on top for the fields it moves, and still
// cannot widen MaxUSDPerPing — which the strategy, unlike an override, is allowed to set.
func TestSessionOverrideStillWinsOverAMatchingStrategy(t *testing.T) {
	k, _, clock := testKeeper(t, Limits{})
	now := clock.now()
	strategy := tenant.Strategy{
		ID: "biz-hours", Active: true, IdleSeconds: 150, MaxPings: 3, MinPrefixTokens: 5000,
		MaxUSDPerPing: 0.5,
		Windows:       []tenant.Window{{Start: "00:00", End: "24:00"}},
		Target:        tenant.Target{Mode: tenant.TargetAll}, UpdatedAt: now,
	}
	k.setStrategies([]tenant.Strategy{strategy})

	account := CachePolicy{KeepAlive: false, Idle: 999 * time.Second, MaxPings: 99}
	afterStrategy, applied := k.applyStrategy("t1", account, now)
	if applied != "biz-hours" {
		t.Fatalf("applied = %q, want %q", applied, "biz-hours")
	}
	if afterStrategy.Idle != 150*time.Second || afterStrategy.MaxPings != 3 ||
		afterStrategy.MinPrefixTokens != 5000 || afterStrategy.MaxUSDPerPing != 0.5 {
		t.Fatalf("strategy did not resolve onto the policy: %+v", afterStrategy)
	}

	armOn(t, k, "sess-1", 60*time.Second, 7, now.Add(time.Hour))
	final := k.overrideFor("t1", "sess-1", afterStrategy)
	if final.Idle != 60*time.Second || final.MaxPings != 7 {
		t.Errorf("the session override did not win on top of the strategy: %+v", final)
	}
	if final.MaxUSDPerPing != 0.5 {
		t.Errorf("the override moved MaxUSDPerPing to %v; it may not widen a strategy's ceiling "+
			"any more than it may widen the account's own", final.MaxUSDPerPing)
	}
	if !final.KeepAlive {
		t.Error("the resolved policy is not on")
	}
}

// validStrategyBounds enforces the SAME numeric bounds validOverride does, at least as
// tightly, plus its own check on MaxUSDPerPing (which an override does not expose) and,
// when headTTL1h is set, the wider 1h-tier idle/ping band instead of the 5m one.
func TestValidStrategyBounds(t *testing.T) {
	cases := []struct {
		name             string
		idle             time.Duration
		pings            int
		minPrefix        int
		maxUSDPerPing    float64
		headTTL1h        bool
		headTTLMinTokens int
		ok               bool
	}{
		{"in bounds", 280 * time.Second, 2, 20000, 0.25, false, 0, true},
		{"idle too low", minOverrideIdle - time.Second, 2, 0, 0, false, 0, false},
		{"idle too high", maxOverrideIdle + time.Second, 2, 0, 0, false, 0, false},
		{"idle at floor", minOverrideIdle, 2, 0, 0, false, 0, true},
		{"idle at ceiling", maxOverrideIdle, 2, 0, 0, false, 0, true},
		{"pings too low", 280 * time.Second, minOverridePings - 1, 0, 0, false, 0, false},
		{"pings too high", 280 * time.Second, maxOverridePings + 1, 0, 0, false, 0, false},
		{"negative prefix", 280 * time.Second, 2, -1, 0, false, 0, false},
		{"negative ceiling", 280 * time.Second, 2, 0, -0.01, false, 0, false},
		{"zero ceiling means default, and is fine", 280 * time.Second, 2, 0, 0, false, 0, true},
		{"negative head-ttl-min-tokens", 280 * time.Second, 2, 0, 0, false, -1, false},
		{"head-ttl-min-tokens too large to x4", 280 * time.Second, 2, 0, 0, false, 1 << 40, false},

		// The 1h-tier band, only reachable while headTTL1h is set. A positive
		// headTTLMinTokens (50000, mirroring config.DefaultHeadTTLMinTokens) is used
		// throughout so each case isolates the ONE bound it's actually testing —
		// idle/pings — rather than also tripping the separate zero-token-floor refusal
		// below.
		{"1h idle beyond the 5m ceiling is fine under the 1h band",
			maxOverrideIdle + time.Second, 2, 0, 0, true, 50000, true},
		{"1h idle at its own ceiling", maxOverrideIdle1h, 2, 0, 0, true, 50000, true},
		{"1h idle past its own ceiling", maxOverrideIdle1h + time.Second, 2, 0, 0, true, 50000, false},
		{"1h idle below the shared floor", minOverrideIdle - time.Second, 2, 0, 0, true, 50000, false},
		{"1h pings at its own ceiling", 3360 * time.Second, maxOverridePings1h, 0, 0, true, 50000, true},
		{"1h pings beyond its own ceiling but under the 5m one",
			3360 * time.Second, maxOverridePings1h + 1, 0, 0, true, 50000, false},
		{"1h negative head-ttl-min-tokens", 3360 * time.Second, 2, 0, 0, true, -1, false},
		// The new refusal this test data exists to exercise: headTTL1h=true paired
		// with a zero (not merely non-negative) token floor is invalid on its own,
		// independent of every other bound — see validStrategyBounds' own doc comment
		// on why 0 there is worse than merely "unset."
		{"1h zero head-ttl-min-tokens is invalid on its own", 3360 * time.Second, 2, 0, 0, true, 0, false},
		{"5m zero head-ttl-min-tokens is fine (headTTL1h is off)",
			280 * time.Second, 2, 0, 0, false, 0, true},
	}
	for _, c := range cases {
		err := validStrategyBounds(c.idle, c.pings, c.minPrefix, c.maxUSDPerPing,
			c.headTTL1h, c.headTTLMinTokens)
		if (err == nil) != c.ok {
			t.Errorf("%s: validStrategyBounds() = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// knownPredictorIDs and keepalive's predictorFor are two separate lists by construction (a map a
// strategy is validated against, a switch pingable() actually evaluates), and nothing forces them
// to agree except this test — the exact drift a Strategy naming a "known" predictor pingable()
// cannot actually run would produce. predictorFor is keepalive's own, so the lockstep is checked
// through the keeper: a strategy naming a KNOWN id with threshold 0 is tracked (the gate passes every
// prediction), and an UNKNOWN id is refused (pingable fails toward not spending).
func TestKnownPredictorIDsMatchPredictorFor(t *testing.T) {
	tracked := func(id string) bool {
		k, _, clock := testKeeper(t, Limits{})
		pol := kaPolicy()
		pol.PredictorID = id
		pol.PredictorThreshold = 0
		recordOne(t, k, pol, kaBody, clock.now(), upstream{base: "http://up", path: "/v1/messages"})
		return k.Stats().Live == 1
	}
	for id := range knownPredictorIDs {
		if !tracked(id) {
			t.Errorf("%q is in knownPredictorIDs but the keeper's predictorFor does not recognise it", id)
		}
	}
	for _, id := range []string{"not-a-real-predictor", "stop_reason", "STOP-REASON-GATED"} {
		if knownPredictorIDs[id] {
			continue
		}
		if tracked(id) {
			t.Errorf("the keeper accepted predictor %q, which knownPredictorIDs does not list", id)
		}
	}
}

// applyStrategy must carry PredictorID/PredictorThreshold from the matched strategy onto
// the resolved policy — the one thing that makes the whole opt-in gate reachable at all.
func TestApplyStrategyCopiesPredictorFields(t *testing.T) {
	k, _, clock := testKeeper(t, Limits{})
	now := clock.now()
	s := tenant.Strategy{
		ID: "s1", Active: true, Target: tenant.Target{Mode: tenant.TargetAll},
		Windows:     []tenant.Window{{Start: "00:00", End: "24:00"}},
		IdleSeconds: 280, MaxPings: 1,
		PredictorID:        "stop-reason-gated",
		PredictorThreshold: 0.5,
	}
	k.setStrategies([]tenant.Strategy{s})
	got, applied := k.applyStrategy("t1", CachePolicy{}, now)
	if applied != "s1" {
		t.Fatalf("applied = %q, want %q", applied, "s1")
	}
	if got.PredictorID != "stop-reason-gated" || got.PredictorThreshold != 0.5 {
		t.Errorf("predictor fields did not carry through: %+v", got)
	}
}

// resolveHeadTTL is the request-path counterpart to applyStrategy: same matching walk,
// but for the write-tier half of the policy rather than the ping-scheduling half.

func TestResolveHeadTTLNoMatchReturnsTheAccountFallbackUnchanged(t *testing.T) {
	k, _, clock := testKeeper(t, Limits{})
	on, tokens := k.resolveHeadTTL("t1", clock.now(), true, 12345)
	if !on || tokens != 12345 {
		t.Errorf("resolveHeadTTL with no strategies = (%v, %d), want the account's own (true, 12345)",
			on, tokens)
	}
	on, tokens = k.resolveHeadTTL("t1", clock.now(), false, 0)
	if on || tokens != 0 {
		t.Errorf("resolveHeadTTL with no strategies = (%v, %d), want the account's own (false, 0)",
			on, tokens)
	}
}

func TestResolveHeadTTLMatchingStrategyOverridesTheAccount(t *testing.T) {
	k, _, clock := testKeeper(t, Limits{})
	now := clock.now()
	s := tenant.Strategy{
		ID: "s1", Active: true, Target: tenant.Target{Mode: tenant.TargetAll},
		Windows:     []tenant.Window{{Start: "00:00", End: "24:00"}},
		IdleSeconds: 280, MaxPings: 1,
		HeadTTL1h:        true,
		HeadTTLMinTokens: 50000,
	}
	k.setStrategies([]tenant.Strategy{s})
	on, tokens := k.resolveHeadTTL("t1", now, false, 0)
	if !on || tokens != 200000 {
		t.Errorf("resolveHeadTTL = (%v, %d), want the matched strategy's (true, 200000 bytes = 50000 tokens x 4)", on, tokens)
	}
}

// A strategy can only turn HeadTTL1h ON, never off — matching applyStrategy's own
// pol.KeepAlive = true. A matching strategy with HeadTTL1h false must not suppress an
// account that already opted itself in.
func TestResolveHeadTTLCannotTurnTheAccountsOwnSettingOff(t *testing.T) {
	k, _, clock := testKeeper(t, Limits{})
	now := clock.now()
	s := tenant.Strategy{
		ID: "s1", Active: true, Target: tenant.Target{Mode: tenant.TargetAll},
		Windows:     []tenant.Window{{Start: "00:00", End: "24:00"}},
		IdleSeconds: 280, MaxPings: 1, HeadTTL1h: false,
	}
	k.setStrategies([]tenant.Strategy{s})
	on, tokens := k.resolveHeadTTL("t1", now, true, 50000)
	if !on || tokens != 50000 {
		t.Errorf("resolveHeadTTL = (%v, %d), want the account's own (true, 50000) left alone", on, tokens)
	}
}

// A nil keeper (keepalive not built into this deployment at all) must behave exactly like
// "no strategy matched" — the account's own setting, unchanged.
func TestResolveHeadTTLNilKeeperFallsBackToTheAccount(t *testing.T) {
	var k *keeper
	on, tokens := k.resolveHeadTTL("t1", time.Now(), true, 777)
	if !on || tokens != 777 {
		t.Errorf("resolveHeadTTL on a nil keeper = (%v, %d), want the account's own (true, 777)",
			on, tokens)
	}
}

func TestValidPredictorRef(t *testing.T) {
	if err := validPredictorRef("", 0); err != nil {
		t.Errorf("no predictor named (the default) was refused: %v", err)
	}
	if err := validPredictorRef("", 99); err != nil {
		t.Errorf("an unused threshold with no predictor named was refused: %v", err)
	}
	if err := validPredictorRef("stop_reason", 0.5); err == nil {
		t.Error("an unregistered predictor id was accepted; knownPredictorIDs is " +
			"deliberately empty until the runtime gating hook exists")
	}
	if err := validPredictorRef("", -0.5); err != nil {
		t.Errorf("an out-of-range threshold with no predictor named was refused: %v", err)
	}
	if orig := knownPredictorIDs["stop_reason"]; !orig {
		knownPredictorIDs["stop_reason"] = true
		defer delete(knownPredictorIDs, "stop_reason")
	}
	if err := validPredictorRef("stop_reason", 1.5); err == nil {
		t.Error("a registered predictor with an out-of-range threshold was accepted")
	}
	if err := validPredictorRef("stop_reason", 0.5); err != nil {
		t.Errorf("a registered predictor with a valid threshold was refused: %v", err)
	}
	// A named predictor with a threshold <= 0 makes predictorFor's gate a no-op — every
	// possible prediction (predictorFor only ever returns values in [0,1]) satisfies
	// ">= 0", so the strategy would ping unconditionally while still being labeled and
	// billed as predictor-gated.
	if err := validPredictorRef("stop_reason", 0); err == nil {
		t.Error("a registered predictor with a zero threshold was accepted; the gate would be a no-op")
	}
	if err := validPredictorRef("stop_reason", -0.1); err == nil {
		t.Error("a registered predictor with a negative threshold was accepted")
	}
}

// A strategy created through the control route is visible to the keeper's own
// resolution on the very next call, with no restart — "no re-push needed, since matching
// is live" — and a manager-only gate refuses a plain user. Update and delete take
// effect just as immediately.
func TestKeepAliveStrategyControlRoutesResolveLiveWithNoRestart(t *testing.T) {
	// Pinned to the last minute of the day in DefaultStrategyTZ. With the wall clock this test
	// failed for one minute in 1440: a window ending "23:59" is exclusive and misses 23:59:xx.
	// "24:00" is the end-of-day spelling; the fixed instant keeps that regression covered.
	loc, _ := time.LoadLocation(tenant.DefaultStrategyTZ)
	at := time.Date(2026, 10, 14, 23, 59, 30, 0, loc)
	f := newMgrFixture(t)
	mgrJar, _ := f.signUpJar(t, "boss@ibm.com")
	userJar, userID := f.signUpJar(t, "user@ibm.com")

	// A plain user may not create one.
	body := `{"name":"biz hours","idle_seconds":280,"max_pings":2,"min_prefix_tokens":20000,
		"max_usd_per_ping":0.25,"active":true,
		"windows":[{"start":"00:00","end":"24:00"}],"target":{"mode":"all"}}`
	w, _ := f.do(t, http.MethodPost, "/api/keepalive/strategies", body, userJar)
	if w.Code != http.StatusForbidden {
		t.Fatalf("a plain user's create = %d, want 403: %s", w.Code, w.Body)
	}

	w, out := f.do(t, http.MethodPost, "/api/keepalive/strategies", body, mgrJar)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201: %s", w.Code, w.Body)
	}
	id, _ := out["id"].(string)
	if id == "" {
		t.Fatalf("no id in create response: %v", out)
	}

	// Live in the keeper right now, with no restart: an all-target strategy that is
	// active and covers this instant matches any tenant, including the one that just
	// signed up.
	if _, applied := f.h.keeper.applyStrategy(userID, CachePolicy{}, at); applied != id {
		t.Errorf("applyStrategy after create = %q, want %q", applied, id)
	}

	// The audit trail names the strategy by its id in the field column, actor and target
	// both the manager's own id.
	entries, err := f.reg.Audit("", 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Field == id && e.After == "created: biz hours" {
			found = true
		}
	}
	if !found {
		t.Errorf("no audit row named the new strategy by id: %+v", entries)
	}

	// PATCH turns it off; the very next resolution stops matching.
	w, _ = f.do(t, http.MethodPatch, "/api/keepalive/strategies/"+id, `{"active":false}`, mgrJar)
	if w.Code != http.StatusOK {
		t.Fatalf("patch = %d, want 200: %s", w.Code, w.Body)
	}
	if _, applied := f.h.keeper.applyStrategy(userID, CachePolicy{}, at); applied != "" {
		t.Errorf("a deactivated strategy still applied: %q", applied)
	}

	// PATCH turns it back on; the list route reports it as such.
	w, _ = f.do(t, http.MethodPatch, "/api/keepalive/strategies/"+id, `{"active":true}`, mgrJar)
	if w.Code != http.StatusOK {
		t.Fatalf("re-activating patch = %d, want 200: %s", w.Code, w.Body)
	}
	w, out = f.do(t, http.MethodGet, "/api/keepalive/strategies", "", mgrJar)
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d, want 200: %s", w.Code, w.Body)
	}
	list, _ := out["strategies"].([]any)
	if len(list) != 1 {
		t.Fatalf("list has %d strategies, want 1: %v", len(list), out)
	}
	row, _ := list[0].(map[string]any)
	if inWindow, _ := row["in_window"].(bool); !inWindow {
		t.Errorf("a strategy whose window covers all day is not reported in_window: %v", row)
	}

	// DELETE stops it matching immediately, and it disappears from the list.
	w, _ = f.do(t, http.MethodDelete, "/api/keepalive/strategies/"+id, "", mgrJar)
	if w.Code != http.StatusOK {
		t.Fatalf("delete = %d, want 200: %s", w.Code, w.Body)
	}
	if _, applied := f.h.keeper.applyStrategy(userID, CachePolicy{}, at); applied != "" {
		t.Errorf("a deleted strategy still applied: %q", applied)
	}
	w, out = f.do(t, http.MethodGet, "/api/keepalive/strategies", "", mgrJar)
	if w.Code != http.StatusOK {
		t.Fatalf("list after delete = %d, want 200: %s", w.Code, w.Body)
	}
	if list, _ := out["strategies"].([]any); len(list) != 0 {
		t.Errorf("deleted strategy still listed: %v", list)
	}
}

// Validation runs at the control-route level too: an out-of-bounds idle interval and a
// window with no schedule are both refused with a 400, and nothing is created.
func TestKeepAliveStrategyCreateValidatesAtTheRoute(t *testing.T) {
	f := newMgrFixture(t)
	mgrJar, _ := f.signUpJar(t, "boss@ibm.com")

	tooFast := `{"name":"x","idle_seconds":1,"max_pings":2,"windows":[{"start":"00:00","end":"23:59"}],
		"target":{"mode":"all"}}`
	w, _ := f.do(t, http.MethodPost, "/api/keepalive/strategies", tooFast, mgrJar)
	if w.Code != http.StatusBadRequest {
		t.Errorf("an idle interval below the floor = %d, want 400: %s", w.Code, w.Body)
	}

	noWindows := `{"name":"x","idle_seconds":280,"max_pings":2,"windows":[],"target":{"mode":"all"}}`
	w, _ = f.do(t, http.MethodPost, "/api/keepalive/strategies", noWindows, mgrJar)
	if w.Code != http.StatusBadRequest {
		t.Errorf("a strategy with no windows = %d, want 400: %s", w.Code, w.Body)
	}

	list, err := f.reg.ListStrategies()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Errorf("a refused create nonetheless persisted %d strategies", len(list))
	}
}

func TestValidWindowsRequiresAtLeastOne(t *testing.T) {
	if err := validWindows(nil); err == nil {
		t.Error("a strategy with no windows was accepted; it can never fire")
	}
	if err := validWindows([]tenant.Window{{Start: "09:00", End: "18:00"}}); err != nil {
		t.Errorf("a single valid window was refused: %v", err)
	}
	if err := validWindows([]tenant.Window{{Start: "18:00", End: "09:00"}}); err == nil {
		t.Error("an overnight window was accepted")
	}
}

// #1243: a manager's stored strategy may switch on the 1-hour-on-wait ping, the same way it sets the other
// strategy keys. It only turns it ON; a strategy that leaves it off keeps the account's own setting.
func TestStoredStrategyTurnsOnTheOneHourOnWaitPing(t *testing.T) {
	loc, _ := time.LoadLocation(tenant.DefaultStrategyTZ)
	at := time.Date(2026, 10, 14, 12, 0, 0, 0, loc)
	f := newMgrFixture(t)
	mgrJar, _ := f.signUpJar(t, "boss@ibm.com")
	_, userID := f.signUpJar(t, "user@ibm.com")

	body := `{"name":"1h on wait","idle_seconds":240,"max_pings":2,"min_prefix_tokens":20000,
		"max_usd_per_ping":0.25,"active":true,"one_hour_on_wait":true,
		"windows":[{"start":"00:00","end":"24:00"}],"target":{"mode":"all"}}`
	w, out := f.do(t, http.MethodPost, "/api/keepalive/strategies", body, mgrJar)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", w.Code, w.Body)
	}
	if out["one_hour_on_wait"] != true {
		t.Errorf("the response does not report one_hour_on_wait: %v", out)
	}
	id, _ := out["id"].(string)
	pol, applied := f.h.keeper.applyStrategy(userID, CachePolicy{WaitPlan: true}, at)
	if applied != id || !pol.OneHourOnWait || !pol.WaitPlan {
		t.Fatalf("the stored strategy did not turn the ping on for a hosted tenant: applied=%q policy=%+v", applied, pol)
	}

	// Turned off by PATCH: the policy no longer carries it.
	w, _ = f.do(t, http.MethodPatch, "/api/keepalive/strategies/"+id, `{"one_hour_on_wait":false}`, mgrJar)
	if w.Code != http.StatusOK {
		t.Fatalf("patch = %d: %s", w.Code, w.Body)
	}
	if pol, _ := f.h.keeper.applyStrategy(userID, CachePolicy{}, at); pol.OneHourOnWait {
		t.Error("the strategy still turned the ping on after it was patched off")
	}
	// A strategy cannot turn the account's own setting OFF.
	if pol, _ := f.h.keeper.applyStrategy(userID, CachePolicy{OneHourOnWait: true}, at); !pol.OneHourOnWait {
		t.Error("a strategy with the key off switched the account's own setting off")
	}
}

// #1261: the apply hook of the 1-hour modes asks the keeper only for the main thread with tools declared,
// and only when the account's policy turns a mode on. C (the opt-in) needs no probe.
func TestOneHourFirstHookFollowsThePolicy(t *testing.T) {
	f := newMgrFixture(t)
	body := []byte(`{"model":"aws/claude-sonnet-5"}`)
	hook := func(cache CachePolicy) func(session, threadID, model string, tools bool) bool {
		return f.h.oneHourFirstFor(&reqInfo{tn: &Tenancy{ID: "acct", Cache: cache}, body: body, provider: bschemas.Anthropic,
			endpoint: "http://up", route: "/v1/messages"})
	}
	base := CachePolicy{KeepAlive: true, Idle: 240 * time.Second, MaxPings: 2}
	if h := hook(base); h == nil || h("s1", "", "m", true) {
		t.Error("a policy with no 1-hour mode relabelled a request")
	}
	on := base
	on.OneHourAlways = true
	h := hook(on)
	if !h("s2", "", "m", true) {
		t.Error("the opt-in did not put a new main thread at 1 hour from its first request")
	}
	if h("s3", "a:agent", "m", true) || h("s3", "", "m", false) || h("", "", "m", true) {
		t.Error("a subagent, a request with no tools, or one with no session was relabelled")
	}
	// D without a costly route (no probe ran): auto, nothing relabelled.
	d := base
	d.OneHourOnWait = true
	if hook(d)("s4", "", "m", true) {
		t.Error("1-hour-on-wait relabelled a request on a route that is not costly")
	}
}

// #1261: a manager's stored strategy MAY set 1-hour-always (mode C), like one_hour_on_wait: no hosted/local
// difference. It only turns it ON. It is the manager's knowing choice: on most users it does not pay off.
func TestStoredStrategyTurnsOnTheOneHourAlwaysMode(t *testing.T) {
	loc, _ := time.LoadLocation(tenant.DefaultStrategyTZ)
	at := time.Date(2026, 10, 14, 12, 0, 0, 0, loc)
	f := newMgrFixture(t)
	mgrJar, _ := f.signUpJar(t, "boss@ibm.com")
	_, userID := f.signUpJar(t, "user@ibm.com")

	body := `{"name":"1h always","idle_seconds":240,"max_pings":2,"min_prefix_tokens":20000,
		"max_usd_per_ping":0.25,"active":true,"one_hour_always":true,
		"windows":[{"start":"00:00","end":"24:00"}],"target":{"mode":"all"}}`
	w, out := f.do(t, http.MethodPost, "/api/keepalive/strategies", body, mgrJar)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", w.Code, w.Body)
	}
	if out["one_hour_always"] != true || out["one_hour_on_wait"] != false {
		t.Errorf("the response does not report one_hour_always alone: %v", out)
	}
	id, _ := out["id"].(string)
	pol, applied := f.h.keeper.applyStrategy(userID, CachePolicy{WaitPlan: true}, at)
	if applied != id || !pol.OneHourAlways || pol.OneHourOnWait || !pol.WaitPlan {
		t.Fatalf("the stored strategy did not turn mode C on for a hosted tenant: applied=%q policy=%+v", applied, pol)
	}
	w, _ = f.do(t, http.MethodPatch, "/api/keepalive/strategies/"+id, `{"one_hour_always":false}`, mgrJar)
	if w.Code != http.StatusOK {
		t.Fatalf("patch = %d: %s", w.Code, w.Body)
	}
	if pol, _ := f.h.keeper.applyStrategy(userID, CachePolicy{}, at); pol.OneHourAlways {
		t.Error("the strategy still turned the mode on after it was patched off")
	}
	// A strategy cannot turn the account's own setting OFF.
	if pol, _ := f.h.keeper.applyStrategy(userID, CachePolicy{OneHourAlways: true}, at); !pol.OneHourAlways {
		t.Error("a strategy with the key off switched the account's own setting off")
	}
}

// A parked account that keeps D off (-1) keeps it when a manager strategy switches 1-hour-on-wait on: the
// strategy fills the switch and leaves the account's threshold alone.
func TestAStoredStrategyLeavesTheAccountsDOffAlone(t *testing.T) {
	loc, _ := time.LoadLocation(tenant.DefaultStrategyTZ)
	at := time.Date(2026, 10, 14, 12, 0, 0, 0, loc)
	f := newMgrFixture(t)
	mgrJar, _ := f.signUpJar(t, "boss@ibm.com")
	_, userID := f.signUpJar(t, "user@ibm.com")
	body := `{"name":"1h on wait","idle_seconds":240,"max_pings":2,"min_prefix_tokens":20000,
		"max_usd_per_ping":0.25,"active":true,"one_hour_on_wait":true,
		"windows":[{"start":"00:00","end":"24:00"}],"target":{"mode":"all"}}`
	if w, _ := f.do(t, http.MethodPost, "/api/keepalive/strategies", body, mgrJar); w.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", w.Code, w.Body)
	}
	pol, _ := f.h.keeper.applyStrategy(userID, CachePolicy{OneHourRebuildTokens: -1}, at)
	if !pol.OneHourOnWait || pol.OneHourRebuildTokens != -1 {
		t.Errorf("policy = onWait %v rebuild %d, want the switch on and the account's -1 kept", pol.OneHourOnWait, pol.OneHourRebuildTokens)
	}
}

// #1596: the host hook gives the keeper the tenant's store. The record of a main thread is written, and a NEW
// keeper (a restart) on the same store sees the thread's last touch and enters the mode on its first cold return.
func TestOneHourFirstHookKeepsTheStateAcrossARestart(t *testing.T) {
	f := newMgrFixture(t)
	st := store.NewMemory(store.Options{})
	tn := &Tenancy{ID: "acct", Store: st, Cache: CachePolicy{KeepAlive: true, Idle: 240 * time.Second, MaxPings: 2, OneHourOnWait: true}}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	newKeeper := func(at time.Time) *keepalive.Keeper {
		return keepalive.New(keepalive.Options{Dispatcher: f.h.keeper.d, Now: func() time.Time { return at }, Go: func(fn func()) { fn() }})
	}
	hook := func() func(session, threadID, model string, tools bool) bool {
		return f.h.oneHourFirstFor(&reqInfo{tn: tn, body: []byte(`{"model":"m"}`), provider: bschemas.Anthropic,
			endpoint: "http://up", route: "/v1/messages"})
	}
	f.h.keeper.Keeper = newKeeper(now)
	f.h.keeper.Keeper.Record(keepalive.Record{Key: keepalive.Key{Tenant: "acct", Session: "s9"}, StartedAt: now,
		Body: []byte(`{"model":"m"}`), Provider: bschemas.Anthropic, Route: "/v1/messages", Status: http.StatusOK,
		UsageOK: true, Usage: keepalive.Usage{CacheRead: 190000, CacheWrite: 1000},
		Policy: keepalive.Policy{OneHourOnWait: true}, Store: st})
	if _, ok := st.Get(store.OneHourStatePrefix + "s9"); !ok {
		t.Fatal("the keeper wrote no record to the tenant's store")
	}
	// A restart, 13 minutes later: a new keeper, the same store.
	f.h.keeper.Keeper = newKeeper(now.Add(13 * time.Minute))
	if !hook()("s9", "", "m", true) {
		t.Error("after a restart the cold return of a big prefix did not enter the mode")
	}
	// A thread with no record does not enter.
	if hook()("s10", "", "m", true) {
		t.Error("a thread with no record entered the mode")
	}
}
