package apply_test

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/context-guru/tooldefer"
	"github.com/tidwall/gjson"
)

// The effort experiment on the apply path (#1694): the effort guide block, and the effort markers, for a
// host that calls apply.BodyOpts and nothing else.

const (
	expOn    = "preset: ultrahigh\neffort_experiment:\n  enabled: true\n"
	expModel = "claude-opus-5-5"
)

func ccMain() agent.Client {
	return agent.Identify(http.Header{"User-Agent": {"claude-cli/2.1.300 (external, cli)"}})
}

func ccSub() agent.Client {
	return agent.Identify(http.Header{"User-Agent": {"claude-cli/2.1.300 (external, cli)"}, "X-Claude-Code-Agent-Id": {"sub1"}})
}

// expBody is a Claude Code style request. msgs are JSON messages.
func expBody(msgs ...string) []byte {
	return []byte(`{"model":"` + expModel + `","max_tokens":64,"thinking":{"type":"adaptive"},` +
		`"tools":[{"name":"Bash","description":"run","input_schema":{"type":"object"}},{"name":"Read","description":"read","input_schema":{"type":"object"}}],` +
		`"system":[{"type":"text","text":"billing"},{"type":"text","text":"You are Claude Code.","cache_control":{"type":"ephemeral"}}],` +
		`"messages":[` + strings.Join(msgs, ",") + `]}`)
}

func expUser(text string) string {
	return `{"role":"user","content":[{"type":"text","text":"` + text + `"}]}`
}

func expAsst(text string) string {
	return `{"role":"assistant","content":[{"type":"text","text":"` + text + `"}]}`
}

const expOffer = `Switch to low? [cg:effort-offer=low]`

func expAnswered() []byte {
	return expBody(expUser("task"), expAsst(expOffer), expUser("yes"))
}

