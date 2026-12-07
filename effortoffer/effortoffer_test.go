package effortoffer

import (
	"bytes"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/schema"
)

const (
	offerLow  = `Switch this session to low effort? Reply yes or no. [cg:effort-offer=low]`
	offerHigh = `Plan next. Use high effort? [cg:effort-offer=high]`
)

func userMsg(text string) string {
	return `{"role":"user","content":[{"type":"text","text":` + quote(text) + `}]}`
}

func asstMsg(text string) string {
	return `{"role":"assistant","content":[{"type":"text","text":` + quote(text) + `}]}`
}

func quote(s string) string {
	return string(gjson.AppendJSONString(nil, s))
}

func marker(level string) string {
	return `{"role":"system","content":[],"output_config":{"effort":"` + level + `"}}`
}

func req(model, thinking string, msgs ...string) string {
	th := ""
	if thinking != "" {
		th = `,"thinking":{"type":"` + thinking + `"}`
	}
	return `{"model":"` + model + `","max_tokens":1000` + th + `,"tools":[{"name":"t"}],"system":[{"type":"text","text":"s"}],"messages":[` +
		strings.Join(msgs, ",") + `]}`
}

func TestApply(t *testing.T) {
	const opus = "claude-opus-5-5"
	first := userMsg("do the task")
	tests := []struct {
		name   string
		wire   string
		body   string
		want   string // "" means unchanged
		fresh  bool
		nApply int
	}{
		{"offer and yes", schema.WireAnthropic,
			req(opus, "adaptive", first, asstMsg(offerLow), userMsg("yes")),
			req(opus, "adaptive", first, asstMsg(offerLow), userMsg("yes"), marker("low")), true, 1},
		{"yes after later turns keeps the marker in place", schema.WireAnthropic,
			req(opus, "adaptive", first, asstMsg(offerHigh), userMsg("Yes."), asstMsg("ok"), userMsg("next")),
			req(opus, "adaptive", first, asstMsg(offerHigh), userMsg("Yes."), marker("high"), asstMsg("ok"), userMsg("next")), false, 1},
		{"string content", schema.WireAnthropic,
			req(opus, "adaptive", `{"role":"user","content":"hi"}`, `{"role":"assistant","content":`+quote(offerLow)+`}`, `{"role":"user","content":"  OK!  "}`),
			req(opus, "adaptive", `{"role":"user","content":"hi"}`, `{"role":"assistant","content":`+quote(offerLow)+`}`, `{"role":"user","content":"  OK!  "}`, marker("low")), true, 1},
		{"every listed affirmative", schema.WireAnthropic, "", "", false, 0}, // filled in by the loop below
		{"no", schema.WireAnthropic, req(opus, "adaptive", first, asstMsg(offerLow), userMsg("no")), "", false, 0},
		{"longer reply", schema.WireAnthropic, req(opus, "adaptive", first, asstMsg(offerLow), userMsg("yes, and also fix the bug")), "", false, 0},
		{"yes with an image", schema.WireAnthropic,
			req(opus, "adaptive", first, asstMsg(offerLow), `{"role":"user","content":[{"type":"text","text":"yes"},{"type":"image","source":{}}]}`), "", false, 0},
		{"tool result is not an answer", schema.WireAnthropic,
			req(opus, "adaptive", first, asstMsg(offerLow), `{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":"yes"}]}`), "", false, 0},
		{"offer without an answer", schema.WireAnthropic, req(opus, "adaptive", first, asstMsg(offerLow)), "", false, 0},
		{"marker not at the end", schema.WireAnthropic,
			req(opus, "adaptive", first, asstMsg("[cg:effort-offer=low] then more text"), userMsg("yes")), "", false, 0},
		{"marker in a user message", schema.WireAnthropic,
			req(opus, "adaptive", userMsg("x [cg:effort-offer=low]"), userMsg("yes")), "", false, 0},
		{"two offers", schema.WireAnthropic,
			req(opus, "adaptive", first, asstMsg(offerLow), userMsg("yes"), asstMsg("work"), userMsg("more"), asstMsg(offerHigh), userMsg("y")),
			req(opus, "adaptive", first, asstMsg(offerLow), userMsg("yes"), marker("low"), asstMsg("work"), userMsg("more"), asstMsg(offerHigh), userMsg("y"), marker("high")), true, 2},
		{"client already sent one there", schema.WireAnthropic,
			req(opus, "adaptive", first, asstMsg(offerLow), userMsg("yes"), marker("max")), "", false, 0},
		{"unsupported model", schema.WireAnthropic, req("claude-opus-4-8", "adaptive", first, asstMsg(offerLow), userMsg("yes")), "", false, 0},
		{"unsupported model that starts like a supported one", schema.WireAnthropic,
			req("claude-opus-5-1", "adaptive", first, asstMsg(offerLow), userMsg("yes")), "", false, 0},
		{"supported model with a gateway prefix and a date", schema.WireAnthropic,
			req("aws/claude-haiku-5-5-20261201", "enabled", first, asstMsg(offerLow), userMsg("yes")),
			req("aws/claude-haiku-5-5-20261201", "enabled", first, asstMsg(offerLow), userMsg("yes"), marker("low")), true, 1},
		{"between_tools on sonnet 5.5", schema.WireAnthropic, req("claude-sonnet-5-5", "between_tools", first, asstMsg(offerLow), userMsg("yes")), "", false, 0},
		{"between_tools on another model", schema.WireAnthropic,
			req(opus, "between_tools", first, asstMsg(offerLow), userMsg("yes")),
			req(opus, "between_tools", first, asstMsg(offerLow), userMsg("yes"), marker("low")), true, 1},
		{"thinking off", schema.WireAnthropic, req(opus, "disabled", first, asstMsg(offerLow), userMsg("yes")), "", false, 0},
		{"thinking absent", schema.WireAnthropic, req(opus, "", first, asstMsg(offerLow), userMsg("yes")), "", false, 0},
		{"openai wire", schema.WireOpenAI, req(opus, "adaptive", first, asstMsg(offerLow), userMsg("yes")), "", false, 0},
		{"responses wire", schema.WireResponses, req(opus, "adaptive", first, asstMsg(offerLow), userMsg("yes")), "", false, 0},
		{"unknown level", schema.WireAnthropic, req(opus, "adaptive", first, asstMsg("x [cg:effort-offer=turbo]"), userMsg("yes")), "", false, 0},
		{"unclosed marker", schema.WireAnthropic, req(opus, "adaptive", first, asstMsg("x [cg:effort-offer=low"), userMsg("yes")), "", false, 0},
		{"empty level", schema.WireAnthropic, req(opus, "adaptive", first, asstMsg("x [cg:effort-offer=]"), userMsg("yes")), "", false, 0},
		{"not JSON", schema.WireAnthropic, `{"model":`, "", false, 0},
		{"no messages", schema.WireAnthropic, `{"model":"claude-opus-5-5","thinking":{"type":"adaptive"}}`, "", false, 0},
	}
	for _, a := range Affirmatives() {
		tests = append(tests, struct {
			name   string
			wire   string
			body   string
			want   string
			fresh  bool
			nApply int
		}{"affirmative " + a, schema.WireAnthropic,
			req(opus, "adaptive", first, asstMsg(offerLow), userMsg(strings.ToUpper(a)+"  ")),
			req(opus, "adaptive", first, asstMsg(offerLow), userMsg(strings.ToUpper(a)+"  "), marker("low")), true, 1})
	}
	for _, tc := range tests {
		if tc.body == "" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			in := []byte(tc.body)
			orig := bytes.Clone(in)
			out, res := Apply(tc.wire, agent.Client{}, in)
			if !bytes.Equal(in, orig) {
				t.Fatal("Apply changed its input")
			}
			want := tc.want
			if want == "" {
				want = tc.body
			}
			if string(out) != want {
				t.Fatalf("body\n got %s\nwant %s", out, want)
			}
			if res.Applied != tc.nApply || res.Fresh != tc.fresh {
				t.Fatalf("result = %+v, want applied %d fresh %v", res, tc.nApply, tc.fresh)
			}
			if tc.want != "" && !gjson.ValidBytes(out) {
				t.Fatal("output is not valid JSON")
			}
			// Idempotence: applying the rule to its own output changes nothing.
			again, res2 := Apply(tc.wire, agent.Client{}, out)
			if !bytes.Equal(again, out) || res2.Applied != 0 {
				t.Fatalf("second pass changed the body or reported %+v", res2)
			}
			// Determinism: the same input gives the same bytes.
			out2, _ := Apply(tc.wire, agent.Client{}, []byte(tc.body))
			if !bytes.Equal(out, out2) {
				t.Fatal("two runs gave different bytes")
			}
		})
	}
}

