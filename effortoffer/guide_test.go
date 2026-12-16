package effortoffer

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/schema"
)

func claudeMain() agent.Client {
	return agent.Identify(http.Header{"User-Agent": {"claude-cli/2.1.300 (external, cli)"}})
}

func claudeSub() agent.Client {
	return agent.Identify(http.Header{"User-Agent": {"claude-cli/2.1.300 (external, cli)"}, "X-Claude-Code-Agent-Id": {"sub1"}})
}

const guideModel = "claude-opus-5-5"

func sysBody(system string) []byte {
	sys := ""
	if system != "" {
		sys = `"system":` + system + `,`
	}
	return []byte(`{"model":"` + guideModel + `","max_tokens":10,"tools":[{"name":"t"}],` + sys + `"messages":[{"role":"user","content":"hi"}]}`)
}

// The guide goes to the end of `system`, as a string suffix or as a last block with no cache mark.
func TestAddGuideShapes(t *testing.T) {
	arr := `[{"type":"text","text":"a"},{"type":"text","text":"b","cache_control":{"type":"ephemeral"}}]`
	out, row := AddGuide(schema.WireAnthropic, claudeMain(), sysBody(arr))
	if !row.Present() || row.Model != guideModel || row.Bytes != len(out)-len(sysBody(arr)) {
		t.Fatalf("row = %+v", row)
	}
	blocks := gjson.GetBytes(out, "system").Array()
	if len(blocks) != 3 || blocks[2].Get("text").String() != Guide || blocks[2].Get("cache_control").Exists() {
		t.Fatalf("system = %s", gjson.GetBytes(out, "system").Raw)
	}
	if blocks[1].Get("cache_control.type").String() != "ephemeral" || blocks[0].Raw != `{"type":"text","text":"a"}` {
		t.Fatalf("the client's blocks changed: %s", gjson.GetBytes(out, "system").Raw)
	}
	if !strings.HasPrefix(blocks[2].Get("text").String(), GuideTag) {
		t.Fatal("the block does not start with the tag")
	}

	out, row = AddGuide(schema.WireAnthropic, claudeMain(), sysBody(`"You are <b>a</b> & co."`))
	if !row.Present() {
		t.Fatal("string system: no block")
	}
	if got, want := gjson.GetBytes(out, "system").String(), "You are <b>a</b> & co.\n\n"+Guide; got != want {
		t.Fatalf("string system = %q", got)
	}
	if !bytes.HasPrefix(out, []byte(`{"model":"`+guideModel+`","max_tokens":10,"tools":[{"name":"t"}],"system":"You are <b>a</b> & co.`)) {
		t.Fatalf("the client's bytes before the guide changed: %s", out[:120])
	}
	// Only `system` differs: the messages and the other fields keep their bytes.
	if gjson.GetBytes(out, "messages").Raw != gjson.GetBytes(sysBody(`"x"`), "messages").Raw {
		t.Fatal("messages changed")
	}

	// An empty array gets the one block.
	out, row = AddGuide(schema.WireAnthropic, claudeMain(), sysBody(`[]`))
	if !row.Present() || len(gjson.GetBytes(out, "system").Array()) != 1 {
		t.Fatalf("empty system array: %s", gjson.GetBytes(out, "system").Raw)
	}
}

// The same input gives the same bytes. Applying twice changes nothing. The tag is detected in both forms.
func TestAddGuideIsDeterministicAndIdempotent(t *testing.T) {
	for _, sys := range []string{`[{"type":"text","text":"a"}]`, `"plain"`} {
		in := sysBody(sys)
		a, _ := AddGuide(schema.WireAnthropic, claudeMain(), in)
		b, _ := AddGuide(schema.WireAnthropic, claudeMain(), in)
		if !bytes.Equal(a, b) {
			t.Fatalf("%s: two runs differ", sys)
		}
		c, row := AddGuide(schema.WireAnthropic, claudeMain(), a)
		if !bytes.Equal(a, c) || row.Present() {
			t.Fatalf("%s: a second pass changed the body or booked bytes (%+v)", sys, row)
		}
		if n := strings.Count(string(c), GuideTag); n != 1 {
			t.Fatalf("%s: the tag appears %d times, want 1", sys, n)
		}
	}
}

// The block is the same on every request of a session: two bodies with the same system and different
// messages give the same block bytes.
func TestAddGuideBlockIsStableAcrossRequests(t *testing.T) {
	a, _ := AddGuide(schema.WireAnthropic, claudeMain(), sysBody(`[{"type":"text","text":"s"}]`))
	longer := bytes.Replace(sysBody(`[{"type":"text","text":"s"}]`), []byte(`"hi"}]`), []byte(`"hi"},{"role":"assistant","content":"x"},{"role":"user","content":"more"}]`), 1)
	b, _ := AddGuide(schema.WireAnthropic, claudeMain(), longer)
	if gjson.GetBytes(a, "system").Raw != gjson.GetBytes(b, "system").Raw {
		t.Fatal("the system field differs between two requests of one session")
	}
}

