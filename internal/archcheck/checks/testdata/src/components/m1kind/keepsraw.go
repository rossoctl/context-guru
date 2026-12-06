package m1kind

import (
	"encoding/json"
	"sync"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
	"github.com/tidwall/gjson"
)

func init() { components.Register("keepsraw", newKeepsRaw) } // row kind: none

func newKeepsRaw(raw []byte) (any, error) { return nil, nil }

var seen = map[string]string{}
var cache sync.Map

func keep(st store.Store, s string) { st.Put("x", []byte(s)) }

func viaHelper(st store.Store, m schemas.ChatMessage) {
	keep(st, schema.MessageText(m)) // want `component keepsraw reads schema.MessageText \(customer content\) and keeps it \(keep \(it keeps the argument\)\), but docs/data-dependence/components/keepsraw.md says it keeps nothing; update the row`
}

func direct(st store.Store, m schemas.ChatMessage) {
	txt := schema.MessageText(m)
	st.Put("k", []byte(txt)) // want `reads schema.MessageText \(customer content\) and keeps it \(store.Put\)`
}

func field(st store.Store, b schemas.ChatContentBlock) {
	t := *b.Text
	store.PutStash(st, "k", []byte(t+"!")) // want `reads ChatContentBlock.Text \(customer content\) and keeps it \(store.PutStash\)`
}

func promoted(m schemas.ChatMessage) {
	for _, tc := range m.ToolCalls {
		seen["a"] = tc.Function.Arguments // want `reads ChatAssistantMessageToolCallFunction.Arguments .*the package variable seen`
	}
	if m.Reasoning != nil {
		cache.Store("r", *m.Reasoning) // want `reads ChatAssistantMessage.Reasoning .*sync.Map.Store`
	}
}

func raw(st store.Store, body []byte) {
	tools := gjson.GetBytes(body, "tools").String()
	st.Put("t", []byte(tools)) // want `reads the body key tools \(customer content\) and keeps it \(store.Put\)`
}

func whole(st store.Store, req *schemas.BifrostChatRequest) {
	b, _ := json.Marshal(req.Input)
	st.Put("all", b) // want `reads a chat message \(customer content\) and keeps it \(store.Put\)`
}

func elemWrite(st store.Store, m schemas.ChatMessage) {
	out := make([]string, 1)
	out[0] = schema.MessageText(m)
	st.Put("o", []byte(out[0])) // want `keeps it \(store.Put\)`
}

func marked(st store.Store, m schemas.ChatMessage) {
	st.Put("ok", []byte(schema.MessageText(m))) //arch:ok m1 the row for keepsraw is being changed in another PR
}
