package effortoffer

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/internal/tokens"
	"github.com/rossoctl/context-guru/schema"
)

// The effort guide. Without it, nothing tells the model to make an effort offer. A skill (the
// cg-skills plugin) did that, and in a week of real sessions the model never loaded it, so no offer
// was made. A skill also needs a Claude Code plugin, and a host such as Cortex installs none. The guide
// is one text block, added by the library to the `system` field of a main-session request, so every
// host gets it and the model needs no file.
//
// Where. At the END of the top-level `system` field. A `system` string gets the guide after a blank
// line. A `system` array gets a new text block. The block has no `cache_control`: the breakpoints
// stay where the client put them.
//
// Cache. The text is one constant, and the rule that adds it reads only the request's shape: the
// client, the tools, the model and the guide's own tag. So the block is the same, byte for byte, on
// every request of a session from the first one, and the cached prefix stays stable. Adding it twice
// changes nothing (the tag says it is there).
//
// Style. The text states facts. It gives no command, because a command in injected text can trip a
// client's prompt-injection defence. The text is ASD-STE100.
//
// Fail open. Any doubt returns the body unchanged.
//
// Metadata. The rule reads no text of the request except the tag in `system`. It reads the model
// id, the client (headers) and whether `tools` exists. See docs/data-dependence/features/effort-guide.md.

// GuideTag starts the guide. It is how the rule finds a guide that is already in `system`.
const GuideTag = "[cg:effort-guide]"

// Guide is the whole text of the block. One constant, so the bytes never vary.
const Guide = GuideTag + `
Context Guru can change the effort level of this session without a cache break. These are the rules of that feature.

Effort offers:
- The first reply of a main session ends with this offer: "This session can run at low effort. Reply yes, a role name, or no. [cg:effort-offer=low]".
- If the repo has cg-config.yaml with effort.roles, the offer lists the roles instead: "Roles: integrator (low), reviewer (high)." The text names the first 5 roles, then "and N more (see cg-config.yaml)". The marker carries up to 20 roles: [cg:effort-offer=low roles=integrator:low,reviewer:high].
- The marker is the last text of the reply. A tool call never follows it, and none is in the same reply.
- Before a hard step the reply ends with an offer for high. Hard steps: planning or design across many files, a correctness or security review, a third try at the same job. The level is xhigh for a design or a security review. After the hard step, the reply ends with an offer for low.
- When the user asks for another level, the reply ends with an offer for that level.
- The marker appears only at the end of an offer. It does not appear in a subagent, and not when this text is quoted.
- A reply of "no" or any other text means no change. The same offer is not made again unless the user asks.
- After an answered offer, /effort does not override the level. A new offer does. If CLAUDE_CODE_EFFORT_LEVEL is set, the environment fixes the level and no offer is made.

Subagents:
- The effort setting of the Agent tool depends on the task. Find or locate: low. Summarise logs or docs: low or medium. Mechanical edit from an exact spec: low or medium. Research on current facts: medium. Write or fix code, debug: high, or the level of this session. Design, correctness review, security: high or xhigh.
- Work goes to a subagent for a named reason: much reading, parallel work, or a permission boundary. A task of 1 to 3 tool calls stays in the main session.`

// GuideRow is what the guide adds to ONE forwarded request. It holds sizes only: no text. The host
// that prices the request reads it; this package prices nothing. The zero value says the request has
// no guide from us.
//
// Bytes is the growth of the request body, as the body writes it (the JSON escapes and the block's own
// braces count). It is the input to the accountant's request ratio, the one way to turn bytes into
// tokens. Tokens is Context Guru's own count of the text, for a display, not for pricing.
type GuideRow struct {
	// Model is the model id of the request. The block is priced at the rates of this model.
	Model  string `json:"model,omitempty"`
	Bytes  int    `json:"bytes,omitempty"`
	Tokens int    `json:"tokens,omitempty"`
}

