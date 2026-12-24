package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/tidwall/gjson"
)

// The marker and tool deferral are both refused: the marker-free resend is refused again, so the
// deferral original goes last. Order: marker + deferral, marker-free + deferral, original.
func TestEffortMarkerAndDeferralRefusedTwice(t *testing.T) {
	var mu sync.Mutex
	type round struct {
		header http.Header
		body   string
	}
	var rounds []round
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if probe := gjson.GetBytes(b, "tools.1.name").String(); strings.HasPrefix(probe, "cg_probe_") {
			// The support probe: answer as the API does, so deferral turns on. The billing-confirm
			// call (confirmBilling, tooldefer#1653) strips defer_loading and resends, so it must
			// bill more input tokens than the deferred call, or the probe fails on billing.
			tokens := 10
			if !gjson.GetBytes(b, "tools.1.defer_loading").Bool() {
				tokens = 40
			}
			fmt.Fprintf(w, `{"content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"tool_search_tool_bm25","input":{}},`+
				`{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":%q}]}},`+
				`{"type":"tool_use","id":"t","name":%q,"input":{"code":7}}],"usage":{"input_tokens":%d,"output_tokens":5}}`, probe, probe, tokens)
			return
		}
		mu.Lock()
		rounds = append(rounds, round{r.Header.Clone(), string(b)})
		mu.Unlock()
		if strings.Contains(r.Header.Get("Anthropic-Beta"), effortoffer.Beta) || strings.Contains(string(b), `"defer_loading"`) {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"nope"}}`))
			return
		}
		w.Write([]byte(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`))
	}))
	t.Cleanup(upstream.Close)
	h := tdHandler(t, "ultrahigh\neffort_experiment:\n  enabled: true", upstream.URL)
	srv := httptest.NewServer(h.Mux())
	t.Cleanup(srv.Close)
	// A first request lets deferral start (it is not refused: nothing defers yet).
	tdPost(t, srv, bytes.Replace(tdBody(), []byte("claude-sonnet-5-5"), []byte("claude-opus-5-5"), 1))
	mu.Lock()
	warm := len(rounds)
	mu.Unlock()
	offer := string(tdBody(
		`{"role":"assistant","content":[{"type":"text","text":"Switch to low? [cg:effort-offer=low]"}]}`,
		`{"role":"user","content":[{"type":"text","text":"yes"}]}`))
	offer = strings.Replace(offer, `"max_tokens":64,`, `"max_tokens":64,"thinking":{"type":"adaptive"},`, 1)
	offer = strings.Replace(offer, "claude-sonnet-5-5", "claude-opus-5-5", 1)
	offer = strings.Replace(offer, "sess-1", "sess-2", 1)
	before, refusedBefore := effortoffer.Stats(), effortoffer.Refusals()
	resp, body := tdPost(t, srv, []byte(offer))
	mu.Lock()
	n := len(rounds) - warm
	mu.Unlock()
	if n != 3 {
		t.Fatalf("the request did not carry both a marker and deferral (%d upstream requests): %s", n, body)
	}
	mu.Lock()
	first, second, third := rounds[warm], rounds[warm+1], rounds[warm+2]
	mu.Unlock()
	if !strings.Contains(first.header.Get("Anthropic-Beta"), effortoffer.Beta) || !strings.Contains(first.body, "defer_loading") {
		t.Fatalf("round 1 must carry the marker and deferral: %s", first.body)
	}
	if strings.Contains(second.header.Get("Anthropic-Beta"), effortoffer.Beta) || !strings.Contains(second.body, "defer_loading") ||
		strings.Contains(second.body, `"effort":"low"`) {
		t.Errorf("round 2 must drop the marker and keep deferral: %v %s", second.header, second.body)
	}
	if strings.Contains(third.header.Get("Anthropic-Beta"), effortoffer.Beta) || strings.Contains(third.body, "defer_loading") ||
		strings.Contains(third.body, `"effort":"low"`) {
		t.Errorf("round 3 must be the original: %v %s", third.header, third.body)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"ok"`) {
		t.Fatalf("the client saw %d %s", resp.StatusCode, body)
	}
	if now := effortoffer.Stats(); now != before {
		t.Errorf("totals %+v, want %+v: the marker is retracted", now, before)
	}
	if effortoffer.Refusals() != refusedBefore {
		t.Error("a refusal the marker-free resend shares was blamed on the marker")
	}
	if !h.deferGate().Broken("", "claude-opus-5-5") {
		t.Error("the deferral original was accepted, so deferral must be off")
	}
}
