package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/metrics"
	"github.com/rossoctl/context-guru/store"
)

// TestParentThreadNilSafe and TestRawProjectNilSafe are the unit-level half of #1915's
// review-round-1 fix (both reviewers flagged the duplicated, untested thread.parent rule in
// proxy.go's Touch closure): parentThread()/rawProject() are now the ONE place that rule is
// written, and a nil capture or one with no inherit/no project must answer "", not panic, the
// same contract reqT0 (proxy/reqtiming.go) already keeps.
func TestParentThreadNilSafe(t *testing.T) {
	var nilCap *capture
	if got := nilCap.parentThread(); got != "" {
		t.Errorf("a nil capture's parentThread = %q, want \"\"", got)
	}
	noInherit := &capture{hasInherit: false, inherits: "stale-value-must-not-leak"}
	if got := noInherit.parentThread(); got != "" {
		t.Errorf("hasInherit=false parentThread = %q, want \"\" (the guard must win over a stale inherits field)", got)
	}
	withInherit := &capture{hasInherit: true, inherits: "p:abc123"}
	if got := withInherit.parentThread(); got != "p:abc123" {
		t.Errorf("hasInherit=true parentThread = %q, want %q", got, "p:abc123")
	}
}

func TestRawProjectNilSafe(t *testing.T) {
	var nilCap *capture
	if got := nilCap.rawProject(); got != "" {
		t.Errorf("a nil capture's rawProject = %q, want \"\"", got)
	}
	withProject := &capture{project: "/repo/demo"}
	if got := withProject.rawProject(); got != "/repo/demo" {
		t.Errorf("rawProject = %q, want %q", got, "/repo/demo")
	}
}

