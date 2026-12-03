package compactionpoint

import "sync"

// This file is the rule "a session that grows past the assumed point proves it wrong" (#1629).
//
// THE RULE. A request whose point is a ClaudeAssumed one gets the old table point for its model
// when its session's previous billed input (main thread) is above RaiseFactor x the assumed point,
// with no compaction in between. After that the session keeps the old point, also after the
// transcript shrinks.
//
// WHY A FACTOR. The point is in billed tokens. The client counts its own tokens, and one real
// session billed 1.186 times the client's count (see ClientToBilled). A client that compacts at
// its threshold can therefore bill a little above it. A factor of 1.25 covers that ratio and the
// growth of one turn. A session above it kept going, so the client's point is higher than assumed.
//
// STATE. Raised sessions are kept in memory, at most maxRaised. At the limit all are dropped. A
// dropped session is raised again by the rule on its next request when it is still above the
// limit, and else it returns to the assumed point, which is the safe direction. No state is
// written to the store. The key is a session id only: the host namespaces it by tenant.
// FALLBACK. No session id, an unknown figure or any other source gives the point unchanged.

// RaiseFactor is how far above the assumed point a session must go to prove it wrong.
const RaiseFactor = 1.25

// maxRaised bounds the in-memory set.
const maxRaised = 4096

var raised = struct {
	sync.Mutex
	m map[string]struct{}
}{m: map[string]struct{}{}}

// RaiseIfProvenWrong gives the point a request must use. p is the resolved point, session the
// request's session id and prevBilled the previous billed input of the session's main thread
// (0 = unknown). When the rule fires it gives the old table point for model and true.
func RaiseIfProvenWrong(p Point, model, session string, prevBilled int) (Point, bool) {
	if p.Source != ClaudeAssumed || p.Abs <= 0 || session == "" {
		return p, false
	}
	raised.Lock()
	defer raised.Unlock()
	_, was := raised.m[session]
	if !was {
		if prevBilled <= 0 || float64(prevBilled) <= RaiseFactor*float64(p.Abs) {
			return p, false
		}
		if len(raised.m) >= maxRaised {
			raised.m = map[string]struct{}{}
		}
		raised.m[session] = struct{}{}
	}
	return For(model), true
}

// forgetRaised empties the set. Tests only.
func forgetRaised() {
	raised.Lock()
	raised.m = map[string]struct{}{}
	raised.Unlock()
}
