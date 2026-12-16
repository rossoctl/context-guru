package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/effortoffer"
)

// effortExpBody is a Claude Code shaped session that ends with an answered effort offer.
func effortExpBody(t *testing.T) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(claudeCodeBody(2, "M a.go"), &doc); err != nil {
		t.Fatal(err)
	}
	doc["model"] = "claude-opus-5-5"
	doc["thinking"] = map[string]any{"type": "adaptive"}
	doc["messages"] = append(doc["messages"].([]any),
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Switch to low? [cg:effort-offer=low]"}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "yes"}}})
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The effort guide block and the effort marker are text Context Guru adds. The accountant must tie the
// client body to the forwarded body (sum check) and book no operation for either. The marker is priced
// off the body without it (Prepare places it last); the guide is in the client body the accountant reads.
func TestEffortExperimentKeepsTheAccountantSumCheck(t *testing.T) {
	for _, tc := range []struct {
		name, doc     string
		guide, marker bool
	}{
		{"experiment on", "preset: ultrahigh\neffort_experiment:\n  enabled: true\n", true, true},
		{"experiment off", "preset: ultrahigh\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fwdBody string
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				fwdBody = string(b)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],`+
					`"stop_reason":"end_turn","usage":{"input_tokens":50,"output_tokens":5,`+
					`"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d}}`, len(b)/8, len(b)/16)
			}))
			defer up.Close()
			h, _, tap := accHandlerYAML(t, up.URL, tc.doc)
			srv := httptest.NewServer(h.Mux())
			defer srv.Close()
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages", strings.NewReader(string(effortExpBody(t))))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("User-Agent", "claude-cli/2.1.0 (external, cli)")
			req.Header.Set("x-context-guru-session", "s-effortexp-"+strings.ReplaceAll(tc.name, " ", "-"))
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if has := strings.Contains(fwdBody, effortoffer.GuideTag); has != tc.guide {
				t.Fatalf("guide forwarded = %v, want %v", has, tc.guide)
			}
			if has := strings.Contains(fwdBody, `"output_config"`); has != tc.marker {
				t.Fatalf("marker forwarded = %v, want %v", has, tc.marker)
			}
			e := tap.waitAll(t, 1)[0]
			r, _ := e.AccountantResult()
			if fb := e.AccountantFallback(); fb != "" {
				t.Errorf("the request fell back: %q, checks %+v", fb, r.Checks)
			}
			if len(r.Checks) != 0 {
				t.Errorf("checks failed: %+v", r.Checks)
			}
			for _, o := range r.Ops {
				if strings.Contains(o.Operator, "effort") {
					t.Errorf("an operation books the guide or the marker: %+v", o)
				}
			}
		})
	}
}
