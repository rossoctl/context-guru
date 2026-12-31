package thread

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// conv builds an Anthropic-dialect body from a list of message texts. Even indexes are user
// turns, odd ones assistant turns; the LAST message carries the cache breakpoint, which is
// where Claude Code puts it, so it moves on every turn.
func conv(texts ...string) []byte {
	msgs := make([]any, len(texts))
	for i, t := range texts {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		block := map[string]any{"type": "text", "text": t}
		if i == len(texts)-1 {
			block["cache_control"] = map[string]any{"type": "ephemeral"}
		}
		msgs[i] = map[string]any{"role": role, "content": []any{block}}
	}
	b, _ := json.Marshal(map[string]any{"model": "claude-sonnet-5", "system": "sys", "messages": msgs})
	return b
}

func testTracker() *Tracker {
	t := New()
	at := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	t.now = func() time.Time { at = at.Add(time.Second); return at }
	return t
}

func TestKeyOfThePrimaryThreadIsTheSession(t *testing.T) {
	if got := Key("s1", Primary); got != "s1" {
		t.Fatalf("Key(s1, primary) = %q, want the session itself", got)
	}
	if Key("s1", "a:x") == "s1" {
		t.Fatal("a subagent thread keys like the session")
	}
}

// The fingerprint must not change for the edits an agent makes in place without starting a new
// thread, or the main thread would split into a new thread on every turn.
func TestFingerprintIgnoresWhatAnAgentRewritesInPlace(t *testing.T) {
	base := `{"messages":[
	  {"role":"user","content":[{"type":"text","text":"go"}]},
	  {"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"S1"},
	    {"type":"tool_use","id":"tu_1","name":"Bash","input":{"command":"ls"}}]},
	  {"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"a b c"}]}]}`
	edited := `{"messages":[
	  {"role":"user","content":[{"type":"text","text":"go","cache_control":{"type":"ephemeral"}}]},
	  {"role":"assistant","content":[{"type":"thinking","thinking":"other","signature":"S2"},
	    {"type":"tool_use","id":"tu_1","name":"Bash","input":{"command":"ls"}}]},
	  {"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"[Old tool result content cleared]"}]}]}`
	a, okA := Fingerprint([]byte(base))
	b, okB := Fingerprint([]byte(edited))
	if !okA || !okB || len(a) != 3 || len(b) != 3 {
		t.Fatalf("fingerprints not computed: %v %v %d %d", okA, okB, len(a), len(b))
	}
	if a[2] != b[2] {
		t.Error("cache_control, thinking or a cleared tool result changed the fingerprint")
	}
	// Positive control: a real change to the conversation DOES change it.
	changed := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"stop"}]}]}`)
	c, _ := Fingerprint(changed)
	if c[0] == a[0] {
		t.Error("a different first message has the same fingerprint")
	}
}

// #426's real second cause (confirmed against a real request-pair capture, not a hypothesis):
// Claude Code sends the NEWEST user turn's content as a one-element block array, carrying the
// cache_control breakpoint. Once a later turn displaces it, it resends the SAME message as a
// plain string. The provider normalizes both to one text block and its cache still hits — this
// package must agree, or every second request of a new turn splits the thread.
func TestFingerprintTreatsAStringAndAOneTextBlockArrayAsTheSameContent(t *testing.T) {
	tr := testTracker()
	turn1 := []byte(`{"tools":[{"name":"Bash","input_schema":{"type":"object"}}],"messages":[` +
		`{"role":"user","content":[{"type":"text","text":"fix the bug","cache_control":{"type":"ephemeral"}}]}]}`)
	if id := tr.Resolve("t\x00s", "", turn1, false).ID; id != Primary {
		t.Fatalf("precondition: turn 1 got %q, want primary", id)
	}
	// Turn 2's first request: the same first message, now a plain string (no longer the
	// newest turn, so no cache_control to carry), plus the real new turn's own messages.
	turn2 := []byte(`{"tools":[{"name":"Bash","input_schema":{"type":"object"}}],"messages":[` +
		`{"role":"user","content":"fix the bug"},` +
		`{"role":"assistant","content":[{"type":"text","text":"done"}]},` +
		`{"role":"user","content":[{"type":"text","text":"now add tests",` +
		`"cache_control":{"type":"ephemeral"}}]}]}`)
	if id := tr.Resolve("t\x00s", "", turn2, false).ID; id != Primary {
		t.Fatalf("turn 2 got %q, want primary (the string/array content difference split the thread)", id)
	}
	// Positive control, at the Fingerprint level: the string and array forms of a DIFFERENT
	// text must still differ.
	asString, _ := Fingerprint([]byte(`{"messages":[{"role":"user","content":"go"}]}`))
	asArray, _ := Fingerprint([]byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"go"}]}]}`))
	otherString, _ := Fingerprint([]byte(`{"messages":[{"role":"user","content":"stop"}]}`))
	if asString[0] != asArray[0] {
		t.Error("a string and its equivalent one-text-block array must hash the same")
	}
	if asString[0] == otherString[0] {
		t.Error("the equivalence swallowed a real content difference")
	}
}

func TestFingerprintHasNoMessageListToMatch(t *testing.T) {
	for name, body := range map[string]string{
		"server-held history": `{"previous_response_id":"resp_1","input":[{"role":"user","content":"hi"}]}`,
		"no messages":         `{"model":"m"}`,
		"not json":            `garbage`,
		"empty list":          `{"messages":[]}`,
	} {
		if _, ok := Fingerprint([]byte(body)); ok {
			t.Errorf("%s: fingerprint reported a message list", name)
		}
	}
}

// Test 2 and 4 of the issue, at the source: a subagent interleaved with the main thread gets its
// own thread, and the main thread keeps the primary id — with the header and without it.
func TestSubagentGetsItsOwnThreadWithAndWithoutTheHeader(t *testing.T) {
	type req struct {
		agent string
		body  []byte
	}
	reqs := []req{
		{"", conv("fix the bug")},
		{"", conv("fix the bug", "spawning", "task result pending")},
		{"agentS", conv("investigate file x")},
		{"agentS", conv("investigate file x", "reading", "contents")},
		{"", conv("fix the bug", "spawning", "task result pending", "waiting", "still waiting")},
		{"agentS", conv("investigate file x", "reading", "contents", "done", "ok")},
		{"", conv("fix the bug", "spawning", "task result pending", "waiting", "still waiting", "x", "y")},
	}
	run := func(useHeader bool) []string {
		tr := testTracker()
		var ids []string
		for _, r := range reqs {
			agent := ""
			if useHeader {
				agent = r.agent
			}
			ids = append(ids, tr.Resolve("t\x00s", agent, r.body, false).ID)
		}
		return ids
	}
	withHeader, without := run(true), run(false)
	for i, r := range reqs {
		if (r.agent == "") != (withHeader[i] == Primary) {
			t.Errorf("header path, request %d (agent %q): thread %q", i, r.agent, withHeader[i])
		}
		if (r.agent == "") != (without[i] == Primary) {
			t.Errorf("fallback path, request %d (agent %q): thread %q", i, r.agent, without[i])
		}
	}
	// The same GROUPING on both paths: every subagent request in one thread, which is not the
	// main thread. The ids differ (a header id against a fingerprint id); the partition must not.
	if partition(withHeader) != partition(without) {
		t.Errorf("grouping differs:\n header:   %v\n fallback: %v", withHeader, without)
	}
}

