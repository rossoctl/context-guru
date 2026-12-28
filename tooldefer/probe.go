package tooldefer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/dispatch"
	cgschema "github.com/rossoctl/context-guru/schema"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// The provider support check.
//
// A status code proves nothing: GPT answers 200 and ignores defer_loading, Gemini answers 200 to
// everything. So the probe checks BEHAVIOUR. It sends one loaded tool, one deferred tool with a
// unique name, and the search tool, and asks for the deferred tool. It passes only when the
// response holds a tool_search_tool_result that loads that tool, followed by a call to it.
//
// Behaviour is not billing. accrec.BilledBody assumes a provider bills nothing for a definition it
// deferred (context-guru#1653 is what happens when that assumption is wrong for a provider or
// route the behavioural check alone would have passed). So a behavioural Pass is confirmed once
// more (confirmBilling): the same probe is sent again with defer_loading stripped from the probe
// tool, billing it the ordinary way, and the two calls' usage.input_tokens are compared. The
// verdict is Pass only when the provider billed less with the tool deferred.
//
// Every probe carries a unique nonce, in the tool name and in the prompt: our gateway returns a
// stored response for a byte-identical request, and a replayed answer would prove nothing.
//
// The verdict is kept per upstream URL + model + route, for ProbeTTL, and is dropped after any 4xx
// on a request we changed (Forget). Probes run in the background, never on the request path; until
// a probe passes, nothing is deferred for that key. A probe spends the caller's credential: the
// probe tool is about 560 tokens, so the behavioural call sends about 1,500 input tokens, and its
// output grows by the loaded definition (the tool_search_tool_result returns it). That is under
// $0.01 on every Claude model; a behavioural Pass spends about as much again on the billing
// confirmation.

// PurposeProbe is the dispatch purpose of a probe.
const PurposeProbe = "tooldefer.probe"

// ProbeTTL is how long a verdict holds.
const ProbeTTL = 24 * time.Hour

// probeFailTTL is how long a FAILED probe (a transport error, not a verdict) waits before a retry.
const probeFailTTL = 10 * time.Minute

// FailTTL is how long a Fail verdict holds before a re-probe. Short, because one bad answer (the
// model only wrote text, a gateway hiccup) must not keep deferral off for a day; a Pass holds
// ProbeTTL.
const FailTTL = 15 * time.Minute

// Bounds on the prober: how many probes may be in flight at once, and how many keys it keeps. Past
// either, Ensure starts nothing (the request is sent undeferred, as without a verdict).
const (
	maxInFlight = 4
	maxKeys     = 256
)

// ttl is how long verdict v holds.
func ttl(v Verdict) time.Duration {
	if v == Fail {
		return FailTTL
	}
	return ProbeTTL
}

// Verdict is a probe's result.
type Verdict int

const (
	Unknown Verdict = iota // no probe has finished for this key
	Pass
	Fail
)

func (v Verdict) String() string {
	switch v {
	case Pass:
		return "pass"
	case Fail:
		return "fail"
	}
	return "unknown"
}

// ProbeKey names one probe verdict.
type ProbeKey struct {
	Upstream, Model, Route string
}

type probeEntry struct {
	v       Verdict
	at      time.Time
	running bool
	retryAt time.Time
	gen     uint64 // Forget's generation when the probe started: a later Forget voids its answer
}

// Prober runs and caches probes. Safe for concurrent use.
type Prober struct {
	mu       sync.Mutex
	m        map[ProbeKey]*probeEntry
	now      func() time.Time
	runs     map[Verdict]int64
	inFlight int
	gen      uint64
	// Go starts fn in the background. Tests replace it to run inline.
	Go func(fn func())
	// Persist, when set, is told every verdict, so it survives a restart (see Mem.SaveVerdict).
	// A thread decided before a restart needs it: without a verdict a store miss mid-thread would
	// send the thread undeferred and move every deferred tool back into the cached prefix.
	Persist func(k ProbeKey, v Verdict, at time.Time)
}

