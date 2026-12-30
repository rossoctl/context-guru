package thread

import (
	"strings"
	"testing"
)

// #1906. A client that marks its subagents (agent.Client.MarksSubagents) sends an agent id on every
// subagent request. For it, a request with tools and no agent id is the main agent. When such a request
// matches no thread but continues the conversation of the thread that holds "", it takes "" and the
// old holder moves to a fingerprint id.

var marking = ClientFacts{MarksSubagents: true}

// long makes a message text of n bytes, so the shared prefix outweighs the changed tail (inheritMass).
func long(tag string, n int) string { return tag + strings.Repeat(tag, n/len(tag)) }

// base is a conversation of 6 long messages. A request that shares only its first 3 messages is not
// a rewritten tail of it (that rule needs all but the last 2), so it matches no thread.
func base() []string {
	return []string{long("A", 300), long("B", 300), long("C", 300), long("D", 300), long("E", 300), long("F", 300)}
}

// lostMain is a request with tools that continues base's first 3 messages and then goes its own way.
func lostMain(tail ...string) []byte {
	return withTools(conv(append([]string{base()[0], base()[1], base()[2]}, tail...)...))
}

func resolve(tr *Tracker, facts ClientFacts, agentID string, body []byte) Result {
	return tr.ResolveFacts("t\x00s", agentID, body, false, facts)
}

func TestAMarkedMainAgentTakesThePrimaryBackFromAHolderWithTools(t *testing.T) {
	tr := testTracker()
	if id := resolve(tr, marking, "", withTools(conv(base()...))).ID; id != Primary {
		t.Fatalf("precondition: the first request got %q", id)
	}
	res := resolve(tr, marking, "", lostMain("x1", "x2", "x3", "x4"))
	if res.ID != Primary {
		t.Fatalf("the main agent got %q, want the primary", res.ID)
	}
	if !strings.HasPrefix(res.Inherits, "p:") || res.Inherits == Primary {
		t.Fatalf("Inherits = %q, want the old holder's new p: id", res.Inherits)
	}
	// The old holder is on that p: id. Its own next request continues it, and does not take "" back.
	own := resolve(tr, marking, "", withTools(conv(append(base(), "a7", "u8")...)))
	if own.ID != res.Inherits {
		t.Fatalf("the old holder's next request got %q, want %q", own.ID, res.Inherits)
	}
	// The new main thread continues on "".
	next := resolve(tr, marking, "", lostMain("x1", "x2", "x3", "x4", "x5", "x6"))
	if next.ID != Primary {
		t.Fatalf("the main thread's next request got %q, want the primary", next.ID)
	}
}

func TestAClientThatDoesNotMarkItsSubagentsKeepsTodaysRule(t *testing.T) {
	tr := testTracker()
	resolve(tr, ClientFacts{}, "", withTools(conv(base()...)))
	res := resolve(tr, ClientFacts{}, "", lostMain("x1", "x2", "x3", "x4"))
	if res.ID == Primary || !strings.HasPrefix(res.ID, "p:") {
		t.Fatalf("an unmarked client got %q, want a p: id", res.ID)
	}
	if res.Inherits != Primary {
		t.Fatalf("Inherits = %q, want the holder %q", res.Inherits, Primary)
	}
	// Resolve is ResolveFacts with the zero facts.
	tr2 := testTracker()
	tr2.Resolve("t\x00s", "", withTools(conv(base()...)), false)
	if id := tr2.Resolve("t\x00s", "", lostMain("x1", "x2", "x3", "x4"), false).ID; id == Primary {
		t.Fatal("Resolve took the primary")
	}
}

func TestASubagentRequestNeverTakesThePrimaryInTheHandOver(t *testing.T) {
	tr := testTracker()
	resolve(tr, marking, "", withTools(conv(base()...)))
	res := resolve(tr, marking, "agent7", lostMain("x1", "x2", "x3", "x4"))
	if res.ID != AgentThread("agent7") {
		t.Fatalf("a subagent request got %q, want its agent thread", res.ID)
	}
	if id := resolve(tr, marking, "", withTools(conv(append(base(), "a7", "u8")...))).ID; id != Primary {
		t.Fatalf("the main thread lost the primary to a subagent: %q", id)
	}
}

