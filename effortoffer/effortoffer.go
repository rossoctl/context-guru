// Package effortoffer turns an answered effort offer into a per-message effort marker.
//
// The problem. Claude Code sends the effort level as one top-level field. When the user changes
// it with `/effort`, the API treats the whole cached conversation as a miss. A message in
// `messages` can carry the level instead: `{"role":"system","content":[],"output_config":
// {"effort":"<level>"}}`. It changes the level for the turns after it, and the cached prefix stays
// valid (API beta mid-conversation-output-config-2026-07-01).
//
// The offer. The effort-offer skill asks the user a question that ends with `[cg:effort-offer=
// <level>]`. When the next user message is only a short "yes", Apply inserts the marker message
// right after that "yes". The level then applies to the reply to the "yes". An offer may list
// roles (`roles=<name>:<level>,...`). A reply that is exactly one of those names chooses that
// role's level. The grammar is above the constants below.
//
// No state. The client sends the whole history on every request, and it never sends our marker
// back. Apply is a pure function of the history: it finds the same pairs on every request and
// inserts the same markers in the same places. A marker that moves or goes away breaks the
// prompt cache after it, so the rule must give the same bytes for the same history.
//
// Fail open. Any error, panic or doubt returns the input body unchanged.
//
// Where it runs. Place (run.go) is the one call of the step. apply.BodyOpts calls it as its last step,
// for a host that opted in (Opts.EffortHostHandles), because only that host adds the beta.
// lifecycle.Prepare calls it instead, last after its own steps, for the proxy, which does not opt in. The
// host's transport work (the beta header, the resend on a refusal) is one value, Run, which Place gives back.
//
// The guide (guide.go) is the other half: one text block in `system` that tells the model when to make
// an offer, so no plugin, skill or hook is needed.
//
// Metadata. The rule reads two pieces of content: its own offer marker at the end of an assistant
// text, and the text of the one short user message after it. It stores nothing. See
// docs/data-dependence/features/effort-offer.md.
package effortoffer

import (
	"slices"
	"strings"
	"sync/atomic"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/internal/tokens"
	"github.com/rossoctl/context-guru/schema"
)

// Beta is the API beta that allows a message-level `output_config`.
const Beta = "mid-conversation-output-config-2026-07-01"

var (
	// levels are the effort levels an offer may name, from the lowest to the highest.
	levels = []string{"low", "medium", "high", "xhigh", "max"}

	// affirmatives are the short user answers that accept an offer. A match is case-insensitive,
	// on the trimmed text, and may end with punctuation. Anything else, a "no" included, changes
	// nothing.
	affirmatives = []string{"yes", "y", "yep", "yeah", "ok", "okay", "sure", "go", "do it"}

	// supportedModels are the models that take a per-message effort change. A name matches after
	// the gateway prefix, a date suffix and a context-size suffix are removed.
	supportedModels = []string{
		"claude-opus-5-5", "claude-opus-5", "claude-sonnet-5-5", "claude-haiku-5-5",
		"claude-fable-5-1", "claude-fable-5-2", "claude-mythos-5-1", "claude-mythos-5-2",
	}
)

// Levels returns the effort levels an offer may name, from the lowest to the highest. A copy.
func Levels() []string { return slices.Clone(levels) }

// Affirmatives returns the short answers that accept an offer. A copy.
func Affirmatives() []string { return slices.Clone(affirmatives) }

// SupportedModels returns the models that take a per-message effort change. A copy.
func SupportedModels() []string { return slices.Clone(supportedModels) }

// The offer marker grammar. This is the one place that states it. The marker is the LAST text of
// an assistant message, and it has one of two forms:
//
//	[cg:effort-offer=<level>]
//	[cg:effort-offer=<level> roles=<name>:<level>(,<name>:<level>)*]
//
// <level> is one of Levels(). A <name> is 1 to MaxRoleNameBytes of a-z, 0-9, "_" and "-". There are
// at most MaxRoles roles, and no name repeats. A marker that does not match is no offer.
//
// A short affirmative reply accepts the offer's own <level>. A reply that is exactly one role name
// from the marker's own list chooses that role's <level>. Any other reply changes nothing.
const (
	markerOpen = "[cg:effort-offer="
	rolesKey   = " roles="

	// MaxRoles is the most roles one marker may list.
	MaxRoles = 20
	// MaxRoleNameBytes is the longest role name.
	MaxRoleNameBytes = 32
)

// maxAnswerBytes bounds a user message that may be an answer: the longest role name or affirmative
// and some punctuation.
const maxAnswerBytes = MaxRoleNameBytes + 8