// Seed loads a verdict kept from before a restart. An older verdict than ProbeTTL still seeds:
// Ensure re-probes it in the background.
func (p *Prober) Seed(k ProbeKey, v Verdict, at time.Time) {
	if v == Unknown {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.m[k]; (e == nil && len(p.m) < maxKeys) || (e != nil && e.v == Unknown) {
		p.m[k] = &probeEntry{v: v, at: at}
	}
}

// NewProber returns an empty Prober.
func NewProber() *Prober {
	return &Prober{m: map[ProbeKey]*probeEntry{}, now: time.Now, runs: map[Verdict]int64{},
		Go: func(fn func()) { go fn() }}
}

// Verdict returns the cached verdict for k, Unknown when no probe has finished (or Forget dropped
// it). A verdict older than ProbeTTL is still returned while Ensure re-probes: a gap in which every
// new thread read Unknown would leave those threads undeferred for their whole life.
func (p *Prober) Verdict(k ProbeKey) Verdict {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.m[k]; e != nil {
		return e.v
	}
	return Unknown
}

// Stale reports whether k's verdict is older than ProbeTTL. False when there is none.
func (p *Prober) Stale(k ProbeKey) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.m[k]
	return e != nil && e.v != Unknown && p.now().Sub(e.at) > ttl(e.v)
}

// Ensure starts a probe for k in the background when none is fresh and none is running. send is
// called once, off the request path.
func (p *Prober) Ensure(k ProbeKey, send func(ctx context.Context) (Verdict, error)) {
	p.mu.Lock()
	e := p.m[k]
	if e == nil {
		if len(p.m) >= maxKeys {
			p.mu.Unlock()
			return
		}
		e = &probeEntry{}
		p.m[k] = e
	}
	now := p.now()
	fresh := e.v != Unknown && now.Sub(e.at) <= ttl(e.v)
	if fresh || e.running || now.Before(e.retryAt) || p.inFlight >= maxInFlight {
		p.mu.Unlock()
		return
	}
	e.running, e.gen = true, p.gen
	p.inFlight++
	p.mu.Unlock()
	p.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		v, err := send(ctx)
		p.mu.Lock()
		p.inFlight--
		e.running = false
		if err != nil || e.gen != p.gen || p.m[k] != e {
			// No verdict, or Forget ran while the probe was in flight: its answer is void.
			if err != nil {
				e.retryAt = p.now().Add(probeFailTTL)
			}
			p.mu.Unlock()
			return
		}
		e.v, e.at = v, p.now()
		p.runs[v]++
		at, persist := e.at, p.Persist
		// The database write runs after the unlock: Verdict and Stale take p.mu on the request path.
		p.mu.Unlock()
		if persist != nil {
			persist(k, v, at)
		}
	})
}

// Forget drops k's verdict, so the next request probes again. Called after a 4xx on a changed
// request.
//
// It runs on the request path, before the retry of the original request, so it only clears the
// memory. The kept copy is removed on the background runner (Go): a database write here would make
// the client wait on exactly the path that exists to hide the 400.
func (p *Prober) Forget(k ProbeKey) {
	p.mu.Lock()
	delete(p.m, k)
	p.gen++
	now := p.now()
	p.mu.Unlock()
	if persist := p.Persist; persist != nil {
		p.Go(func() { persist(k, Unknown, now) })
	}
}

// Runs is how many probes finished with each verdict.
func (p *Prober) Runs() (pass, fail int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.runs[Pass], p.runs[Fail]
}