func TestNoHandOverWhenTheRequestDoesNotInheritTheHolder(t *testing.T) {
	// 1. Nothing is shared: a new conversation.
	tr := testTracker()
	resolve(tr, marking, "", withTools(conv(base()...)))
	other := withTools(conv(long("Z", 300), long("Y", 300), long("X", 300)))
	if res := resolve(tr, marking, "", other); res.ID == Primary || res.Inherits != "" {
		t.Fatalf("an unrelated request got id %q, Inherits %q; want a p: id and no Inherits", res.ID, res.Inherits)
	}
	// 2. Another thread shares more with the request than the holder does.
	tr = testTracker()
	longD := long("Q", 300)
	resolve(tr, ClientFacts{}, "", withTools(conv(base()...))) // holder ""
	p1 := resolve(tr, ClientFacts{}, "", withTools(conv(base()[0], base()[1], base()[2], longD,
		"x1", "x2", "x3", "x4", "x5", "x6")))
	if p1.ID == Primary {
		t.Fatalf("precondition: the fork took the primary")
	}
	// This request shares A, B, C and Q with p1, but only A, B, C with the holder, and it matches
	// neither list as a prefix or as a rewritten tail.
	req := withTools(conv(base()[0], base()[1], base()[2], longD, "y1", "y2", "y3"))
	res := resolve(tr, marking, "", req)
	if res.ID == Primary {
		t.Fatal("the request took the primary, though it continues another thread")
	}
	if res.Inherits != p1.ID {
		t.Fatalf("Inherits = %q, want %q", res.Inherits, p1.ID)
	}
	// The holder kept its id.
	if id := resolve(tr, marking, "", withTools(conv(append(base(), "a7", "u8")...))).ID; id != Primary {
		t.Fatalf("the holder lost the primary: %q", id)
	}
}

// A request with no tools never takes the primary from a holder with tools, marked client or not.
func TestAToolLessRequestNeverTakesThePrimaryInTheHandOver(t *testing.T) {
	tr := testTracker()
	resolve(tr, marking, "", withTools(conv(base()...)))
	req := conv(base()[0], base()[1], base()[2], "x1", "x2", "x3", "x4")
	if res := resolve(tr, marking, "", req); res.ID == Primary {
		t.Fatal("a tool-less request took the primary")
	}
}

// The risk of #1906: a marking client with 2 main windows on one session id (a resume with no fork).
// Window A holds "". Window B shares the conversation up to a point and goes its own way.
//
// What the Inherits condition does NOT do: it does not stop the FIRST swap. B's first unmatched request
// continues the holder's conversation, so B takes "" and A moves to a p: id, once.
//
// What stops the rest: each window's next request extends its own last list, so prefix continuity
// pins A to its p: thread and B to "". The two windows do not swap on each request.
func TestTwoMainWindowsSwapThePrimaryOnceAndThenStay(t *testing.T) {
	windowA := func(n int) []byte {
		extra := []string{"a7", "u8", "a9", "u10", "a11", "u12"}[:n]
		return withTools(conv(append(base(), extra...)...))
	}
	windowB := func(n int) []byte {
		extra := []string{"b4", "c5", "b6", "c7", "b8", "c9", "b10", "c11"}[:n]
		return withTools(conv(append([]string{base()[0], base()[1], base()[2]}, extra...)...))
	}

	run := func(facts ClientFacts) (swaps int, last map[string]string) {
		tr := testTracker()
		last = map[string]string{}
		holder := ""
		note := func(w string, res Result) {
			last[w] = res.ID
			if w == "B" && res.ID == Primary && holder == "A" {
				holder = "B"
				swaps++
			} else if w == "A" && res.ID == Primary && holder == "B" {
				holder = "A"
				swaps++
			}
		}
		resolve(tr, facts, "", windowA(0))
		holder = "A"
		for n := 1; n <= 4; n++ {
			note("A", resolve(tr, facts, "", windowA(n)))
			note("B", resolve(tr, facts, "", windowB(n+1)))
		}
		return swaps, last
	}

	swaps, last := run(marking)
	if swaps != 1 {
		t.Fatalf("marking client: %d swaps of the primary, want exactly 1 (the first divergence)", swaps)
	}
	if last["B"] != Primary || last["A"] == Primary || !strings.HasPrefix(last["A"], "p:") {
		t.Fatalf("marking client: last ids = %v, want B on the primary and A on a p: id", last)
	}
	// Control: a client that does not mark its subagents never swaps (today's behavior).
	swaps, last = run(ClientFacts{})
	if swaps != 0 || last["A"] != Primary || last["B"] == Primary {
		t.Fatalf("unmarked client: swaps = %d, last = %v; want 0 swaps, A on the primary", swaps, last)
	}
}

