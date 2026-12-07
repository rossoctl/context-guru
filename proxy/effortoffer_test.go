package proxy_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/tidwall/gjson"
)

const effortOfferBody = `{"model":"claude-opus-5-5","max_tokens":64,"thinking":{"type":"adaptive"},` +
	`"messages":[{"role":"user","content":"task"},` +
	`{"role":"assistant","content":[{"type":"text","text":"Switch to low? [cg:effort-offer=low]"}]},` +
	`{"role":"user","content":[{"type":"text","text":"yes"}]}]}`

func postEffortOffer(t *testing.T, yaml string) upstreamRound {
	t.Helper()
	var up upstreamCapture
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.record(r)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`))
	}))
	t.Cleanup(upstream.Close)
	h, _ := buildHandler(t, yaml, upstream.URL)
	srv := httptest.NewServer(h.Mux())
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages", strings.NewReader(effortOfferBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Anthropic-Beta", "client-beta-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if up.hits() != 1 {
		t.Fatalf("want 1 upstream request, got %d", up.hits())
	}
	return up.round(1)
}

// An answered offer reaches the upstream as a per-message effort marker, with the API beta added
// to the client's own betas. Off: the body and the header go through untouched.
func TestEffortOfferReachesTheUpstreamOnlyWhenOn(t *testing.T) {
	before := effortoffer.Stats()
	for _, tc := range []struct {
		name string
		yaml string
		on   bool
	}{
		{"setting on", "preset: off\neffort_offer:\n  enabled: true\n", true},
		{"ultrahigh preset", "preset: ultrahigh\n", true},
		{"ultrahigh with the setting off", "preset: ultrahigh\neffort_offer:\n  enabled: false\n", false},
		{"default", "preset: off\n", false},
		{"xhigh", "preset: xhigh\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := postEffortOffer(t, tc.yaml)
			marker := gjson.GetBytes(got.body, "messages.3")
			if !tc.on {
				if marker.Exists() {
					t.Fatalf("a marker went upstream: %s", marker.Raw)
				}
				if h := got.header.Get("Anthropic-Beta"); h != "client-beta-1" {
					t.Fatalf("Anthropic-Beta = %q, want the client's own", h)
				}
				return
			}
			if marker.Raw != `{"role":"system","content":[],"output_config":{"effort":"low"}}` {
				t.Fatalf("messages.3 = %s", marker.Raw)
			}
			if h := got.header.Get("Anthropic-Beta"); h != "client-beta-1,"+effortoffer.Beta {
				t.Fatalf("Anthropic-Beta = %q", h)
			}
		})
	}
	if now := effortoffer.Stats(); now.Fresh-before.Fresh != 2 {
		t.Errorf("fresh markers rose by %d, want 2", now.Fresh-before.Fresh)
	}
}
