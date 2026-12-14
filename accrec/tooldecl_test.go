package accrec

import (
	"testing"

	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/schema"
)

func TestBuildToolDeclsUnknownWhenClientBodyInvalid(t *testing.T) {
	for _, raw := range [][]byte{nil, []byte(``), []byte(`not json`)} {
		decls, known := BuildToolDecls(schema.WireAnthropic, raw, nil, nil)
		if known {
			t.Errorf("raw=%q: known = true, want false", raw)
		}
		if decls != nil {
			t.Errorf("raw=%q: decls = %+v, want nil", raw, decls)
		}
	}
}

func TestBuildToolDeclsKnownWithNoToolsField(t *testing.T) {
	decls, known := BuildToolDecls(schema.WireAnthropic, []byte(`{"messages":[]}`), nil, nil)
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
	decls, known := BuildToolDecls(schema.WireAnthropic, client, forwarded, []string{"Bash"})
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
	decls, known := BuildToolDecls(schema.WireAnthropic, client, forwarded, nil)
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

func TestBuildToolDeclsAddedByHost(t *testing.T) {
	client := []byte(`{"tools":[{"name":"Bash","input_schema":{"type":"object"}}]}`)
	forwarded := []byte(`{"tools":[
		{"name":"Bash","input_schema":{"type":"object"}},
		{"name":"HostAddedTool","input_schema":{"type":"object"}}
	]}`)
	decls, _ := BuildToolDecls(schema.WireAnthropic, client, forwarded, nil)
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

func TestBuildToolDeclsAnthropicProviderServerTool(t *testing.T) {
	client := []byte(`{"tools":[{"type":"web_search_20250305","name":"web_search"}]}`)
	decls, _ := BuildToolDecls(schema.WireAnthropic, client, client, nil)
	if len(decls) != 1 {
		t.Fatalf("len(decls) = %d, want 1", len(decls))
	}
	d := decls[0]
	if d.Kind != "other" || !d.Search || d.SchemaJSON != "" {
		t.Errorf("provider server tool = %+v, want kind=other search=true no schema", d)
	}
}

func TestBuildToolDeclsChatCompletions(t *testing.T) {
	client := []byte(`{"tools":[{"type":"function","function":{"name":"Bash","parameters":{"type":"object"}}}]}`)
	decls, _ := BuildToolDecls(schema.WireOpenAI, client, client, []string{"Bash"})
	if len(decls) != 1 || decls[0].Name != "Bash" || decls[0].Kind != "builtin" {
		t.Errorf("decls = %+v, want one Bash/builtin", decls)
	}
}

func TestBuildToolDeclsResponsesFunctionAndHostedTool(t *testing.T) {
	client := []byte(`{"tools":[
		{"type":"function","name":"Bash","parameters":{"type":"object"}},
		{"type":"web_search"}
	]}`)
	decls, _ := BuildToolDecls(schema.WireResponses, client, client, []string{"Bash"})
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
	if byName["web_search"].Kind != "other" || !byName["web_search"].Search {
		t.Errorf("web_search = %+v, want kind=other search=true", byName["web_search"])
	}
}

func TestBuildToolDeclsClientToolSearch(t *testing.T) {
	client := []byte(`{"tools":[{"name":"ToolSearch","input_schema":{"type":"object"}}]}`)
	decls, _ := BuildToolDecls(schema.WireAnthropic, client, client, nil)
	if len(decls) != 1 || !decls[0].Search {
		t.Errorf("decls = %+v, want ToolSearch with Search=true", decls)
	}
}