// TestARealRequestsParentThreadAndProjectReachAPingReport is #1915's own serve-path regression
// test (offload-review round 1, both reviewers): the wiring in proxy.go's Touch closure --
// ac.parentThread()/ac.rawProject(), which read capture.hasInherit/.inherits/.project -- ran in
// no test before this. This test drives two real requests through Mux() and a real keep-alive
// ping, and checks the ping's own components.KeepAliveReport carries the SAME raw parent-thread
// and project values the request that established the entry carried.
//
// The parent-thread value comes from thread.ClientFacts.MarksSubagents's own "take the primary
// thread back" rule (context-guru#1906, thread/handover_test.go's
// TestAMarkedMainAgentTakesThePrimaryBackFromAHolderWithTools): a Claude-Code-identified client
// (User-Agent claude-cli) that re-establishes the primary thread, after an earlier request on
// a DIFFERENT, unrelated conversation sent the primary thread to a fingerprint id, makes the
// RETURNING request's own thread.Resolve set Inherits to that old holder's new "p:" id -- a
// real, non-primary, non-empty parent, unlike every other inherit case in this codebase (which
// all resolve to the primary thread's own "" id and so cannot tell a real wiring bug from the
// zero value). This also means the SAME two requests both land on the primary thread's own
// key, so the ordinary turn-count gate (a thread's first-ever touch is never pingable) is
// satisfied by the SECOND of them, exactly as every other keep-alive test here arranges it --
// no manual-ping thread targeting, no reach into keepalive-package internals needed.
func TestARealRequestsParentThreadAndProjectReachAPingReport(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// cache_read_input_tokens nonzero: see cache_aware_keepalive_integration_test.go's own
		// comment on why a zero-usage response is never tracked for a ping at all.
		w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"aws/claude-sonnet-5",` +
			`"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",` +
			`"usage":{"input_tokens":5,"output_tokens":8,"cache_read_input_tokens":100,"cache_creation_input_tokens":0}}`))
	}))
	defer upstream.Close()

	sink := &reportSink{}
	pipe := components.NewPipeline(nil, sink)
	h := New(pipe, store.NewMemory(store.Options{}), metrics.NewAggregator(), Options{
		AnthropicUpstream: upstream.URL,
		Cache: CachePolicy{KeepAlive: true, Idle: time.Second, MaxPings: 1,
			MaxUSDPerPing: 1, MinPrefixTokens: 0},
	})
	t.Cleanup(h.Close)
	clock := &testClock{at: time.Now()}
	rebuildKeeper(h, nil, clock) // the test clock and an inline runner; pings still go to `upstream`
	srv := httptest.NewServer(h.Mux())
	defer srv.Close()

	const session = "it-parent-project"
	const wantProject = "/repo/demo"

	post := func(messages []any) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"model":      "aws/claude-sonnet-5",
			"max_tokens": 64,
			"tools": []any{map[string]any{
				"name": "Bash", "description": "run a command", "input_schema": map[string]any{"type": "object"}}},
			"messages": messages,
		})
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		// claude-cli identifies this client as Claude Code (agent.ClientClaude), whose
		// MarksSubagents() is true -- the #1906 rule this test's parent-thread value depends on.
		req.Header.Set("User-Agent", "claude-cli/2.1.294 (external, cli)")
		req.Header.Set("x-context-guru-session", session)
		req.Header.Set("x-api-key", "sk-test-key")
		req.Header.Set("anthropic-version", "2023-06-01")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("proxy returned %d", resp.StatusCode)
		}
	}

	msg := func(role, text string) map[string]any { return map[string]any{"role": role, "content": text} }
	// long makes a message long enough that a shared prefix of it outweighs a changed tail
	// (thread's own inheritMass rule) -- the same helper thread/handover_test.go uses.
	long := func(tag string, n int) string { return tag + strings.Repeat(tag, n/len(tag)) }
	base := []any{
		msg("user", long("A", 300)), msg("assistant", long("B", 300)), msg("user", long("C", 300)),
		msg("assistant", long("D", 300)), msg("user", long("E", 300)), msg("assistant", long("F", 300)),
	}

	// Turn 1: the main agent's first request (tools declared, no agent id -- Claude Code's own
	// main-thread shape) -- takes the primary thread "".
	post(base)

	// Turn 2: a request that shares only the first 3 of base's 6 messages, plus its own new
	// tail -- not a rewritten tail of turn 1 (thread's own rule needs all but the last 2), so it
	// matches no existing thread by prefix. With tools declared, no agent id, and a
	// MarksSubagents client, thread.Resolve's #1906 rule reads this as the MAIN agent
	// returning: it takes the primary thread "" BACK, and the thread that held "" until now
	// (turn 1's) moves to a fresh "p:" id -- which THIS request's own Inherits names. The new
	// tail's last message also states the project.
	lostMain := append(append([]any{}, base[0], base[1], base[2]),
		msg("user", "x1"), msg("assistant", "x2"), msg("user", "x3"),
		msg("assistant", "Primary working directory: "+wantProject+"\nx4"))
	post(lostMain)

	// Turn 2 is the primary thread's SECOND touch, so its entry is pingable; advance the clock
	// past Idle and sweep.
	sweepUntil(t, h.keeper, clock, 3*time.Second, "the ping goes out", func() bool { return h.keeper.Stats().Pings >= 1 })

	reps := sink.all()
	if len(reps) == 0 {
		t.Fatal("no keep-alive report was sent")
	}
	r := reps[len(reps)-1]
	if r.Thread != "" {
		t.Fatalf("the ping's own Thread = %q, want \"\" (the primary thread)", r.Thread)
	}
	if !strings.HasPrefix(r.ParentThread, "p:") {
		t.Errorf("ParentThread = %q, want a real, non-primary thread id (prefix p:) -- "+
			"the raw value turn 2's own thread.Resolve set, carried through keepalive.Record, "+
			"kaEntry and the report unchanged", r.ParentThread)
	}
	if r.Project != wantProject {
		t.Errorf("Project = %q, want %q", r.Project, wantProject)
	}
}
