package eventfacts

import (
	"testing"

	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/toolnames"
)

func TestBuildToolDeclsUnknownWhenClientBodyInvalid(t *testing.T) {
	for _, raw := range [][]byte{nil, []byte(``), []byte(`not json`)} {
		decls, known := BuildToolDecls(schema.WireAnthropic, raw, nil)
		if known {
			t.Errorf("raw=%q: known = true, want false", raw)
		}
		if decls != nil {
			t.Errorf("raw=%q: decls = %+v, want nil", raw, decls)
		}
	}
}

func TestBuildToolDeclsKnownWithNoToolsField(t *testing.T) {
	decls, known := BuildToolDecls(schema.WireAnthropic, []byte(`{"messages":[]}`), nil)
	if !known {
		t.Error("known = false, want true: a real body with no tools field is known, not unparsed")
	}
	if len(decls) != 0 {
		t.Errorf("decls = %+v, want empty", decls)
	}
}

func TestBuildToolDeclsAnthropicCustomSentBuiltinMCP(t *testing.T) {
	client := []byte(`{"tools":[
		{"name":"Bash","input_schema":{"type":"object"}},
		{"name":"mcp__github__search","input_schema":{"type":"object"}},
		{"name":"my_custom_tool","input_schema":{"type":"object"}}
	]}`)
	forwarded := client
	decls, known := BuildToolDecls(schema.WireAnthropic, client, forwarded)
	if !known {
		t.Fatal("known = false, want true")
	}
	if len(decls) != 3 {
		t.Fatalf("len(decls) = %d, want 3", len(decls))
	}
	byName := map[string]events.ToolDecl{}
	for _, d := range decls {
		byName[d.Name] = d
	}
	if byName["Bash"].Kind != "builtin" || byName["Bash"].State != "sent" {
		t.Errorf("Bash = %+v, want kind=builtin state=sent", byName["Bash"])
	}
	if byName["mcp__github__search"].Kind != "mcp" {
		t.Errorf("mcp tool kind = %q, want mcp", byName["mcp__github__search"].Kind)
	}
	if byName["my_custom_tool"].Kind != "custom" {
		t.Errorf("custom tool kind = %q, want custom", byName["my_custom_tool"].Kind)
	}
}

func TestBuildToolDeclsAnthropicDeferredAndRemoved(t *testing.T) {
	client := []byte(`{"tools":[
		{"name":"Bash","input_schema":{"type":"object"}},
		{"name":"Read","input_schema":{"type":"object"}}
	]}`)
	forwarded := []byte(`{"tools":[
		{"name":"Bash","input_schema":{"type":"object"},"defer_loading":true}
	]}`)
	decls, known := BuildToolDecls(schema.WireAnthropic, client, forwarded)
	if !known {
		t.Fatal("known = false, want true")
	}
	byName := map[string]events.ToolDecl{}
	for _, d := range decls {
		byName[d.Name] = d
	}
	if byName["Bash"].State != "deferred" {
		t.Errorf("Bash.State = %q, want deferred", byName["Bash"].State)
	}
	if byName["Read"].State != "removed" {
		t.Errorf("Read.State = %q, want removed", byName["Read"].State)
	}
}

// TestBuildToolDeclsForwardedNilIsSentNotRemoved pins the fail-open drop path (a pipeline panic
// before accEndNow ran, accDrop): proxy.go forwards the client's original body unchanged, so a
// nil forwardedRaw must read every client tool as State "sent", never "removed" (round-1 review,
// both reviewers: a dropped record's tools were not filtered out, the host just never captured
// what went upstream).
func TestBuildToolDeclsForwardedNilIsSentNotRemoved(t *testing.T) {
	client := []byte(`{"tools":[{"name":"Bash","input_schema":{"type":"object"}}]}`)
	decls, known := BuildToolDecls(schema.WireAnthropic, client, nil)
	if !known {
		t.Fatal("known = false, want true")
	}
	if len(decls) != 1 || decls[0].State != "sent" {
		t.Errorf("decls = %+v, want one Bash with state=sent", decls)
	}
}

func TestBuildToolDeclsAddedByHost(t *testing.T) {
	client := []byte(`{"tools":[{"name":"Bash","input_schema":{"type":"object"}}]}`)
	forwarded := []byte(`{"tools":[
		{"name":"Bash","input_schema":{"type":"object"}},
		{"name":"HostAddedTool","input_schema":{"type":"object"}}
	]}`)
	decls, _ := BuildToolDecls(schema.WireAnthropic, client, forwarded)
	byName := map[string]events.ToolDecl{}
	for _, d := range decls {
		byName[d.Name] = d
	}
	if byName["HostAddedTool"].State != "added" {
		t.Errorf("HostAddedTool.State = %q, want added", byName["HostAddedTool"].State)
	}
	if byName["Bash"].State != "sent" {
		t.Errorf("Bash.State = %q, want sent", byName["Bash"].State)
	}
}