// partition renders a list of ids as the shape of the grouping, independent of the names.
func partition(ids []string) string {
	names := map[string]int{}
	out := ""
	for _, id := range ids {
		if _, ok := names[id]; !ok {
			names[id] = len(names)
		}
		out += fmt.Sprint(names[id], ",")
	}
	return out
}

// Test 3: a fork copies its parent's full context and then diverges. It must get its own
// thread, and the parent must keep its own, whichever of the two speaks first after the fork.
func TestForkGetsItsOwnThread(t *testing.T) {
	parent := []string{"task", "a1", "u2", "a2", "u3"}
	for _, forkFirst := range []bool{true, false} {
		for _, useHeader := range []bool{true, false} {
			tr := testTracker()
			name := fmt.Sprintf("forkFirst=%v header=%v", forkFirst, useHeader)
			tr.Resolve("t\x00s", "", conv(parent...), false)
			forkAgent := ""
			if useHeader {
				forkAgent = "fork1"
			}
			parentNext := conv(append(parent, "a3", "u4")...)
			forkNext := conv(append(parent, "fork-a", "fork-u")...)
			var pid, fid string
			if forkFirst {
				fid = tr.Resolve("t\x00s", forkAgent, forkNext, false).ID
				pid = tr.Resolve("t\x00s", "", parentNext, false).ID
			} else {
				pid = tr.Resolve("t\x00s", "", parentNext, false).ID
				fid = tr.Resolve("t\x00s", forkAgent, forkNext, false).ID
			}
			if pid == fid {
				t.Errorf("%s: fork and parent share thread %q", name, pid)
			}
			// Both keep their own thread on their next turn.
			pid2 := tr.Resolve("t\x00s", "", conv(append(parent, "a3", "u4", "a4", "u5")...), false).ID
			fid2 := tr.Resolve("t\x00s", forkAgent, conv(append(parent, "fork-a", "fork-u", "fa2", "fu2")...), false).ID
			if pid2 != pid || fid2 != fid {
				t.Errorf("%s: threads did not hold: parent %q->%q fork %q->%q", name, pid, pid2, fid, fid2)
			}
			if useHeader && !forkFirst && pid != Primary {
				t.Errorf("%s: the parent lost the primary id: %q", name, pid)
			}
		}
	}
}

// A subagent that speaks first (after a restart, say) must not take the primary id from the main
// thread, which never carries a header.
func TestHeaderThreadsDoNotTakeThePrimaryID(t *testing.T) {
	tr := testTracker()
	if id := tr.Resolve("t\x00s", "agentS", conv("sub task"), false).ID; id != "a:agentS" {
		t.Fatalf("subagent thread = %q", id)
	}
	if id := tr.Resolve("t\x00s", "", conv("main task"), false).ID; id != Primary {
		t.Fatalf("main thread after a subagent spoke first = %q, want primary", id)
	}
}

// The agent's own compaction ends one prefix of a thread. The next request starts from a summary,
// matches nothing, and must still be the same thread — or its miss reads as a cold start of a new
// thread instead of the prefix change it is, and its keep-alive entry is orphaned.
func TestTheRequestAfterAnAgentCompactionKeepsItsThread(t *testing.T) {
	tr := testTracker()
	tr.Resolve("t\x00s", "", conv("task", "a1", "u2"), false)
	tr.Resolve("t\x00s", "agentS", conv("sub"), false)
	if id := tr.Resolve("t\x00s", "", conv("task", "a1", "u2", "summarize this conversation"), true).ID; id != Primary {
		t.Fatalf("compaction request thread = %q", id)
	}
	if id := tr.Resolve("t\x00s", "", conv("summary of everything", "continue"), false).ID; id != Primary {
		t.Fatalf("post-compaction request thread = %q, want the compacted thread's id", id)
	}
	// Control: WITHOUT the compaction mark, the same request is a new thread. Otherwise the
	// assertion above would pass for a reason that has nothing to do with compaction.
	tr2 := testTracker()
	tr2.Resolve("t\x00s", "", conv("task", "a1", "u2"), false)
	if id := tr2.Resolve("t\x00s", "", conv("summary of everything", "continue"), false).ID; id == Primary {
		t.Fatal("control: an unrelated request joined the primary thread")
	}
}

// #947: only the request that takes over a compacting thread's id is marked AfterCompaction. The
// compaction request itself, the turns before it, a subagent and the turn after are not.
func TestOnlyTheRequestAfterACompactionIsMarked(t *testing.T) {
	tr := testTracker()
	steps := []struct {
		agent string
		body  []byte
		comp  bool
		want  bool
	}{
		{"", conv("task", "a1", "u2"), false, false},
		{"agentS", conv("sub"), false, false},
		{"", conv("task", "a1", "u2", "summarize this conversation"), true, false},
		{"", conv("summary of everything", "continue"), false, true},
		{"", conv("summary of everything", "continue", "a3", "u4"), false, false},
	}
	for i, s := range steps {
		if got := tr.Resolve("t\x00s", s.agent, s.body, s.comp).AfterCompaction; got != s.want {
			t.Fatalf("step %d: AfterCompaction = %v, want %v", i, got, s.want)
		}
	}
	// Control: the same unrelated request with no compaction before it is a new thread, not marked.
	tr2 := testTracker()
	tr2.Resolve("t\x00s", "", conv("task", "a1", "u2"), false)
	if tr2.Resolve("t\x00s", "", conv("summary of everything", "continue"), false).AfterCompaction {
		t.Fatal("control: a new thread with no compaction before it was marked")
	}
}

// #947 review: Claude Code's tool-less classifier thread can be marked compacting by mistake, when the
// transcript it sends quotes the compaction prompt. Its next request matches no prefix and takes over
// that thread's id. That is not the request after a client compaction, so it must not be marked.
func TestAToolLessAuxiliaryThreadAfterACompactionIsNotMarked(t *testing.T) {
	tr := testTracker()
	tr.Resolve("t\x00s", "", ccBody(true, ccTurn{"user", []string{"fix the bug"}}), false)
	first := tr.Resolve("t\x00s", "", ccBody(false, ccTurn{"user", []string{"<transcript> ... Your task is to create a detailed summary of the conversation so far ..."}}), true)
	if first.ID == Primary {
		t.Fatal("precondition: the classifier took the main thread's id")
	}
	next := tr.Resolve("t\x00s", "", ccBody(false, ccTurn{"user", []string{"<transcript> a later, different transcript"}}), false)
	if next.ID != first.ID {
		t.Fatalf("precondition: the next classifier request got %q, want the classifier thread %q", next.ID, first.ID)
	}
	if next.AfterCompaction {
		t.Fatal("the classifier's next request is marked as the request after a client compaction")
	}
}

