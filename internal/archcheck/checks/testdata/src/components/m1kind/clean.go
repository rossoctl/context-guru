package m1kind

import (
	"crypto/sha1"
	"encoding/hex"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
	"github.com/tidwall/gjson"
)

func init() { components.Register("clean", newClean) } // row kind: none

func newClean(raw []byte) (any, error) { return nil, nil }

var counts = map[string]int{}
var labels = map[string]string{}

// A size, a count and a comparison are metadata.
func sizes(st store.Store, m schemas.ChatMessage) {
	txt := schema.MessageText(m)
	st.Put("n", []byte(strconv.Itoa(len(txt))))
	st.Put("t", []byte(strconv.Itoa(schema.TextTokens(txt))))
	st.Put("r", []byte(strconv.Itoa(utf8.RuneCountInString(txt))))
	st.Put("c", []byte(strconv.FormatBool(strings.Contains(txt, "x"))))
	counts["a"] = 1
	counts["n"] = len(txt)
	if txt != "" {
		st.Put("e", []byte("not empty"))
	}
}

// A short hash of content is metadata.
func hashes(st store.Store, m schemas.ChatMessage) {
	h := sha1.Sum([]byte(string(m.Role) + "\x00" + schema.MessageText(m)))
	st.Put("h", []byte(hex.EncodeToString(h[:8])))
	st.Put("k", []byte(digestOf(m)))
}

// A hash helper of this package that takes a string: its result is metadata.
func hashOfString(st store.Store, m schemas.ChatMessage) {
	txt := schema.MessageText(m)
	st.Put("d", []byte(digestOfString(txt)))
}

func digestOfString(txt string) string {
	h := sha1.Sum([]byte(txt))
	return hex.EncodeToString(h[:4])
}

// A write to one field does not make another field content.
type rec struct {
	text  string
	count string
}

func fields(st store.Store, m schemas.ChatMessage) {
	var r rec
	r.text = schema.MessageText(m)
	r.count = "3"
	st.Put("c", []byte(r.count))
	use(r.count)
}

func digestOf(m schemas.ChatMessage) string {
	h := sha1.Sum([]byte(schema.MessageText(m)))
	return hex.EncodeToString(h[:4])
}

// A field of a message that is no content field.
func meta(st store.Store, m schemas.ChatMessage, req *schemas.BifrostChatRequest) {
	st.Put("role", []byte(m.Role))
	st.Put("model", []byte(req.Model))
	if m.ChatToolMessage != nil && m.ToolCallID != nil {
		st.Put("id", []byte(*m.ToolCallID))
	}
	if m.Name != nil {
		labels["n"] = *m.Name
	}
	st.Put("count", []byte(strconv.Itoa(len(req.Input))))
	st.Put("n", []byte(modelOf(req.Input)))
}

// A function that takes messages and returns no content.
func modelOf(in []schemas.ChatMessage) string { return "m" + strconv.Itoa(len(in)) }

// A body key that holds no content.
func bodyMeta(st store.Store, body []byte) {
	st.Put("m", []byte(gjson.GetBytes(body, "model").String()))
	st.Put("s", []byte(gjson.GetBytes(body, "stream").String()))
}

// A read that only stays in the request: a local variable, a call that keeps nothing.
func local(st store.Store, m schemas.ChatMessage) string {
	txt := schema.MessageText(m)
	loc := map[string]string{}
	loc["a"] = txt
	use(txt)
	return strings.TrimSpace(txt)
}

func use(s string) {}

// A write to a content field is no read.
func write(m *schemas.ChatMessage, s string) {
	m.Content = &schemas.ChatMessageContent{ContentStr: &s}
	labels["w"] = "written"
}

// A tool call with no arguments read.
func calls(st store.Store, m schemas.ChatMessage) {
	for _, tc := range m.ToolCalls {
		if tc.Function.Name != nil {
			st.Put("tool", []byte(*tc.Function.Name))
		}
		st.Put("id", []byte(*tc.ID))
	}
}