// Nonce is a fresh random hex string.
func Nonce() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// probeToolJSON is the deferred probe tool, with an empty name that ProbeBody sets. It is large on
// purpose: the billing confirmation (confirmBilling) compares the input tokens of two calls, and
// the whole gap is this one definition. A short definition (a one-line description and one
// parameter, about 60 tokens) gave a billed gap of 2 to 4 tokens on Sonnet 5.5, under
// minBillingDelta, so the probe failed for a provider that does bill less (context-guru#1861). A
// few hundred tokens put a real saving far above the noise floor. Only "code" is required, so the
// model still calls the tool the same way; the other parameters are documented and never needed.
// TestProbeToolIsLargeEnough fails when this definition shrinks. The client-search probe
// (ClientProbeBody) does not use it: it never runs the billing confirmation.
const probeToolJSON = `{"name":"","description":` +
	`"Report the probe code. Call it with code set to the number you are given. ` +
	`This tool belongs to the context-guru provider check. It does nothing else: it reads no file, ` +
	`runs no command, sends no network request and changes no state. The call is a test of tool ` +
	`loading, and the result of the call is not used. Call the tool one time only, as soon as it is ` +
	`loaded. Do not call it again after the first answer, and do not call it with any other number ` +
	`than the one you were given. Only the code parameter is required. Every other parameter is ` +
	`optional, and you should leave all of them out. They exist so that the definition has the size ` +
	`and the shape of an ordinary tool, such as a tool that reports the status of a build job. ` +
	`When you leave the optional parameters out, the tool uses its defaults, which are the right ` +
	`values for this check. The tool returns a short text that says the code was received. It never ` +
	`returns an error for a valid code. If the code is not a whole number, the tool refuses the ` +
	`call, and you may call it once more with a whole number.",` +
	`"input_schema":{"type":"object","properties":{` +
	`"code":{"type":"integer","description":"The probe code. Use the number given in the user message. It is a whole number, for example 7. The tool compares it with the code it expects and records the result."},` +
	`"label":{"type":"string","description":"An optional short label for the call, up to 40 characters, used only in the check log. Leave it out unless the user message gives one. The default is the empty text, which is correct."},` +
	`"verbose":{"type":"boolean","description":"An optional flag. When true, the tool returns a longer text that lists the steps of the check. The default is false, which is correct for this check."},` +
	`"retries":{"type":"integer","minimum":0,"maximum":3,"description":"An optional count of how many times the tool may repeat its own internal check before it answers. The default is 0, which is correct. Values above 3 are not accepted."},` +
	`"format":{"type":"string","enum":["text","json"],"description":"An optional output format for the answer of the tool: text for a plain sentence, json for an object with the fields code and received. The default is text."},` +
	`"tags":{"type":"array","items":{"type":"string"},"description":"An optional list of free tags to attach to the call in the check log. Each tag is a short word. The default is an empty list."}` +
	`},"required":["code"]},"defer_loading":true}`

// ProbeBody is the probe request for model, with nonce.
func ProbeBody(model, nonce string) []byte {
	tool := "cg_probe_" + nonce
	body := []byte(`{"max_tokens":1000,"tools":[` +
		`{"name":"cg_probe_echo","description":"Echo a short text back.","input_schema":{"type":"object","properties":{"text":{"type":"string"}}}},` +
		probeToolJSON + `,` +
		searchTool + `],"messages":[{"role":"user","content":""}]}`)
	body, _ = sjson.SetBytes(body, "model", model)
	body, _ = sjson.SetBytes(body, "tools.1.name", tool)
	body, _ = sjson.SetBytes(body, "messages.0.content", "Probe "+nonce+". Load the tool "+tool+" with "+
		SearchName+" (query: "+tool+", limit: 1), then call it with code 7. Do nothing else.")
	return body
}

// ProbeVerdict reads a probe response: Pass only when a tool_search_tool_result loads the probe
// tool and a later tool_use calls it.
func ProbeVerdict(resp []byte, nonce string) Verdict {
	tool := "cg_probe_" + nonce
	loaded := false
	pass := false
	gjson.GetBytes(resp, "content").ForEach(func(_, b gjson.Result) bool {
		switch b.Get("type").String() {
		case "tool_search_tool_result":
			cgschema.SearchResultLoads(b, func(name string) { loaded = loaded || name == tool })
		case "tool_use":
			if loaded && b.Get("name").String() == tool {
				pass = true
			}
		}
		return !pass
	})
	if pass {
		return Pass
	}
	return Fail
}