func expPipe(t *testing.T, doc string) *components.Pipeline {
	t.Helper()
	cfg, err := config.LoadBytes([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	p, err := cfg.Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func expRun(t *testing.T, doc string, body []byte, mut func(*apply.Opts), st store.Store) apply.Result {
	t.Helper()
	if st == nil {
		st = store.NewMemory(store.Options{})
	}
	// EffortHostHandles: the test host plays a host that handles Trace.Effort. A case that wants no opt-in
	// sets it false in mut.
	o := apply.Opts{Provider: bschemas.Anthropic, Body: body, Session: "exp-s1", Client: ccMain(), EffortHostHandles: true}
	if mut != nil {
		mut(&o)
	}
	return apply.BodyOpts(context.Background(), expPipe(t, doc), st, o)
}

func guideBlocks(body []byte) (n int) {
	gjson.GetBytes(body, "system").ForEach(func(_, b gjson.Result) bool {
		if strings.HasPrefix(b.Get("text").String(), effortoffer.GuideTag) {
			n++
		}
		return true
	})
	return n
}

// The block goes into a main-session request only with the preset AND the flag. Every other config gives
// the body byte for byte. The guide row holds the bytes.
func TestEffortGuideByConfig(t *testing.T) {
	body := expBody(expUser("task"))
	for _, tc := range []struct {
		name, doc string
		on        bool
	}{
		{"ultrahigh with the flag", expOn, true},
		{"ultrahigh alone", "preset: ultrahigh\n", false},
		{"ultrahigh with the flag off", "preset: ultrahigh\neffort_experiment:\n  enabled: false\n", false},
		{"xhigh with the flag", "preset: xhigh\neffort_experiment:\n  enabled: true\n", false},
		{"off with the flag", "preset: off\neffort_experiment:\n  enabled: true\n", false},
		{"the offer key alone", "preset: ultrahigh\neffort_offer:\n  enabled: true\n", false},
		{"the flag, the offer key false", expOn + "effort_offer:\n  enabled: false\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := expRun(t, tc.doc, body, nil, nil)
			if tc.on {
				if guideBlocks(res.Body) != 1 || !res.EffortGuide.Present() || res.EffortGuide.Bytes != len(res.Body)-len(body) || !res.Changed {
					t.Fatalf("blocks=%d row=%+v changed=%v", guideBlocks(res.Body), res.EffortGuide, res.Changed)
				}
				if res.EffortGuide.Model != expModel {
					t.Fatalf("model = %q", res.EffortGuide.Model)
				}
				return
			}
			if !bytes.Equal(res.Body, body) || res.EffortGuide.Present() || res.Changed {
				t.Fatalf("the body changed, or the row is set: %+v", res.EffortGuide)
			}
		})
	}
}

// A subagent request, another client, a bypassed request and an observed one get no block.
func TestEffortGuideMainSessionOnly(t *testing.T) {
	body := expBody(expUser("task"))
	for _, tc := range []struct {
		name string
		mut  func(*apply.Opts)
		on   bool
	}{
		{"main", nil, true},
		{"subagent", func(o *apply.Opts) { o.Client = ccSub() }, false},
		{"no signal", func(o *apply.Opts) { o.Client = agent.Client{} }, false},
		{"opencode", func(o *apply.Opts) { o.Client = agent.Identify(http.Header{"User-Agent": {"opencode/2.4.1"}}) }, false},
		{"bypassed", func(o *apply.Opts) { o.Bypass = true }, false},
		{"observe mode", func(o *apply.Opts) { o.Mode = components.ModeObserve }, false},
		{"the host keeps the guide out (the /compact endpoint)", func(o *apply.Opts) { o.NoEffortGuide = true }, false},
		{"no opt-in for the marker: the guide still goes in", func(o *apply.Opts) { o.EffortHostHandles = false }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := expRun(t, expOn, body, tc.mut, nil)
			if tc.on != (guideBlocks(res.Body) == 1) {
				t.Fatalf("blocks = %d", guideBlocks(res.Body))
			}
			if !tc.on && !bytes.Equal(res.Body, body) {
				t.Fatal("the body changed")
			}
		})
	}
	// The Responses wire is out of scope: no change.
	resp := []byte(`{"model":"gpt-5","instructions":"s","input":[{"role":"user","content":"hi"}],"tools":[{"type":"function","name":"f"}]}`)
	res := expRun(t, expOn, resp, func(o *apply.Opts) { o.Provider = bschemas.OpenAI; o.API = "responses" }, nil)
	if !bytes.Equal(res.Body, resp) {
		t.Fatalf("the responses body changed: %s", res.Body)
	}
}

// The block is the same on every request, goes in once, and a string `system` works too.
func TestEffortGuideIsStable(t *testing.T) {
	first := expBody(expUser("task"))
	later := expBody(expUser("task"), expAsst("ok"), expUser("more"))
	a := expRun(t, expOn, first, nil, nil)
	b := expRun(t, expOn, later, nil, nil)
	if gjson.GetBytes(a.Body, "system").Raw != gjson.GetBytes(b.Body, "system").Raw {
		t.Fatal("the system field differs between two requests of one session")
	}
	c := expRun(t, expOn, first, nil, nil)
	if !bytes.Equal(a.Body, c.Body) {
		t.Fatal("same input, different bytes")
	}
	// Feeding the output back in changes nothing.
	again := expRun(t, expOn, a.Body, nil, nil)
	if !bytes.Equal(again.Body, a.Body) || guideBlocks(again.Body) != 1 || again.EffortGuide.Present() {
		t.Fatalf("a second pass changed the body (%d blocks)", guideBlocks(again.Body))
	}
	// No cache mark on the block; the client's own mark is where it was.
	blocks := gjson.GetBytes(a.Body, "system").Array()
	if len(blocks) != 3 || blocks[2].Get("cache_control").Exists() || !blocks[1].Get("cache_control").Exists() {
		t.Fatalf("system = %s", gjson.GetBytes(a.Body, "system").Raw)
	}
	str := bytes.Replace(first, []byte(gjson.GetBytes(first, "system").Raw), []byte(`"You are Claude Code."`), 1)
	s := expRun(t, expOn, str, nil, nil)
	if got := gjson.GetBytes(s.Body, "system").String(); got != "You are Claude Code.\n\n"+effortoffer.Guide {
		t.Fatalf("string system = %q", got)
	}
}

// The accountant's client body gets the same block, so the two bodies tie by section. The block is
// no operation.
func TestAccountantClientTiesTheGuide(t *testing.T) {
	body := expBody(expUser("task"))
	res := expRun(t, expOn, body, nil, nil)
	client := apply.AccountantClient(body, res.Trace)
	if gjson.GetBytes(client, "system").Raw != gjson.GetBytes(res.Body, "system").Raw {
		t.Fatalf("system differs:\n%s\n%s", gjson.GetBytes(client, "system").Raw, gjson.GetBytes(res.Body, "system").Raw)
	}
	if !bytes.Equal(client, res.Body) {
		t.Fatal("the client body and the forwarded body do not tie")
	}
	if len(res.Ops) != 0 {
		t.Fatalf("the guide reported %d operations", len(res.Ops))
	}
	// With no guide, the client body is untouched.
	off := expRun(t, "preset: ultrahigh\n", body, nil, nil)
	if !bytes.Equal(apply.AccountantClient(body, off.Trace), body) {
		t.Fatal("AccountantClient changed a body with no guide")
	}
}

// ---- the effort markers on the apply path ----

// A host that calls BodyOpts alone gets the marker, and the Run for its transport.
func TestEffortMarkerOnTheApplyPath(t *testing.T) {
	body := expAnswered()
	res := expRun(t, expOn, body, nil, nil)
	if res.Effort == nil || res.Effort.Result.Applied != 1 || !res.Changed {
		t.Fatalf("Effort = %+v", res.Effort)
	}
	items := gjson.GetBytes(res.Body, "messages").Array()
	if len(items) != 4 || items[3].Raw != `{"role":"system","content":[],"output_config":{"effort":"low"}}` {
		t.Fatalf("messages = %s", gjson.GetBytes(res.Body, "messages").Raw)
	}
	if res.Effort.BetaHeader([]string{"a"}) != "a,"+effortoffer.Beta {
		t.Fatalf("beta = %q", res.Effort.BetaHeader([]string{"a"}))
	}
	if !res.Effort.Result.Fresh || res.Effort.ThreadKey != "exp-s1" {
		t.Fatalf("run = %+v", res.Effort)
	}
	// The guide and the marker go in together, and Without gives the body with the guide only.
	if guideBlocks(res.Body) != 1 {
		t.Fatal("no guide")
	}
	back, ok := res.Effort.Without(res.Body)
	if !ok || strings.Contains(string(back), "output_config") || guideBlocks(back) != 1 {
		t.Fatalf("Without: ok=%v %s", ok, back)
	}
	if !bytes.Equal(res.Effort.Before, back) {
		t.Fatal("Before and Without disagree")
	}
	// A body edited after apply (tool deferral) still gives back its marker-free form.
	deferred, names, ok := tooldefer.Rewrite(res.Body, map[string]bool{"Read": true})
	if !ok || len(names) == 0 {
		t.Fatalf("setup: tool deferral did nothing (%v)", names)
	}
	wo, ok := res.Effort.Without(deferred)
	if !ok || strings.Contains(string(wo), "output_config") || !strings.Contains(string(wo), "defer_loading") {
		t.Fatalf("Without after deferral: ok=%v\n%s", ok, wo)
	}
	// The markers' own measurement row is the same as before the move.
	if res.Effort.Result.Model != expModel || res.Effort.Result.PrefixBytes == 0 {
		t.Fatalf("result = %+v", res.Effort.Result)
	}
}

// The marker is the host's opt-in. The step runs for the explicit key alone (as before the experiment)
// when the host opted in, and never twice. A host that did not opt in gets no marker, whatever the config.
func TestEffortMarkerGate(t *testing.T) {
	body := expAnswered()
	for _, tc := range []struct {
		name, doc string
		mut       func(*apply.Opts)
		st        func() store.Store
		want      bool
	}{
		{"experiment", expOn, nil, nil, true},
		{"the offer key alone, preset off", "preset: off\neffort_offer:\n  enabled: true\n", nil, nil, true},
		{"ultrahigh alone", "preset: ultrahigh\n", nil, nil, false},
		{"the offer key false", expOn + "effort_offer:\n  enabled: false\n", nil, nil, false},
		{"the host did not opt in", expOn, func(o *apply.Opts) { o.EffortHostHandles = false }, nil, false},
		{"the offer key alone, the host did not opt in", "preset: off\neffort_offer:\n  enabled: true\n", func(o *apply.Opts) { o.EffortHostHandles = false }, nil, false},
		{"bypassed", expOn, func(o *apply.Opts) { o.Bypass = true }, nil, false},
		{"observe", expOn, func(o *apply.Opts) { o.Mode = components.ModeObserve }, nil, false},
		{"a thread that refused a marker", expOn, nil, func() store.Store {
			st := store.NewMemory(store.Options{})
			effortoffer.NoteRefused(st, "exp-s1")
			return st
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var st store.Store
			if tc.st != nil {
				st = tc.st()
			}
			res := expRun(t, tc.doc, body, tc.mut, st)
			has := strings.Contains(string(res.Body), `"output_config"`)
			if has != tc.want || (res.Effort != nil) != tc.want {
				t.Fatalf("marker in body=%v, Run set=%v, want %v", has, res.Effort != nil, tc.want)
			}
		})
	}
	// Applying the output again adds no second marker.
	first := expRun(t, expOn, body, nil, nil)
	again := expRun(t, expOn, first.Body, nil, nil)
	if n := strings.Count(string(again.Body), `"output_config"`); n != 1 || again.Effort != nil {
		t.Fatalf("a second pass: %d markers, run=%v", n, again.Effort)
	}
	// A thread id the host resolved keys the flag.
	res := expRun(t, expOn, body, func(o *apply.Opts) {
		o.ThreadOf = func(string) thread.Result { return thread.Result{ID: "a:sub", Source: thread.SourceHeader} }
	}, nil)
	if res.Effort == nil || res.Effort.ThreadKey != thread.Key("exp-s1", "a:sub") {
		t.Fatalf("thread key = %+v", res.Effort)
	}
}

// A host that calls BodyOpts and nothing else does the whole transport work from the Run: add the beta,
// resend Without(body) on a refusal, and Settle. This is what Cortex does, with tool deferral run after
// apply. Nothing in the host names the effort offer.
func TestAHostThatCallsApplyAloneHandlesARefusal(t *testing.T) {
	var sent []struct {
		beta string
		body []byte
	}
	upstream := func(beta string, body []byte) int {
		sent = append(sent, struct {
			beta string
			body []byte
		}{beta, body})
		if strings.Contains(beta, effortoffer.Beta) {
			return 400 // a gateway that does not know the beta
		}
		return 200
	}
	st := store.NewMemory(store.Options{})
	before := effortoffer.Stats()
	res := expRun(t, expOn, expAnswered(), nil, st)
	if res.Effort == nil {
		t.Fatal("no Run")
	}
	// The host's own edit after apply: tool deferral.
	final, _, _ := tooldefer.Rewrite(res.Body, map[string]bool{"Read": true})
	// 1. add the beta, send.
	status := upstream(res.Effort.BetaHeader([]string{"client-beta"}), final)
	// 2. a refusal: send the body without the marker and without the beta.
	if status != 400 {
		t.Fatalf("setup: status %d", status)
	}
	again, ok := res.Effort.Without(final)
	if !ok {
		t.Fatal("Without refused the body")
	}
	status = upstream("client-beta", again)
	// 3. accepted: settle.
	if status != 200 || !res.Effort.Settle(st, status) {
		t.Fatalf("settle: status %d", status)
	}
	if strings.Contains(string(sent[1].body), "output_config") || !strings.Contains(string(sent[1].body), "defer_loading") || sent[1].beta != "client-beta" {
		t.Fatalf("the second send: beta=%q\n%s", sent[1].beta, sent[1].body)
	}
	if now := effortoffer.Stats(); now != before {
		t.Fatalf("totals %+v, want %+v: a retracted marker is not counted", now, before)
	}
	// The next request of the thread gets no marker.
	next := expRun(t, expOn, expBody(expUser("task"), expAsst(expOffer), expUser("yes"), expAsst("ok"), expUser("go on")), nil, st)
	if next.Effort != nil || strings.Contains(string(next.Body), "output_config") {
		t.Fatal("a marker went to a thread that refused one")
	}
}
