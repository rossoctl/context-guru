package lifecycle

import (
	"context"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

// accountBody is a chat request with a skills listing that holds two cg-skills lines.
func accountBody() []byte {
	listing := `<system-reminder>\nThe following skills are available for use with the Skill tool:\n\n` +
		`- cg-skills:subagent-effort: Decide when to hand work to a subagent.\n- dataviz: Use for charts.\n` +
		`- cg-skills:effort-offer: Offer a higher effort level.\n</system-reminder>`
	return []byte(`{"model":"claude-opus-5","system":[{"type":"text","text":"You are an agent."}],` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"start"}]},` +
		`{"role":"system","content":"` + listing + `"},` +
		`{"role":"user","content":[{"type":"text","text":"go on"}]}]}`)
}

// A host that uses only Prepare and Pre.Account gets a client body that ties to the forwarded body.
// It calls no apply.ClientForAccountant of its own. The same request with Pre.Orig as the client body
// fails the sum check, so the test would catch a library that stopped building the body.
func TestAccountGivesTheAccountantAClientBodyThatTies(t *testing.T) {
	cfg, err := config.LoadBytes([]byte("preset: medium\n"))
	if err != nil {
		t.Fatal(err)
	}
	pipe, err := cfg.Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	orig := accountBody()
	var client func() []byte
	var adjust func([]byte) []byte
	var forwarded []byte
	var ops []accountant.Operation
	called := false
	out := Prepare(Pre{
		Wire: "chat", Provider: bschemas.Anthropic, Mode: components.ModeSync, Pipe: pipe,
		Store: persists(true), Orig: orig,
		Apply: func(b []byte, threadOf func(string) thread.Result) ([]byte, time.Duration, apply.Trace) {
			res := apply.BodyOpts(context.Background(), pipe, store.NewMemory(store.Options{}), apply.Opts{
				Provider: bschemas.Anthropic, Body: b, Session: "s1", Client: agent.Client{},
			})
			return res.Body, 0, res.Trace
		},
		Account: func(_ thread.Result, body []byte, tr apply.Trace, c func() []byte, adj func([]byte) []byte) {
			called, client, adjust, forwarded, ops = true, c, adj, body, tr.Ops
		},
	})
	if out.Panic != nil || !called {
		t.Fatalf("panic %v, Account called %v", out.Panic, called)
	}
	if strings.Contains(string(forwarded), "cg-skills:") {
		t.Fatal("the cg-skills lines were forwarded; the test proves nothing")
	}
	checks := func(clientBody []byte) int {
		r := accrec.NewRecorder()
		meta := accountant.RequestMeta{RequestID: "r1", Session: "s1", At: time.Unix(1000, 0),
			Billing: accountant.Billing{Mode: accountant.BillingAPI}}
		req := r.Begin(meta, clientBody)
		r.Record(req, accrec.RecordIn{Meta: meta, Client: clientBody, Forwarded: forwarded, Ops: ops, ThreadID: "main"})
		return len(r.Compute(req, accrec.Usage{FreshInput: 10, CacheRead: 100}).Checks)
	}
	if got := checks(client()); got != 0 {
		t.Errorf("library client body: checks failed: %d", got)
	}
	// A host with its own client body gets that body back less the cg-skills lines, and it ties.
	// "begin" has the length of "start", so only an adjust that reads its argument keeps the difference.
	own := []byte(strings.Replace(string(orig), "start", "begin", 1))
	adjusted := adjust(own)
	if !strings.Contains(string(adjusted), "begin") || strings.Contains(string(adjusted), "start") {
		t.Error("adjust(own) lost the difference from Pre.Orig: it ignores its argument")
	}
	if strings.Contains(string(adjusted), "cg-skills:") {
		t.Error("adjust(own) kept the cg-skills lines")
	}
	if got := checks(adjusted); got != 0 {
		t.Errorf("adjust(own client body): checks failed: %d", got)
	}
	// Fail open: an own body with fewer cg-skills lines than the request removed comes back unchanged.
	few := []byte(strings.Replace(string(orig), `- cg-skills:effort-offer: Offer a higher effort level.\n`, "", 1))
	if string(few) == string(orig) {
		t.Fatal("the test body kept both cg-skills lines")
	}
	if got := adjust(few); string(got) != string(few) {
		t.Error("adjust with fewer lines than removed changed the body")
	}
	if got := checks(orig); got == 0 {
		t.Error("the original client body ties too: the cg-skills removal is not what the test needs")
	}
}