// Result says what Apply did, and is the row of the measurement. The zero value means Apply
// changed nothing. The dollars are the accountant's: this package states facts only.
//
// The saving counts once per answered offer, on the request that carries the new marker for the
// first time. That request is the one where the marker is the LAST message of the body, right
// after the user's "yes". On every later request the marker is inserted again, but the same change
// through `/effort` would not break the cache there, so nothing is saved. The test needs no state:
// the "yes" is the newest message only on the first request after it. A client that sends the
// same body twice (a retry) counts Fresh twice. That affects the metrics only, and no dollars
// come from them.
type Result struct {
	// Model is the model id of the request (effort_offer.model).
	Model string
	// Applied is the number of markers Apply inserted on this request, fresh or replayed
	// (effort_markers_applied).
	Applied int
	// Fresh is true when the last marker is the last message of the request. Only then the
	// two fields below are set.
	Fresh bool
	// PrefixTokensKept is the host's own token count of the prompt prefix before the fresh marker:
	// tools, system and messages up to the marker (prefix_tokens_kept). These are the tokens that
	// a change through `/effort` would have rewritten at the cache-write price instead of reading
	// at the cache-read price. A host estimate: the accountant converts PrefixBytes with the
	// request's live ratio, as for every other removal.
	PrefixTokensKept int
	// PrefixBytes is the size in bytes of the same prefix, as serialized in the request.
	PrefixBytes int
}

var (
	appliedTotal atomic.Int64
	freshTotal   atomic.Int64
	freshBytes   atomic.Int64
	freshTokens  atomic.Int64
)

// Totals are the process totals of Apply: markers inserted, fresh markers, and the prefix bytes
// and host tokens of the fresh markers. A host exports them as metrics.
type Totals struct{ Applied, Fresh, FreshPrefixBytes, FreshPrefixTokens int64 }

// Stats returns the process totals.
func Stats() Totals {
	return Totals{appliedTotal.Load(), freshTotal.Load(), freshBytes.Load(), freshTokens.Load()}
}

// Apply returns body with a marker message after each answered offer. It leaves the body
// unchanged (and Result zero) when the request is not an Anthropic Messages request, when the
// model does not take a per-message effort change, when thinking is off, or on any error.
//
// wire is schema.WireFor of the request. client is the request's agent.Client: it decides which
// extra user text blocks the rule ignores (agent.Client.IsInjectedOnlyBlock). A zero Client
// ignores none, so any extra block means the message is more than a short reply.
func Apply(wire string, client agent.Client, body []byte) (out []byte, res Result) {
	out = body
	defer func() {
		if recover() != nil {
			out, res = body, Result{}
		}
	}()
	if wire != schema.WireAnthropic || !gjson.ValidBytes(body) {
		return body, Result{}
	}
	root := gjson.ParseBytes(body)
	if !modelSupported(root.Get("model").String(), root.Get("thinking.type").String()) {
		return body, Result{}
	}
	msgs := root.Get("messages")
	if !msgs.IsArray() {
		return body, Result{}
	}
	items := msgs.Array()
	// Each insertion point is the end of an answering user message, in order.
	type point struct {
		after int // index of the user message
		level string
	}
	var points []point
	for i := 0; i+1 < len(items); i++ {
		o, ok := parseOffer(items[i])
		if !ok {
			continue
		}
		level, ok := answerLevel(items[i+1], o, client)
		if !ok {
			continue
		}
		if i+2 < len(items) && isEffortMessage(items[i+2]) {
			continue // the client, or an earlier pass, already put one here
		}
		points = append(points, point{after: i + 1, level: level})
	}
	if len(points) == 0 {
		return body, Result{}
	}
	var b strings.Builder
	b.Grow(len(body) + len(points)*80)
	cut := 0
	for _, p := range points {
		end := items[p.after].Index + len(items[p.after].Raw)
		b.Write(body[cut:end])
		b.WriteString("," + markerMessage(p.level))
		cut = end
	}
	b.Write(body[cut:])
	out = []byte(b.String())
	res.Model, res.Applied = root.Get("model").String(), len(points)
	if last := points[len(points)-1]; last.after == len(items)-1 {
		res.Fresh = true
		end := items[last.after].Index + len(items[last.after].Raw)
		tools, system := root.Get("tools").Raw, root.Get("system").Raw
		res.PrefixBytes = len(tools) + len(system) + end - msgs.Index
		res.PrefixTokensKept = tokens.Count(tools + system + string(body[msgs.Index:end]))
	}
	appliedTotal.Add(int64(res.Applied))
	if res.Fresh {
		freshTotal.Add(1)
		freshBytes.Add(int64(res.PrefixBytes))
		freshTokens.Add(int64(res.PrefixTokensKept))
	}
	return out, res
}

// BetaHeader returns the value of the Anthropic-Beta header with Beta added. values are the
// header's current values, one per header line. A host sets the header only when Apply reports
// Applied > 0.
func BetaHeader(values []string) string {
	var all []string
	for _, v := range values {
		for _, f := range strings.Split(v, ",") {
			if f = strings.TrimSpace(f); f != "" {
				all = append(all, f)
			}
		}
	}
	if !slices.Contains(all, Beta) {
		all = append(all, Beta)
	}
	return strings.Join(all, ",")
}

