package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/dash"
	"github.com/rossoctl/context-guru/internal/testutil"
	"github.com/rossoctl/context-guru/lifecycle"
)

const learnCompactPrompt = "CRITICAL: Respond with TEXT ONLY. Do NOT call any tools.\n\n" +
	"Your task is to create a detailed summary of the conversation so far, paying close attention to the user's requests."

// Three Claude Code compactions through the handler teach the point. The next request then carries a
// point whose source is "learned" on its dashboard row (#1629). The compaction flag comes from chat's
// own pristine-body detection: serve must not work it out again on the final body.
func TestThreeClientCompactionsTeachTheLearnedPoint(t *testing.T) {
	learnFlow(t, false)
}

// The same, but the model answers each compaction first with an expand tool call, so the body the
// loop forwards in its last round ends with a tool result and no longer holds the compaction prompt.
// serve must use chat's flag. A second detection on that body would miss every compaction (#1645).
func TestCompactionsWithAnExpandRoundAreStillLearned(t *testing.T) {
	learnFlow(t, true)
}

func learnFlow(t *testing.T, expandRound bool) {
	var n, expands atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if expandRound && strings.Contains(string(b), "Your task is to create a detailed summary") &&
			!strings.Contains(string(b), `"tool_result"`) {
			expands.Add(1)
			// Round 1 of a compaction: ask to expand the marker. The tiny usage here is not the figure that counts.
			w.Write([]byte(`{"id":"m1","type":"message","role":"assistant","model":"claude","content":[` +
				`{"type":"tool_use","id":"c1","name":"context_guru_expand","input":{"id":"HASH"}}],` +
				`"stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":1}}`))
			return
		}
		fmt.Fprintf(w, `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],
		  "stop_reason":"end_turn","usage":{"input_tokens":%d,"output_tokens":3,
		  "cache_read_input_tokens":0,"cache_creation_input_tokens":0}}`, 300_000+n.Add(1))
	}))
	defer up.Close()
	h, rec := dashHandler(t, up.URL, dash.Options{})
	h.store.Put("HASH", []byte(strings.Repeat("the original content that had to come back\n", 20)))
	h.tracker.SetStartedAt(time.Now().Add(-2 * time.Hour).UnixMilli())
	srv := httptest.NewServer(h.Mux())
	defer srv.Close()

	send := func(session string, msgs ...map[string]any) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"model": "claude-opus-5", "max_tokens": 64, "messages": msgs,
			"tools": []any{map[string]any{"name": "read_file", "description": "read", "input_schema": map[string]any{"type": "object"}}}})
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages", strings.NewReader(string(b)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "claude-cli/2.1.334 (external, cli)")
		req.Header.Set("x-context-guru-session", session)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	tn, err := h.tenancyFor(httptest.NewRequest("POST", "/anthropic/v1/messages", nil))
	if err != nil {
		t.Fatal(err)
	}
	user := func(s string) map[string]any { return map[string]any{"role": "user", "content": s} }
	asst := map[string]any{"role": "assistant", "content": "ok"}
	for i := 0; i < 3; i++ {
		session := fmt.Sprintf("sess-learn-%d", i)
		send(session, user("start "+session))
		want := 300_000 + n.Load()
		testutil.WaitForState(t, "the turn's billed input is kept", func() bool {
			return int64(apply.LastBilledInput(tn.Store, sessionOfRow(t, rec, session), "")) == want
		}, func() string { return fmt.Sprintf("want %d", want) })
		first := "start " + session
		if expandRound {
			first += " earlier output <<cg:HASH>>" // the marker makes the expand tool available
		}
		send(session, user(first), asst, user(learnCompactPrompt))
		want = 300_000 + n.Load()
		if expandRound {
			continue // after an expand round no billed figure is kept for the next turn; each session is separate
		}
		testutil.WaitForState(t, "the compaction's billed input is kept", func() bool {
			return int64(apply.LastBilledInput(tn.Store, sessionOfRow(t, rec, session), "")) == want
		}, func() string { return fmt.Sprintf("want %d", want) })
	}
	if expandRound && expands.Load() != 3 {
		t.Fatalf("precondition: each compaction needs an expand round, got %d", expands.Load())
	}
	// The learner sees a compaction in the handler's deferred steps, after the client has the response. Wait
	// for the third observation, or the final request can read the learner first and keep a table point.
	hdr := http.Header{"User-Agent": {"claude-cli/2.1.334 (external, cli)"}}
	key := compactionpoint.LearnKeyFor(agent.Identify(hdr), "claude-opus-5", lifecycle.LearnRoute("anthropic", "/v1/messages"))
	testutil.WaitForState(t, "the learner has the third compaction", func() bool {
		_, ok := compactionpoint.Learner{}.Point(tn.Store, key, 0)
		return ok
	}, func() string { return "no learned point yet" })
	send("sess-learn-final", user("one more turn"))
	testutil.WaitForState(t, "the final row is stored", func() bool {
		page, err := rec.DB().Requests(dash.Filter{}, 0, 50)
		if err != nil {
			return false
		}
		for _, e := range page.Requests {
			if e.SessionID == "sess-learn-final" {
				return e.CompactionPointSource == string(compactionpoint.Learned) && e.CompactionPoint > 300_000
			}
		}
		return false
	}, func() string { return "no learned row yet" })
}

// sessionOfRow gives the id apply derived for a client session name. The header names the session, so it is
// the same string.
func sessionOfRow(t *testing.T, _ *dash.Recorder, session string) string { t.Helper(); return session }
