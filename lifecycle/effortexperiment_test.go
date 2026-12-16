package lifecycle

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
	"github.com/tidwall/gjson"
)

const expBody = `{"model":"claude-opus-5-5","max_tokens":64,"thinking":{"type":"adaptive"},` +
	`"tools":[{"name":"Bash","description":"run","input_schema":{"type":"object"}}],` +
	`"system":[{"type":"text","text":"You are Claude Code."}],"messages":[` +
	`{"role":"user","content":"task"},` +
	`{"role":"assistant","content":[{"type":"text","text":"Switch to low? [cg:effort-offer=low]"}]},` +
	`{"role":"user","content":[{"type":"text","text":"yes"}]}]}`

// prepareExp runs Prepare as the proxy does: Apply calls apply.BodyOpts with the options of
// Request.Opts. mutate may change them (a test of a host that opts in as well).
func prepareExp(t *testing.T, mutate func(*apply.Opts)) (*Prepared, []byte, []byte) {
	t.Helper()
	cfg, err := config.LoadBytes([]byte("preset: ultrahigh\neffort_experiment:\n  enabled: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	pipe, err := cfg.Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewMemory(store.Options{})
	cl := agent.Identify(http.Header{"User-Agent": {"claude-cli/2.1.300 (external, cli)"}})
	var doneBody, clientBody []byte
	p := Pre{
		Wire: schema.WireAnthropic, Provider: bschemas.Anthropic, Pipe: pipe, Store: persists(true),
		Client: cl, EffortStore: st, InjectExpand: expand.InjectNever, InjectAdjudicate: "never", Orig: []byte(expBody),
		Apply: func(b []byte, _ func(string) thread.Result) ([]byte, time.Duration, apply.Trace) {
			o := Request{Provider: bschemas.Anthropic, Body: b, Session: "s1", Client: cl}.Opts()
			if mutate != nil {
				mutate(&o)
			}
			res := apply.BodyOpts(context.Background(), pipe, st, o)
			return res.Body, 0, res.Trace
		},
		Done: func(_ thread.Result, b []byte, _ apply.Trace) { doneBody = b },
		Account: func(_ thread.Result, _ []byte, _ apply.Trace, client func() []byte, _ func([]byte) []byte) {
			clientBody = client()
		},
	}
	return Prepare(p), doneBody, clientBody
}

func markers(b []byte) int { return strings.Count(string(b), `"output_config"`) }

// lifecycle.Request.Opts does not opt in to the markers on the apply path: Prepare places them for the
// proxy, so apply places none and no request gets one twice.
func TestRequestOptsDoesNotOptInToTheApplyPathMarkers(t *testing.T) {
	if (Request{}).Opts().EffortHostHandles {
		t.Fatal("Request.Opts sets EffortHostHandles")
	}
}

// Through Prepare the marker goes in once, last. The savings record sees the body without it, and the
// accountant's client body carries the same guide block as the forwarded body.
func TestPrepareWithApplyPlacesTheMarkerOnce(t *testing.T) {
	out, done, client := prepareExp(t, nil)
	if markers(out.Body) != 1 || out.Effort == nil || out.Effort.Result.Applied != 1 {
		t.Fatalf("markers = %d, run = %+v", markers(out.Body), out.Effort)
	}
	if out.Effort.Result != out.EffortOffer || !bytes.Equal(out.Effort.Before, out.BeforeEffort) || out.Effort.ThreadKey != out.EffortThreadKey {
		t.Fatal("Prepared.Effort and the old fields disagree")
	}
	if markers(done) != 0 {
		t.Fatalf("Done saw the marker: %s", done)
	}
	if !bytes.Equal(out.Effort.Before, done) {
		t.Fatal("the body before the marker is not the body Done saw")
	}
	if got, ok := out.Effort.Without(out.Body); !ok || !bytes.Equal(got, done) {
		t.Fatalf("Without(Body) != the body Done saw (ok=%v)", ok)
	}
	// The guide is in the forwarded body, and in the client body the accountant reads.
	if !strings.Contains(string(done), effortoffer.GuideTag) {
		t.Fatal("no guide in the forwarded body")
	}
	if gjson.GetBytes(client, "system").Raw != gjson.GetBytes(done, "system").Raw || !bytes.Equal(client, done) {
		t.Fatalf("the client body does not tie:\n%s\n%s", gjson.GetBytes(client, "system").Raw, gjson.GetBytes(done, "system").Raw)
	}
}

// A host that opts in on the apply path AND runs Prepare gets the marker from apply. Prepare then finds it in
// the body and adds none: the marker is never doubled.
func TestPrepareDoesNotDoubleAMarkerApplyPlaced(t *testing.T) {
	out, done, _ := prepareExp(t, func(o *apply.Opts) { o.EffortHostHandles = true })
	if markers(out.Body) != 1 {
		t.Fatalf("markers = %d, want 1:\n%s", markers(out.Body), out.Body)
	}
	if markers(done) != 1 {
		t.Fatalf("setup: apply did not place it (done has %d)", markers(done))
	}
	if out.Effort != nil {
		t.Fatal("Prepare reports a marker it did not place")
	}
}