// A client that never declares tools keeps its first thread as the primary. Its compaction is still
// reported: the successor of the primary thread is the main agent.
func TestAToolLessClientsCompactionIsMarked(t *testing.T) {
	tr := testTracker()
	tr.Resolve("t\x00s", "", conv("task", "a1", "u2"), false)
	tr.Resolve("t\x00s", "", conv("task", "a1", "u2", "summarize this conversation"), true)
	if r := tr.Resolve("t\x00s", "", conv("summary of everything", "continue"), false); r.ID != Primary || !r.AfterCompaction {
		t.Fatalf("post-compaction request = %+v, want the primary thread, marked", r)
	}
}

// Test 7 at the source: the OpenAI chat and Responses dialects group the same way.
func TestOpenAIAndResponsesDialectsGroupByPrefix(t *testing.T) {
	chat := func(n int, first string) []byte {
		msgs := []any{map[string]any{"role": "system", "content": "sys"}}
		for i := 0; i < n; i++ {
			if i == 0 {
				msgs = append(msgs, map[string]any{"role": "user", "content": first})
				continue
			}
			msgs = append(msgs,
				map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": fmt.Sprint("c", first, i), "type": "function"}}},
				map[string]any{"role": "tool", "tool_call_id": fmt.Sprint("c", first, i), "content": "out"})
		}
		b, _ := json.Marshal(map[string]any{"model": "gpt-5", "messages": msgs})
		return b
	}
	responses := func(n int, first string) []byte {
		items := []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": first}}}}
		for i := 1; i < n; i++ {
			items = append(items,
				map[string]any{"type": "reasoning", "encrypted_content": fmt.Sprint("enc", i)},
				map[string]any{"type": "function_call", "call_id": fmt.Sprint("c", first, i), "name": "shell"},
				map[string]any{"type": "function_call_output", "call_id": fmt.Sprint("c", first, i), "output": "out"})
		}
		b, _ := json.Marshal(map[string]any{"model": "gpt-5", "input": items})
		return b
	}
	for name, mk := range map[string]func(int, string) []byte{"chat": chat, "responses": responses} {
		tr := testTracker()
		ids := []string{
			tr.Resolve("t\x00s", "", mk(1, "main"), false).ID,
			tr.Resolve("t\x00s", "", mk(2, "main"), false).ID,
			tr.Resolve("t\x00s", "", mk(1, "sub"), false).ID,
			tr.Resolve("t\x00s", "", mk(3, "main"), false).ID,
			tr.Resolve("t\x00s", "", mk(2, "sub"), false).ID,
		}
		if want := "0,0,1,0,1,"; partition(ids) != want {
			t.Errorf("%s: grouping %v (%s), want %s", name, ids, partition(ids), want)
		}
		if ids[0] != Primary {
			t.Errorf("%s: the first thread is %q, not primary", name, ids[0])
		}
	}
}

// Test 5's tracker half: a request with no usable message list falls back to the session, and
// leaves no state that could merge later requests.
func TestNoMessageListFallsBackToTheSession(t *testing.T) {
	tr := testTracker()
	r := tr.Resolve("t\x00s", "", []byte(`{"previous_response_id":"r1","input":"hi"}`), false)
	if r.ID != Primary || r.Source != SourceSession {
		t.Fatalf("got %+v, want the session", r)
	}
	var nilTracker *Tracker
	if r := nilTracker.Resolve("t\x00s", "x", conv("a"), false); r.ID != Primary {
		t.Fatalf("nil tracker gave %+v", r)
	}
}

