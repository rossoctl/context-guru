package proxy

import (
	"context"
	"encoding/json"
	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/store"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/thread"
)

// stripFingerprint is ops as a host that sends no fingerprint reports them.
func stripFingerprint(ops []accountant.Operation) []accountant.Operation {
	out := append([]accountant.Operation(nil), ops...)
	for i := range out {
		out[i].BeforeHash, out[i].AfterHash, out[i].SetsTTL = 0, 0, ""
		out[i].InsertedHashes, out[i].RemovedHashes, out[i].RemovedSizes = nil, nil, nil
	}
	return out
}

type fpStep struct {
	client, fwd []byte
	ops         []accountant.Operation
	usage       Usage
}

// runSteps books the steps one after the other on one thread. fp false strips the fingerprint from every step.
func runSteps(t *testing.T, fp bool, steps []fpStep) []accountant.Result {
	t.Helper()
	st := newSavingsTracker()
	t0 := time.Unix(1_700_000_000, 0)
	var out []accountant.Result
	for i, s := range steps {
		ops := s.ops
		if !fp {
			ops = stripFingerprint(ops)
		}
		req := st.begin(accountant.RequestMeta{RequestID: "r" + strings.Repeat("x", i+1), Session: "s", Model: "m", At: t0.Add(time.Duration(i) * time.Minute)}, s.client)
		st.end(req, accountant.Thread{ID: "main"}, s.fwd, ops, accountant.EntryFacts{TTL: time.Hour, Lifetime: accountant.LifetimeExact})
		out = append(out, st.compute(req, s.usage))
	}
	return out
}

// fpMarked is a body with one message of three blocks, the cache mark on block at.
func fpMarked(at int) []byte {
	blocks := make([]string, 3)
	for i, txt := range []string{"one", "two", strings.Repeat("three ", 2000)} {
		m := ""
		if i == at {
			m = `,"cache_control":{"type":"ephemeral"}`
		}
		blocks[i] = `{"type":"text","text":"` + txt + `"` + m + `}`
	}
	return []byte(`{"model":"aws/claude-opus-5","system":[{"type":"text","text":"head","cache_control":{"type":"ephemeral"}}],` +
		`"messages":[{"role":"user","content":[` + strings.Join(blocks, ",") + `]}]}`)
}

func logRun(t *testing.T, name string, steps []fpStep) (with, without []accountant.Result) {
	t.Helper()
	with, without = runSteps(t, true, steps), runSteps(t, false, steps)
	for i := range with {
		t.Logf("%s step %d: with fp active=%d checks=%d | without fp active=%d checks=%d", name, i,
			with[i].ActiveOps, len(with[i].Checks), without[i].ActiveOps, len(without[i].Checks))
	}
	return with, without
}

func TestFPCarriedRelabelAfterAMarkMove(t *testing.T) {
	c1, c2 := fpMarked(0), fpMarked(1)
	f1, ops1 := relabelled(t, c1, thread.Primary)
	f2, _ := relabelled(t, c2, thread.Primary)
	for _, o := range ops1 {
		if o.SetsTTL != "1h" || o.BeforeHash == 0 || o.BeforeHash != o.AfterHash {
			t.Errorf("relabel %s: SetsTTL %q, hashes %x %x", o.ChangeID, o.SetsTTL, o.BeforeHash, o.AfterHash)
		}
	}
	for _, tc := range []struct {
		name       string
		fwd        []byte
		wantActive int
	}{
		{"the relabel stays: the forwarded mark still asks 1h", f2, 2},
		{"the relabel ends: the forwarded mark is gone", c2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			with, _ := logRun(t, tc.name, []fpStep{{c1, f1, ops1, Usage{CacheWrite: 3000, CacheWrite1h: 3000}}, {c2, tc.fwd, nil, Usage{CacheRead: 3000}}})
			if with[1].ActiveOps != tc.wantActive || len(with[1].Checks) != 0 {
				t.Errorf("active %d (want %d), checks %+v", with[1].ActiveOps, tc.wantActive, with[1].Checks)
			}
		})
	}
}

func fpMsgs(n int) []string {
	var m []string
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		m = append(m, mustMsg(role, strings.Repeat("m"+string(rune('a'+i))+" ", 300)))
	}
	return m
}

