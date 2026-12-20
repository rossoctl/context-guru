// Package eventfacts builds the structural-event body-shape facts accountant#85's events schema
// (docs/events/events.md in the accountant repo) needs from one request/response body: the tool
// declarations (§6.5.2) and the message-shape breakdown (§6.5). Both Context Guru's own proxy
// (accrec, a thin wrapper over this package) and Cortex (which embeds the Context Guru engine as a
// plugin) call this code, so the two cannot drift against each other the way their own,
// independently-written copies once did.
//
// This package is a dependency-light leaf on purpose: Cortex's lite/envoy/cpex build profiles link
// its plugin WITHOUT the Context Guru engine, and must not gain a modernc.org/sqlite dependency
// through this package. It imports only schema, agent, github.com/tidwall/gjson,
// github.com/rossoctl/context-guru/toolnames and accountant/events -- never accrec, tooldefer,
// apply, components, or anything else engine-coupled. `go list -deps` on this package must never
// show modernc.org/sqlite.
package eventfacts

import (
	"strings"

	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/toolnames"
	"github.com/tidwall/gjson"
)

// This file builds §6.5.2 Tool declarations (docs/events/events.md): tools.decl is one list, one
// map per declaration in the CLIENT body, in order, then one map per declaration the forwarded
// body carries that the client body does not name (state "added"). The host fills Name/
// SchemaJSON/Kind/Bytes/State/Search on each events.ToolDecl; the events module itself computes
// the id (id_hash of name + schema) and decides whether Name is allowlisted enough to leave in
// clear (events.WithNames' own BuiltinTools, wired at Emitter construction, not read here) -- this
// file never makes that decision itself.

// mcpToolPrefix is the established convention this codebase already uses in three other places
// (apply/toolfilter.go, tooldefer/tooldefer.go, components/reformat/toolfilter.go) to name an MCP
// tool: mcp__<server>__<tool>. A fourth, minimal check here (existence only, no server-name
// extraction) avoids pulling eventfacts into any of those packages' own concerns.
const mcpToolPrefix = "mcp__"

// BuildToolDecls reads tools.decl from the client body's own "tools" array, in order, then from
// the forwarded body's own "tools" array for any entry the client body does not name ("added").
// known is true whenever clientRaw was a real JSON body (events.MessageShape.Parsed's own E4
// rule): a request a gate refused before accBegin, or a dropped record with no captured client
// body, gives known=false rather than a false "no tools declared". known is true even when the
// body has no "tools" field at all: that is simply a request that declared none, the normal case,
// not an unparsed one.
//
// A nil forwardedRaw is not "every client tool was removed": the client's own body, tools
// included, is what went upstream on the one path that used to leave it nil (a pipeline panic
// before accEndNow ran, accDrop -- proxy/proxy.go's own "the original goes upstream" fail-open).
// BuildToolDecls reads that case as State "sent" for every client-declared tool, not "removed".
// The caller (proxy/eventsemit.go, through accrec.BuildToolDecls) no longer actually passes nil
// there: it now sets accForwardedRaw to the client's own raw bytes on that same fail-open path
// (and earlier, so a panic inside Record itself also still leaves the real forwarded bytes), so
// this case normally takes the default branch below instead, comparing the client's tools against
// the real (or, on that one path, identical) forwarded ones -- a nil forwardedRaw is now only a
// defensive fallback for a caller this host does not have today.
func BuildToolDecls(wire string, clientRaw, forwardedRaw []byte) (decls []events.ToolDecl, known bool) {
	if !gjson.ValidBytes(clientRaw) {
		return nil, false
	}
	known = true
	clientArr := gjson.GetBytes(clientRaw, "tools").Array()
	forwardDropped := forwardedRaw == nil
	forwardedArr := gjson.GetBytes(forwardedRaw, "tools").Array()

	forwardedByName := make(map[string]gjson.Result, len(forwardedArr))
	for _, f := range forwardedArr {
		if n := toolDeclName(wire, f); n != "" {
			forwardedByName[n] = f
		}
	}

	seen := make(map[string]bool, len(clientArr))
	for _, t := range clientArr {
		name, schemaJSON, kind, search := toolDeclShape(wire, t)
		if name == "" {
			continue // an entry this host cannot name at all: never key it by a guess
		}
		seen[name] = true
		d := events.ToolDecl{
			Name: name, SchemaJSON: schemaJSON, Kind: kind, Search: search,
			Bytes: len(t.Raw),
		}
		switch {
		case forwardDropped:
			d.State = "sent"
		default:
			if f, ok := forwardedByName[name]; ok {
				if f.Get("defer_loading").Bool() {
					d.State = "deferred"
				} else {
					d.State = "sent"
				}
			} else {
				d.State = "removed"
			}
		}
		decls = append(decls, d)
	}
	for _, f := range forwardedArr {
		name := toolDeclName(wire, f)
		if name == "" || seen[name] {
			continue
		}
		_, schemaJSON, kind, search := toolDeclShape(wire, f)
		decls = append(decls, events.ToolDecl{
			Name: name, SchemaJSON: schemaJSON, Kind: kind, Search: search,
			Bytes: len(f.Raw), State: "added",
		})
	}
	return decls, known
}

