package effortoffer

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/schema"
)

func twoAnswers() string {
	return req("claude-opus-5-5", "adaptive",
		userMsg("task"), asstMsg(offerLow), userMsg("yes"), asstMsg("ok"), userMsg("go on"), asstMsg(offerHigh), userMsg("Yes."), asstMsg("done"), userMsg("next"))
}

// Place is the one call of the step: the body with the markers, and a Run that says what the host does.
func TestPlace(t *testing.T) {
	in := []byte(twoAnswers())
	kv := memKV{}
	out, run := Place(schema.WireAnthropic, claudeMain(), kv, "k", in)
	if run == nil || run.Result.Applied != 2 || !bytes.Equal(run.Before, in) || run.ThreadKey != "k" {
		t.Fatalf("run = %+v", run)
	}
	if strings.Count(string(out), marker("low")) != 1 || strings.Count(string(out), marker("high")) != 1 {
		t.Fatalf("markers: %s", out)
	}
	if got := run.BetaHeader([]string{"a,b"}); got != "a,b,"+Beta {
		t.Fatalf("BetaHeader = %q", got)
	}
	if b := run.Betas(); len(b) != 1 || b[0] != Beta {
		t.Fatalf("Betas = %v", b)
	}
	// Placing again on the result adds nothing: the markers are there.
	if again, run2 := Place(schema.WireAnthropic, claudeMain(), kv, "k", out); run2 != nil || !bytes.Equal(again, out) {
		t.Fatal("a second Place changed the body")
	}
	// No answered offer, no Run.
	if same, r := Place(schema.WireAnthropic, claudeMain(), kv, "k", []byte(req("claude-opus-5-5", "adaptive", userMsg("x")))); r != nil || len(same) == 0 {
		t.Fatal("Run without a marker")
	}
	// A thread where the upstream refused a marker before gets none.
	NoteRefused(kv, "k")
	if same, r := Place(schema.WireAnthropic, claudeMain(), kv, "k", in); r != nil || !bytes.Equal(same, in) {
		t.Fatal("a marker went to a thread that refused one")
	}
	// Another wire: nothing.
	if _, r := Place(schema.WireOpenAI, claudeMain(), nil, "k", in); r != nil {
		t.Fatal("Run on another wire")
	}
}

// Without is the exact inverse of Place, also after the host edited the body (tool deferral puts a
// message at index 1).
func TestRunWithout(t *testing.T) {
	in := []byte(twoAnswers())
	out, run := Place(schema.WireAnthropic, claudeMain(), nil, "k", in)
	back, ok := run.Without(out)
	if !ok || !bytes.Equal(back, in) {
		t.Fatalf("Without(Place(x)) != x (ok=%v)\n%s\n%s", ok, back, in)
	}
	// The host edited the head after the step: a names list at messages[1] and a changed tools array.
	edited := bytes.Replace(out, []byte(`"messages":[`), []byte(`"messages":[`+`{"role":"user","content":"names"},`+`{"role":"assistant","content":"ack"},`), 1)
	edited = bytes.Replace(edited, []byte(`"tools":[{"name":"t"}]`), []byte(`"tools":[{"name":"t","defer_loading":true}]`), 1)
	back, ok = run.Without(edited)
	if !ok || strings.Contains(string(back), `"output_config"`) || !strings.Contains(string(back), `"defer_loading":true`) || !strings.Contains(string(back), `"names"`) {
		t.Fatalf("Without on an edited body: ok=%v\n%s", ok, back)
	}
	// A body that has a different number of markers than the Run placed is refused: no guess.
	if _, ok := run.Without(in); ok {
		t.Fatal("Without accepted a body with no markers")
	}
	if _, ok := run.Without([]byte(`{`)); ok {
		t.Fatal("Without accepted bad JSON")
	}
	// A client's own effort message that we did not place is kept: the count then differs, so it is refused.
	own := []byte(req("claude-opus-5-5", "adaptive", userMsg("task"), asstMsg(offerLow), userMsg("yes"), marker("low"), asstMsg("a"), userMsg("x"), asstMsg(offerHigh), userMsg("yes")))
	out2, run2 := Place(schema.WireAnthropic, claudeMain(), nil, "k", own)
	if run2 == nil || run2.Result.Applied != 1 {
		t.Fatalf("setup: %+v", run2)
	}
	if _, ok := run2.Without(out2); ok {
		t.Fatal("Without removed or counted a marker of the client")
	}
	// A nil Run is no Run: every method does nothing.
	var nilRun *Run
	if b, ok := nilRun.Without(in); !ok || !bytes.Equal(b, in) {
		t.Fatal("nil Run changed a body")
	}
	if nilRun.Betas() != nil || nilRun.BetaHeader([]string{"a", "b"}) != "a,b" || nilRun.Settle(nil, 200) {
		t.Fatal("nil Run does something")
	}
}

// Settle records the flag when the marker-free send is accepted, and takes the markers out of the totals.
func TestRunSettle(t *testing.T) {
	in := []byte(twoAnswers())
	t0 := Stats()
	_, run := Place(schema.WireAnthropic, claudeMain(), nil, "kk", in)
	if got := Stats().Applied - t0.Applied; got != 2 {
		t.Fatalf("applied rose by %d", got)
	}
	kv := memKV{}
	if run.Settle(kv, 500) || Refused(kv, "kk") {
		t.Fatal("a failed resend set the flag")
	}
	if got := Stats().Applied - t0.Applied; got != 0 {
		t.Fatalf("totals not retracted: %d", got)
	}
	if !run.Settle(kv, 200) || !Refused(kv, "kk") {
		t.Fatal("an accepted resend did not set the flag")
	}
}

// Refusal ties the Run to RetryRefused with the body before the marker.
func TestRunRefusal(t *testing.T) {
	in := []byte(twoAnswers())
	_, run := Place(schema.WireAnthropic, claudeMain(), nil, "kr", in)
	kv := memKV{}
	var sent []byte
	resp, err, body, retried := RetryRefused(resp(400), nil, []byte("with marker"), run.Refusal(kv, func(b []byte) (*http.Response, error) {
		sent = b
		return resp(200), nil
	}))
	if err != nil || resp.StatusCode != 200 || !retried || !bytes.Equal(sent, in) || !bytes.Equal(body, in) || !Refused(kv, "kr") {
		t.Fatalf("retried=%v sent=%s", retried, sent)
	}
}

// Settle retracts at most once: twice, or after RetryRefused already did.
func TestRunSettleRetractsOnce(t *testing.T) {
	in := []byte(twoAnswers())
	t0 := Stats()
	_, run := Place(schema.WireAnthropic, claudeMain(), nil, "ko", in)
	kv := memKV{}
	run.Settle(kv, 200)
	run.Settle(kv, 200)
	if got := Stats().Applied - t0.Applied; got != 0 {
		t.Fatalf("after two Settles, applied rose by %d, want 0", got)
	}
	_, run2 := Place(schema.WireAnthropic, claudeMain(), nil, "ko2", in)
	if got := Stats().Applied - t0.Applied; got != 2 {
		t.Fatalf("setup: applied rose by %d", got)
	}
	_, _, _, retried := RetryRefused(resp(400), nil, []byte("x"), run2.Refusal(kv, func([]byte) (*http.Response, error) { return resp(200), nil }))
	if !retried {
		t.Fatal("not retried")
	}
	run2.Settle(kv, 200)
	if got := Stats().Applied - t0.Applied; got != 0 {
		t.Fatalf("after RetryRefused and Settle, applied rose by %d, want 0 (retracted twice?)", got)
	}
}
