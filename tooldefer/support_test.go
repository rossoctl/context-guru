package tooldefer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/internal/testutil"
	"github.com/rossoctl/context-guru/internal/testutil/testdb"
	"github.com/rossoctl/context-guru/internal/tokens"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ── probe ────────────────────────────────────────────────────────────────

type fakeD struct {
	status int
	// seq, when set, is the status of each call in order (the last entry repeats past its
	// length); it overrides status. Used to give the billing-confirm call a different status
	// than the behavioural one.
	seq    []int
	resp   func(body []byte) []byte
	err    error
	bodies [][]byte
}

func (f *fakeD) Do(_ context.Context, r dispatch.Request) (dispatch.Response, error) {
	f.bodies = append(f.bodies, append([]byte(nil), r.Body...))
	if f.err != nil {
		return dispatch.Response{}, f.err
	}
	status := f.status
	if len(f.seq) > 0 {
		i := len(f.bodies) - 1
		if i >= len(f.seq) {
			i = len(f.seq) - 1
		}
		status = f.seq[i]
	}
	return dispatch.Response{Status: status, Body: f.resp(r.Body)}, nil
}
func (f *fakeD) Release(dispatch.Ref) {}
func (f *fakeD) Price(context.Context, string, string, int64) (dispatch.Price, bool) {
	return dispatch.Price{}, false
}

// good answers like the API: a search that loads the probe tool, then a call to it.
func good(body []byte) []byte {
	tool := gjson.GetBytes(body, "tools.1.name").String()
	return []byte(`{"content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"tool_search_tool_bm25","input":{"query":"` + tool + `"}},` +
		`{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"` + tool + `"}]}},` +
		`{"type":"tool_use","id":"t1","name":"` + tool + `","input":{"code":7}}]}`)
}

func TestProbeVerdicts(t *testing.T) {
	for name, tc := range map[string]struct {
		d    *fakeD
		want Verdict
		err  bool
	}{
		"pass":                      {&fakeD{status: 200, resp: good}, Pass, false},
		"200 that ignores deferral": {&fakeD{status: 200, resp: func([]byte) []byte { return []byte(`{"content":[{"type":"text","text":"7"}]}`) }}, Fail, false},
		"called without a search": {&fakeD{status: 200, resp: func(b []byte) []byte {
			return []byte(`{"content":[{"type":"tool_use","id":"t","name":"` + gjson.GetBytes(b, "tools.1.name").String() + `","input":{}}]}`)
		}}, Fail, false},
		"400 unknown variant": {&fakeD{status: 400, resp: func([]byte) []byte { return []byte(`{"error":{}}`) }}, Fail, false},
		"429 is no verdict":   {&fakeD{status: 429, resp: func([]byte) []byte { return nil }}, Unknown, true},
		"401 is no verdict":   {&fakeD{status: 401, resp: func([]byte) []byte { return nil }}, Unknown, true},
		"404 is no verdict":   {&fakeD{status: 404, resp: func([]byte) []byte { return nil }}, Unknown, true},
		"408 is no verdict":   {&fakeD{status: 408, resp: func([]byte) []byte { return nil }}, Unknown, true},
		"409 is no verdict":   {&fakeD{status: 409, resp: func([]byte) []byte { return nil }}, Unknown, true},
		"413 is no verdict":   {&fakeD{status: 413, resp: func([]byte) []byte { return nil }}, Unknown, true},
		"pause_turn is no verdict": {&fakeD{status: 200, resp: func([]byte) []byte {
			return []byte(`{"stop_reason":"pause_turn","content":[{"type":"server_tool_use","id":"s","name":"tool_search_tool_bm25","input":{}}]}`)
		}}, Unknown, true},
		"403 is no verdict": {&fakeD{status: 403, resp: func([]byte) []byte { return nil }}, Unknown, true},
		"transport error":   {&fakeD{err: errors.New("boom")}, Unknown, true},
	} {
		v, err := RunProbe(context.Background(), tc.d, "r", "", "claude-sonnet-5-5")
		if v != tc.want || (err != nil) != tc.err {
			t.Errorf("%s: v=%v err=%v", name, v, err)
		}
	}
}

// Every probe is unique: the gateway replays a stored answer for a byte-identical request. good's
// response carries no usage object, so confirmBilling has nothing to confirm against and makes no
// second call (TestProbeConfirmsBilling covers the second call this test does not trigger).
func TestProbeCarriesANonce(t *testing.T) {
	d := &fakeD{status: 200, resp: good}
	RunProbe(context.Background(), d, "r", "", "claude-x")
	RunProbe(context.Background(), d, "r", "", "claude-x")
	if len(d.bodies) != 2 {
		t.Fatalf("bodies = %d, want 2 (no usage to confirm billing against)", len(d.bodies))
	}
	if string(d.bodies[0]) == string(d.bodies[1]) {
		t.Fatal("two probes sent identical bytes")
	}
	if !gjson.GetBytes(d.bodies[0], "tools.1.defer_loading").Bool() || gjson.GetBytes(d.bodies[0], "tools.2.type").String() != SearchType {
		t.Fatalf("probe shape: %s", d.bodies[0])
	}
}