func TestValidHeaderID(t *testing.T) {
	for v, want := range map[string]bool{
		"a9b99ca1f8284c823": true, "agent_1.x:y-z": true, "researcher@session-ab47f1d6": true,
		"": false, "has space": false, "new\nline": false, "nul\x00": false,
		string(make([]byte, maxHeaderID+1)): false,
	} {
		if got := ValidHeaderID(v); got != want {
			t.Errorf("ValidHeaderID(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestDisagreementIsReportedWhenTheHeaderNamesAKnownThread(t *testing.T) {
	tr := testTracker()
	tr.Resolve("t\x00s", "", conv("main"), false)
	tr.Resolve("t\x00s", "agentS", conv("sub"), false)
	// The header says agentS, but the message list continues the main thread.
	r := tr.Resolve("t\x00s", "agentS", conv("main", "a", "u"), false)
	if r.ID != "a:agentS" || !r.Disagree {
		t.Fatalf("got %+v, want the header's id with Disagree set", r)
	}
	// A NEW header thread that shares a prefix (a fork at creation) is not a disagreement.
	if r := tr.Resolve("t\x00s", "fork", conv("main", "a", "u", "b"), false); r.Disagree {
		t.Fatal("a fork's first request was reported as a disagreement")
	}
}

func TestThreadsPerSessionAreBounded(t *testing.T) {
	tr := testTracker()
	for i := 0; i < maxThreadsPerSession*3; i++ {
		tr.Resolve("t\x00s", "", conv(fmt.Sprint("aux ", i)), false)
	}
	if n := len(tr.sessions["t\x00s"].threads); n > maxThreadsPerSession {
		t.Fatalf("%d threads held, bound is %d", n, maxThreadsPerSession)
	}
}

// A new thread that is mostly an old conversation (a rewind, an edited turn) inherits that
// conversation, so its miss is not called a cold start. A genuinely new conversation (a
// subagent's task) does not, and neither does one that shares only a small leading part.
func TestANewThreadInheritsByContentMass(t *testing.T) {
	big := strings.Repeat("tool output line\n", 500)
	tr := testTracker()
	tr.Resolve("t\x00s", "", conv("task", big, "u2 "+big, "a2", "u3"), false)

	// Rewind: the user edits the latest turn. Everything before it is shared, and that is most
	// of the bytes.
	r := tr.Resolve("t\x00s", "", conv("task", big, "u2 "+big, "a2 EDITED"), false)
	if r.ID == Primary {
		t.Fatal("precondition: the rewind matched the primary thread by prefix, so the mass rule is not reached")
	}
	if from, ok := r.InheritsFrom(); !ok || from != Primary {
		t.Errorf("rewind: inherits (%q, %v), want the primary thread", from, ok)
	}
	// A subagent's first request shares nothing.
	if _, ok := tr.Resolve("t\x00s", "agentS", conv("investigate x"), false).InheritsFrom(); ok {
		t.Error("a subagent's first request inherited a thread")
	}
	// An edit right after the first message shares only that small first message.
	if r := tr.Resolve("t\x00s", "", conv("task", "different "+big, "u2"), false); r.Inherits != "" || r.inherits {
		t.Errorf("a request sharing a small prefix inherited %q", r.Inherits)
	}
	// Only a thread's FIRST request carries the mark: later turns are the thread's own.
	again := tr.Resolve("t\x00s", "", conv("task", big, "u2 "+big, "a2 EDITED", "next"), false)
	if _, ok := again.InheritsFrom(); ok {
		t.Error("the inherited thread's second request still carries the mark")
	}
}

// Codex 0.160 re-serializes its earlier reasoning items on `codex exec resume`, adding
// `"content": null`. Seen live on the Responses route (PR #426). The fingerprint skips reasoning
// items, which is what keeps a resumed Codex session on its thread; without that, every resume
// would start a new thread and its keep-alive entry would be orphaned.
func TestACodexResumeStaysOnItsThread(t *testing.T) {
	before := `{"model":"azure/gpt-5.6-luna","input":[
	  {"type":"message","role":"user","content":[{"type":"input_text","text":"task"}]},
	  {"type":"reasoning","summary":[],"encrypted_content":"ENC1"},
	  {"type":"function_call","call_id":"c1","name":"exec_command","arguments":"{}"},
	  {"type":"function_call_output","call_id":"c1","output":"ok"}]}`
	resumed := `{"model":"azure/gpt-5.6-luna","input":[
	  {"type":"message","role":"user","content":[{"type":"input_text","text":"task"}]},
	  {"type":"reasoning","summary":[],"content":null,"encrypted_content":"ENC1"},
	  {"type":"function_call","call_id":"c1","name":"exec_command","arguments":"{}"},
	  {"type":"function_call_output","call_id":"c1","output":"ok"},
	  {"type":"message","role":"user","content":[{"type":"input_text","text":"go on"}]}]}`
	tr := testTracker()
	tr.Resolve("t\x00s", "", []byte(before), false)
	if r := tr.Resolve("t\x00s", "", []byte(resumed), false); r.ID != Primary || r.Source != SourcePrefix {
		t.Fatalf("resumed Codex request got %+v, want the primary thread by prefix", r)
	}
}

// With two threads compacting at once, the post-compaction request inherits the MOST RECENT one:
// the agent sends it right after its own compaction request. Slice order would pick the older.
func TestTwoCompactingThreadsTheLaterOneIsTheSuccessor(t *testing.T) {
	tr := testTracker()
	tr.Resolve("t\x00s", "", conv("first conversation", "a", "u"), false)
	second := tr.Resolve("t\x00s", "", conv("second conversation", "a", "u"), false).ID
	if second == Primary {
		t.Fatal("precondition: the second conversation took the primary id")
	}
	// The primary (first in the slice) compacts first; the second thread compacts later.
	tr.Resolve("t\x00s", "", conv("first conversation", "a", "u", "summarize"), true)
	tr.Resolve("t\x00s", "", conv("second conversation", "a", "u", "summarize"), true)
	if id := tr.Resolve("t\x00s", "", conv("summary of the second", "go on"), false).ID; id != second {
		t.Fatalf("post-compaction request got %q, want %q, the thread that compacted last", id, second)
	}
}

// #426: a tool-less side request (Claude Code's title suggestion, quota check, end-of-turn note)
// shares the main thread's prefix and appends its OWN extra message. It must not move the main
// thread's recorded tail: the next real turn extends the ORIGINAL conversation, not the side
// request's, so if the tail moved, the real turn's prefix no longer matches it and the main
// thread wrongly splits into a new "p:" id instead of staying "".
func TestASideRequestDoesNotMoveTheMainThreadsTail(t *testing.T) {
	tr := testTracker()
	if id := tr.Resolve("t\x00s", "", withTools(conv("fix the bug")), false).ID; id != Primary {
		t.Fatalf("precondition: main agent's first turn got %q, want primary", id)
	}
	if id := tr.Resolve("t\x00s", "", withTools(conv("fix the bug", "a1", "u2")), false).ID; id != Primary {
		t.Fatalf("precondition: main agent's second turn got %q, want primary", id)
	}
	// A side request: same prefix as the main thread's last request, plus its own extra message,
	// no tools declared. It must get its OWN thread — never the main thread's id, which every
	// other structure keyed by that id (keep-alive, the prefix-ask stash, wait-cause state) is
	// still relying on reading exactly as the main thread's own traffic left it — and that
	// thread must say it inherits from the main thread.
	side := tr.Resolve("t\x00s", "", conv("fix the bug", "a1", "u2", "generate a title"), false)
	if side.ID == Primary || strings.HasPrefix(side.ID, "a:") {
		t.Fatalf("side request got %q, want its own thread, not the main thread's", side.ID)
	}
	if from, ok := side.InheritsFrom(); !ok || from != Primary {
		t.Fatalf("side request Inherits = %q, %v, want the main thread", from, ok)
	}
	// The real next turn extends the conversation BEFORE the side request, not the side
	// request's own tail, and must still be the main thread.
	if id := tr.Resolve("t\x00s", "", withTools(conv("fix the bug", "a1", "u2", "a3", "u4")), false).ID; id != Primary {
		t.Fatalf("main agent's third turn got %q, want primary (the side request split the thread)", id)
	}
}

// A side request's own thread must never take the primary id "" — Primary is reserved for the
// main agent, told by metadata (declaring tools), and a side request never does.
func TestASideRequestNeverTakesThePrimaryID(t *testing.T) {
	tr := testTracker()
	tr.Resolve("t\x00s", "", withTools(conv("fix the bug")), false)
	side := tr.Resolve("t\x00s", "", conv("fix the bug", "generate a title"), false)
	if side.ID == Primary {
		t.Fatal("a side request took the primary id")
	}
}

// Edge case: if the main agent itself ever sends one genuinely tool-less request — not a side
// request, but its own next turn, continued afterwards by a tools-declaring request — the
// tracker cannot tell the two apart by content alone (both are "tool-less, extends a
// tools-declaring thread's prefix"). It resolves the same way a side request does: its own new
// thread, chained to the main thread by Inherits. The REAL point of this test is that the chain
// does not break: the FOLLOWING tools-declaring request, which extends THIS tool-less request's
// own tail, continues THAT thread (the longest matching prefix), not a third, unrelated one, and
// not the stale main thread. Attribution (which reads Inherits) still sees one continuous
// conversation; it is only the literal "" label that does not survive.
func TestAGenuineToolLessMainTurnStillChainsForward(t *testing.T) {
	tr := testTracker()
	tr.Resolve("t\x00s", "", withTools(conv("fix the bug")), false)
	mid := tr.Resolve("t\x00s", "", conv("fix the bug", "a1", "u2"), false)
	if mid.ID == Primary {
		t.Fatal("precondition: the tool-less turn took the primary id (would mean no fix is needed)")
	}
	cont := tr.Resolve("t\x00s", "", withTools(conv("fix the bug", "a1", "u2", "a3", "u4")), false)
	if cont.ID != mid.ID {
		t.Fatalf("the next turn continued %q, want %q (the tool-less turn's own thread)", cont.ID, mid.ID)
	}
}

// A tool-less AGENT COMPACTION request is not a side request, even though it is tool-less and
// extends a tools-declaring thread's prefix exactly like one — its prompt tells the model not
// to call any tools, so it can arrive with no tools declared. It must still match the main
// thread and set its `compacting` flag, or the post-compaction request (which matches no
// prefix, by design — it starts from a summary) gets a brand-new id on every compaction instead
// of the main thread's.
func TestAToolLessAgentCompactionDoesNotSplitTheMainThread(t *testing.T) {
	tr := testTracker()
	tr.Resolve("t\x00s", "", withTools(conv("fix the bug")), false)
	tr.Resolve("t\x00s", "", withTools(conv("fix the bug", "a1", "u2")), false)
	// The compaction request: tool-less, extends the main thread's prefix, agentCompaction=true.
	compact := tr.Resolve("t\x00s", "", conv("fix the bug", "a1", "u2", "summarize this conversation"), true)
	if compact.ID != Primary {
		t.Fatalf("compaction request got %q, want primary", compact.ID)
	}
	// The post-compaction request starts from a summary: it matches no thread by prefix, and
	// must inherit the main thread's id via the `compacting` flag the request above set. It
	// declares tools, as Claude Code's does: it is the main agent's next turn.
	post := tr.Resolve("t\x00s", "", withTools(conv("summary of everything", "continue")), false)
	if post.ID != Primary {
		t.Fatalf("post-compaction request got %q, want primary (the compaction request's thread)", post.ID)
	}
}

// withTools adds a tools declaration, the metadata that marks the main agent.
func withTools(body []byte) []byte {
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	m["tools"] = []any{map[string]any{"name": "Bash", "input_schema": map[string]any{"type": "object"}}}
	b, _ := json.Marshal(m)
	return b
}

// The #426 review's live case: a tool-less auxiliary request (a title, Claude Code's security
// monitor) speaks before the main agent. The main agent, which declares tools, still gets "",
// and the auxiliary thread moves to its own id and stays there.
func TestTheMainAgentGetsThePrimaryEvenWhenAnAuxiliaryRequestComesFirst(t *testing.T) {
	tr := testTracker()
	if id := tr.Resolve("t\x00s", "", conv("generate a title"), false).ID; id != Primary {
		t.Fatalf("precondition: the first request did not take the primary (%q)", id)
	}
	if id := tr.Resolve("t\x00s", "", withTools(conv("fix the bug")), false).ID; id != Primary {
		t.Fatalf("main agent got %q, want the primary", id)
	}
	if id := tr.Resolve("t\x00s", "", withTools(conv("fix the bug", "a", "u")), false).ID; id != Primary {
		t.Fatalf("main agent's second turn got %q", id)
	}
	aux := tr.Resolve("t\x00s", "", conv("generate a title", "Title", "again"), false).ID
	if aux == Primary || !strings.HasPrefix(aux, "p:") {
		t.Fatalf("auxiliary thread's next request got %q, want its own p: id", aux)
	}
	// A client that never declares tools keeps its first thread as the primary, as before.
	tr2 := testTracker()
	tr2.Resolve("t\x00s", "", conv("chat"), false)
	tr2.Resolve("t\x00s", "", conv("other chat"), false)
	if id := tr2.Resolve("t\x00s", "", conv("chat", "a", "u"), false).ID; id != Primary {
		t.Fatalf("tool-less client: first thread got %q, want the primary", id)
	}
}

// ccTurn is one message in the shape Claude Code 2.1.296 sends: content blocks, and a role that
// may be "system" (it ends every request with a `<total_tokens>` system message).
type ccTurn struct {
	role   string
	blocks []string
}

func ccBody(tools bool, turns ...ccTurn) []byte {
	msgs := make([]any, len(turns))
	for i, t := range turns {
		blocks := make([]any, len(t.blocks))
		for j, b := range t.blocks {
			blocks[j] = map[string]any{"type": "text", "text": b}
		}
		msgs[i] = map[string]any{"role": t.role, "content": blocks}
	}
	m := map[string]any{"model": "claude-sonnet-5-5", "system": "sys", "messages": msgs}
	if tools {
		m["tools"] = []any{map[string]any{"name": "Read", "input_schema": map[string]any{"type": "object"}}}
	}
	b, _ := json.Marshal(m)
	return b
}

// #518, in the request shapes recorded from Claude Code 2.1.296. Its compaction request does
// NOT extend the main thread: it has the same messages as the turn before, with the prompt added
// as a second text block of the last user message, and the trailing system message still after
// it. Then a tool-less side request, then the next turn, which starts from the summary. The main
// thread must keep the primary id through all of it, or the status line, keep-alive and
// summarizer follow a thread that died at the compaction.
func TestAClaudeCodeCompactionKeepsTheMainThread(t *testing.T) {
	read := ccTurn{"user", []string{"read README.md"}}
	sys := ccTurn{"system", []string{"<total_tokens>15000000 tokens left</total_tokens>"}}
	answer := ccTurn{"assistant", []string{"it is a proxy"}}
	ask := ccTurn{"user", []string{"name 1 command"}}
	compactAsk := ccTurn{"user", []string{"name 1 command", "CRITICAL: Respond with TEXT ONLY. Your task is to create a detailed summary of this conversation."}}
	post := ccTurn{"user", []string{"This session is being continued from a previous conversation."}}

	run := func(agentCompaction bool) (compaction, side, next string) {
		tr := testTracker()
		if id := tr.Resolve("t\x00s", "", ccBody(true, read, sys), false).ID; id != Primary {
			t.Fatalf("precondition: first turn got %q", id)
		}
		if id := tr.Resolve("t\x00s", "", ccBody(true, read, sys, answer, ask, sys), false).ID; id != Primary {
			t.Fatalf("precondition: second turn got %q", id)
		}
		compaction = tr.Resolve("t\x00s", "", ccBody(true, read, sys, answer, compactAsk, sys), agentCompaction).ID
		side = tr.Resolve("t\x00s", "", ccBody(false, ccTurn{"user", []string{"a side task"}}), false).ID
		next = tr.Resolve("t\x00s", "", ccBody(true, post, sys), false).ID
		return
	}
	compaction, side, next := run(true)
	if compaction != Primary {
		t.Fatalf("compaction request got %q, want the main thread's id", compaction)
	}
	if side == Primary {
		t.Fatal("the tool-less side request after the compaction took the main thread's id")
	}
	if next != Primary {
		t.Fatalf("turn after the compaction got %q, want the main thread's id", next)
	}
	// Control: without the compaction mark, the request after the compaction splits the thread.
	// Otherwise the assertions above could pass for a reason that has nothing to do with
	// compaction. (The unmarked compaction request itself still joins the main thread: it repeats
	// the main thread's last request except its last two messages, see the rewritten-tail tests.)
	if _, _, next := run(false); next == Primary {
		t.Fatalf("control: the unmarked post-compaction request kept the main thread")
	}
}

// A compaction request that shares its leading messages with both the main thread and a
// tool-less side thread (a title request carries the main prefix plus its own message) belongs
// to the main thread, even when the side thread spoke last.
func TestACompactionPrefersTheThreadThatDeclaresTools(t *testing.T) {
	tr := testTracker()
	tr.Resolve("t\x00s", "", withTools(conv("fix the bug", "a1", "u2")), false)
	if id := tr.Resolve("t\x00s", "", conv("fix the bug", "a1", "u2", "a2", "write a title"), false).ID; id == Primary {
		t.Fatal("precondition: the side request took the main thread's id")
	}
	compact := withTools(conv("fix the bug", "a1", "u2 + Your task is to create a detailed summary of this conversation."))
	if id := tr.Resolve("t\x00s", "", compact, true).ID; id != Primary {
		t.Fatalf("compaction request got %q, want the main thread's id", id)
	}
}

// withModel sets the request's model.
func withModel(body []byte, model string) []byte {
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	m["model"] = model
	b, _ := json.Marshal(m)
	return b
}

// When two threads tie on shared messages and on tools, a compaction request joins the one on
// its own model, even when the other spoke last. Here a second conversation on another model,
// which shares only the first two messages, is the more recent.
func TestACompactionTieGoesToTheThreadOnTheSameModel(t *testing.T) {
	tr := testTracker()
	tr.Resolve("t\x00s", "", withModel(withTools(conv("task", "a1", "u2", "a2", "u3", "a3")), "opus"), false)
	if id := tr.Resolve("t\x00s", "", withModel(withTools(conv("task", "a1", "other", "b2", "v3", "b3")), "sonnet"), false).ID; id == Primary {
		t.Fatal("precondition: the second conversation took the main thread's id")
	}
	compact := withModel(withTools(conv("task", "a1", "u2 + Your task is to create a detailed summary of this conversation.")), "opus")
	if id := tr.Resolve("t\x00s", "", compact, true).ID; id != Primary {
		t.Fatalf("compaction request got %q, want the thread on its own model", id)
	}
}

// With two threads compacting at once, the post-compaction request takes the one on its own
// model, even when the other compacted later. Without a model match, the later one still wins
// (TestTwoCompactingThreadsTheLaterOneIsTheSuccessor).
func TestTwoCompactingThreadsTheSameModelIsTheSuccessor(t *testing.T) {
	tr := testTracker()
	tr.Resolve("t\x00s", "", withModel(withTools(conv("first conversation", "a", "u")), "opus"), false)
	second := tr.Resolve("t\x00s", "", withModel(withTools(conv("second conversation", "a", "u")), "sonnet"), false).ID
	if second == Primary {
		t.Fatal("precondition: the second conversation took the primary id")
	}
	tr.Resolve("t\x00s", "", withModel(withTools(conv("first conversation", "a", "u", "summarize")), "opus"), true)
	tr.Resolve("t\x00s", "", withModel(withTools(conv("second conversation", "a", "u", "summarize")), "sonnet"), true)
	if id := tr.Resolve("t\x00s", "", withModel(withTools(conv("summary of the first", "go on")), "opus"), false).ID; id != Primary {
		t.Fatalf("post-compaction request got %q, want the primary, the thread on its own model", id)
	}
}

// A model change does not split a thread: Opus plan mode plans on one model and works on another
// in the same conversation.
func TestAModelChangeKeepsTheThread(t *testing.T) {
	tr := testTracker()
	tr.Resolve("t\x00s", "", withModel(withTools(conv("plan the fix")), "opus"), false)
	if id := tr.Resolve("t\x00s", "", withModel(withTools(conv("plan the fix", "a1", "now do it")), "sonnet"), false).ID; id != Primary {
		t.Fatalf("the turn on another model got %q, want the main thread's id", id)
	}
}

// #518, seen live: at a turn start Claude Code changed the last user message, or dropped the
// trailing system message, instead of only appending. The request matches no thread by prefix,
// yet it is the main thread's next turn.
func TestARewrittenTailKeepsTheMainThread(t *testing.T) {
	read := ccTurn{"user", []string{"read README.md"}}
	sys := ccTurn{"system", []string{"<total_tokens>15000000 tokens left</total_tokens>"}}
	answer := ccTurn{"assistant", []string{"it is a proxy"}}
	ask := ccTurn{"user", []string{"name 1 command"}}
	for name, next := range map[string][]ccTurn{
		"last user message changed": {read, sys, answer, {"user", []string{"name 1 command", "a background task finished"}}, sys},
		"trailing system dropped":   {read, sys, answer, ask, {"assistant", []string{"done"}}, {"user", []string{"thanks"}}},
	} {
		t.Run(name, func(t *testing.T) {
			tr := testTracker()
			tr.Resolve("t\x00s", "", ccBody(true, read, sys), false)
			if id := tr.Resolve("t\x00s", "", ccBody(true, read, sys, answer, ask, sys), false).ID; id != Primary {
				t.Fatalf("precondition: second turn got %q", id)
			}
			if id := tr.Resolve("t\x00s", "", ccBody(true, next...), false).ID; id != Primary {
				t.Fatalf("rewritten turn got %q, want the main thread's id", id)
			}
		})
	}
	// Control: a header-less request that shares only the first message is a fork, not the same
	// conversation, and keeps its own thread — also against a thread so short that "all but the
	// last two messages" would be nothing.
	tr := testTracker()
	tr.Resolve("t\x00s", "", ccBody(true, read, sys), false)
	if id := tr.Resolve("t\x00s", "", ccBody(true, read, ccTurn{"assistant", []string{"another way"}}, ccTurn{"user", []string{"go"}}, sys), false).ID; id == Primary {
		t.Fatal("control: a fork that shares only the first message joined the main thread")
	}
}

// #518, seen live: Claude Code's auto-mode classifier sends the session transcript in one tool-less
// message. When the transcript quotes the compaction prompt, the classifier request is flagged as
// a compaction and its thread is marked compacting. A later main-agent request that matches no
// thread must not take that thread's id.
func TestAToolLessCompactingThreadDoesNotTakeTheMainAgent(t *testing.T) {
	tr := testTracker()
	tr.Resolve("t\x00s", "", ccBody(true, ccTurn{"user", []string{"fix the bug"}}), false)
	classifier := tr.Resolve("t\x00s", "", ccBody(false, ccTurn{"user", []string{"<transcript> ... Your task is to create a detailed summary of the conversation so far ..."}}), true).ID
	if classifier == Primary {
		t.Fatal("precondition: the classifier took the main thread's id")
	}
	if id := tr.Resolve("t\x00s", "", ccBody(true, ccTurn{"user", []string{"a new conversation"}}, ccTurn{"system", []string{"x"}}), false).ID; id == classifier {
		t.Fatalf("a main-agent request took the tool-less classifier thread %q", id)
	}
}

// texts builds n message texts m0..m(n-1).
func texts(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("m%d", i)
	}
	return out
}

func with(prefix []string, more ...string) []string {
	return append(append([]string{}, prefix...), more...)
}

// #519 review: a forked subagent names itself with the agent header and carries its parent's
// messages plus its own. A header-less main turn whose tail was rewritten shares as much with the
// fork as with the main thread, and must still stay on the main thread.
func TestARewrittenTailDoesNotJoinAHeaderThread(t *testing.T) {
	tr := testTracker()
	main := texts(10)
	tr.Resolve("t\x00s", "", withTools(conv(main...)), false)
	if id := tr.Resolve("t\x00s", "f1", withTools(conv(with(main, "directive")...)), false).ID; id != "a:f1" {
		t.Fatalf("precondition: fork got %q", id)
	}
	if id := tr.Resolve("t\x00s", "", withTools(conv(with(main[:9], "m9 rewritten", "x")...)), false).ID; id != Primary {
		t.Fatalf("main turn with a rewritten tail got %q, want the main thread's id", id)
	}
}

// The same for a compaction: it must not mark the fork compacting, or the post-compaction request
// takes the fork's id.
func TestACompactionDoesNotMarkAHeaderThread(t *testing.T) {
	tr := testTracker()
	main := texts(8)
	tr.Resolve("t\x00s", "", withTools(conv(main...)), false)
	tr.Resolve("t\x00s", "f1", withTools(conv(with(main, "directive")...)), false)
	if id := tr.Resolve("t\x00s", "", withTools(conv(with(main[:7], "m7 + the compaction prompt")...)), true).ID; id != Primary {
		t.Fatalf("compaction request got %q, want the main thread's id", id)
	}
	if id := tr.Resolve("t\x00s", "", withTools(conv("This session is being continued", "ok", "go")), false).ID; id != Primary {
		t.Fatalf("post-compaction request got %q, want the main thread's id", id)
	}
}

// The rewritten-tail rule is for the main agent only: a tool-less request that repeats the main
// thread's last request with a changed last message is a side request, not the main thread's turn.
func TestAToolLessRewrittenTailDoesNotJoinTheMainThread(t *testing.T) {
	tr := testTracker()
	main := texts(6)
	tr.Resolve("t\x00s", "", withTools(conv(main...)), false)
	if id := tr.Resolve("t\x00s", "", conv(with(main[:5], "a side task")...), false).ID; id == Primary {
		t.Fatal("a tool-less request joined the main thread through the rewritten-tail rule")
	}
}

// "All but the last one or two messages" is the bound: a request that shares all but three is not
// the same conversation, even when it shares more than half.
func TestARequestSharingAllButThreeMessagesIsANewThread(t *testing.T) {
	tr := testTracker()
	main := texts(8)
	tr.Resolve("t\x00s", "", withTools(conv(main...)), false)
	if id := tr.Resolve("t\x00s", "", withTools(conv(with(main[:5], "x5", "x6", "x7")...)), false).ID; id == Primary {
		t.Fatal("a request sharing 5 of 8 messages joined the main thread")
	}
}

// The "more than half" half of the rewritten-tail rule at its exact boundary (#610): a
// 4-message thread is the smallest where 2*lcp == n is reachable. A request sharing exactly 2
// messages PASSES the all-but-two half (2 >= 4-2) and must still be declined, because sharing
// half a conversation is not sharing a conversation. One message more — all but the last, a
// rewritten final message — joins, as the rule exists to let it.
func TestAShortThreadIsNotJoinedByARequestSharingExactlyHalf(t *testing.T) {
	tr := testTracker()
	main := texts(4)
	tr.Resolve("t\x00s", "", withTools(conv(main...)), false)
	if id := tr.Resolve("t\x00s", "", withTools(conv(with(main[:2], "x2", "x3")...)), false).ID; id == Primary {
		t.Fatal("a request sharing exactly half of a 4-message thread (2 >= n-2, but 2*lcp == n) " +
			"joined the main thread")
	}
	if id := tr.Resolve("t\x00s", "", withTools(conv(with(main[:3], "m3 rewritten")...)), false).ID; id != Primary {
		t.Fatalf("a request sharing all but the last message got %q, want the main thread's id", id)
	}
}

// convTail builds a conversation whose last message is a volatile system reminder that the next
// turn replaces, as Claude Code sends it: texts are the stable messages, reminder is the trailing
// message. It declares tools, as every real Claude Code main-agent request does.
func convTail(reminder string, texts ...string) []byte {
	msgs := make([]any, 0, len(texts)+1)
	for i, t := range texts {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, map[string]any{"role": role, "content": []any{map[string]any{"type": "text", "text": t}}})
	}
	msgs = append(msgs, map[string]any{"role": "system", "content": []any{map[string]any{"type": "text", "text": reminder, "cache_control": map[string]any{"type": "ephemeral"}}}})
	b, _ := json.Marshal(map[string]any{
		"model": "claude-sonnet-5", "system": "sys", "messages": msgs,
		"tools": []any{map[string]any{"name": "Bash", "input_schema": map[string]any{"type": "object"}}},
	})
	return b
}

// A replaced trailing system message (#519) keeps a growing conversation on one thread.
func TestAReplacedTrailingSystemReminderKeepsTheThread(t *testing.T) {
	tr := testTracker()
	var ids []string
	for n := 3; n <= 9; n += 2 { // a conversation growing by a user/assistant pair each turn
		texts := make([]string, n)
		for i := range texts {
			texts[i] = fmt.Sprintf("message %d", i)
		}
		ids = append(ids, tr.Resolve("s", "", convTail(fmt.Sprintf("reminder for turn %d", n), texts...), false).ID)
	}
	for i, id := range ids {
		if id != ids[0] {
			t.Fatalf("turn %d resolved to thread %q, the first turn to %q: a replaced trailing reminder split the conversation", i, id, ids[0])
		}
	}
}

// convTools is conv with a tools declaration, as every real Claude Code main-agent request has.
func convTools(texts ...string) []byte {
	var m map[string]any
	_ = json.Unmarshal(conv(texts...), &m)
	m["tools"] = []any{map[string]any{"name": "Bash", "input_schema": map[string]any{"type": "object"}}}
	b, _ := json.Marshal(m)
	return b
}

// Two conversations that only share their first message are two threads: a rewritten tail may
// replace the last message or two, but not everything after the first. (Tolerating only the last
// message, as #499 did, joins [hello hi] and [hello other x] into one thread.)
func TestTwoConversationsSharingOnlyTheFirstMessageStayTwoThreads(t *testing.T) {
	tr := testTracker()
	a := tr.Resolve("s", "", convTools("hello", "hi"), false)
	b := tr.Resolve("s", "", convTools("hello", "other", "x"), false)
	if a.ID == b.ID {
		t.Fatalf("conversations sharing only their first message share thread %q", a.ID)
	}
}

// Conversations that share nothing are separate threads.
func TestUnrelatedConversationsWithTrailingRemindersStayTwoThreads(t *testing.T) {
	tr := testTracker()
	a := tr.Resolve("s", "", convTail("r1", "alpha one", "alpha two", "alpha three"), false)
	b := tr.Resolve("s", "", convTail("r2", "beta one", "beta two", "beta three"), false)
	if a.ID == b.ID {
		t.Fatalf("two conversations that share no messages must not share a thread (both %q)", a.ID)
	}
}

// The "all but the last one or two" half at n-3 (#610), in the shape the rule exists for: a
// trailing reminder the next turn replaces. This request shares 4 of a 7-message thread — more
// than half (2*4 > 7), so the half-rule alone would join it — but one message MORE than the
// n-2 bound allows, so it must get a new thread. Unlike the unrelated test above, this request
// DOES reach rewrittenTailParent, so deleting the rule (or its n-2 half) fails here.
func TestARequestSharingAllButThreeMessagesOfAReminderThreadIsANewThread(t *testing.T) {
	tr := testTracker()
	stable := texts(6) // 7 messages with the trailing reminder
	tr.Resolve("s", "", convTail("reminder one", stable...), false)
	next := tr.Resolve("s", "", convTail("reminder two", with(stable[:4], "x4", "x5")...), false)
	if next.ID == Primary {
		t.Fatal("a request sharing 4 of 7 messages (more than half, but n-3) joined the main thread")
	}
}

// #708, replayed from the live session's own request log (hashes and key names only): the user quit
// Claude Code 2.1.303 and resumed the session with 2.1.309. The resumed request repeated every one
// of the 1,877 earlier messages and added three, and the provider's cache read the whole old prefix.
// One thing differed: 2.1.309 adds `output_config` to the system-role message it sends second,
// with the same content. That alone moved the main conversation off the primary id onto a new
// "p:" id, and the proxy lost the thread's state with it.
func TestAResumeByANewerClaudeCodeKeepsTheMainThread(t *testing.T) {
	const tools = `"tools":[{"name":"Bash","input_schema":{"type":"object"}}]`
	// One turn of the session as 2.1.303 sent it, then the same session resumed by 2.1.309.
	body := func(effort string, extra ...string) []byte {
		msgs := []string{
			`{"role":"user","content":[{"type":"text","text":"start"}]}`,
			`{"role":"system",` + effort + `"content":"# Environment"}`,
			`{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Bash","input":{"command":"ls"}}]}`,
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"a"}]}`,
			`{"role":"assistant","content":[{"type":"text","text":"done"}]}`,
		}
		msgs = append(msgs, extra...)
		return []byte(`{"model":"claude-opus-5-5",` + tools + `,"messages":[` + strings.Join(msgs, ",") + `]}`)
	}
	tr := testTracker()
	before := tr.Resolve("s", "", body(""), false)
	if before.ID != Primary {
		t.Fatalf("precondition: the main conversation got %q, want the primary id", before.ID)
	}
	resumed := tr.Resolve("s", "", body(`"output_config":{"effort":"medium"},`,
		`{"role":"user","content":"go on"}`,
		`{"role":"system","content":"<reminder>"}`), false)
	if resumed.ID != Primary {
		t.Fatalf("the resumed request got %q, want the primary id: a message-level output_config split the main thread", resumed.ID)
	}

	// Positive controls: the key is left out on the message object only. Inside a tool input it is
	// the agent's own data and still counts, and a real content change still counts.
	inInput := func(v string) []byte {
		return []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Bash","input":{"output_config":` + v + `}}]}]}`)
	}
	a, _ := Fingerprint(inInput(`"low"`))
	b, _ := Fingerprint(inInput(`"high"`))
	if a[0] == b[0] {
		t.Error("output_config inside a tool input was left out of the fingerprint")
	}
	c, _ := Fingerprint([]byte(`{"messages":[{"role":"system","output_config":{"effort":"medium"},"content":"# Environment"}]}`))
	d, _ := Fingerprint([]byte(`{"messages":[{"role":"system","output_config":{"effort":"medium"},"content":"# Other"}]}`))
	if c[0] == d[0] {
		t.Error("a content change on a message with output_config did not change the fingerprint")
	}
}