// TestBuildToolDeclsAnthropicWebSearchIsNotToolSearch pins round-1 review's fix: a web-search
// provider tool is not a tool-SEARCH tool (events.md §6.5.2's own distinction). Only an exact
// type/name match counts; a substring match on "search" is what round 1 found wrong.
func TestBuildToolDeclsAnthropicWebSearchIsNotToolSearch(t *testing.T) {
	client := []byte(`{"tools":[{"type":"web_search_20250305","name":"web_search"}]}`)
	decls, _ := BuildToolDecls(schema.WireAnthropic, client, client)
	if len(decls) != 1 {
		t.Fatalf("len(decls) = %d, want 1", len(decls))
	}
	d := decls[0]
	if d.Kind != "other" || d.Search || d.SchemaJSON != "" {
		t.Errorf("provider web-search tool = %+v, want kind=other search=false no schema", d)
	}
}

// TestBuildToolDeclsAnthropicHostSearchIsToolSearch pins the host's own Anthropic provider-hosted
// search tool (toolnames' bm25 search, added when tooldefer defers a tool): Search must be true.
func TestBuildToolDeclsAnthropicHostSearchIsToolSearch(t *testing.T) {
	client := []byte(`{"tools":[{"type":"` + toolnames.SearchType + `","name":"` + toolnames.SearchName + `"}]}`)
	decls, _ := BuildToolDecls(schema.WireAnthropic, client, client)
	if len(decls) != 1 || !decls[0].Search {
		t.Errorf("decls = %+v, want one entry with Search=true", decls)
	}
}

func TestBuildToolDeclsChatCompletions(t *testing.T) {
	client := []byte(`{"tools":[{"type":"function","function":{"name":"Bash","parameters":{"type":"object"}}}]}`)
	decls, _ := BuildToolDecls(schema.WireOpenAI, client, client)
	if len(decls) != 1 || decls[0].Name != "Bash" || decls[0].Kind != "builtin" {
		t.Errorf("decls = %+v, want one Bash/builtin", decls)
	}
}

// TestBuildToolDeclsChatCompletionsHostSearchIsToolSearch pins the host's own cross-wire search
// tool (toolnames.ClientSearchName), added on Chat Completions as an ordinary function tool: it
// has no native wire type of its own, so only the exact name marks it as a tool-search tool.
func TestBuildToolDeclsChatCompletionsHostSearchIsToolSearch(t *testing.T) {
	client := []byte(`{"tools":[{"type":"function","function":{"name":"` + toolnames.ClientSearchName + `","parameters":{"type":"object"}}}]}`)
	decls, _ := BuildToolDecls(schema.WireOpenAI, client, client)
	if len(decls) != 1 || !decls[0].Search {
		t.Errorf("decls = %+v, want one entry with Search=true", decls)
	}
}

func TestBuildToolDeclsResponsesFunctionAndHostedTool(t *testing.T) {
	client := []byte(`{"tools":[
		{"type":"function","name":"Bash","parameters":{"type":"object"}},
		{"type":"web_search"}
	]}`)
	decls, _ := BuildToolDecls(schema.WireResponses, client, client)
	if len(decls) != 2 {
		t.Fatalf("len(decls) = %d, want 2", len(decls))
	}
	byName := map[string]events.ToolDecl{}
	for _, d := range decls {
		byName[d.Name] = d
	}
	if byName["Bash"].Kind != "builtin" {
		t.Errorf("Bash.Kind = %q, want builtin", byName["Bash"].Kind)
	}
	if byName["web_search"].Kind != "other" || byName["web_search"].Search {
		t.Errorf("web_search = %+v, want kind=other search=false (a web search is not a tool search)", byName["web_search"])
	}
}

// TestBuildToolDeclsResponsesNativeToolSearch pins the Responses wire's own native tool-search
// type (the provider/client's own, as Codex sends; tooldefer.NativeSearch reads the same type).
func TestBuildToolDeclsResponsesNativeToolSearch(t *testing.T) {
	client := []byte(`{"tools":[{"type":"tool_search"}]}`)
	decls, _ := BuildToolDecls(schema.WireResponses, client, client)
	if len(decls) != 1 || !decls[0].Search {
		t.Errorf("decls = %+v, want one entry with Search=true", decls)
	}
}

func TestBuildToolDeclsClientToolSearch(t *testing.T) {
	client := []byte(`{"tools":[{"name":"ToolSearch","input_schema":{"type":"object"}}]}`)
	decls, _ := BuildToolDecls(schema.WireAnthropic, client, client)
	if len(decls) != 1 || !decls[0].Search {
		t.Errorf("decls = %+v, want ToolSearch with Search=true", decls)
	}
}