// A behavioural Pass is downgraded to Fail when the provider bills about the same whether the
// probe tool is deferred or loaded: BilledBody's exemption assumption does not hold.
func TestProbeConfirmsBilling(t *testing.T) {
	withUsage := func(tokens int64) func([]byte) []byte {
		return func(body []byte) []byte {
			resp, _ := sjson.SetBytes(good(body), "usage.input_tokens", tokens)
			return resp
		}
	}
	for name, tc := range map[string]struct {
		d    *fakeD
		want Verdict
	}{
		"provider bills less deferred":       {&fakeD{status: 200, resp: seqResp(withUsage(1000), withUsage(1040))}, Pass},
		"provider bills the same either way": {&fakeD{status: 200, resp: seqResp(withUsage(1000), withUsage(1001))}, Fail},
		"provider bills MORE deferred (should not happen, still no exemption)": {
			&fakeD{status: 200, resp: seqResp(withUsage(1000), withUsage(998))}, Fail},
		"no usage on either call keeps the behavioural pass": {&fakeD{status: 200, resp: good}, Pass},
	} {
		v, err := RunProbe(context.Background(), tc.d, "r", "", "claude-sonnet-5-5")
		if v != tc.want || err != nil {
			t.Errorf("%s: v=%v err=%v, want %v", name, v, err, tc.want)
		}
	}
}

// seqResp answers the behavioural call with first, and every later call (the billing confirm) with
// rest.
func seqResp(first func([]byte) []byte, rest func([]byte) []byte) func([]byte) []byte {
	n := 0
	return func(body []byte) []byte {
		n++
		if n == 1 {
			return first(body)
		}
		return rest(body)
	}
}

// A rate limit, a server error or a credential problem on the billing-confirm call says nothing
// about billing, the same as on the behavioural call: it must retry (Unknown), not cache a Fail.
// Round-1 review finding: confirmBilling used to return Fail for every non-200 on this call,
// including a 429 right after the behavioural call succeeded under the same credential.
func TestProbeConfirmBillingTransientStatusRetries(t *testing.T) {
	withUsage := func(tokens int64) func([]byte) []byte {
		return func(body []byte) []byte {
			resp, _ := sjson.SetBytes(good(body), "usage.input_tokens", tokens)
			return resp
		}
	}
	for name, status := range map[string]int{
		"429": http.StatusTooManyRequests, "401": http.StatusUnauthorized, "500": http.StatusInternalServerError,
	} {
		d := &fakeD{seq: []int{http.StatusOK, status}, resp: withUsage(1000)}
		v, err := RunProbe(context.Background(), d, "r", "", "claude-sonnet-5-5")
		if v != Unknown || err == nil {
			t.Errorf("%s on the confirm call: v=%v err=%v, want Unknown with a transport error", name, v, err)
		}
		if len(d.bodies) != 2 {
			t.Errorf("%s: bodies = %d, want 2 (behavioural + billing-confirm)", name, len(d.bodies))
		}
	}
}

// clientGood answers a client-search probe (ClientProbeBody) the way ClientProbeVerdict reads as
// a Pass: a direct call to the probe tool, no search round (the scripted messages already loaded
// it).
func clientGood(body []byte) []byte {
	tool := gjson.GetBytes(body, "tools.1.name").String()
	return []byte(`{"content":[{"type":"tool_use","id":"t1","name":"` + tool + `","input":{"code":7}}]}`)
}

// The client-search probe (#898) never runs the billing confirm: its scripted messages assume the
// probe tool stayed deferred, so stripping defer_loading for a second call is an unverified shape
// change. A behavioural Pass with usage present must still make exactly one call.
func TestClientProbeNeverConfirmsBilling(t *testing.T) {
	withUsage := func(tokens int64) func([]byte) []byte {
		return func(body []byte) []byte {
			resp, _ := sjson.SetBytes(clientGood(body), "usage.input_tokens", tokens)
			return resp
		}
	}
	d := &fakeD{status: 200, resp: withUsage(1000)}
	v, err := RunClientProbeBeta(context.Background(), d, "r", "", "claude-x", "")
	if v != Pass || err != nil {
		t.Fatalf("v=%v err=%v, want Pass", v, err)
	}
	if len(d.bodies) != 1 {
		t.Fatalf("bodies = %d, want 1 (the client-search probe never runs the billing confirm)", len(d.bodies))
	}
}

func TestProberCachesPerKeyAndForgets(t *testing.T) {
	p := NewProber()
	p.Go = func(fn func()) { fn() }
	now := time.Unix(1000, 0)
	p.now = func() time.Time { return now }
	calls := 0
	send := func(context.Context) (Verdict, error) { calls++; return Pass, nil }
	k := ProbeKey{"https://gw", "claude-a", "/v1/messages"}
	p.Ensure(k, send)
	p.Ensure(k, send)
	if calls != 1 || p.Verdict(k) != Pass {
		t.Fatalf("calls=%d verdict=%v", calls, p.Verdict(k))
	}
	if p.Verdict(ProbeKey{"https://gw", "claude-b", "/v1/messages"}) != Unknown {
		t.Fatal("a verdict leaked to another model")
	}
	now = now.Add(ProbeTTL + time.Second)
	if p.Verdict(k) != Pass {
		t.Fatal("an expired verdict was dropped before the re-probe finished")
	}
	p.Ensure(k, func(context.Context) (Verdict, error) { calls++; return Fail, nil })
	if calls != 2 || p.Verdict(k) != Fail {
		t.Fatal("no re-probe after 24h")
	}
	p.Forget(k)
	if p.Verdict(k) != Unknown {
		t.Fatal("Forget kept the verdict")
	}
	// A transport failure waits before a retry.
	fails := 0
	k2 := ProbeKey{"x", "y", "z"}
	p.Ensure(k2, func(context.Context) (Verdict, error) { fails++; return Unknown, errors.New("x") })
	p.Ensure(k2, func(context.Context) (Verdict, error) { fails++; return Unknown, errors.New("x") })
	if fails != 1 {
		t.Fatalf("retried at once after a failure: %d", fails)
	}
}

// ── ledger ───────────────────────────────────────────────────────────────