func fpSummary(t *testing.T) (cl1, fw1, cl2, fw2 []byte, op accountant.Operation) {
	t.Helper()
	m := fpMsgs(8)
	sum := mustMsg("user", "summary of the middle")
	cl1, fw1 = body(m[:6]...), body(m[0], sum, m[4], m[5])
	cl2, fw2 = body(m[:7]...), body(m[0], sum, m[4], m[5], m[6])
	n := len(m[1]) + len(m[2]) + len(m[3])
	op = accountant.Operation{Kind: accountant.KindRewrite, Operator: "context-guru.summarize", ChangeID: "cg:summarize:1:abc",
		At: accountant.Position{Section: accountant.SectionMessages, Index: 1}, SizeBefore: accountant.Size{Bytes: n}, SizeAfter: accountant.Size{Bytes: len(sum)},
		MessageSplice: &accountant.MessageSplice{At: 1, Removed: 3, Inserted: 1}}
	if !accwire.SetSpliceLists(&op, [][]byte{[]byte(m[1]), []byte(m[2]), []byte(m[3])}, [][]byte{[]byte(sum)}) {
		t.Fatal("lists")
	}
	return
}

func TestFPSummaryStopsExactly(t *testing.T) {
	cl1, fw1, cl2, fw2, op := fpSummary(t)
	u := Usage{FreshInput: 100, CacheWrite: 2000}
	ops := []accountant.Operation{op}
	t.Run("stopped", func(t *testing.T) {
		with, _ := logRun(t, "summary stopped", []fpStep{{cl1, fw1, ops, u}, {cl2, cl2, nil, u}})
		if with[1].ActiveOps != 0 || len(with[1].Checks) != 0 {
			t.Errorf("active %d, checks %+v", with[1].ActiveOps, with[1].Checks)
		}
	})
	t.Run("carried", func(t *testing.T) {
		with, _ := logRun(t, "summary carried", []fpStep{{cl1, fw1, ops, u}, {cl2, fw2, nil, u}})
		if with[1].ActiveOps != 1 || len(with[1].Checks) != 0 {
			t.Errorf("active %d, checks %+v", with[1].ActiveOps, with[1].Checks)
		}
	})
}

func TestFPRestoreInsertionEndsAndStaysExactly(t *testing.T) {
	m := fpMsgs(5)
	restored := mustMsg("user", "restored original "+strings.Repeat("x ", 300))
	cl1, fw1 := body(m[:3]...), body(m[0], m[1], restored, m[2])
	cl2, fw2 := body(m[:4]...), body(m[0], m[1], restored, m[2], m[3])
	op := accountant.Operation{Kind: accountant.KindRewrite, Operator: "context-guru.expand-restore", ChangeID: "cg:restore:id1",
		At: accountant.Position{Section: accountant.SectionMessages, Index: 2}, SizeAfter: accountant.Size{Bytes: len(restored)},
		MessageSplice: &accountant.MessageSplice{At: 2, Removed: 0, Inserted: 1}}
	if !accwire.SetSpliceLists(&op, nil, [][]byte{[]byte(restored)}) {
		t.Fatal("lists")
	}
	u := Usage{FreshInput: 100, CacheWrite: 2000}
	for _, tc := range []struct {
		name       string
		fwd        []byte
		wantActive int
	}{{"stays", fw2, 1}, {"ends", cl2, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			with, _ := logRun(t, "restore "+tc.name, []fpStep{{cl1, fw1, []accountant.Operation{op}, u}, {cl2, tc.fwd, nil, u}})
			if with[1].ActiveOps != tc.wantActive || len(with[1].Checks) != 0 {
				t.Errorf("active %d (want %d), checks %+v", with[1].ActiveOps, tc.wantActive, with[1].Checks)
			}
		})
	}
}

// Nothing is carried: the first request of each case books the same figures with and without the fingerprint.
func TestFPFirstRequestBooksTheSameFigures(t *testing.T) {
	c1 := fpMarked(0)
	f1, ops1 := relabelled(t, c1, thread.Primary)
	cl1, fw1, _, _, sop := fpSummary(t)
	big, nBig := msg("user", strings.Repeat("tool result ", 400))
	small, nSmall := msg("user", "[masked]")
	m0, _ := msg("user", "first")
	for name, st := range map[string]fpStep{
		"relabel": {c1, f1, ops1, Usage{CacheWrite: 3000, CacheWrite1h: 3000}},
		"summary": {cl1, fw1, []accountant.Operation{sop}, Usage{FreshInput: 100, CacheWrite: 2000}},
		"mask":    {body(m0, big), body(m0, small), []accountant.Operation{rewriteOp("cg:mask:a1", 1, nBig, nSmall)}, Usage{FreshInput: 10, CacheWrite: 300}},
	} {
		with, without := runSteps(t, true, []fpStep{st}), runSteps(t, false, []fpStep{st})
		a, _ := json.Marshal(with[0])
		b, _ := json.Marshal(without[0])
		if string(a) != string(b) {
			t.Errorf("%s: booked figures changed:\nwith    %s\nwithout %s", name, a, b)
		}
	}
}

