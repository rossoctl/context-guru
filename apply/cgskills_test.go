package apply_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cgskills"
	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/store"
	"github.com/tidwall/gjson"
)

// The listing lines of Context Guru's own skills (package cgskills) and of skills that are not. The
// text is JSON-escaped, as it sits inside a message string: `\n` is a newline.
const (
	cgLineA   = `- cg-skills:subagent-effort: Decide when to hand work to a subagent.`
	cgLineB   = `- cg-skills:effort-offer: Offer a higher effort level.\n  A second line of its own.`
	otherLine = `- dataviz: Use for charts and plots.`
	// A prefix is the plugin name and a colon: a skill that only starts with the same letters is not a cg-skill.
	lookalikeA = `- cg-skillsX:thing: Looks like one, is not.`
	lookalikeB = `- context-guru:insights: Savings in one place.`
)

// cgBody is a chat request whose message 1 is the skills listing, as Claude Code sends it, followed by
// extra messages (JSON, each with a leading comma).
func cgBody(system, extra string, lines ...string) []byte {
	listing := `<system-reminder>\nThe following skills are available for use with the Skill tool:\n\n` +
		strings.Join(lines, `\n`) + `\n</system-reminder>`
	return []byte(`{"model":"claude-opus-5","tools":[` +
		`{"name":"Skill","description":"Invoke a skill.","input_schema":{"type":"object"}},` +
		`{"name":"Bash","description":"run a command","input_schema":{"type":"object"}}],` +
		`"system":[{"type":"text","text":"` + system + `"}],` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"start"}]},` +
		`{"role":"system","content":"` + listing + `"}` + extra + `]}`)
}

func runCG(t *testing.T, doc string, body []byte, bypass bool) apply.Result {
	t.Helper()
	cfg, err := config.LoadBytes([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	p, err := cfg.Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	return apply.BodyOpts(context.Background(), p, store.NewMemory(store.Options{}), apply.Opts{
		Provider: bschemas.Anthropic, Body: body, Session: "s1", Bypass: bypass, Client: agent.Client{},
	})
}

func cgListed(t *testing.T, body []byte) string {
	t.Helper()
	return strings.Join(listedSkills(t, body), ",")
}

const sysPlain = `You are an agent. Prefer Bash for shell work.`

// TestCGSkillsByPreset is the whole rule of the feature: the cg-skills are in the listing only in the
// ultrahigh preset, and the config key overrides it either way.
func TestCGSkillsByPreset(t *testing.T) {
	const withOthers = "dataviz,cg-skillsX:thing,context-guru:insights"
	const all = "cg-skills:subagent-effort,cg-skills:effort-offer," + withOthers
	lines := []string{cgLineA, cgLineB, otherLine, lookalikeA, lookalikeB}
	for _, tc := range []struct {
		name, doc, want string
		changed         bool
	}{
		{"off is a pure passthrough", "preset: off\n", all, false},
		{"conservative", "preset: conservative\n", withOthers, true},
		{"medium", "preset: medium\n", withOthers, true},
		{"high", "preset: high\n", withOthers, true},
		{"xhigh", "preset: xhigh\n", withOthers, true},
		{"ultrahigh keeps them", "preset: ultrahigh\n", all, false},
		{"keep in a lower preset", "preset: conservative\ncg_skills: keep\n", all, false},
		{"keep in off", "preset: off\ncg_skills: keep\n", all, false},
		{"remove in off: still no edit", "preset: off\ncg_skills: remove\n", all, false},
		{"remove in ultrahigh", "preset: ultrahigh\ncg_skills: remove\n", withOthers, true},
		{"auto is the default", "preset: xhigh\ncg_skills: auto\n", withOthers, true},
		{"a pipeline with no toolfilter", "pipeline: [format]\n", withOthers, true},
		{"a pipeline with a toolfilter that does not defer", "pipeline: [format, toolfilter]\n", withOthers, true},
		{"a pipeline with the deferral on", "pipeline: [format, toolfilter]\ncomponents:\n  toolfilter:\n    defer: auto\n", all, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := cgBody(sysPlain, "", lines...)
			res := runCG(t, tc.doc, body, false)
			if got := cgListed(t, res.Body); got != tc.want {
				t.Errorf("listing = [%s], want [%s]", got, tc.want)
			}
			// The edit is invisible to the pipeline's own change test, so the body must be forwarded.
			if res.Changed != tc.changed {
				t.Errorf("Changed = %v, want %v", res.Changed, tc.changed)
			}
			if !tc.changed && !bytes.Equal(res.Body, body) {
				t.Error("nothing was removed, but the body is not byte-identical")
			}
			// It is no saving: no host may read the removal as a filtered declaration.
			if res.FilteredDecls != 0 || res.FilteredDeclTokens != 0 || res.FilteredDeclBytes != 0 {
				t.Errorf("the removal reached the saving counters: %d decls, %d tokens, %d bytes",
					res.FilteredDecls, res.FilteredDeclTokens, res.FilteredDeclBytes)
			}
			if tc.changed && res.CGSkills.Removed != 2 {
				t.Errorf("Removed = %d, want 2", res.CGSkills.Removed)
			}
			if !tc.changed && res.CGSkills.Removed != 0 {
				t.Errorf("Removed = %d, want 0", res.CGSkills.Removed)
			}
			// What else is in the request does not move.
			if a, b := gjson.GetBytes(body, "tools").Raw, gjson.GetBytes(res.Body, "tools").Raw; a != b {
				t.Errorf("tools changed:\n%s\n%s", a, b)
			}
			if a, b := gjson.GetBytes(body, "system").Raw, gjson.GetBytes(res.Body, "system").Raw; a != b {
				t.Errorf("system changed:\n%s\n%s", a, b)
			}
		})
	}
}

// TestCGSkillsRemovalKeepsTheUsersOwnList: the user's `skill__` entries and the cg removal act together,
// and only the user's entry reaches the saving counters.
func TestCGSkillsRemovalKeepsTheUsersOwnList(t *testing.T) {
	body := cgBody(sysPlain, "", cgLineA, otherLine, lookalikeB)
	res := runCG(t, "preset: conservative\ncomponents:\n  toolfilter:\n    remove: [skill__dataviz]\n", body, false)
	if got := cgListed(t, res.Body); got != "context-guru:insights" {
		t.Errorf("listing = [%s]", got)
	}
	if res.FilteredDecls != 1 {
		t.Errorf("FilteredDecls = %d, want 1 (the user's skill only)", res.FilteredDecls)
	}
	if res.CGSkills.Removed != 1 {
		t.Errorf("Removed = %d, want 1", res.CGSkills.Removed)
	}
}

// TestCGSkillsRemovalFailsOpen: every shape that is not a clean listing leaves the body as it came.
func TestCGSkillsRemovalFailsOpen(t *testing.T) {
	prose := `You are an agent. Use cg-skills:subagent-effort when you pick an effort.`
	for _, tc := range []struct {
		name   string
		body   []byte
		bypass bool
	}{
		{"no listing", []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"cg-skills:x"}]}`), false},
		{"bypass", cgBody(sysPlain, "", cgLineA), true},
		{"the name is in the system prompt's prose", cgBody(prose, "", cgLineA), false},
		{"the listing holds none", cgBody(sysPlain, "", otherLine), false},
		{"the only entry is a lookalike", cgBody(sysPlain, "", lookalikeA), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runCG(t, "preset: conservative\n", tc.body, tc.bypass)
			if !bytes.Equal(res.Body, tc.body) {
				t.Errorf("the body changed:\n%s", res.Body)
			}
			if res.CGSkills.Removed != 0 {
				t.Errorf("Removed = %d, want 0", res.CGSkills.Removed)
			}
		})
	}
}