// SearchSpend is the search-turn cost as token counts: the output, the second pass and the next write.
func TestSearchSpend(t *testing.T) {
	model := "claude-sonnet-5-5"
	f, _ := tokens.LegacyFactor(model)
	if _, ok := (Request{Model: model, DeferredTokens: 10000}).SearchSpend(); ok {
		t.Fatal("a request with no search has a search spend")
	}
	// Usage did not say the output: 30 per search, marked as an estimate.
	s, ok := Request{Model: model, Searches: 2, LoadedTokens: 1500, Tier: TierRead}.SearchSpend()
	if !ok || s.Output != 60 || !s.OutputEstimated || s.Write1h || s.Loaded != int64(math.Round(1500*f)) {
		t.Fatalf("estimate: ok=%v %+v", ok, s)
	}
	// The output is stated, and the thread is on the 1-hour tier.
	s, _ = Request{Model: model, Searches: 1, SearchOutput: 40, LoadedTokens: 1500, Tier: TierWrite1h}.SearchSpend()
	if s.Output != 40 || s.OutputEstimated || !s.Write1h {
		t.Fatalf("stated: %+v", s)
	}
}

// The ledger counts in Add and adds dollars in AddMoney: an unpriced request counts in Unpriced.
func TestLedgerCountsAndMoney(t *testing.T) {
	var l Ledger
	l.Add(Request{DeferredTokens: 10000, ListTokens: 100})
	l.AddMoney("", Money{Gross: 3, Cost: 1, Net: 2}, true)
	l.Add(Request{DeferredTokens: 10000, ListTokens: 100, Searches: 1, LoadedTokens: 1500})
	l.AddMoney("", Money{Gross: 3, Cost: 2, Net: 1}, true)
	l.Add(Request{Model: "unknown", DeferredTokens: 5})
	l.AddMoney("", Money{}, false)
	s := l.Snapshot()
	if s.Requests != 3 || s.Searches != 1 || s.Unpriced != 1 || s.Gross != 6 || s.Cost != 3 || s.Net != 3 {
		t.Fatalf("ledger: %+v", s)
	}
	// N8: per account, with the wrong guesses and the dropped searches.
	l.Add(Request{Tenant: "acct", Model: "m", Searches: 2, WrongGuesses: 1, DroppedSearches: 1, Tier: TierRead})
	l.AddMoney("acct", Money{Gross: 1, Cost: 0, Net: 1}, true)
	s = l.Snapshot()
	acc := l.Accounts()
	if s.WrongGuesses != 1 || s.DroppedSearches != 1 || s.Requests != 4 || s.Net != 4 {
		t.Fatalf("total: %+v", s)
	}
	if a := acc["acct"]; a.Requests != 1 || a.Searches != 2 || a.WrongGuesses != 1 || a.DroppedSearches != 1 || a.Net != 1 {
		t.Fatalf("account acct: %+v", a)
	}
	if a := acc[""]; a.Requests != 3 || a.WrongGuesses != 0 || a.Unpriced != 1 || a.Net != 3 {
		t.Fatalf("account \"\": %+v", a)
	}
	if TierOf(5, 5, 0) != TierRead || TierOf(0, 5, 0) != TierWrite || TierOf(0, 5, 5) != TierWrite1h || TierOf(0, 0, 0) != TierFresh {
		t.Fatal("TierOf")
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

// ── history ──────────────────────────────────────────────────────────────

func openDB(t *testing.T) *sql.DB {
	return testdb.Open(t, filepath.Join(t.TempDir(), "h.db"))
}

func waitReady(t *testing.T, m *Mem) {
	t.Helper()
	testutil.WaitFor(t, "history loaded", m.Ready)
}

func TestHistoryObserveAndRule(t *testing.T) {
	m := NewMem(nil)
	stop := m.Open(0, nil)
	defer stop()
	tools := catalogue()
	for i, sid := range []string{"a", "b", "c"} {
		used := ""
		if sid == "c" {
			used = `{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"UsedOnce","input":{}}]}`
		}
		var b []byte
		if used != "" {
			b = body(tools, "", used)
		} else {
			b = body(tools, "")
		}
		m.Observe("t", sid, "/w", b, int64(100+i))
	}
	// The current session "d" is left out: only a, b, c count.
	got := strings.Join(Decide(m, Input{Tenant: "t", Session: "d", Project: "/w", Body: body(tools, "")}), ",")
	if strings.Contains(got, "UsedOnce") || !strings.Contains(got, "Workflow") {
		t.Fatalf("deferred = %s", got)
	}
	// Another tenant has no history: nothing.
	if g := Decide(m, Input{Tenant: "u", Session: "d", Body: body(tools, "")}); len(g) != 0 {
		t.Fatalf("history leaked across tenants: %v", g)
	}
	// The current session is excluded: deciding as "c" sees only a and b.
	if g := Decide(m, Input{Tenant: "t", Session: "c", Body: body(tools, "")}); len(g) != 0 {
		t.Fatalf("the current session counted: %v", g)
	}
}

// The project veto: a project that used the tool in its last 10 sessions keeps it loaded.
func TestHistoryProjectVeto(t *testing.T) {
	m := NewMem(nil)
	m.Open(0, nil)
	use := `{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"Workflow","input":{}}]}`
	m.Observe("t", "old", "/proj", body(catalogue(), "", use), 1)
	for i, sid := range []string{"a", "b", "c"} {
		m.Observe("t", sid, "/other", body(catalogue(), ""), int64(10+i))
	}
	in := Input{Tenant: "t", Session: "d", Body: body(catalogue(), "")}
	// "old" is the 4th-newest session, so the user rule sees a, b, c only.
	in.Project = "/proj"
	if g := strings.Join(Decide(m, in), ","); strings.Contains(g, "Workflow") {
		t.Fatalf("project veto ignored: %s", g)
	}
	in.Project = "/other"
	if g := strings.Join(Decide(m, in), ","); !strings.Contains(g, "Workflow") {
		t.Fatalf("veto applied to the wrong project: %s", g)
	}
}

// Claude Code's own deferred built-ins count as declared, and a load through either search counts
// as used.
func TestHistoryRecordsDeferredListAndLoads(t *testing.T) {
	b := []byte(`{"tools":[` + decl("Bash") + `,{"name":"DeferredToolPlaceholder","defer_loading":true}],"messages":[{"role":"user","content":"hi"},` +
		`{"role":"system","content":"x\n\nThe following deferred tools are now available via ToolSearch.\nCronList\nmcp__a__b\n\n"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"ToolSearch","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"tool_reference","tool_name":"CronList"},{"type":"text","text":"Tool loaded."}]}]}]}`)
	d := DeclaredNames(b)
	if !d["CronList"] || !d["mcp__a__b"] || !d["Bash"] || d["DeferredToolPlaceholder"] {
		t.Fatalf("declared = %v", d)
	}
	if u := recentUses(b); !u["CronList"] {
		t.Fatalf("a load through Claude Code's search was not a use: %v", u)
	}
}

func TestHistoryPersistsAcrossRestart(t *testing.T) {
	db := openDB(t)
	m := NewMem(db)
	stop := m.Open(time.Hour, nil)
	waitReady(t, m)
	for i, sid := range []string{"a", "b", "c"} {
		m.Observe("t", sid, "/w", body(catalogue(), ""), int64(i+1))
	}
	stop() // flushes
	// Read the table directly, so a failure names its cause (#1114): the flush wrote nothing, or
	// the load read nothing.
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM tool_defer_history`).Scan(&rows); err != nil {
		t.Fatalf("count rows after stop: %v", err)
	}
	if rows == 0 {
		t.Fatal("stop() flushed no rows to tool_defer_history")
	}
	m2 := NewMem(db)
	stop2 := m2.Open(time.Hour, nil)
	defer stop2()
	waitReady(t, m2)
	if got := m2.UserSessions("t", "", 3); len(got) != 3 || !got[0].Declared["Workflow"] {
		t.Fatalf("after restart: %d sessions", len(got))
	}
}

// B4a. The seed copies one tenant's own sessions, at that tenant's first deferral request, and no
// other tenant's.
func TestHistorySeedsOneTenantFromDashboardTables(t *testing.T) {
	db := openDB(t)
	for _, q := range []string{
		`CREATE TABLE tool_declarations (tenant_id TEXT, session_id TEXT, kind TEXT, name TEXT, ts INTEGER)`,
		`CREATE TABLE tool_uses (tenant_id TEXT, session_id TEXT, project TEXT, name TEXT)`,
		`INSERT INTO tool_declarations VALUES ('t','a','tool','Workflow',1),('t','b','tool','Workflow',2),('t','c','tool','Workflow',3),('t','c','skill','x',3)`,
		`INSERT INTO tool_declarations VALUES ('other','o1','tool','Workflow',1),('other','o2','tool','Workflow',2)`,
		`INSERT INTO tool_uses VALUES ('t','b','/w/.claude/worktrees/z','Bash')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	m := NewMem(nil)
	m.SeedDB = db
	stop := m.Open(time.Hour, nil)
	defer stop()
	waitReady(t, m)
	if got := m.UserSessions("t", "", 3); len(got) != 0 {
		t.Fatalf("seeded before the tenant asked: %d", len(got))
	}
	<-m.SeedTenant("t") // closed when the copy has finished
	got := m.UserSessions("t", "", 3)
	if len(got) != 3 || !got[0].Declared["Workflow"] || got[0].Declared["x"] {
		t.Fatalf("seed: %+v", got)
	}
	if n := len(m.UserSessions("t", "", 10)); n != 3 {
		t.Fatalf("tenant t holds %d sessions, want its own 3", n)
	}
	if !m.ProjectUsed("t", "/w", "Bash", "", 10) {
		t.Fatal("seeded use lost its (normalized) project")
	}
	if n := len(m.UserSessions("other", "", 10)); n != 0 {
		t.Fatalf("another tenant was seeded: %d sessions", n)
	}
}

// B3. Rows older than the retention are deleted, in memory and on disk.
func TestHistoryRetentionPrunes(t *testing.T) {
	db := openDB(t)
	m := NewMem(db)
	now := time.Unix(100000, 0)
	m.now = func() time.Time { return now }
	m.Retention = time.Hour
	stop := m.Open(time.Hour, nil)
	waitReady(t, m)
	m.Observe("t", "old", "/w", body(catalogue(), ""), now.Add(-2*time.Hour).UnixMilli())
	m.Observe("t", "new", "/w", body(catalogue(), ""), now.UnixMilli())
	stop() // flushes
	if got := m.UserSessions("t", "", 10); len(got) != 1 {
		t.Fatalf("%d sessions in memory after the prune", len(got))
	}
	var n int
	db.QueryRow(`SELECT COUNT(DISTINCT session_id) FROM tool_defer_history`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d sessions on disk after the prune", n)
	}
}

func TestHistoryKeepsNewestSessions(t *testing.T) {
	m := NewMem(nil)
	m.Open(0, nil)
	for i := 0; i < MaxSessions+10; i++ {
		m.Observe("t", "s"+itoa(i), "", body([]string{decl("Bash")}, ""), int64(i))
	}
	if got := m.UserSessions("t", "", MaxSessions+10); len(got) != MaxSessions {
		t.Fatalf("kept %d sessions", len(got))
	}
}

// A verdict survives a restart with the history, and Forget removes the kept copy.
func TestProbeVerdictPersists(t *testing.T) {
	db := openDB(t)
	k := ProbeKey{"https://gw", "claude-a", "/v1/messages"}
	m := NewMem(db)
	m.SaveVerdict(k, Pass, time.Unix(1000, 0))
	p := NewProber()
	stop := m.Open(time.Hour, p)
	waitReady(t, m)
	stop()
	if p.Verdict(k) != Pass {
		t.Fatal("verdict not seeded after a restart")
	}
	p.Persist = m.SaveVerdict
	p.Go = func(fn func()) { fn() } // run the background removal inline
	p.Forget(k)
	p2 := NewProber()
	m.LoadVerdicts(p2)
	if p2.Verdict(k) != Unknown {
		t.Fatal("Forget left the kept verdict")
	}
}

// Observe and Decide run on concurrent requests. UserSessions once returned the live maps, and a
// Decide reading them while an Observe wrote them was a fatal "concurrent map read and map write".
func TestHistoryConcurrentObserveAndDecide(t *testing.T) {
	m := NewMem(nil)
	m.Open(0, nil)
	for i, sid := range []string{"a", "b", "c"} {
		m.Observe("t", sid, "/w", body(catalogue(), ""), int64(i))
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for g := 0; g < 8; g++ {
		wg.Add(2)
		go func(g int) {
			defer wg.Done()
			<-start
			for i := 0; i < 300; i++ {
				use := fmt.Sprintf(`{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"T%d_%d","input":{}}]}`, g, i)
				m.Observe("t", "a", "/w", body(catalogue(), "", use), int64(100+i))
			}
		}(g)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < 300; i++ {
				Decide(m, Input{Tenant: "t", Session: "z", Project: "/w", Body: body(catalogue(), "")})
			}
		}()
	}
	close(start)
	wg.Wait()
}

// The deterministic half of the guard above: what UserSessions hands out must not change when the
// history is written afterwards. Live maps would, and a reader of live maps races every writer.
func TestHistoryUserSessionsReturnsCopies(t *testing.T) {
	m := NewMem(nil)
	m.Open(0, nil)
	for i, sid := range []string{"a", "b", "c"} {
		m.Observe("t", sid, "/w", body(catalogue(), ""), int64(i))
	}
	got := m.UserSessions("t", "", 3)
	before := len(got[0].Used) + len(got[1].Used) + len(got[2].Used)
	use := `{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"Fresh","input":{}}]}`
	for _, sid := range []string{"a", "b", "c"} {
		m.Observe("t", sid, "/w", body(catalogue(), "", use), 50)
	}
	if after := len(got[0].Used) + len(got[1].Used) + len(got[2].Used); after != before {
		t.Fatalf("UserSessions returned live maps: %d uses before a later Observe, %d after", before, after)
	}
}

// A Fail verdict is re-probed once it is older than ProbeTTL: one bad answer must not keep
// deferral off forever (it is also kept across restarts).
func TestStaleFailVerdictIsReprobed(t *testing.T) {
	e := env(t, threeUnused())
	k := ProbeKey{"u", "m", "r"}
	now := time.Unix(5000, 0)
	e.Prober.now = func() time.Time { return now }
	e.Prober.Seed(k, Fail, now)
	o := Apply(e, req(body(catalogue(), "")))
	if o.Changed || o.NeedProbe {
		t.Fatalf("a fresh Fail: %s", show(o))
	}
	now = now.Add(ProbeTTL + time.Minute)
	if !e.Prober.Stale(k) {
		t.Fatal("not stale after ProbeTTL")
	}
	r := req(body(catalogue(), ""))
	r.Session = "s2"
	if o = Apply(e, r); !o.NeedProbe {
		t.Fatalf("a stale Fail asked for no re-probe: %s", show(o))
	}
	// The re-probe passes: the next new thread defers.
	e.Prober.Ensure(k, func(context.Context) (Verdict, error) { return Pass, nil })
	r.Session = "s3"
	if o = Apply(e, r); !o.Changed || o.NeedProbe {
		t.Fatalf("after a passing re-probe: %s", show(o))
	}
}

// Forget runs on the request path: it must not wait on the kept copy.
func TestForgetDoesNotPersistOnTheCaller(t *testing.T) {
	p := NewProber()
	var ran func()
	p.Go = func(fn func()) { ran = fn } // the background runner, held
	block := make(chan struct{})
	called := make(chan struct{}, 1)
	p.Persist = func(ProbeKey, Verdict, time.Time) { called <- struct{}{}; <-block }
	k := ProbeKey{"u", "m", "r"}
	p.Seed(k, Pass, time.Now())
	done := make(chan struct{})
	go func() { p.Forget(k); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Forget waited on Persist")
	}
	if p.Verdict(k) != Unknown {
		t.Fatal("Forget kept the verdict in memory")
	}
	select {
	case <-called:
		t.Fatal("Persist ran on the caller")
	default:
	}
	if ran == nil {
		t.Fatal("the kept copy is never removed")
	}
	close(block)
	go ran()
	<-called
}

// Through the real history: one session that used one tool of a server keeps the whole server
// loaded in the next session.
func TestHistoryMCPServerUseCarriesOver(t *testing.T) {
	m := NewMem(nil)
	m.Open(0, nil)
	tools := append([]string{decl("Bash")}, serverTools("big", 30)...)
	use := `{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"mcp__big__t4","input":{}}]}`
	m.Observe("t", "a", "/w", body(tools, ""), 1)
	m.Observe("t", "b", "/w", body(tools, "", use), 2)
	m.Observe("t", "c", "/w", body(tools, ""), 3)
	if got := Decide(m, Input{Tenant: "t", Session: "d", Body: body(tools, "")}); len(got) != 0 {
		t.Fatalf("server deferred after one of its tools was used: %v", got)
	}
	m.Observe("t", "e", "/w", body(tools, ""), 4)
	m.Observe("t", "g", "/w", body(tools, ""), 5) // now c, e, g: the use in b is out of the window
	if got := Decide(m, Input{Tenant: "t", Session: "f", Body: body(tools, "")}); len(got) != 30 {
		t.Fatalf("after 3 newer unused sessions: %d deferred, want 30", len(got))
	}
}

// H2. The probe leaves room for a preamble, and a Fail holds FailTTL (15 minutes), not a day.
func TestProbeFailIsShortLived(t *testing.T) {
	if n := gjson.GetBytes(ProbeBody("claude-x", "n"), "max_tokens").Int(); n != 1000 {
		t.Fatalf("probe max_tokens = %d", n)
	}
	p := NewProber()
	p.Go = func(fn func()) { fn() }
	now := time.Unix(1000, 0)
	p.now = func() time.Time { return now }
	k := ProbeKey{"u", "m", "r"}
	calls := 0
	p.Ensure(k, func(context.Context) (Verdict, error) { calls++; return Fail, nil })
	now = now.Add(FailTTL - time.Minute)
	if p.Stale(k) {
		t.Fatal("a Fail went stale early")
	}
	p.Ensure(k, func(context.Context) (Verdict, error) { calls++; return Pass, nil })
	if calls != 1 {
		t.Fatal("a fresh Fail was probed again")
	}
	now = now.Add(2 * time.Minute)
	if !p.Stale(k) {
		t.Fatal("a Fail older than FailTTL is not stale")
	}
	p.Ensure(k, func(context.Context) (Verdict, error) { calls++; return Pass, nil })
	if calls != 2 || p.Verdict(k) != Pass {
		t.Fatalf("calls=%d verdict=%v", calls, p.Verdict(k))
	}
	// A Pass still holds the full ProbeTTL.
	now = now.Add(FailTTL + time.Hour)
	if p.Stale(k) {
		t.Fatal("a Pass went stale after FailTTL")
	}
}

// B2. A probe's verdict is written to the database AFTER p.mu is released: Verdict and Stale run on
// the request path and must not wait on a slow write.
func TestEnsurePersistsOutsideTheLock(t *testing.T) {
	p := NewProber()
	block := make(chan struct{})
	entered := make(chan struct{})
	p.Persist = func(ProbeKey, Verdict, time.Time) { close(entered); <-block }
	k := ProbeKey{"u", "m", "r"}
	p.Ensure(k, func(context.Context) (Verdict, error) { return Pass, nil }) // runs on its own goroutine
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("Persist never ran")
	}
	done := make(chan Verdict, 1)
	go func() { done <- p.Verdict(k); p.Stale(k) }()
	select {
	case v := <-done:
		if v != Pass {
			t.Fatalf("verdict %v", v)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Verdict waited on Persist")
	}
	close(block)
}

// H4. At most maxInFlight probes run at once, and the prober keeps at most maxKeys keys.
func TestProberCaps(t *testing.T) {
	p := NewProber()
	var held []func()
	p.Go = func(fn func()) { held = append(held, fn) }
	for i := 0; i < maxInFlight+3; i++ {
		p.Ensure(ProbeKey{"u", "m" + itoa(i), "r"}, func(context.Context) (Verdict, error) { return Pass, nil })
	}
	if len(held) != maxInFlight {
		t.Fatalf("%d probes started, want %d", len(held), maxInFlight)
	}
	for _, fn := range held {
		fn()
	}
	p.Go = func(fn func()) { fn() }
	for i := 0; i < maxKeys+20; i++ {
		p.Ensure(ProbeKey{"u2", "m" + itoa(i), "r"}, func(context.Context) (Verdict, error) { return Pass, nil })
		p.Seed(ProbeKey{"u3", "m" + itoa(i), "r"}, Pass, time.Now())
	}
	p.mu.Lock()
	n := len(p.m)
	p.mu.Unlock()
	if n > maxKeys {
		t.Fatalf("%d keys, cap %d", n, maxKeys)
	}
}

// A probe in flight when Forget runs does not write its answer back.
func TestForgetVoidsAProbeInFlight(t *testing.T) {
	p := NewProber()
	var held []func()
	p.Go = func(fn func()) { held = append(held, fn) }
	k := ProbeKey{"u", "m", "r"}
	p.Ensure(k, func(context.Context) (Verdict, error) { return Pass, nil })
	p.Forget(k)
	held[0]() // the probe finishes now, after the Forget
	if p.Verdict(k) != Unknown {
		t.Fatal("a probe that finished after Forget wrote its verdict back")
	}
}

func TestNormProject(t *testing.T) {
	if NormProject("/r/.claude/worktrees/x") != "/r" || NormProject("/r") != "/r" {
		t.Fatal("NormProject")
	}
}

// N8. A search with no result (sent with another tool call) counts as dropped, in a message and
// in a stream.
func TestReadSearchesCountsDropped(t *testing.T) {
	msg := []byte(`{"content":[{"type":"tool_use","id":"t1","name":"Read","input":{}},` +
		`{"type":"server_tool_use","id":"srvtoolu_1","name":"tool_search_tool_bm25","input":{}},` +
		`{"type":"server_tool_use","id":"srvtoolu_2","name":"tool_search_tool_bm25","input":{}},` +
		`{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_2","content":{"tool_references":[{"type":"tool_reference","tool_name":"Monitor"}]}}]}`)
	r := ReadSearches(msg)
	if r.Searches != 2 || r.Results != 1 || r.Dropped() != 1 || strings.Join(r.Loaded, ",") != "Monitor" {
		t.Fatalf("%+v dropped=%d", r, r.Dropped())
	}
	sse := []byte("data: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"server_tool_use\",\"name\":\"tool_search_tool_bm25\"}}\n")
	if r := ReadSearchesSSE(sse); r.Searches != 1 || r.Dropped() != 1 {
		t.Fatalf("sse: %+v", r)
	}
	if (SearchRead{Searches: 1, Results: 2}).Dropped() != 0 {
		t.Fatal("more results than searches is not a negative drop")
	}
}

// N12a. The probe sends the client's auth betas, and only those.
func TestProbeSendsAuthBetas(t *testing.T) {
	if got := AuthBetas([]string{"interleaved-thinking-2025-05-14, oauth-2025-04-20", "context-1m-2025-08-07"}); got != "oauth-2025-04-20" {
		t.Fatalf("AuthBetas = %q", got)
	}
	if got := AuthBetas(nil); got != "" {
		t.Fatalf("AuthBetas(nil) = %q", got)
	}
	var hdr http.Header
	d := &hdrD{fakeD: fakeD{status: 200, resp: good}, hdr: &hdr}
	if v, err := RunProbeBeta(context.Background(), d, "r", "", "claude-x", "oauth-2025-04-20"); v != Pass || err != nil {
		t.Fatalf("probe: %v %v", v, err)
	}
	if hdr.Get("Anthropic-Beta") != "oauth-2025-04-20" {
		t.Fatalf("probe headers: %v", hdr)
	}
	RunProbe(context.Background(), d, "r", "", "claude-x")
	if _, ok := hdr["Anthropic-Beta"]; ok {
		t.Fatalf("a probe without betas sent one: %v", hdr)
	}
}

// hdrD is fakeD that keeps the last request's headers.
type hdrD struct {
	fakeD
	hdr *http.Header
}

func (d *hdrD) Do(ctx context.Context, r dispatch.Request) (dispatch.Response, error) {
	*d.hdr = r.Header.Clone()
	return d.fakeD.Do(ctx, r)
}

// ── #866 history items ───────────────────────────────────────────────────

func diskLast(t *testing.T, db *sql.DB, sid string) (rows int, last int64) {
	t.Helper()
	db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(last_ts),0) FROM tool_defer_history WHERE session_id = ?`, sid).Scan(&rows, &last)
	return rows, last
}

// N1. A failed write marks the sessions dirty again, so the next flush writes them.
func TestHistoryFailedFlushRetries(t *testing.T) {
	db := openDB(t)
	m := NewMem(db)
	stop := m.Open(time.Hour, nil)
	defer stop()
	waitReady(t, m)
	if _, err := db.Exec(`DROP TABLE tool_defer_history`); err != nil {
		t.Fatal(err)
	}
	m.Observe("t", "s1", "/w", body(catalogue(), ""), 1000)
	m.flush(false) // fails: no table
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	m.flush(false)
	if n, _ := diskLast(t, db, "s1"); n != len(DeclaredNames(body(catalogue(), ""))) {
		t.Fatalf("%d rows on disk after the retry, want %d", n, len(DeclaredNames(body(catalogue(), ""))))
	}
}

// N2. A request that changes no tool set does not rewrite the session's rows; its time reaches
// the disk at close (or after lastTSEvery).
func TestHistoryTimeAloneIsNotDirty(t *testing.T) {
	db := openDB(t)
	m := NewMem(db)
	now := time.UnixMilli(1_000_000)
	m.now = func() time.Time { return now }
	stop := m.Open(time.Hour, nil)
	waitReady(t, m)
	b := body(catalogue(), "")
	m.Observe("t", "s1", "/w", b, 1_000_000)
	m.flush(false)
	m.Observe("t", "s1", "/w", b, 1_005_000) // the same sets, 5 s later
	m.mu.Lock()
	dirty := m.find("t", "s1").dirty
	m.mu.Unlock()
	if dirty {
		t.Fatal("a new time alone marked the session dirty")
	}
	now = now.Add(5 * time.Second)
	m.flush(false)
	if _, last := diskLast(t, db, "s1"); last != 1_000_000 {
		t.Fatalf("a flush wrote a time-only change: last_ts %d", last)
	}
	// A set change is dirty and writes the new time with it.
	use := `{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"Monitor","input":{}}]}`
	m.Observe("t", "s1", "/w", body(catalogue(), "", use), 1_006_000)
	m.flush(false)
	if _, last := diskLast(t, db, "s1"); last != 1_006_000 {
		t.Fatalf("a set change did not write the time: last_ts %d", last)
	}
	// Time only again: written at close.
	m.Observe("t", "s1", "/w", body(catalogue(), "", use), 1_009_000)
	stop()
	if _, last := diskLast(t, db, "s1"); last != 1_009_000 {
		t.Fatalf("close did not write the time: last_ts %d", last)
	}
	// And by the bound, for a session that runs for hours.
	m2 := NewMem(db)
	m2.now = func() time.Time { return now }
	stop2 := m2.Open(time.Hour, nil)
	defer stop2()
	waitReady(t, m2)
	m2.Observe("t", "s1", "/w", body(catalogue(), "", use), 1_010_000)
	now = time.UnixMilli(1_009_000).Add(lastTSEvery)
	m2.flush(false)
	if _, last := diskLast(t, db, "s1"); last != 1_010_000 {
		t.Fatalf("a time lastTSEvery behind was not written: last_ts %d", last)
	}
}

// N3. A project's newest 10 sessions stay, however many newer sessions other projects have, so the
// project veto still sees them.
func TestHistoryKeepsTenPerProject(t *testing.T) {
	m := NewMem(nil)
	m.Open(0, nil)
	use := `{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"Monitor","input":{}}]}`
	m.Observe("t", "b0", "/b", body(catalogue(), "", use), 1)
	for i := 1; i < ProjectSessions; i++ {
		m.Observe("t", "b"+itoa(i), "/b", body(catalogue(), ""), int64(1+i))
	}
	for i := 0; i < MaxSessions+20; i++ {
		m.Observe("t", "a"+itoa(i), "/a", body(catalogue(), ""), int64(100+i))
	}
	if !m.ProjectUsed("t", "/b", "Monitor", "", ProjectSessions) {
		t.Fatal("project /b's older sessions were pushed out; the veto no longer sees its use")
	}
	if n := len(m.UserSessions("t", "", 1000)); n != MaxSessions+ProjectSessions {
		t.Fatalf("kept %d sessions, want %d", n, MaxSessions+ProjectSessions)
	}
	// /a keeps its newest 64 only: past them, its own older sessions go.
	if m.Has("t", "a0") || !m.Has("t", "a"+itoa(MaxSessions+19)) {
		t.Fatal("the per-project bound kept the wrong /a sessions")
	}
	// The total is bounded too.
	for i := 0; i < maxKeptSessions; i++ {
		m.Observe("t", "p"+itoa(i), "/p"+itoa(i), body(catalogue(), ""), int64(10_000+i))
	}
	if n := len(m.UserSessions("t", "", 10_000)); n != maxKeptSessions {
		t.Fatalf("kept %d sessions, want the bound %d", n, maxKeptSessions)
	}
}

// setLoaded closes the ready channel once, however often it runs.
func TestHistorySetLoadedTwice(t *testing.T) {
	m := NewMem(nil)
	m.setLoaded()
	m.setLoaded()
	if !m.WaitReady(time.Millisecond) {
		t.Fatal("not ready")
	}
}

// A ready history always reads ready, even with a zero wait. A select with both cases ready picks
// one at random, so WaitReady must check the ready channel first.
func TestWaitReadyOnAReadyHistoryNeverReadsNotReady(t *testing.T) {
	m := NewMem(nil)
	m.setLoaded()
	for i := 0; i < 10000; i++ {
		if !m.WaitReady(0) {
			t.Fatalf("call %d: a ready history read not ready", i)
		}
	}
}

// N8. A wrong guess is a tool WE deferred on this request, loaded by a search in its response, that
// no earlier message had loaded. Once per tool.
func TestWrongGuesses(t *testing.T) {
	earlier := `{"role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_0","name":"tool_search_tool_bm25","input":{}},` +
		`{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_0","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"Monitor"}]}}]}`
	fresh := body(catalogue(), "")
	again := body(catalogue(), "", earlier, `{"role":"user","content":"more"}`)
	deferred := []string{"Monitor", "Workflow"}
	for _, tc := range []struct {
		name     string
		original []byte
		loaded   []string
		want     int
	}{
		{"a tool we deferred, loaded for the first time", fresh, []string{"Monitor"}, 1},
		{"loaded twice in one response counts once", fresh, []string{"Monitor", "Monitor"}, 1},
		{"two of ours", fresh, []string{"Monitor", "Workflow"}, 2},
		{"a tool Claude Code deferred is not ours", fresh, []string{"WebFetch"}, 0},
		{"a re-search of a tool loaded earlier is not new", again, []string{"Monitor"}, 0},
		{"an earlier load of one tool does not hide another", again, []string{"Monitor", "Workflow"}, 1},
	} {
		if got := WrongGuesses(deferred, tc.original, tc.loaded); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A stream with CRLF framing and a [DONE] marker reads like one with LF (#1499). This is a
// regression pin: the old reader also coped, because TrimSpace dropped the "\r".
func TestReadSearchesSSEFraming(t *testing.T) {
	sse := []byte("data: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"server_tool_use\",\"name\":\"tool_search_tool_bm25\"}}\r\n\r\n" +
		"data: [DONE]\r\n\r\n")
	if r := ReadSearchesSSE(sse); r.Searches != 1 {
		t.Fatalf("crlf: %+v", r)
	}
}

// LoadedBytes is the size of the loaded definitions as sent, and SearchSpend carries it (#1533).
func TestLoadedBytesAreTheDefinitionsAsSent(t *testing.T) {
	a := `{"name":"alpha","description":"first tool","input_schema":{"type":"object"}}`
	b := `{"name":"beta","description":"second tool","input_schema":{"type":"object"}}`
	body := []byte(`{"tools":[` + a + `,` + b + `]}`)
	if got := LoadedBytes(body, []string{"beta"}); got != len(b) {
		t.Fatalf("LoadedBytes(beta) = %d, want %d", got, len(b))
	}
	if got := LoadedBytes(body, []string{"alpha", "beta", "alpha", "missing"}); got != len(a)+len(b) {
		t.Fatalf("LoadedBytes(all) = %d, want %d (each tool once, a missing name nothing)", got, len(a)+len(b))
	}
	s, ok := Request{Model: "claude-sonnet-5-5", Searches: 1, LoadedTokens: 100, LoadedBytes: 321}.SearchSpend()
	if !ok || s.LoadedBytes != 321 {
		t.Fatalf("SearchSpend = %+v ok=%v, want LoadedBytes 321", s, ok)
	}
}
