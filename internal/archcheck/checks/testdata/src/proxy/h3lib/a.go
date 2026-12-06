package h3lib

import (
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"gopkg.in/yaml.v3"
)

// hits: a literal that equals a wire field, and a gjson or sjson path with one in a segment.

func literals(typ, reason string) bool {
	if typ != "tool_use" { // want `reads provider field tool_use; parse it in a library package \(respfacts/a.go\)`
		return false
	}
	switch reason {
	case "tool_calls": // want `reads provider field tool_calls`
		return true
	}
	return reason == "stop_reason" // want `reads provider field stop_reason`
}

func paths(body []byte, s string) {
	_ = gjson.GetBytes(body, "usage.input_tokens") // want `reads provider field usage`
	_ = gjson.Get(s, "choices.0.finish_reason")    // none: finish_reason is not in the fake index
	_ = gjson.Get(s, "message.usage")              // want `reads provider field usage`
	_ = gjson.Get(s, "a").Get("cache_control")     // want `reads provider field cache_control`
	_, _ = sjson.Set(s, "usage.input_tokens", 1)   // want `uses provider field usage`
	_ = gjson.Get(s, "usageMetadata")              // want `reads provider field usageMetadata`
}

func jsonKey() []byte {
	_ = `"tool_calls"`       // want `reads provider field tool_calls`
	_ = `"tool_calls":`      // want `reads provider field tool_calls`
	return []byte(`"usage"`) // want `reads provider field usage`
}

// A map[string]any is a body the host builds: its keys are hits.
func body() map[string]any {
	return map[string]any{"max_tokens": 1, "type": "tool_use"} // want `uses provider field max_tokens` `uses provider field tool_use`
}

// A struct that the package only decodes holds the provider's names.
type transcript struct {
	Usage json.RawMessage `json:"usage"`                 // want `reads provider field usage`
	Stop  string          `json:"stop_reason,omitempty"` // want `reads provider field stop_reason`
	Other string          `json:"model"`
}

func decode(b []byte) transcript {
	var t transcript
	_ = json.Unmarshal(b, &t)
	return t
}

// A struct that the package decodes and also encodes is its own record: its tags are no hits.
type record struct {
	Output int64 `json:"input_tokens"`
}

func roundTrip(b []byte) []byte {
	var r record
	_ = json.Unmarshal(b, &r)
	out, _ := json.Marshal(r)
	return out
}

// A struct that is only encoded is an API payload: its tags are no hits.
type payload struct {
	Stop string `json:"stop_reason"`
}

func encode() []byte {
	out, _ := json.Marshal(payload{})
	return out
}

// A struct that nobody decodes has no read.
type unused struct {
	Stop string `json:"stop_reason"`
}

// A nested struct of a decoded struct is decoded too.
type outer struct {
	Inner struct {
		Reason string `json:"stop_reason"` // want `reads provider field stop_reason`
	} `json:"inner"`
}

func decodeOuter(d *json.Decoder) outer {
	var o outer
	_ = d.Decode(&o)
	return o
}

// A struct that json decodes and yaml unmarshals too is still decoded: yaml.Unmarshal is no encode,
// although its name holds "marshal".
type both struct {
	Stop string `json:"stop_reason"` // want `reads provider field stop_reason`
}

func decodeBoth(b []byte) both {
	var v both
	_ = json.Unmarshal(b, &v)
	_ = yaml.Unmarshal(b, &v)
	return v
}

// A struct that only a yaml Unmarshal and a wrapper named decode... take is decoded too.
type viaWrapper struct {
	Usage json.RawMessage `json:"usage"` // want `reads provider field usage`
}

func decodeJSON(b []byte, v any) error { return json.Unmarshal(b, v) }

func useWrapper(b []byte) viaWrapper {
	var v viaWrapper
	_ = decodeJSON(b, &v)
	return v
}

type viaYAML struct {
	Stop string `json:"stop_reason"` // want `reads provider field stop_reason`
}

func onlyYAML(b []byte) viaYAML {
	var v viaYAML
	_ = yaml.Unmarshal(b, &v)
	return v
}

// A wrapper named encode... or write...JSON still encodes: the struct is its own record.
type viaWriter struct {
	Stop string `json:"stop_reason"`
}

func writeJSON(v any) {}

func roundTripWriter(b []byte) {
	var v viaWriter
	_ = json.Unmarshal(b, &v)
	writeJSON(v)
}

// near misses: no hit.

func labels(q url.Values, r *http.Request, h http.Header) {
	// A lookup table keyed by a label, with string values: an API parameter and a column.
	_ = map[string]string{"stop_reason": "r.stop_reason", "usage": "u"}
	_ = map[string]int{"max_tokens": 1}
	// A query parameter and a header are no body.
	_ = q.Get("stop_reason")
	_ = r.URL.Query().Get("usage")
	_ = r.FormValue("tool_use")
	_ = h.Get("usage")
	// Part of a longer string: SQL, a message, a log key.
	_ = "SELECT r.stop_reason FROM requests"
	_ = "the usage object is missing"
	_ = "stop_reason is blank"
	_ = "r.stop_reason"
	_ = "usage_reported"
	// A name that is not in the index.
	_ = "end_turn"
	_ = "model"
	_ = "content"
	// A path with no field of the index.
	_ = gjson.Get("", "messages.0.content")
	_ = gjson.Get("", "choices.#.index")
	// Not a gjson call: a path in a plain method of another type.
	_ = other{}.Get("usage.input_tokens")
}

type other struct{}

func (other) Get(string) string { return "" }

func marked(s string) bool {
	//arch:ok h3 the test shows a marker on the line above
	_ = s == "tool_use"
	_ = s == "tool_calls" //arch:ok h3 the test shows a marker on the same line
	//arch:ok h3
	return s == "stop_reason" // want `reads provider field stop_reason`
}