// The marker goes in the same place when the history grows: the body of request n+1 holds the
// body of request n (marker included) as a prefix of its messages.
func TestMarkerStaysInPlaceAsTheHistoryGrows(t *testing.T) {
	const opus = "claude-opus-5-5"
	msgs := []string{userMsg("task"), asstMsg(offerLow), userMsg("yes")}
	var prev string
	for turn := 0; turn < 4; turn++ {
		out, _ := Apply(schema.WireAnthropic, agent.Client{}, []byte(req(opus, "adaptive", msgs...)))
		got := gjson.GetBytes(out, "messages").Array()
		if len(got) != len(msgs)+1 {
			t.Fatalf("turn %d: %d messages, want %d", turn, len(got), len(msgs)+1)
		}
		if got[3].Raw != marker("low") {
			t.Fatalf("turn %d: message 3 = %s, want the marker", turn, got[3].Raw)
		}
		if prev != "" && !strings.HasPrefix(gjson.GetBytes(out, "messages").Raw, strings.TrimSuffix(prev, "]")) {
			t.Fatalf("turn %d: earlier messages moved", turn)
		}
		prev = gjson.GetBytes(out, "messages").Raw
		msgs = append(msgs, asstMsg("reply"), userMsg("again"))
	}
}

func TestFreshPrefixBytes(t *testing.T) {
	body := req("claude-opus-5-5", "adaptive", userMsg("task"), asstMsg(offerLow), userMsg("yes"))
	out, res := Apply(schema.WireAnthropic, agent.Client{}, []byte(body))
	if !res.Fresh {
		t.Fatal("not fresh")
	}
	// The prefix is everything the provider reads before the marker: tools, system, messages.
	root := gjson.ParseBytes(out)
	want := len(root.Get("tools").Raw) + len(root.Get("system").Raw)
	for _, m := range root.Get("messages").Array()[:3] {
		want += len(m.Raw)
	}
	want += 3 // the array bracket and the two commas between three messages
	if res.PrefixBytes != want {
		t.Fatalf("PrefixBytes = %d, want %d", res.PrefixBytes, want)
	}
	if res.PrefixTokensKept <= 0 || res.PrefixTokensKept > res.PrefixBytes {
		t.Fatalf("PrefixTokensKept = %d for %d bytes", res.PrefixTokensKept, res.PrefixBytes)
	}
	if res.Model != "claude-opus-5-5" || res.Applied != 1 {
		t.Fatalf("row = %+v", res)
	}
	// A request that already moved on has no fresh marker.
	_, res = Apply(schema.WireAnthropic, agent.Client{}, []byte(req("claude-opus-5-5", "adaptive", userMsg("task"), asstMsg(offerLow), userMsg("yes"), asstMsg("a"), userMsg("b"))))
	if res.Fresh || res.PrefixBytes != 0 || res.PrefixTokensKept != 0 {
		t.Fatalf("result = %+v, want not fresh", res)
	}
}

