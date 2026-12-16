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

// A Claude Code style request: tools, a `system` array with the client's own cache mark, an answered offer.
const effortGuideBody = `{"model":"claude-opus-5-5","max_tokens":64,"thinking":{"type":"adaptive"},` +
	`"metadata":{"user_id":"{\"session_id\":\"guide-sess\"}"},` +
	`"tools":[{"name":"Bash","description":"run","input_schema":{"type":"object"}}],` +
	`"system":[{"type":"text","text":"You are Claude Code.","cache_control":{"type":"ephemeral"}}],` +
	`"messages":[{"role":"user","content":"task"},` +
	`{"role":"assistant","content":[{"type":"text","text":"Switch to low? [cg:effort-offer=low]"}]},` +
	`{"role":"user","content":[{"type":"text","text":"yes"}]}]}`

func postEffortGuide(t *testing.T, yaml string, hdr map[string]string) upstreamRound {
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
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages", strings.NewReader(effortGuideBody))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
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

// The effort experiment through the proxy: with the preset and the flag, a main Claude Code request
// gets the guide block and the marker. Without the flag, or on a subagent request, the body goes through as
// the client sent it. The proxy copies no rule: the library's step decides.
func TestEffortExperimentThroughTheProxy(t *testing.T) {
	main := map[string]string{"User-Agent": "claude-cli/2.1.300 (external, cli)"}
	sub := map[string]string{"User-Agent": "claude-cli/2.1.300 (external, cli)", "x-claude-code-agent-id": "sub1"}
	const exp = "preset: ultrahigh\neffort_experiment:\n  enabled: true\n"
	for _, tc := range []struct {
		name   string
		yaml   string
		hdr    map[string]string
		guide  bool
		marker bool
	}{
		{"experiment, main session", exp, main, true, true},
		{"experiment, subagent: marker only", exp, sub, false, true},
		{"experiment, no client signal: marker only", exp, nil, false, true},
		{"flag without ultrahigh", "preset: xhigh\neffort_experiment:\n  enabled: true\n", main, false, false},
		{"ultrahigh without the flag", "preset: ultrahigh\n", main, false, false},
		{"the flag, the offer key false", exp + "effort_offer:\n  enabled: false\n", main, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := postEffortGuide(t, tc.yaml, tc.hdr)
			sys := gjson.GetBytes(got.body, "system").Array()
			hasGuide := len(sys) == 2 && strings.HasPrefix(sys[1].Get("text").String(), effortoffer.GuideTag)
			if hasGuide != tc.guide {
				t.Fatalf("guide in system = %v, want %v: %s", hasGuide, tc.guide, gjson.GetBytes(got.body, "system").Raw)
			}
			if tc.guide && (sys[1].Get("cache_control").Exists() || !sys[0].Get("cache_control").Exists()) {
				t.Fatalf("cache marks moved: %s", gjson.GetBytes(got.body, "system").Raw)
			}
			if !tc.guide && len(sys) != 1 {
				t.Fatalf("system changed: %s", gjson.GetBytes(got.body, "system").Raw)
			}
			marker := gjson.GetBytes(got.body, "messages.3").Exists()
			if marker != tc.marker {
				t.Fatalf("marker = %v, want %v", marker, tc.marker)
			}
			beta := strings.Contains(got.header.Get("Anthropic-Beta"), effortoffer.Beta)
			if beta != tc.marker {
				t.Fatalf("beta header = %v, want %v", beta, tc.marker)
			}
			// The messages are the client's own, whatever happens to `system`.
			if gjson.GetBytes(got.body, "messages.0").Raw != gjson.Get(effortGuideBody, "messages.0").Raw {
				t.Fatal("a client message changed")
			}
		})
	}
}

// The /compact endpoint hands the body back to the caller. The guide block would stay in the caller's
// context, so it gets none, with the experiment on. It gets no marker either.
func TestCompactEndpointGetsNoEffortGuide(t *testing.T) {
	h, _ := buildHandler(t, "preset: ultrahigh\neffort_experiment:\n  enabled: true\n", "http://127.0.0.1:1")
	srv := httptest.NewServer(h.Mux())
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/compact?provider=anthropic", strings.NewReader(effortGuideBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "claude-cli/2.1.300 (external, cli)")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !gjson.ValidBytes(out) {
		t.Fatalf("/compact = %d %s", resp.StatusCode, out)
	}
	if strings.Contains(string(out), effortoffer.GuideTag) || strings.Contains(string(out), `"output_config"`) {
		t.Fatalf("/compact returned a guide or a marker: %s", out)
	}
	if gjson.GetBytes(out, "system.#").Int() != 1 {
		t.Fatalf("system changed: %s", gjson.GetBytes(out, "system").Raw)
	}
}
