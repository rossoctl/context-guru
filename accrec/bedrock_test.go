package accrec

import (
	"reflect"
	"testing"

	"github.com/rossoctl/accountant"
)

// A Bedrock Converse cachePoint is a mark on the block before it, not a position of its own (accountant#215,
// v0.22.0). The Recorder lists one breakpoint per mark, at the position of the block that holds it. accwire counted
// the cachePoint entry as a position (system 1, not system 0), so its position space differs for a Bedrock body.
func TestBedrockCachePointsAreBreakpoints(t *testing.T) {
	body := []byte(`{"system":[{"text":"s"},{"cachePoint":{"type":"default"}}],"messages":[{"role":"user","content":[{"text":"a"},{"cachePoint":{"type":"default"}}]}]}`)
	want := []accountant.Breakpoint{{Pos: accountant.Position{Section: accountant.SectionSystem, Index: 0}, TTL: "5m"},
		{Pos: accountant.Position{Section: accountant.SectionMessages, Index: 0}, TTL: "5m"}}
	r := NewRecorder()
	var got EndRecord
	r.OnEnd = func(_ *accountant.Request, rec EndRecord) { got = rec }
	req := r.Begin(recMeta(1, "s"), body)
	r.End(req, ThreadOf("main", "", false), body, nil, recFacts)
	r.Drop(req)
	if !reflect.DeepEqual(got.Breakpoints, want) {
		t.Fatalf("Recorder gave %+v, want %+v", got.Breakpoints, want)
	}
}