// modelSupported says whether the model takes a per-message effort change with this thinking mode.
func modelSupported(model, thinkingType string) bool {
	if thinkingType == "" || thinkingType == "disabled" {
		return false
	}
	base := baseModel(model)
	ok := false
	for _, m := range supportedModels {
		if base == m {
			ok = true
			break
		}
	}
	// On Sonnet 5.5 with between_tools thinking, a per-message effort change returns a 400.
	return ok && !(base == "claude-sonnet-5-5" && thinkingType == "between_tools")
}

// baseModel strips the gateway prefix ("aws/"), a "@version" or "[1m]" suffix and an 8-digit date.
// It strips no dotted prefix such as "us.anthropic.": a Bedrock route is not verified for this
// beta, so the rule stays off there until someone tests it.
func baseModel(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	if i := strings.IndexAny(m, "@["); i >= 0 {
		m = m[:i]
	}
	if i := strings.LastIndex(m, "-"); i >= 0 && len(m)-i-1 == 8 && allDigits(m[i+1:]) {
		m = m[:i]
	}
	return m
}

func allDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// offer is a parsed offer marker.
type offer struct {
	level string
	roles map[string]string // role name to level; nil when the marker has no roles
}

// parseOffer returns the offer an assistant message ends with. A marker that does not match the
// grammar above is no offer.
func parseOffer(m gjson.Result) (offer, bool) {
	if m.Get("role").String() != "assistant" {
		return offer{}, false
	}
	text, ok := lastText(m.Get("content"))
	if !ok {
		return offer{}, false
	}
	text = strings.TrimRight(text, " \t\r\n")
	if !strings.HasSuffix(text, "]") {
		return offer{}, false
	}
	i := strings.LastIndex(text, markerOpen)
	if i < 0 {
		return offer{}, false
	}
	body := text[i+len(markerOpen) : len(text)-1]
	level, rest, hasRoles := strings.Cut(body, rolesKey)
	if !validLevel(level) {
		return offer{}, false
	}
	o := offer{level: level}
	if !hasRoles {
		return o, true
	}
	o.roles = map[string]string{}
	for _, pair := range strings.Split(rest, ",") {
		name, lvl, ok := strings.Cut(pair, ":")
		if !ok || !validRoleName(name) || !validLevel(lvl) || len(o.roles) >= MaxRoles {
			return offer{}, false
		}
		if _, dup := o.roles[name]; dup {
			return offer{}, false
		}
		o.roles[name] = lvl
	}
	return o, true
}

func validLevel(l string) bool { return slices.Contains(levels, l) }

func validRoleName(n string) bool {
	if n == "" || len(n) > MaxRoleNameBytes {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// lastText is the text of the last text block of a message content (a string is one block).
func lastText(c gjson.Result) (string, bool) {
	if c.Type == gjson.String {
		return c.String(), true
	}
	if !c.IsArray() {
		return "", false
	}
	arr := c.Array()
	for i := len(arr) - 1; i >= 0; i-- {
		if arr[i].Get("type").String() == "text" {
			return arr[i].Get("text").String(), true
		}
	}
	return "", false
}

// answerLevel returns the level a user message chooses for an offer. The message must be only a
// short reply: a short affirmative gives the offer's level, and exactly one role name from the
// offer's list gives that role's level. A text block that the client injected beside the person's
// text is ignored (agent.Client.IsInjectedOnlyBlock: Claude Code's <system-reminder> block; every
// other client gets no such rule, so an extra block is more than a reply). Any other kind of
// block (a tool result, an image) also makes the message more than a reply. An affirmative wins
// over a role of the same name. The text is trimmed the same way in the string and the array form.
func answerLevel(m gjson.Result, o offer, client agent.Client) (string, bool) {
	if m.Get("role").String() != "user" {
		return "", false
	}
	c := m.Get("content")
	var texts []string
	switch {
	case c.Type == gjson.String:
		texts = []string{strings.TrimSpace(c.String())}
	case c.IsArray():
		for _, b := range c.Array() {
			if b.Get("type").String() != "text" {
				return "", false
			}
			t := strings.TrimSpace(b.Get("text").String())
			if client.IsInjectedOnlyBlock(t) {
				continue
			}
			texts = append(texts, t)
		}
	default:
		return "", false
	}
	if len(texts) != 1 || len(texts[0]) > maxAnswerBytes {
		return "", false
	}
	t := strings.ToLower(strings.TrimSpace(texts[0]))
	t = strings.TrimRight(t, ".!,;: \t\r\n")
	if slices.Contains(affirmatives, t) {
		return o.level, true
	}
	if lvl, ok := o.roles[t]; ok {
		return lvl, true
	}
	return "", false
}

// isEffortMessage says whether a message is already an effort-only system message.
func isEffortMessage(m gjson.Result) bool {
	return m.Get("role").String() == "system" && m.Get("output_config.effort").Exists()
}