// evictLog is a WithOnEvict recorder: each call appends the (session, thread) pair it got.
type evictLog struct{ got []string }

func (l *evictLog) record(session, thread string) { l.got = append(l.got, session+"/"+thread) }

func TestOnEvictFiresWhenASessionsThreadsOverflow(t *testing.T) {
	var log evictLog
	tr := New(WithOnEvict(log.record))
	at := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	tr.now = func() time.Time { at = at.Add(time.Second); return at }

	var firstID string
	for i := 0; i < maxThreadsPerSession; i++ {
		res := tr.Resolve("s1", "", conv(fmt.Sprint("aux ", i)), false)
		if i == 0 {
			firstID = res.ID
		}
	}
	if len(log.got) != 0 {
		t.Fatalf("got %d evictions before the bound, want 0: %v", len(log.got), log.got)
	}

	// The session's OLDEST thread (its first request, "aux 0") goes to make room for the next one.
	tr.Resolve("s1", "", conv(fmt.Sprint("aux ", maxThreadsPerSession)), false)
	if len(log.got) != 1 {
		t.Fatalf("got %d evictions past the bound, want 1: %v", len(log.got), log.got)
	}
	if want := "s1/" + firstID; log.got[0] != want {
		t.Errorf("evicted %q, want %q (the oldest thread)", log.got[0], want)
	}
}

