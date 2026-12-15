package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// withCGSkillsListing puts a skills listing with two cg-skills lines and one other line after the first message.
func withCGSkillsListing(t *testing.T, body []byte) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	listing := "<system-reminder>\nThe following skills are available for use with the Skill tool:\n\n" +
		"- cg-skills:subagent-effort: Decide when to hand work to a subagent.\n" +
		"- dataviz: Use for charts and plots.\n" +
		"- cg-skills:effort-offer: Offer a higher effort level.\n</system-reminder>"
	msgs := doc["messages"].([]any)
	doc["messages"] = append([]any{msgs[0], map[string]any{"role": "system", "content": listing}}, msgs[1:]...)
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The removal of the cg-skills lines (below ultrahigh) is no saving, and the accountant must still tie the
// client body to the forwarded body. Before the fix the sum check failed on every such request (#1696) and
// the request booked nothing. Ultrahigh keeps the lines and `off` edits nothing: both tie as before.
func TestCGSkillsRemovalKeepsTheAccountantSumCheck(t *testing.T) {
	for _, preset := range []string{"conservative", "medium", "high", "xhigh", "ultrahigh", "off"} {
		t.Run(preset, func(t *testing.T) {
			runCGSkillsAcc(t, "preset: "+preset+"\n", preset, preset == "ultrahigh" || preset == "off", false)
		})
	}
}

// A user's own `remove` list runs beside the automatic removal. A removed skill line is the toolfilter's own
// operation (#1732), so every combination ties and books the user's saving.
func TestCGSkillsRemovalWithAUserRemoveList(t *testing.T) {
	const other = "components:\n  toolfilter:\n    remove: [skill__dataviz]\n"
	runCGSkillsAcc(t, "preset: medium\n"+other, "user-other", false, false)
	runCGSkillsAcc(t, "preset: medium\ncg_skills: keep\n"+other, "user-other-uh", true, false)
	runCGSkillsAcc(t, "preset: medium\ncomponents:\n  toolfilter:\n    remove: [\"skill__cg-skills:effort-offer\"]\n", "user-cg", false, false)
	runCGSkillsAcc(t, "preset: medium\ncomponents:\n  toolfilter:\n    remove: [\"skill__cg-skills:effort-offer\", \"skill__cg-skills:subagent-effort\", skill__dataviz]\n", "user-all", false, false)
}

// A `skill__<name>` entry alone removes that skill's line from the listing. The accountant must hear of it as
// the toolfilter's operation: the sum check ties and the request books the saving (#1732).
func TestSkillRemovalIsReportedToTheAccountant(t *testing.T) {
	const doc = "preset: medium\ncg_skills: keep\ncomponents:\n  toolfilter:\n    remove: [skill__dataviz]\n"
	runCGSkillsAcc(t, doc, "user-skill-alone", true, false)
	found := false
	for _, op := range lastCGSkillsOps {
		found = found || op == "context-guru.toolfilter"
	}
	if !found {
		t.Errorf("no toolfilter operation booked; operators: %v", lastCGSkillsOps)
	}
}

// lastCGSkillsOps are the operators the accountant booked for the last runCGSkillsAcc request.
var lastCGSkillsOps []string

// runCGSkillsAcc sends one request and checks the accountant. With expectGap it does not fail on a sum check,
// and returns the gap in bytes (bodies minus ops).
func runCGSkillsAcc(t *testing.T, doc, session string, wantKept, expectGap bool) (gap int) {
	t.Helper()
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
	h, _, tap := accHandlerYAML(t, up.URL, doc)
	srv := httptest.NewServer(h.Mux())
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages",
		strings.NewReader(string(withCGSkillsListing(t, claudeCodeBody(2, "M a.go")))))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "claude-cli/2.1.0 (external, cli)")
	req.Header.Set("x-context-guru-session", "s-cg-"+session)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if has := strings.Contains(fwdBody, "cg-skills:subagent-effort"); has != wantKept {
		t.Fatalf("cg-skills line forwarded = %v, want %v", has, wantKept)
	}
	e := tap.waitAll(t, 1)[0]
	r, _ := e.AccountantResult()
	lastCGSkillsOps = nil
	for _, o := range r.Ops {
		lastCGSkillsOps = append(lastCGSkillsOps, o.Operator)
	}
	if expectGap {
		if len(r.Checks) == 1 {
			var ops, bodies int
			if _, err := fmt.Sscanf(r.Checks[0].Detail, "section=messages ops=%d bodies=%d", &ops, &bodies); err == nil {
				gap = bodies - ops
			}
		}
		return gap
	}
	if fb := e.AccountantFallback(); fb != "" {
		t.Errorf("the request fell back: %q, checks %+v", fb, r.Checks)
	}
	if len(r.Checks) != 0 {
		t.Errorf("checks failed: %+v", r.Checks)
	}
	for _, c := range r.Ops {
		if strings.Contains(c.Operator, "cgskills") || strings.Contains(c.Operator, "cg-skills") {
			t.Errorf("an operation books the removal: %+v", c)
		}
	}
	if !strings.Contains(session, "user") && (e.FilteredDeclBytes != 0 || e.FilteredDeclTokens != 0) {
		t.Errorf("the cg-skills removal was counted as a saving: %d bytes, %d tokens", e.FilteredDeclBytes, e.FilteredDeclTokens)
	}
	return 0
}
