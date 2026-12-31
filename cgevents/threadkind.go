package cgevents

import (
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/thread"
)

// ExtraThreadKind is the host extra key (docs/events/events.md §6.12, context-guru#1916) a host
// declares with ThreadKindExtra and sets with ThreadKind: whether a record's thread is the main
// agent, an agent thread (a subagent or an agent-team teammate), or a thread this engine told
// apart by prefix continuity (a fork, a rewind or a side request). The wire name is
// "x.<service.name>.thread_kind" (events' own namespacing rule); the collector's curated views
// read it back by its bare key, "thread_kind" (deploy/events-collector/clickhouse's own x_str/
// x_num convention), so a query does not care which host's service name produced the row.
const ExtraThreadKind = "thread_kind"

// ThreadKindMain, ThreadKindAgent and ThreadKindPrefix are the 3 values ExtraThreadKind carries
// (context-guru#1916). They name the library's own 3 thread kinds (package thread's own doc
// comment): the session's first/primary thread, a thread the agent named with its own header,
// and a thread this engine told apart by prefix continuity alone.
const (
	ThreadKindMain   = "main"
	ThreadKindAgent  = "agent"
	ThreadKindPrefix = "prefix"
)

// threadKindValues is ExtraThreadKind's enum value list, in the order ThreadKindExtra declares
// them. Unexported: a package outside cgevents must not mutate this engine's own enum list at
// run time. Call ThreadKindValues() for a copy.
var threadKindValues = []string{ThreadKindMain, ThreadKindAgent, ThreadKindPrefix}

// ThreadKindValues returns a copy of ExtraThreadKind's enum value list, in the order
// ThreadKindExtra declares them. A host that builds its own events.Names.Enums (none does for an
// extra, since WithExtra carries its own Enum type, but a host's own documentation or test may
// still want the list) uses this function rather than repeating the 3 literals. The copy means a
// caller cannot change this engine's own enum list by mutating the returned slice.
func ThreadKindValues() []string {
	out := make([]string, len(threadKindValues))
	copy(out, threadKindValues)
	return out
}

// ThreadKindExtra is the events.Option that declares ExtraThreadKind as an Enum of
// ThreadKindValues (events.WithExtra, docs/events/events.md §6.12). Both hosts that emit this
// engine's cg.* facts call this exact function when they build their own Emitter -- this proxy's
// own proxyapp/eventsexport.Start, and Cortex's own equivalent -- so the extra's key and type have
// one home and cannot drift between the two hosts' own declarations.
func ThreadKindExtra() events.Option {
	return events.WithExtra(ExtraThreadKind, events.Enum(threadKindValues...))
}

// ThreadKind classifies id, A RAW THREAD ID THIS ENGINE'S OWN thread PACKAGE PRODUCED (thread.
// Resolve's own Result.ID: thread.Primary, a thread.AgentThread id, or a prefix id), into one of
// the 3 ExtraThreadKind values (context-guru#1916):
//
//   - "" (thread.Primary) or the literal "main" (accrec.ThreadID's own translation of it) give
//     ThreadKindMain, so a caller may pass either the raw id or the host's own "main"-translated
//     form with the same result;
//   - a thread.IsAgentThread id (the agent named it with its own header: a subagent or an
//     agent-team teammate) gives ThreadKindAgent;
//   - a thread.IsPrefixThread id (prefix continuity named it, with no header: a fork, a rewind,
//     or a side request) gives ThreadKindPrefix.
//
// Every id thread.Resolve can return is one of these 3 shapes, so a context-guru caller (this
// proxy, the bifrost adapter) never hits the default case below.
//
// A host whose thread ids are NOT one of these 3 shapes cannot classify its own thread from the id
// string alone and must not call this function for that purpose: Cortex's own subagent id is the
// bare `X-Claude-Code-Agent-Id` header value, with no "a:" prefix (context-guru#1916's research
// comment), so IsAgentThread(id) would read it as a prefix-named id (false) or, worse, collide
// with a real prefix id by accident. Such a host sets ExtraThreadKind directly from the facts it
// already holds (for Cortex: whether its own accounting thread came from a subagent id, or from
// its own plugin's prefix-matched Source) -- never through this function.
//
// ThreadKind returns "" for a shape it does not recognize (the Cortex case above, if this function
// were ever misapplied to it). "" is not a value WithExtra declares, so the accountant module's
// own encoder sends it as "other" on the wire (events.Enum's own doc comment), the same answer any
// other unrecognized value gets -- never main by default, which would misreport an unknown thread
// as the primary one.
func ThreadKind(id string) string {
	switch {
	case id == "" || id == "main":
		return ThreadKindMain
	case thread.IsAgentThread(id):
		return ThreadKindAgent
	case thread.IsPrefixThread(id):
		return ThreadKindPrefix
	default:
		return ""
	}
}

// ThreadKindExtraValue builds the single-key Extra map a host sets on an event it has already
// built, from id (the same raw thread id this engine's own thread package produced, as ThreadKind
// itself takes). This is the one shape each of the 4 call sites in proxy/eventsemit.go,
// proxy/accountant_wire.go and proxyapp/eventskeepalive.go needs
// (map[string]any{ExtraThreadKind: ThreadKind(id)}), so the literal has one home and the 4 sites
// cannot drift from each other.
func ThreadKindExtraValue(id string) map[string]any {
	return map[string]any{ExtraThreadKind: ThreadKind(id)}
}