func TestOnEvictFiresForEveryThreadOfAStaleSession(t *testing.T) {
	var log evictLog
	tr := New(WithOnEvict(log.record))
	at := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	tr.now = func() time.Time { return at }

	tr.Resolve("s1", "", conv("task"), false)
	tr.Resolve("s1", "agentA", conv("investigate x"), false)

	at = at.Add(staleAfter + time.Second)
	tr.mu.Lock()
	tr.pruneLocked(at)
	tr.mu.Unlock()

	if len(log.got) != 2 {
		t.Fatalf("got %d evictions pruning a stale session, want 2 (one per thread): %v", len(log.got), log.got)
	}
	for _, got := range log.got {
		if !strings.HasPrefix(got, "s1/") {
			t.Errorf("eviction %q is not session s1's", got)
		}
	}
}

func TestOnEvictFiresForEveryThreadOnTheSessionMapWipe(t *testing.T) {
	var log evictLog
	tr := New(WithOnEvict(log.record))
	at := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	tr.now = func() time.Time { return at }

	tr.Resolve("s1", "", conv("task"), false)
	tr.Resolve("s2", "", conv("task"), false)

	tr.mu.Lock()
	for len(tr.sessions) < maxSessions {
		tr.sessions[fmt.Sprintf("filler-%d", len(tr.sessions))] = &sessionState{last: at}
	}
	log.got = nil
	tr.pruneLocked(at) // none of these sessions are stale; only the maxSessions wipe applies
	tr.mu.Unlock()

	if len(tr.sessions) != 0 {
		t.Fatalf("session map not wiped: %d sessions left", len(tr.sessions))
	}
	var sawS1, sawS2 bool
	for _, got := range log.got {
		sawS1 = sawS1 || got == "s1/"
		sawS2 = sawS2 || got == "s2/"
	}
	if !sawS1 || !sawS2 {
		t.Fatalf("the wipe did not report both real sessions' threads: %v", log.got)
	}
}

// TestIsPrefixThread checks the "p:" shape IsPrefixThread reports, and that it agrees with
// fingerprintID's own output (context-guru#1916: cgevents.ThreadKind relies on this function to
// tell a prefix-continuity thread apart from the primary thread and an agent-header thread).
func TestIsPrefixThread(t *testing.T) {
	cases := []struct {
		id   string
		want bool
	}{
		{Primary, false},
		{AgentThread("abc"), false},
		{fingerprintID(0x1234), true},
		{"p:aabbccddeeff", true},
		{"p:", true}, // the bare prefix alone still has the shape
	}
	for _, c := range cases {
		if got := IsPrefixThread(c.id); got != c.want {
			t.Errorf("IsPrefixThread(%q) = %v, want %v", c.id, got, c.want)
		}
	}
}