// Present reports whether the request carries a guide that this rule added.
func (r GuideRow) Present() bool { return r.Bytes > 0 }

// ModelSupported says whether the model takes a per-message effort change (the models of
// SupportedModels), whatever the thinking mode. The guide uses it: an offer on another model would
// change nothing.
func ModelSupported(model string) bool {
	base := baseModel(model)
	for _, m := range supportedModels {
		if base == m {
			return true
		}
	}
	return false
}

// AddGuide adds the guide to a main-session request. It returns body unchanged, and a zero row, when:
//   - the request is not an Anthropic Messages request;
//   - the client is not one that gets the guide, or the request is a subagent's
//     (agent.Client.WantsEffortGuide);
//   - the request declares no tools (not an interactive coding session);
//   - the model does not take a per-message effort change;
//   - the request has no `system` field, or it already holds the guide;
//   - on any error.
//
// wire is schema.WireFor of the request. The decision reads the request's shape and the client only.
func AddGuide(wire string, client agent.Client, body []byte) (out []byte, row GuideRow) {
	out = body
	defer func() {
		if recover() != nil {
			out, row = body, GuideRow{}
		}
	}()
	if wire != schema.WireAnthropic || !client.WantsEffortGuide() || !gjson.ValidBytes(body) {
		return body, GuideRow{}
	}
	root := gjson.ParseBytes(body)
	if !root.Get("tools.0").Exists() || !ModelSupported(root.Get("model").String()) {
		return body, GuideRow{}
	}
	with, ok := WithGuide(body)
	if !ok {
		return body, GuideRow{}
	}
	return with, GuideRow{Model: root.Get("model").String(), Bytes: len(with) - len(body), Tokens: tokens.Count(Guide)}
}

// WithGuide puts the guide at the end of the `system` field, with no check of the client, the model
// or the tools. ok is false when the body has no usable `system` (absent, or neither a string nor an
// array), when the guide is already there, or on any error. A host that prices a request reads the
// client's body through it: the guide is part of what the client "sent", as the client body of
// apply.ClientForAccountant is.
func WithGuide(body []byte) (out []byte, ok bool) {
	defer func() {
		if recover() != nil {
			out, ok = body, false
		}
	}()
	if !gjson.ValidBytes(body) {
		return body, false
	}
	sys := gjson.GetBytes(body, "system")
	var raw string
	switch {
	case sys.Type == gjson.String:
		// The guide is already there when the string ends with it (we add it as the suffix). A string that
		// only quotes the tag mid-text gets the guide, as an array block that only quotes it does.
		if strings.HasSuffix(sys.String(), Guide) {
			return body, false
		}
		raw = sys.Raw[:len(sys.Raw)-1] + escapeJSON("\n\n"+Guide) + `"`
	case sys.IsArray():
		var present bool
		sys.ForEach(func(_, b gjson.Result) bool {
			present = present || (b.Get("type").String() == "text" && strings.HasPrefix(b.Get("text").String(), GuideTag))
			return !present
		})
		if present {
			return body, false
		}
		block := `{"type":"text","text":"` + escapeJSON(Guide) + `"}`
		inner := strings.TrimRight(sys.Raw[:len(sys.Raw)-1], " \t\r\n")
		if strings.TrimSpace(inner[1:]) == "" {
			raw = "[" + block + "]"
		} else {
			raw = inner + "," + block + "]"
		}
	default:
		return body, false
	}
	var b bytes.Buffer
	b.Grow(len(body) + len(raw) - len(sys.Raw))
	b.Write(body[:sys.Index])
	b.WriteString(raw)
	b.Write(body[sys.Index+len(sys.Raw):])
	return b.Bytes(), true
}

// escapeJSON is s as the inside of a JSON string, with no HTML escaping, so the bytes are the same on
// every request.
func escapeJSON(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	out := strings.TrimRight(b.String(), "\n")
	return out[1 : len(out)-1]
}