func TestStatsCountMarkers(t *testing.T) {
	before := Stats()
	_, res := Apply(schema.WireAnthropic, agent.Client{}, []byte(req("claude-opus-5-5", "adaptive", userMsg("task"), asstMsg(offerLow), userMsg("yes"))))
	// A later request re-inserts the same marker: counted as applied, not as fresh.
	Apply(schema.WireAnthropic, agent.Client{}, []byte(req("claude-opus-5-5", "adaptive", userMsg("task"), asstMsg(offerLow), userMsg("yes"), asstMsg("a"), userMsg("b"))))
	now := Stats()
	if now.Applied-before.Applied != 2 || now.Fresh-before.Fresh != 1 ||
		now.FreshPrefixBytes-before.FreshPrefixBytes != int64(res.PrefixBytes) ||
		now.FreshPrefixTokens-before.FreshPrefixTokens != int64(res.PrefixTokensKept) {
		t.Fatalf("totals moved from %+v to %+v", before, now)
	}
}

func TestBetaHeader(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want string
	}{
		{nil, Beta},
		{[]string{"a,b"}, "a,b," + Beta},
		{[]string{"a", " b "}, "a,b," + Beta},
		{[]string{"a," + Beta}, "a," + Beta},
		{[]string{Beta}, Beta},
	} {
		if got := BetaHeader(tc.in); got != tc.want {
			t.Errorf("BetaHeader(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBaseModel(t *testing.T) {
	for in, want := range map[string]string{
		"claude-opus-5-5":                "claude-opus-5-5",
		"Claude-Opus-5-5[1m]":            "claude-opus-5-5",
		"aws/claude-sonnet-5-5-20261101": "claude-sonnet-5-5",
		"anthropic/claude-fable-5-2@x":   "claude-fable-5-2",
	} {
		if got := baseModel(in); got != want {
			t.Errorf("baseModel(%q) = %q, want %q", in, got, want)
		}
	}
}

func offerWith(marker string) string { return "Pick one. " + marker }

func TestRoles(t *testing.T) {
	const opus = "claude-opus-5-5"
	roles := "[cg:effort-offer=low roles=integrator:low,reviewer:high,qa-2_x:xhigh]"
	names := make([]string, 0, 21)
	for i := 0; i < 21; i++ {
		names = append(names, "r"+strings.Repeat("a", i%3)+string(rune('a'+i))+":low")
	}
	tests := []struct {
		name  string
		offer string
		reply string
		want  string // the level of the inserted marker, "" for none
	}{
		{"role reply", roles, "reviewer", "high"},
		{"role reply, case and punctuation", roles, "  Reviewer! ", "high"},
		{"role reply, trailing period", roles, "integrator.", "low"},
		{"role with digits, dash and underscore", roles, "QA-2_x", "xhigh"},
		{"yes takes the offer level", roles, "yes", "low"},
		{"yes takes the offer level, other level", "[cg:effort-offer=max roles=a:low]", "ok", "max"},
		{"unknown role", roles, "planner", ""},
		{"role plus words", roles, "reviewer please", ""},
		{"two role names", roles, "reviewer integrator", ""},
		{"role named in a different marker", "[cg:effort-offer=low roles=integrator:low]", "reviewer", ""},
		{"role reply to an offer without roles", "[cg:effort-offer=low]", "reviewer", ""},
		{"no", roles, "no", ""},
		{"malformed: roles key without a list", "[cg:effort-offer=low roles=]", "yes", ""},
		{"malformed: no colon", "[cg:effort-offer=low roles=reviewer]", "yes", ""},
		{"malformed: bad role level", "[cg:effort-offer=low roles=reviewer:turbo]", "yes", ""},
		{"malformed: bad offer level", "[cg:effort-offer=turbo roles=reviewer:high]", "yes", ""},
		{"malformed: upper-case role name", "[cg:effort-offer=low roles=Reviewer:high]", "yes", ""},
		{"malformed: bad character in role name", "[cg:effort-offer=low roles=a.b:high]", "yes", ""},
		{"malformed: empty role name", "[cg:effort-offer=low roles=:high]", "yes", ""},
		{"malformed: repeated role name", "[cg:effort-offer=low roles=a:high,a:low]", "yes", ""},
		{"malformed: trailing comma", "[cg:effort-offer=low roles=a:high,]", "yes", ""},
		{"malformed: space in the list", "[cg:effort-offer=low roles=a:high, b:low]", "yes", ""},
		{"malformed: no space before roles", "[cg:effort-offer=lowroles=a:high]", "yes", ""},
		{"malformed: role name over the limit", "[cg:effort-offer=low roles=" + strings.Repeat("a", MaxRoleNameBytes+1) + ":high]", "yes", ""},
		{"role name at the limit", "[cg:effort-offer=low roles=" + strings.Repeat("a", MaxRoleNameBytes) + ":high]", strings.Repeat("a", MaxRoleNameBytes), "high"},
		{"20 roles", "[cg:effort-offer=low roles=" + strings.Join(names[:20], ",") + "]", "yes", "low"},
		{"more than 20 roles", "[cg:effort-offer=low roles=" + strings.Join(names, ",") + "]", "yes", ""},
		{"an affirmative wins over a role of the same name", "[cg:effort-offer=low roles=go:max]", "go", "low"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := req(opus, "adaptive", userMsg("task"), asstMsg(offerWith(tc.offer)), userMsg(tc.reply))
			out, res := Apply(schema.WireAnthropic, agent.Client{}, []byte(in))
			if tc.want == "" {
				if string(out) != in || res.Applied != 0 {
					t.Fatalf("changed the body: %s (%+v)", out, res)
				}
				return
			}
			want := req(opus, "adaptive", userMsg("task"), asstMsg(offerWith(tc.offer)), userMsg(tc.reply), marker(tc.want))
			if string(out) != want || res.Applied != 1 || !res.Fresh {
				t.Fatalf("body\n got %s\nwant %s\nresult %+v", out, want, res)
			}
			if again, _ := Apply(schema.WireAnthropic, agent.Client{}, out); !bytes.Equal(again, out) {
				t.Fatal("not idempotent")
			}
		})
	}
}

// A role reply is re-derived the same way on every later request: same place, same level.
func TestRoleMarkerStaysInPlace(t *testing.T) {
	const opus = "claude-opus-5-5"
	offer := asstMsg(offerWith("[cg:effort-offer=low roles=reviewer:high]"))
	later, res := Apply(schema.WireAnthropic, agent.Client{}, []byte(req(opus, "adaptive", userMsg("task"), offer, userMsg("reviewer"), asstMsg("done"), userMsg("next"))))
	if res.Fresh || res.Applied != 1 {
		t.Fatalf("later request: %+v", res)
	}
	m := gjson.GetBytes(later, "messages").Array()
	if len(m) != 6 || m[3].Raw != marker("high") {
		t.Fatalf("messages = %s", gjson.GetBytes(later, "messages").Raw)
	}
}

// A text block that is only a <system-reminder> is Claude Code's own packaging: it is ignored for
// Claude Code, and for every other client (and a zero Client) an extra block is more than a reply.
func TestInjectedReminderBlock(t *testing.T) {
	const opus = "claude-opus-5-5"
	reminder := `{"type":"text","text":"<system-reminder>\nnote\n</system-reminder>"}`
	yes := `{"type":"text","text":"sure"}`
	for _, tc := range []struct {
		name   string
		client agent.Client
		reply  string
		want   bool
	}{
		{"claude code, reminder then yes", agent.IdentifyUserAgent("claude-cli/2.1.337 (external, cli)"), reminder + "," + yes, true},
		{"claude code, yes then reminder", agent.IdentifyUserAgent("claude-cli/2.1.337 (external, cli)"), yes + "," + reminder, true},
		{"claude code, reminder only", agent.IdentifyUserAgent("claude-cli/2.1.337 (external, cli)"), reminder, false},
		{"claude code, reminder inside the yes block", agent.IdentifyUserAgent("claude-cli/2.1.337 (external, cli)"),
			`{"type":"text","text":"sure <system-reminder>x</system-reminder>"}`, false},
		{"claude code, other extra block", agent.IdentifyUserAgent("claude-cli/2.1.337 (external, cli)"),
			`{"type":"text","text":"also this"},` + yes, false},
		{"zero client falls back", agent.Client{}, reminder + "," + yes, false},
		{"another client falls back", agent.IdentifyUserAgent("codex_cli_rs/0.5"), reminder + "," + yes, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := req(opus, "adaptive", userMsg("task"), asstMsg(offerLow), `{"role":"user","content":[`+tc.reply+`]}`)
			out, res := Apply(schema.WireAnthropic, tc.client, []byte(in))
			if (res.Applied == 1) != tc.want || (string(out) != in) != tc.want {
				t.Fatalf("applied = %d, body changed = %v, want applied %v", res.Applied, string(out) != in, tc.want)
			}
		})
	}
}

func TestExportedListsAreCopies(t *testing.T) {
	Levels()[0], Affirmatives()[0], SupportedModels()[0] = "x", "x", "x"
	if Levels()[0] != "low" || Affirmatives()[0] != "yes" || SupportedModels()[0] != "claude-opus-5-5" {
		t.Fatal("a caller changed a list the package uses")
	}
}

// The string form and the array form of the same reply trim the same way.
func TestAnswerTrimsLikeInBothForms(t *testing.T) {
	const opus = "claude-opus-5-5"
	pad := strings.Repeat(" ", 100)
	for name, content := range map[string]string{
		"string": quote(pad + "yes" + pad),
		"array":  `[{"type":"text","text":` + quote(pad+"yes"+pad) + `}]`,
	} {
		in := req(opus, "adaptive", userMsg("task"), asstMsg(offerLow), `{"role":"user","content":`+content+`}`)
		if _, res := Apply(schema.WireAnthropic, agent.Client{}, []byte(in)); res.Applied != 1 {
			t.Errorf("%s form: applied = %d, want 1", name, res.Applied)
		}
	}
}
