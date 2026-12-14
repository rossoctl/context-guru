package accrec

import (
	"strings"

	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/agent/claudecode"
	"github.com/rossoctl/context-guru/schema"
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
// extraction) avoids pulling accrec into any of those packages' own concerns.
const mcpToolPrefix = "mcp__"

// BuildToolDecls reads tools.decl from the client body's own "tools" array, in order, then from
// the forwarded body's own "tools" array for any entry the client body does not name ("added").
// known is true whenever clientRaw was a real JSON body (events.MessageShape.Parsed's own E4
// rule): a request a gate refused before accBegin, or a dropped record with no captured client
// body, gives known=false rather than a false "no tools declared". known is true even when the
// body has no "tools" field at all: that is simply a request that declared none, the normal case,
// not an unparsed one.
//
// builtinTools is the host's own allowlist of client-shipped tool names, used ONLY for Kind
// (events.md says kind is H, and "ships with a client" is a host fact distinct from whether the
// events module leaves the name in clear, which is Names.BuiltinTools at Emitter construction --
// the two lists should be the same data, passed to two different places, never guessed twice).
func BuildToolDecls(wire string, clientRaw, forwardedRaw []byte, builtinTools []string) (decls []events.ToolDecl, known bool) {
	if !gjson.ValidBytes(clientRaw) {
		return nil, false
	}
	known = true
	clientArr := gjson.GetBytes(clientRaw, "tools").Array()
	forwardedArr := gjson.GetBytes(forwardedRaw, "tools").Array()

	forwardedByName := make(map[string]gjson.Result, len(forwardedArr))
	for _, f := range forwardedArr {
		if n := toolDeclName(wire, f); n != "" {
			forwardedByName[n] = f
		}
	}

	seen := make(map[string]bool, len(clientArr))
	for _, t := range clientArr {
		name, schemaJSON, kind, search := toolDeclShape(wire, t, builtinTools)
		if name == "" {
			continue // an entry this host cannot name at all: never key it by a guess
		}
		seen[name] = true
		d := events.ToolDecl{
			Name: name, SchemaJSON: schemaJSON, Kind: kind, Search: search,
			Bytes: len(t.Raw),
		}
		if f, ok := forwardedByName[name]; ok {
			if f.Get("defer_loading").Bool() {
				d.State = "deferred"
			} else {
				d.State = "sent"
			}
		} else {
			d.State = "removed"
		}
		decls = append(decls, d)
	}
	for _, f := range forwardedArr {
		name := toolDeclName(wire, f)
		if name == "" || seen[name] {
			continue
		}
		_, schemaJSON, kind, search := toolDeclShape(wire, f, builtinTools)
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
func toolDeclShape(wire string, t gjson.Result, builtinTools []string) (name, schemaJSON, kind string, search bool) {
	switch {
	case wire == schema.WireOpenAI:
		fn := t.Get("function")
		name, schemaJSON = fn.Get("name").Str, fn.Get("parameters").Raw
	case schema.IsResponses(wire):
		if typ := t.Get("type").Str; typ != "" && typ != "function" {
			return typ, "", "other", strings.Contains(typ, "search")
		}
		name, schemaJSON = t.Get("name").Str, t.Get("parameters").Raw
	default: // Anthropic, and Bedrock/Vertex/gateway/other
		if typ := t.Get("type").Str; typ != "" && typ != "custom" {
			name = t.Get("name").Str
			if name == "" {
				name = typ
			}
			return name, "", "other", strings.Contains(typ, "search")
		}
		name, schemaJSON = t.Get("name").Str, t.Get("input_schema").Raw
	}
	if name == "" {
		return "", "", "", false
	}
	switch {
	case strings.HasPrefix(name, mcpToolPrefix):
		kind = "mcp"
	case isAllowlistedTool(name, builtinTools):
		kind = "builtin"
	default:
		kind = "custom"
	}
	search = name == claudecode.ToolSearch
	return name, schemaJSON, kind, search
}

func isAllowlistedTool(name string, builtinTools []string) bool {
	for _, n := range builtinTools {
		if n == name {
			return true
		}
	}
	return false
}
