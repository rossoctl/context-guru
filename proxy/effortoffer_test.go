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
		{"ultrahigh with the experiment", "preset: ultrahigh\neffort_experiment:\n  enabled: true\n", true},
		{"ultrahigh alone", "preset: ultrahigh\n", false},
		{"xhigh with the experiment", "preset: xhigh\neffort_experiment:\n  enabled: true\n", false},
		{"ultrahigh with the experiment and the setting off", "preset: ultrahigh\neffort_experiment:\n  enabled: true\neffort_offer:\n  enabled: false\n", false},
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

// The upstream refuses the marker (a gateway that does not know the beta): the client never sees the
// 400. The proxy sends the request again without the marker and without the beta, and stops
// inserting markers on that thread.
func TestEffortMarkerRefusedByTheUpstreamFailsOpen(t *testing.T) {
	var up upstreamCapture
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.record(r)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.Header.Get("Anthropic-Beta"), effortoffer.Beta) {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"messages.3.role: Input should be 'user' or 'assistant'"}}`))
			return
		}
		w.Write([]byte(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`))
	}))
	t.Cleanup(upstream.Close)
	h, _ := buildHandler(t, "preset: off\neffort_offer:\n  enabled: true\n", upstream.URL)
	srv := httptest.NewServer(h.Mux())
	t.Cleanup(srv.Close)
	sess := "effort-refused-" + strings.ReplaceAll(t.Name(), "/", "-")
	post := func(body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-context-guru-session", sess)
		req.Header.Set("Anthropic-Beta", "client-beta-1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	before := effortoffer.Stats()
	refusedBefore := effortoffer.Refusals()

	if code, body := post(effortOfferBody); code != http.StatusOK || !strings.Contains(body, `"ok"`) {
		t.Fatalf("the client saw %d %s, want the retry's 200", code, body)
	}
	if up.hits() != 2 {
		t.Fatalf("upstream saw %d requests, want 2 (the refused one and the retry)", up.hits())
	}
	if !gjson.GetBytes(up.body(1), "messages.3").Exists() {
		t.Fatal("the first request carried no marker, so nothing was refused")
	}
	retry := up.round(2)
	if gjson.GetBytes(retry.body, "messages.3").Exists() || string(retry.body) != effortOfferBody {
		t.Errorf("the retry is not the client's own body: %s", retry.body)
	}
	if got := retry.header.Get("Anthropic-Beta"); got != "client-beta-1" {
		t.Errorf("the retry's Anthropic-Beta = %q, want only the client's own", got)
	}
	if now := effortoffer.Stats(); now != before {
		t.Errorf("totals %+v, want %+v: a retracted marker is not counted", now, before)
	}
	if effortoffer.Refusals() != refusedBefore+1 {
		t.Error("the refusal was not counted")
	}

	// A later turn of the same thread: no marker, no refusal, one upstream request.
	later := strings.TrimSuffix(effortOfferBody, `]}`) + `,{"role":"assistant","content":"ok"},{"role":"user","content":"next"}]}`
	if code, _ := post(later); code != http.StatusOK {
		t.Fatalf("later turn = %d", code)
	}
	if up.hits() != 3 {
		t.Fatalf("upstream saw %d requests after the later turn, want 3", up.hits())
	}
	last := up.round(3)
	if gjson.GetBytes(last.body, "messages.3").Raw == `{"role":"system","content":[],"output_config":{"effort":"low"}}` ||
		strings.Contains(last.header.Get("Anthropic-Beta"), effortoffer.Beta) {
		t.Errorf("a marker or its beta went upstream after a refusal: %s", last.body)
	}
}

// A 400 that the marker did not cause is not blamed on it: the retry fails too, the client gets
// that answer, and the thread keeps its markers.
func TestEffortMarkerRetryThatFailsToo(t *testing.T) {
	var up upstreamCapture
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.record(r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`))
	}))
	t.Cleanup(upstream.Close)
	h, _ := buildHandler(t, "preset: off\neffort_offer:\n  enabled: true\n", upstream.URL)
	srv := httptest.NewServer(h.Mux())
	t.Cleanup(srv.Close)
	refusedBefore := effortoffer.Refusals()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages", strings.NewReader(effortOfferBody))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), "prompt is too long") {
		t.Fatalf("the client saw %d %s", resp.StatusCode, b)
	}
	if effortoffer.Refusals() != refusedBefore {
		t.Error("a 400 that the retry shares was counted as a marker refusal")
	}
}