// toolDeclName reads just the name of one dialect's tools[] entry, the same field toolDeclShape
// uses, so BuildToolDecls can build its forwarded-by-name lookup without the rest of the shape.
func toolDeclName(wire string, t gjson.Result) string {
	switch {
	case wire == schema.WireOpenAI:
		return t.Get("function.name").Str
	case schema.IsResponses(wire):
		if typ := t.Get("type").Str; typ != "" && typ != "function" {
			return typ
		}
		return t.Get("name").Str
	default: // Anthropic, and Bedrock/Vertex/gateway/other, which relay an Anthropic-shaped body
		if typ := t.Get("type").Str; typ != "" && typ != "custom" {
			if n := t.Get("name").Str; n != "" {
				return n
			}
			return typ
		}
		return t.Get("name").Str
	}
}

// toolDeclShape reads one dialect's tools[] entry into (name, schemaJSON, kind, search).
//
// A client-defined tool (Chat Completions' function wrapper; Responses' flat type:"function"
// entry, or no type at all; Anthropic's name+input_schema entry with no type, or type:"custom")
// carries a real input schema and gets kind mcp/builtin/custom by name. A provider-hosted server
// tool (Anthropic's bash_*/computer_*/text_editor_*/web_search_* types; a Responses entry whose
// type is not "function") chooses its own behavior by type, not a schema the client wrote, so it
// has no SchemaJSON and always gets kind "other" -- never "custom", since the client did not
// define it, and never "builtin"/"mcp", which are about names a CLIENT ships or installs.
func toolDeclShape(wire string, t gjson.Result) (name, schemaJSON, kind string, search bool) {
	var typ string
	switch {
	case wire == schema.WireOpenAI:
		fn := t.Get("function")
		name, schemaJSON = fn.Get("name").Str, fn.Get("parameters").Raw
	case schema.IsResponses(wire):
		if typ = t.Get("type").Str; typ != "" && typ != "function" {
			name = typ
			return name, "", "other", isToolSearch(wire, name, typ)
		}
		name, schemaJSON = t.Get("name").Str, t.Get("parameters").Raw
	default: // Anthropic, and Bedrock/Vertex/gateway/other
		if typ = t.Get("type").Str; typ != "" && typ != "custom" {
			name = t.Get("name").Str
			if name == "" {
				name = typ
			}
			return name, "", "other", isToolSearch(wire, name, typ)
		}
		name, schemaJSON = t.Get("name").Str, t.Get("input_schema").Raw
	}
	if name == "" {
		return "", "", "", false
	}
	switch {
	case strings.HasPrefix(name, mcpToolPrefix):
		kind = "mcp"
	case (agent.Client{}).IsBuiltinTool(name):
		kind = "builtin"
	default:
		kind = "custom"
	}
	return name, schemaJSON, kind, isToolSearch(wire, name, typ)
}

// isToolSearch reports whether a declaration is a tool-search tool (events.md §6.5.2's own
// definition): a provider's server tool of a tool-search type, the client's own tool search, or
// the host's own (toolnames.ClientSearchName on Chat/Responses function-shaped tools, or
// toolnames.SearchName/SearchType, the Anthropic provider-hosted bm25 search, on Anthropic). It
// does not match a provider's unrelated search tool (a web search is not a tool search): only an
// exact type or name, never a substring.
func isToolSearch(wire, name, typ string) bool {
	switch {
	case schema.IsResponses(wire) && typ == "tool_search":
		return true
	case name == toolnames.ClientSearchName:
		return true
	case name == toolnames.SearchName && typ == toolnames.SearchType:
		return true
	default:
		return (agent.Client{}).IsToolSearch(name)
	}
}