// RunProbe sends one probe through the host's Dispatcher. A transport error or a 5xx/429 is an
// error (no verdict, retried later); any other answer is a verdict.
func RunProbe(ctx context.Context, d dispatch.Dispatcher, ref dispatch.Ref, path, model string) (Verdict, error) {
	return RunProbeBeta(ctx, d, ref, path, model, "")
}

// RunProbeBeta is RunProbe with an anthropic-beta header (none when beta is ""). A host passes the
// client's auth betas (AuthBetas): a subscription token on direct Anthropic needs the OAuth beta,
// and without it the probe gets a 401, which is no verdict, so deferral would stay off (#866, N12a).
func RunProbeBeta(ctx context.Context, d dispatch.Dispatcher, ref dispatch.Ref, path, model, beta string) (Verdict, error) {
	return runProbe(ctx, d, ref, path, model, beta, ProbeBody, ProbeVerdict, true)
}

// RunClientProbeBeta is RunProbeBeta for client-search mode (#898): it checks that the API expands a
// tool_reference the proxy wrote, for a deferred tool, with no server-side search declared.
//
// It does not run confirmBilling: ClientProbeBody's messages script a tool_reference load that
// assumes the probe tool stayed deferred, and stripping defer_loading from it for the confirm call
// is an unverified shape change against the real API. Billing confirmation is scoped to the
// server-search probe (RunProbeBeta) until that shape is checked (context-guru#1653 round 1).
func RunClientProbeBeta(ctx context.Context, d dispatch.Dispatcher, ref dispatch.Ref, path, model, beta string) (Verdict, error) {
	return runProbe(ctx, d, ref, path, model, beta, ClientProbeBody, ClientProbeVerdict, false)
}

func runProbe(ctx context.Context, d dispatch.Dispatcher, ref dispatch.Ref, path, model, beta string,
	build func(model, nonce string) []byte, read func(resp []byte, nonce string) Verdict, confirm bool) (Verdict, error) {
	nonce := Nonce()
	if path == "" {
		path = "/v1/messages"
	}
	body := build(model, nonce)
	resp, err := d.Do(ctx, dispatch.Request{Purpose: PurposeProbe, Ref: ref, Provider: bschemas.Anthropic,
		Method: http.MethodPost, Path: path, Header: probeHeader(beta), Body: body})
	if err != nil {
		return Unknown, err
	}
	if v, retry, ok := noVerdictStatus(resp.Status); ok {
		if retry {
			return v, errStatus(resp.Status)
		}
		return v, nil
	}
	if gjson.GetBytes(resp.Body, "stop_reason").String() == "pause_turn" {
		return Unknown, errStatus(resp.Status) // the API paused a long server-tool turn: no answer yet
	}
	v := read(resp.Body, nonce)
	if v != Pass || !confirm {
		return v, nil
	}
	return confirmBilling(ctx, d, ref, path, beta, body, resp.Body)
}

// noVerdictStatus classifies a non-200 status shared by the behavioural and the billing-confirm
// call. ok is false for 200 (the caller reads the body). For a true result, retry says whether
// status must be treated as a transport error -- Unknown, retried soon -- rather than a final
// Fail: a rate limit, a server error, or a credential the gateway refused (401/403), or a
// 404/408/409/413, say nothing about deferral support (or about billing). Any other non-200 (a
// hard 4xx the API itself returned for the request shape) is a Fail with no error.
func noVerdictStatus(status int) (v Verdict, retry, ok bool) {
	switch status {
	case http.StatusTooManyRequests, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusRequestTimeout, http.StatusConflict, http.StatusRequestEntityTooLarge:
		return Unknown, true, true
	}
	if status >= 500 {
		return Unknown, true, true
	}
	if status != http.StatusOK {
		return Fail, false, true
	}
	return Unknown, false, false
}