// TestCGSkillsSameListingEveryTurn: the listing is in the cached prefix, so the answer must not change
// from turn to turn of one session. Only the configuration decides.
func TestCGSkillsSameListingEveryTurn(t *testing.T) {
	var want string
	for n := 0; n < 6; n++ {
		extra := ""
		for i := 0; i < n; i++ {
			extra += `,{"role":"assistant","content":[{"type":"tool_use","id":"t` + string(rune('0'+i)) + `","name":"Bash","input":{"command":"ls"}}]}` +
				`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"t` + string(rune('0'+i)) + `","content":"a b c"}]}`
		}
		res := runCG(t, "preset: high\n", cgBody(sysPlain, extra, cgLineA, otherLine, cgLineB), false)
		got := gjson.GetBytes(res.Body, "messages.1.content").Raw
		if n == 0 {
			want = got
			if cgListed(t, res.Body) != "dataviz" {
				t.Fatalf("turn 0 did not remove: %s", got)
			}
			continue
		}
		if got != want {
			t.Fatalf("turn %d sent another listing:\n got %s\nwant %s", n, got, want)
		}
	}
}

// TestCGSkillsResponsesWireUntouched: the Responses wire is the fallback. Its listing sits in
// `instructions`, where the accountant would book an edit as a saving, so nothing is removed or sized.
func TestCGSkillsResponsesWireUntouched(t *testing.T) {
	body := []byte(`{"model":"gpt-5","instructions":"Be brief.\n<system-reminder>\nThe following skills are available for use with the Skill tool:\n\n` +
		cgLineA + `\n</system-reminder>","input":[{"role":"user","content":"hi"}]}`)
	cfg, err := config.LoadBytes([]byte("preset: conservative\n"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := cfg.Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	res := apply.BodyOpts(context.Background(), p, store.NewMemory(store.Options{}), apply.Opts{
		Provider: bschemas.OpenAI, API: "responses", Body: body, Session: "s1",
	})
	if !bytes.Contains(res.Body, []byte("cg-skills:subagent-effort")) {
		t.Error("the Responses wire lost a cg-skill line")
	}
	if res.CGSkills != (cgskills.Row{}) {
		t.Errorf("the Responses wire reported a row: %+v", res.CGSkills)
	}
}

// loadedPair is an assistant turn that loads one skill, and the user turn that answers it with the body.
func loadedPair(id, skill, bodyText string) string {
	return `,{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"Skill","input":{"skill":"` + skill + `"}}]}` +
		`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"Launching skill: ` + skill + `"},` +
		`{"type":"text","text":"` + bodyText + `"}]}`
}

// TestCGSkillsRowSizes: the row that the accountant's host reads. Bytes are as the body writes them, so
// an escape counts as its two bytes; the model id rides on it; names and text never do.
func TestCGSkillsRowSizes(t *testing.T) {
	const bodyA = `Base directory for this skill: /x/cg-skills/subagent-effort\n\nUse a small effort for a small task.`
	const bodyB = `Base directory for this skill: /x/cg-skills/effort-offer\n\nOffer more effort.`
	const bodyOther = `Base directory for this skill: /x/dataviz\n\nMake a chart.`
	lenA, lenB := len(cgLineA), len(`- cg-skills:effort-offer: Offer a higher effort level.\n  A second line of its own.`)
	for _, tc := range []struct {
		name  string
		extra string
		lines []string
		want  struct{ entries, listing, loaded, loadedBytes int }
	}{
		{name: "no cg-skill at all", lines: []string{otherLine}},
		{name: "one line", lines: []string{cgLineA, otherLine},
			want: struct{ entries, listing, loaded, loadedBytes int }{1, lenA, 0, 0}},
		{name: "two lines; the second has a continuation, its newline counts as 2 bytes", lines: []string{cgLineA, cgLineB},
			want: struct{ entries, listing, loaded, loadedBytes int }{2, lenA + lenB, 0, 0}},
		{name: "a loaded body", extra: loadedPair("t1", "cg-skills:subagent-effort", bodyA), lines: []string{cgLineA},
			want: struct{ entries, listing, loaded, loadedBytes int }{1, lenA, 1, len(bodyA)}},
		{name: "a loaded body with no listing line left", extra: loadedPair("t1", "cg-skills:subagent-effort", bodyA), lines: []string{otherLine},
			want: struct{ entries, listing, loaded, loadedBytes int }{0, 0, 1, len(bodyA)}},
		{name: "a skill that is not a cg-skill is not sized", extra: loadedPair("t1", "dataviz", bodyOther), lines: []string{otherLine}},
		{name: "two loads, both counted",
			extra: loadedPair("t1", "cg-skills:subagent-effort", bodyA) + loadedPair("t2", "cg-skills:effort-offer", bodyB), lines: []string{cgLineA},
			want: struct{ entries, listing, loaded, loadedBytes int }{1, lenA, 2, len(bodyA) + len(bodyB)}},
		{name: "a cg load and an other load: only the cg body counts",
			extra: loadedPair("t1", "dataviz", bodyOther) + loadedPair("t2", "cg-skills:effort-offer", bodyB), lines: []string{otherLine},
			want: struct{ entries, listing, loaded, loadedBytes int }{0, 0, 1, len(bodyB)}},
		{name: "a reload notice is no body: the call is skipped, nothing is sized",
			extra: loadedPair("t1", "cg-skills:subagent-effort", `Skill /cg-skills:subagent-effort is already loaded above; instructions unchanged.`), lines: []string{otherLine}},
		{name: "one cg call and two body parts: which part is whose is unknown, so nothing is sized",
			extra: loadedPair("t1", "cg-skills:subagent-effort", bodyA)[:len(loadedPair("t1", "cg-skills:subagent-effort", bodyA))-2] +
				`,{"type":"text","text":"` + bodyOther + `"}]}`, lines: []string{otherLine}},
		{name: "a cg call and an other call, one body: unpaired, nothing is sized",
			extra: `,{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"Skill","input":{"skill":"dataviz"}},` +
				`{"type":"tool_use","id":"b","name":"Skill","input":{"skill":"cg-skills:effort-offer"}}]}` +
				`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"ok"},{"type":"tool_result","tool_use_id":"b","content":"ok"},` +
				`{"type":"text","text":"` + bodyB + `"}]}`, lines: []string{otherLine}},
		{name: "a name that only looks like ours",
			extra: loadedPair("t1", "cg-skillsX:thing", bodyOther), lines: []string{otherLine}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// ultrahigh keeps the lines, so the row sizes them.
			res := runCG(t, "preset: ultrahigh\n", cgBody(sysPlain, tc.extra, tc.lines...), false)
			r := res.CGSkills
			if r.ListingEntries != tc.want.entries || r.ListingBytes != tc.want.listing ||
				r.LoadedSkills != tc.want.loaded || r.LoadedBytes != tc.want.loadedBytes {
				t.Errorf("row = %+v, want %+v", r, tc.want)
			}
			if r.ListingEntries > 0 && r.ListingTokens == 0 || r.LoadedSkills > 0 && r.LoadedTokens == 0 {
				t.Errorf("sizes in bytes but no tokens: %+v", r)
			}
			if r.Present() != (tc.want.entries+tc.want.loaded > 0) {
				t.Errorf("Present() = %v for %+v", r.Present(), r)
			}
			switch {
			case r.Present() && r.Model != "claude-opus-5":
				t.Errorf("Model = %q", r.Model)
			case !r.Present() && r.Model != "":
				t.Errorf("Model = %q on a row that holds nothing", r.Model)
			}
		})
	}
}

// TestCGSkillsLoadedBodyShapes: the body may be a string turn, a separate user turn, or in a block
// after the tool result. All are sized; a body of another skill never is.
func TestCGSkillsLoadedBodyShapes(t *testing.T) {
	const body = `Base directory for this skill: /x\n\nText.`
	call := `,{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Skill","input":{"skill":"cg-skills:effort-offer"}}]}`
	for name, extra := range map[string]string{
		"a separate user turn": call + `,{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}` +
			`,{"role":"user","content":[{"type":"text","text":"` + body + `"}]}`,
		"a string turn": call + `,{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}` +
			`,{"role":"user","content":"` + body + `"}`,
		"white space before the marker": call + `,{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},` +
			`{"type":"text","text":"\n  ` + body + `"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			res := runCG(t, "preset: ultrahigh\n", cgBody(sysPlain, extra, otherLine), false)
			if res.CGSkills.LoadedSkills != 1 || res.CGSkills.LoadedBytes < len(body) {
				t.Errorf("row = %+v", res.CGSkills)
			}
		})
	}
	t.Run("the client's own turn text is not a body", func(t *testing.T) {
		extra := call + `,{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"text","text":"thanks, now run the tests"}]}`
		if res := runCG(t, "preset: ultrahigh\n", cgBody(sysPlain, extra, otherLine), false); res.CGSkills.LoadedSkills != 0 {
			t.Errorf("row = %+v", res.CGSkills)
		}
	})
}

// TestCGSkillsLoadedBodyStaysInALowerPreset: the history is the client's and is never edited, so a body
// that is already in it stays and is still sized. The listing lines are gone.
func TestCGSkillsLoadedBodyStaysInALowerPreset(t *testing.T) {
	extra := loadedPair("t1", "cg-skills:subagent-effort", `Base directory for this skill: /x\n\nText.`)
	res := runCG(t, "preset: high\n", cgBody(sysPlain, extra, cgLineA, otherLine), false)
	r := res.CGSkills
	if r.ListingEntries != 0 || r.ListingBytes != 0 || r.Removed != 1 || r.LoadedSkills != 1 {
		t.Errorf("row = %+v", r)
	}
	if !strings.Contains(string(res.Body), "Base directory for this skill") {
		t.Error("the loaded body was edited out of the history")
	}
}

// TestCGSkillsUsersOwnEntryBooksASaving: a user's own `skill__cg-skills:<name>` is a saving (the user chose to
// remove a skill that was in their context). The automatic removal of the other cg line books none.
func TestCGSkillsUsersOwnEntryBooksASaving(t *testing.T) {
	body := cgBody(sysPlain, "", cgLineA, otherLine, cgLineB)
	res := runCG(t, "preset: conservative\ncomponents:\n  toolfilter:\n    remove: [skill__cg-skills:subagent-effort]\n", body, false)
	if got := cgListed(t, res.Body); got != "dataviz" {
		t.Errorf("listing = [%s]", got)
	}
	if res.FilteredDecls != 1 || res.FilteredDeclBytes == 0 {
		t.Errorf("the user's own entry did not book: %d decls, %d bytes", res.FilteredDecls, res.FilteredDeclBytes)
	}
	if res.CGSkills.Removed != 1 {
		t.Errorf("Removed = %d, want 1 (the other cg line only)", res.CGSkills.Removed)
	}
}

// TestCGSkillsOffMakesNoEdit: `off` forwards the request untouched. With a cg-skills listing and a loaded
// cg-skill body present, the body is byte-identical, nothing is removed and no row is made.
func TestCGSkillsOffMakesNoEdit(t *testing.T) {
	extra := loadedPair("t1", "cg-skills:subagent-effort", `Base directory for this skill: /x\n\nText.`)
	for _, doc := range []string{"preset: off\n", "preset: off\ncg_skills: remove\n", "pipeline: []\n"} {
		body := cgBody(sysPlain, extra, cgLineA, otherLine, cgLineB)
		res := runCG(t, doc, body, false)
		if !bytes.Equal(res.Body, body) {
			t.Errorf("%q: the body changed:\n%s", doc, res.Body)
		}
		if res.Changed {
			t.Errorf("%q: Changed = true", doc)
		}
		if res.CGSkills != (cgskills.Row{}) {
			t.Errorf("%q: row = %+v, want none", doc, res.CGSkills)
		}
	}
}

// ClientForAccountant takes the removed lines out of the client body and nothing else, and returns the
// body itself when the request removed none or the count differs.
func TestClientForAccountant(t *testing.T) {
	body := cgBody(sysPlain, "", cgLineA, otherLine, cgLineB)
	res := runCG(t, "preset: medium\n", body, false)
	if res.Trace.CGSkills.Removed != 2 {
		t.Fatalf("removed = %d, want 2", res.Trace.CGSkills.Removed)
	}
	got := apply.ClientForAccountant(body, res.Trace)
	if cgListed(t, got) != "dataviz" {
		t.Errorf("client listing = %q, want dataviz", cgListed(t, got))
	}
	if !bytes.Equal(got, res.Body) {
		t.Errorf("client body without the lines differs from the forwarded body of a request with no other edit")
	}
	if out := apply.ClientForAccountant(body, apply.Trace{}); !bytes.Equal(out, body) {
		t.Error("a request that removed none must return the body untouched")
	}
	tr := res.Trace
	tr.CGSkills.Removed = 5
	if out := apply.ClientForAccountant(body, tr); !bytes.Equal(out, body) {
		t.Error("a count that differs must return the body untouched")
	}
}
