package proxy

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/dash"
	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/internal/testutil"
	"github.com/rossoctl/context-guru/metrics"
	"github.com/rossoctl/context-guru/store"
	"github.com/tidwall/gjson"
)

// An answered offer on a thread with the keep-alive on: the ping that holds the cache sends the
// marker in its body and the beta in its Anthropic-Beta header. Without the beta the API may refuse
// the ping, or drop the marker, and the cache entry the ping keeps is not the one the thread reads.
func TestKeepAlivePingCarriesTheEffortMarkerAndItsBeta(t *testing.T) {
	type ping struct {
		beta string
		body []byte
	}
	var mu sync.Mutex
	var pings []ping
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b bytes.Buffer
		b.ReadFrom(r.Body)
		if gjsonMaxTokens(b.Bytes()) == 1 {
			mu.Lock()
			pings = append(pings, ping{r.Header.Get("Anthropic-Beta"), b.Bytes()})
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"ok"}],` +
			`"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":1,"cache_read_input_tokens":48576,"cache_creation_input_tokens":0}}`))
	}))
	defer up.Close()
	rec, err := dash.NewRecorder(dash.Options{DBPath: ":memory:", BatchSize: 1, FlushInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rec.Close() })
	cfg, err := config.LoadBytes([]byte("preset: off\neffort_offer:\n  enabled: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	agg := metrics.NewAggregator()
	pipe, err := cfg.Build(agg)
	if err != nil {
		t.Fatal(err)
	}
	h := New(pipe, store.NewMemory(store.Options{}), agg, Options{AnthropicUpstream: up.URL, Dashboard: rec,
		Cache: CachePolicy{KeepAlive: true, Idle: 60 * time.Second, MaxPings: 2, MaxUSDPerPing: -1, MinPrefixTokens: 1}})
	t.Cleanup(h.Close)
	clock := &testClock{at: time.Now()}
	rebuildKeeper(h, nil, clock)
	srv := httptest.NewServer(h.Mux())
	defer srv.Close()

	sess := fmt.Sprintf("effort-ping-%d", time.Now().UnixNano())
	post := func(texts ...string) {
		var msgs []string
		for i, s := range texts {
			msgs = append(msgs, fmt.Sprintf(`{"role":%q,"content":%q}`, []string{"user", "assistant"}[i%2], s))
		}
		body := `{"model":"claude-opus-5-5","max_tokens":64,"thinking":{"type":"adaptive"},` +
			`"system":[{"type":"text","text":"you are claude code","cache_control":{"type":"ephemeral"}}],` +
			`"tools":[{"name":"Bash","description":"run","input_schema":{"type":"object"}}],"messages":[` + strings.Join(msgs, ",") + `]}`
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-context-guru-session", sess)
		req.Header.Set("x-api-key", "sk-test")
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("anthropic-beta", "client-beta-1")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	settled := func(what string, done func(KeepAliveStats) bool) {
		t.Helper()
		testutil.WaitForState(t, what, func() bool { return done(h.keeper.Stats()) },
			func() string { return fmt.Sprintf("%+v", h.keeper.Stats()) })
	}
	post("fix the bug")
	settled("the first turn is counted skipped", func(st KeepAliveStats) bool { return st.Skipped >= 1 })
	post("fix the bug", "Switch to low effort? Reply yes or no. [cg:effort-offer=low]", "yes")
	settled("the second turn is held", func(st KeepAliveStats) bool { return st.Live >= 1 })

	sweepUntil(t, h.keeper, clock, 61*time.Second, "1 pings", func() bool { return h.keeper.Stats().Pings >= 1 })
	mu.Lock()
	defer mu.Unlock()
	if len(pings) != 1 {
		t.Fatalf("upstream saw %d pings, want 1", len(pings))
	}
	if m := gjson.GetBytes(pings[0].body, "messages.3").Raw; m != `{"role":"system","content":[],"output_config":{"effort":"low"}}` {
		t.Errorf("the ping body has no marker at messages.3: %s", m)
	}
	if want := "client-beta-1," + effortoffer.Beta; pings[0].beta != want {
		t.Errorf("the ping's Anthropic-Beta = %q, want %q", pings[0].beta, want)
	}
}