func init() { accwire.SetFingerprints(true) }

// foldRun runs a body through apply with searchfold and, when oneHour is true, the 1-hour relabel. It returns the
// forwarded body and every operation the proxy would report (messages, and the envelope diff).
func foldRun(t *testing.T, client []byte, oneHour bool) ([]byte, []accountant.Operation) {
	t.Helper()
	cfg, err := config.LoadBytes([]byte("pipeline: [searchfold]\n"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := cfg.Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	res := apply.BodyOpts(context.Background(), p, store.NewMemory(store.Options{}), apply.Opts{
		Provider: bschemas.Anthropic, Body: client, Session: "s",
		ThreadOf:     func(string) thread.Result { return thread.Result{ID: thread.Primary, Source: thread.SourceHeader} },
		OneHourFirst: func(_, _, _ string, _ bool) bool { return oneHour },
	})
	fwd := res.Body
	if fwd == nil {
		fwd = client
	}
	return fwd, append(envelopeOps(client, fwd), res.Trace.Ops...)
}

// fpRg is search output with a repeated path prefix: searchfold folds it.
func fpRg(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString("internal/some/deep/package/file_with_a_long_name.go:" + strings.Repeat("1", 1+i%3) + ":match of the pattern\\n")
	}
	return b.String()
}

// fpFoldBody is a transcript whose message 2 holds 2 tool results that searchfold folds (2 operations on one
// message). The client's cache mark sits on tool result markAt of message 2.
func fpFoldBody(extraTurns, markAt int) []byte {
	tu := `{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"Bash","input":{"command":"rg x"}},{"type":"tool_use","id":"b","name":"Bash","input":{"command":"rg y"}}]}`
	mark := func(i int) string {
		if i == markAt {
			return `,"cache_control":{"type":"ephemeral"}`
		}
		return ""
	}
	tr := `{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"` + fpRg(60) + `"` + mark(0) + `},{"type":"tool_result","tool_use_id":"b","content":"` + fpRg(50) + `"` + mark(1) + `}]}`
	msgs := []string{`{"role":"user","content":"TASK: search"}`, tu, tr, `{"role":"assistant","content":[{"type":"text","text":"ok"}]}`}
	for i := 0; i < extraTurns; i++ {
		msgs = append(msgs, `{"role":"user","content":"more"}`, `{"role":"assistant","content":[{"type":"text","text":"done"}]}`)
	}
	msgs = append(msgs, `{"role":"user","content":"last"}`)
	return []byte(`{"model":"aws/claude-opus-5","system":[{"type":"text","text":"head","cache_control":{"type":"ephemeral"}}],"messages":[` + strings.Join(msgs, ",") + `]}`)
}

// The owner's live failure: a 1-hour relabel is carried (the next request does not repeat it) on a message that searchfold
// changed twice in one request, after the client moved its cache mark. With the fingerprint there is no check failure
// and the changes end or stay exactly.
func TestFPCarriedRelabelOnAMessageSearchfoldChangedTwice(t *testing.T) {
	c1, c2 := fpFoldBody(1, 0), fpFoldBody(2, 1)
	f1, ops1 := foldRun(t, c1, true)
	f2, ops2 := foldRun(t, c2, false)
	var onMsg2, relabel int
	for _, o := range ops1 {
		if o.At.Section == accountant.SectionMessages && o.At.Index == 2 {
			onMsg2++
			if o.BeforeHash == 0 || o.AfterHash == 0 {
				t.Errorf("op on the folded message has no hashes: %+v", o)
			}
			if o.SetsTTL == "1h" {
				relabel++
			}
		}
	}
	if onMsg2 < 3 || relabel != 1 {
		t.Fatalf("precondition: want 2 searchfold ops and a relabel on message 2, got %d ops, %d relabel: %+v", onMsg2, relabel, ops1)
	}
	u1, u2 := Usage{CacheWrite: 3000, CacheWrite1h: 3000}, Usage{CacheRead: 3000}
	steps := []fpStep{{c1, f1, ops1, u1}, {c2, f2, ops2, u2}}
	with, without := runSteps(t, true, steps), runSteps(t, false, steps)
	t.Logf("with fp: active %d checks %+v | without fp: active %d checks %+v", with[1].ActiveOps, with[1].Checks, without[1].ActiveOps, without[1].Checks)
	for i, r := range with {
		for _, c := range r.Checks {
			t.Errorf("request %d: check %s failed with the fingerprint: %s", i, c.Check, c.Detail)
		}
	}
}
