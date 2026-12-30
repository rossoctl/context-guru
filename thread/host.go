package thread

import (
	"fmt"
	"strings"

	"github.com/rossoctl/context-guru/agent/claudecode"
)

// AgentHeader is the request header Claude Code names a subagent's thread with. The rule lives
// in agent/claudecode (its AgentID function); the name stays here for existing callers.
const AgentHeader = claudecode.AgentHeader

// HeaderAgentID is the one parser of an agent id's form. agent.Identify calls it with the Claude Code
// header value (claudecode.AgentID), so the Client's AgentID is already checked. It turns a raw AgentHeader value into the agentID that Resolve and ResolveSession
// take. It trims the value. It gives "" when the header is absent, and also when ValidHeaderID
// refuses it: a header that is present but unusable falls back to prefix continuity. It must not
// become a key, and it must not merge the request into another thread. ok is false only for that
// refused value, so a host can log it.
func HeaderAgentID(v string) (id string, ok bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", true
	}
	if !ValidHeaderID(v) {
		return "", false
	}
	return v, true
}

// ResolveSession is Resolve for a host: the one rule the proxy and every embedding host share
// (#1247). Use it to build apply.Opts.ThreadOf.
//
//   - The scope is tenant + "\x00" + session, as the proxy keys it.
//   - An empty session gives the session itself (Primary, SourceSession), whatever the header
//     says. apply leaves Trace.Session empty when it returns before it resolves the session, so
//     a host that calls this again with Trace.Session gets the primary thread, as the proxy does.
//   - It fails open. A panic gives the session itself, and err describes the panic, so the
//     host can log it. The result is always usable; err never means "drop the request".
//
// agentID is HeaderAgentID's result. body and agentCompaction are as for Resolve: pass the
// request as the agent sent it, and agent.IsClientCompaction of that same Client and body (the mark, then the prompt match).
func (t *Tracker) ResolveSession(tenant, session, agentID string, body []byte, agentCompaction bool) (res Result, err error) {
	return t.ResolveSessionFacts(tenant, session, agentID, body, agentCompaction, ClientFacts{})
}

// ResolveSessionFacts is ResolveSession with the client facts of the request (ClientFacts). A host
// that holds an agent.Client passes ClientFacts{MarksSubagents: cl.MarksSubagents()}. ResolveSession
// is the same call with the zero ClientFacts, so a host that does not pass them keeps the rules
// that held before the facts existed.
func (t *Tracker) ResolveSessionFacts(tenant, session, agentID string, body []byte, agentCompaction bool, facts ClientFacts) (res Result, err error) {
	if session == "" {
		return Result{ID: Primary, Source: SourceSession}, nil
	}
	defer func() {
		if rec := recover(); rec != nil {
			res, err = Result{ID: Primary, Source: SourceSession}, fmt.Errorf("thread: recovered from panic: %v", rec)
		}
	}()
	return t.ResolveFacts(tenant+"\x00"+session, agentID, body, agentCompaction, facts), nil
}

// SplitScope is ResolveSession's own join, in reverse: given a scope WithOnEvict reported for a
// session ResolveSession was called on, it recovers the tenant and the plain session
// ResolveSession was given. A host's WithOnEvict callback uses this to key its own per-session
// state (for example accountant/events.Emitter.ForgetThread, keyed on the plain session) the same
// way ResolveSession's caller does, without the host re-deriving the join this package already
// owns (#1827 review, round 1: the un-split scope is not the host's own session id).
func SplitScope(scope string) (tenant, session string) {
	tenant, session, _ = strings.Cut(scope, "\x00")
	return tenant, session
}