// A main agent can re-key more than once in a session (#1906, round 1). After the first hand-over the
// old holder is OLDER than the new holder of "" and shares the same leading run with the next re-key
// request. The hand-over must still take "" on that tie. Each old holder keeps its own p: id.
func TestTheMainAgentTakesThePrimaryBackOnEveryReKey(t *testing.T) {
	for _, rekeys := range []int{1, 2, 3} {
		tr := testTracker()
		lists := [][]string{base()}
		resolve(tr, marking, "", withTools(conv(lists[0]...)))
		ids := []string{Primary} // the id each list's thread holds now
		for k := 1; k <= rekeys; k++ {
			tail := []string{"x" + string(rune('0'+k)) + "a", "x" + string(rune('0'+k)) + "b", "x" + string(rune('0'+k)) + "c", "x" + string(rune('0'+k)) + "d"}
			list := append([]string{base()[0], base()[1], base()[2]}, tail...)
			res := resolve(tr, marking, "", withTools(conv(list...)))
			if res.ID != Primary {
				t.Fatalf("%d re-keys: re-key %d got %q, want the primary", rekeys, k, res.ID)
			}
			lists = append(lists, list)
			ids = append(ids, Primary)
			// Every older list continues on its own thread; the new main thread continues on "".
			for i := range lists {
				lists[i] = append(append([]string{}, lists[i]...), "a-next", "u-next")
				got := resolve(tr, marking, "", withTools(conv(lists[i]...))).ID
				if i == k {
					if got != Primary {
						t.Fatalf("%d re-keys, after re-key %d: the main thread's next request got %q, want the primary", rekeys, k, got)
					}
					continue
				}
				if got == Primary || !strings.HasPrefix(got, "p:") {
					t.Fatalf("%d re-keys, after re-key %d: old holder %d got %q, want a p: id", rekeys, k, i, got)
				}
				if ids[i] != Primary && ids[i] != got {
					t.Fatalf("%d re-keys, after re-key %d: old holder %d moved from %q to %q", rekeys, k, i, ids[i], got)
				}
				ids[i] = got
			}
			seen := map[string]bool{}
			for i, id := range ids {
				if i != k && seen[id] {
					t.Fatalf("%d re-keys: two old holders share the id %q", rekeys, id)
				}
				seen[id] = true
			}
		}
	}
}

// The tie rule does not widen the hand-over: a thread that shares MORE than the holder still blocks it
// (TestNoHandOverWhenTheRequestDoesNotInheritTheHolder), and the unmarked client never takes it.
func TestAnUnmarkedClientNeverTakesThePrimaryOnASecondReKey(t *testing.T) {
	tr := testTracker()
	resolve(tr, ClientFacts{}, "", withTools(conv(base()...)))
	for k := 1; k <= 3; k++ {
		tail := []string{"x" + string(rune('0'+k)) + "a", "x" + string(rune('0'+k)) + "b", "x" + string(rune('0'+k)) + "c", "x" + string(rune('0'+k)) + "d"}
		if id := resolve(tr, ClientFacts{}, "", lostMain(tail...)).ID; id == Primary {
			t.Fatalf("re-key %d: an unmarked client took the primary", k)
		}
	}
}