// Who gets a block: the main session of Claude Code only. Everything else is unchanged, byte for byte.
func TestAddGuideGate(t *testing.T) {
	sys := `[{"type":"text","text":"s"}]`
	in := sysBody(sys)
	noTools := bytes.Replace(in, []byte(`"tools":[{"name":"t"}],`), nil, 1)
	badModel := bytes.Replace(in, []byte(guideModel), []byte("gpt-4o"), 1)
	for _, tc := range []struct {
		name   string
		wire   string
		client agent.Client
		body   []byte
		on     bool
	}{
		{"claude code main", schema.WireAnthropic, claudeMain(), in, true},
		{"claude code subagent", schema.WireAnthropic, claudeSub(), in, false},
		{"no signal: zero client", schema.WireAnthropic, agent.Client{}, in, false},
		{"no headers", schema.WireAnthropic, agent.Identify(nil), in, false},
		{"codex", schema.WireAnthropic, agent.Identify(http.Header{"User-Agent": {"codex_cli_rs/0.1 (Mac OS)"}, "Session-Id": {"s"}}), in, false},
		{"opencode", schema.WireAnthropic, agent.Identify(http.Header{"User-Agent": {"opencode/2.4.1"}}), in, false},
		{"other wire: chat", schema.WireOpenAI, claudeMain(), in, false},
		{"other wire: responses", schema.WireResponses, claudeMain(), in, false},
		{"no tools", schema.WireAnthropic, claudeMain(), noTools, false},
		{"a model with no per-message effort", schema.WireAnthropic, claudeMain(), badModel, false},
		{"no system field", schema.WireAnthropic, claudeMain(), sysBody(""), false},
		{"not json", schema.WireAnthropic, claudeMain(), []byte(`{"model":`), false},
		{"system is a number", schema.WireAnthropic, claudeMain(), sysBody(`7`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, row := AddGuide(tc.wire, tc.client, tc.body)
			if tc.on != row.Present() || tc.on != !bytes.Equal(out, tc.body) {
				t.Fatalf("on=%v, row=%+v, changed=%v", tc.on, row, !bytes.Equal(out, tc.body))
			}
		})
	}
}

// The text is one constant, and it keeps the rules of the house style: statements, a tag first, no
// cache mark, no more than 3 KiB.
func TestGuideText(t *testing.T) {
	if !strings.HasPrefix(Guide, GuideTag+"\n") {
		t.Fatal("the guide does not start with its tag")
	}
	if len(Guide) > 3072 {
		t.Fatalf("the guide is %d bytes", len(Guide))
	}
	// The three marker forms the guide names are valid offers (they parse by the same grammar).
	for _, m := range []string{"[cg:effort-offer=low]", "[cg:effort-offer=low roles=integrator:low,reviewer:high]"} {
		if !strings.Contains(Guide, m) {
			t.Errorf("the guide does not show %s", m)
		}
		if _, ok := parseOffer(gjson.Parse(asstMsg("Reply yes. " + m))); !ok {
			t.Errorf("%s is not a valid marker", m)
		}
	}
	for _, w := range []string{"Agent tool", "xhigh", "cg-config.yaml", "/effort"} {
		if !strings.Contains(Guide, w) {
			t.Errorf("the guide misses %q", w)
		}
	}
	// A guide in the system field never reads as an offer: parseOffer reads assistant messages only.
	if _, ok := parseOffer(gjson.Parse(`{"role":"system","content":"` + "[cg:effort-offer=low]" + `"}`)); ok {
		t.Fatal("a system message read as an offer")
	}
}

// WithGuide is the unconditional edit the accountant's client body uses. It adds once.
func TestWithGuide(t *testing.T) {
	in := sysBody(`[{"type":"text","text":"s"}]`)
	out, ok := WithGuide(in)
	if !ok || bytes.Equal(in, out) {
		t.Fatal("no guide added")
	}
	if again, ok := WithGuide(out); ok || !bytes.Equal(again, out) {
		t.Fatal("added twice")
	}
	if _, ok := WithGuide(sysBody("")); ok {
		t.Fatal("added to a body with no system")
	}
	via, _ := AddGuide(schema.WireAnthropic, claudeMain(), in)
	if !bytes.Equal(via, out) {
		t.Fatal("AddGuide and WithGuide disagree")
	}
}

// The own-tag test is the same for both forms. A string that ends with the guide has it. A string, or an
// array block, that only quotes the tag mid-text does not: it gets the guide.
func TestGuideDetectionIsTheSameForBothForms(t *testing.T) {
	quote := "Docs: the tag " + GuideTag + " marks the guide. End."
	for _, tc := range []struct{ name, sys string }{
		{"string", `"` + quote + `"`},
		{"array block", `[{"type":"text","text":"` + quote + `"}]`},
	} {
		out, ok := WithGuide(sysBody(tc.sys))
		sys := gjson.GetBytes(out, "system")
		has := strings.HasSuffix(sys.String(), "\n\n"+Guide) // string form
		if sys.IsArray() {
			bl := sys.Array()
			has = len(bl) == 2 && bl[1].Get("text").String() == Guide
		}
		if !ok || !has {
			t.Fatalf("%s: a system that quotes the tag mid-text got no guide (ok=%v)", tc.name, ok)
		}
		if again, ok := WithGuide(out); ok || !bytes.Equal(again, out) {
			t.Fatalf("%s: added twice", tc.name)
		}
	}
	// A block that starts with the tag, and a string that ends with the guide, are already done.
	if _, ok := WithGuide(sysBody(`[{"type":"text","text":"` + GuideTag + ` x"}]`)); ok {
		t.Fatal("a block that starts with the tag got a second guide")
	}
}