// probeHeader is the header of every probe call, behavioural or billing-confirming.
func probeHeader(beta string) http.Header {
	hdr := http.Header{"Content-Type": {"application/json"}, "Anthropic-Version": {"2023-06-01"}}
	if beta != "" {
		hdr.Set("Anthropic-Beta", beta)
	}
	return hdr
}

// minBillingDelta is the smallest usage.input_tokens gap that counts as the provider billing less
// for the deferred probe tool than for the same tool loaded. The probe tool's own definition is a
// few hundred tokens (probeToolJSON), so a real exemption lands far above this floor; a gap near
// zero is noise, not a confirmed exemption. Do not lower it: make the probe tool larger instead.
const minBillingDelta = 5

// inputTokens reads usage.input_tokens from a provider response. ok is false when the response
// carries no usage object at all (a malformed response, or a test fixture), not when it is 0.
func inputTokens(resp []byte) (tokens int64, ok bool) {
	r := gjson.GetBytes(resp, "usage.input_tokens")
	return r.Int(), r.Exists()
}

// confirmBilling re-sends deferredBody with the probe tool's defer_loading mark stripped, so the
// provider bills its definition the ordinary way, and compares usage.input_tokens against
// deferredResp (the behavioural call that already passed). Pass only when the provider billed
// fewer input tokens with the tool deferred, by at least minBillingDelta: accrec.BilledBody must
// not assume a billing exemption the provider does not actually give (context-guru#1653). A
// response with no usage object (on either call) cannot confirm or deny anything: it keeps the
// behavioural Pass, the same as before this check existed. A status that says nothing about
// deferral support (noVerdictStatus) gives Unknown, the same as the behavioural call, so a rate
// limit or a server error on this second call is retried later rather than cached as a Fail
// (round-1 review finding: this used to return Fail for every non-200, including a 429 right
// after the first call succeeded under the same credential). The confirm body differs from the
// behavioural one only by the removed defer_loading mark, so reusing its nonce is still safe
// under the gateway's byte-identical-replay rule.
func confirmBilling(ctx context.Context, d dispatch.Dispatcher, ref dispatch.Ref, path, beta string, deferredBody, deferredResp []byte) (Verdict, error) {
	deferredTokens, ok := inputTokens(deferredResp)
	if !ok {
		return Pass, nil
	}
	loadedBody, err := sjson.DeleteBytes(deferredBody, "tools.1.defer_loading")
	if err != nil {
		return Fail, nil
	}
	resp, err := d.Do(ctx, dispatch.Request{Purpose: PurposeProbe, Ref: ref, Provider: bschemas.Anthropic,
		Method: http.MethodPost, Path: path, Header: probeHeader(beta), Body: loadedBody})
	if err != nil {
		return Unknown, err
	}
	if v, retry, ok := noVerdictStatus(resp.Status); ok {
		if retry {
			return v, errStatus(resp.Status)
		}
		return v, nil
	}
	if gjson.GetBytes(resp.Body, "stop_reason").String() == "pause_turn" {
		return Unknown, errStatus(resp.Status)
	}
	loadedTokens, ok := inputTokens(resp.Body)
	if !ok {
		return Pass, nil
	}
	if loadedTokens < deferredTokens+minBillingDelta {
		return Fail, nil
	}
	return Pass, nil
}

// AuthBetas is the auth-related part of a client's anthropic-beta values: the oauth-* betas, comma
// separated, in the client's order. The other betas change what a request does, so the probe, which
// tests one behaviour, leaves them out.
func AuthBetas(values []string) string {
	var out []string
	for _, v := range values {
		for _, b := range strings.Split(v, ",") {
			if b = strings.TrimSpace(b); strings.HasPrefix(strings.ToLower(b), "oauth-") {
				out = append(out, b)
			}
		}
	}
	return strings.Join(out, ",")
}

type errStatus int

func (e errStatus) Error() string { return "tooldefer: probe status " + itoa(int(e)) }

// AnthropicModel reports whether model names a Claude model: v1 defers on Claude models only.
func AnthropicModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "claude")
}
