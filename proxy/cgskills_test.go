package proxy_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// TestProxyRemovesCGSkillsBelowUltrahigh drives the whole path: a Claude Code request that lists
// Context Guru's own skills goes through the proxy, and the upstream sees them only in ultrahigh (or when
// the config key says so). The other skills in the listing stay in every case.
func TestProxyRemovesCGSkillsBelowUltrahigh(t *testing.T) {
	const listing = `<system-reminder>\nThe following skills are available for use with the Skill tool:\n\n` +
		`- cg-skills:subagent-effort: Decide when to hand work to a subagent.\n` +
		`- dataviz: Use for charts and plots.\n` +
		`- cg-skills:effort-offer: Offer a higher effort level.\n</system-reminder>`
	body := `{"model":"claude-opus-5","messages":[{"role":"user","content":"start"},{"role":"system","content":"` + listing + `"}]}`
	for _, tc := range []struct {
		name, doc string
		kept      bool
	}{
		{"off forwards untouched", "preset: off\n", true},
		{"conservative", "preset: conservative\n", false},
		{"xhigh", "preset: xhigh\n", false},
		{"ultrahigh", "preset: ultrahigh\n", true},
		{"conservative with the key set to keep", "preset: conservative\ncg_skills: keep\n", true},
		{"ultrahigh with the key set to remove", "preset: ultrahigh\ncg_skills: remove\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var up upstreamCapture
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				up.record(r)
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"type":"message","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":1}}`))
			}))
			defer upstream.Close()
			h, _ := buildHandler(t, tc.doc, upstream.URL)
			srv := httptest.NewServer(h.Mux())
			defer srv.Close()
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("User-Agent", "claude-cli/2.1.0 (external, cli)")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			got := string(up.last().body)
			if got == "" {
				t.Fatal("upstream received nothing")
			}
			for _, name := range []string{"cg-skills:subagent-effort", "cg-skills:effort-offer"} {
				if has := strings.Contains(got, name); has != tc.kept {
					t.Errorf("%s in the forwarded body = %v, want %v", name, has, tc.kept)
				}
			}
			if !strings.Contains(got, "- dataviz: Use for charts and plots.") {
				t.Errorf("a skill that is not a cg-skill was removed: %s", gjson.Get(got, "messages.1.content").String())
			}
		})
	}
}
