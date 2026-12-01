package apply

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/tokens"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Mixed-TTL: a one-hour anchor on the request's HEAD, the five-minute default on its tail.
//
// The provider offers two cache lifetimes, and the naive reading of that — ask for 1h
// everywhere, stop losing prefixes to idle gaps — loses money. The premium is levied on
// every request that CREATES an entry while the benefit lands only on the ones that would
// otherwise have missed, and on this service's traffic those populations differ by fifty
// times: measured over 19,805 production requests, a blanket 1h costs an extra $773.00 on
// 14,499 cache-creating requests to recover $754.66 on 290, net **−$18.34**.
//
// Mixed TTL fixes the arithmetic rather than the probability. Billing splits at three
// positions — a read for the highest cache hit, a 1h write for the segment between the 1h
// and 5m breakpoints, a 5m write for the rest — so labelling ONLY the head 1h pays the 2.0x
// premium on the head alone. The premium then lands on head-write events (769 in the
// window) instead of on every writer, and both sides of the ledger scale linearly in the
// head's share f of what gets written, which fixes the ratio at 1.79:1 and means the sign
// never flips: net +$20.19 at f=0.10, +$60.56 at f=0.30.
//
// Three constraints make this the design that fits, and each is load-bearing:
//
//   - **It adds no breakpoint.** The cap is four per request and production's modal layout
//     already uses three (two `system`, one trailing content block, 60.6% of requests and
//     88.9% of spend); 16.1% are already AT four, where adding one is a 400 rather than a
//     cost regression. Re-labelling an existing mark's `ttl` spends no slot, which is why
//     this is reachable where a genuinely new split is not.
//   - **1h entries must appear BEFORE 5m ones.** The head does, by construction: the
//     provider hashes `tools` → `system` → `messages`, so anything in the first two arrays
//     precedes every message breakpoint. This function only ever writes 1h into the head,
//     so it cannot produce the illegal order.
//   - **The 1h tier must actually arrive, and the grant depends on the model and the provider.**
//     Measured live on this gateway with fresh writes, one request each with the head labelled 1h:
//     `aws/claude-haiku-4-5` came back with `ephemeral_1h_input_tokens: 36,251` of 36,574 written
//     (granted); `aws/claude-sonnet-5` came back with 0 of 48,212 (refused, an otherwise normal 200).
//     That refusal was real but is out of date: on 2026-11-19 direct requests to the same gateway
//     (litellm 1.108.4, Bedrock), each writing a fresh ~12.6k-token system block with ttl 1h, were
//     granted on claude-sonnet-5, claude-sonnet-5-5, claude-opus-4-8, claude-opus-5-5 and
//     claude-haiku-5-5 (about 12.6k tokens each). So the `ttl` field reaches the provider, and
//     whether it is honoured varies with model, provider and date.
//
//     `Usage.CacheWrite1h` on a request that WROTE the entry says whether a request that asked for
//     1h got it. A 0 on a request that only read the head says nothing (a read writes nothing).
//
// The head-only shape protects only `tools` and `system`, a small part of a Claude Code prompt
// that other sessions keep warm anyway. The message history stays on the 5-minute tier. For long
// waits use the `1-hour-on-wait` strategy (fallback D): the main thread writes its first cold rebuild of a big
// prefix at 1 hour (RelabelAllTTL1h below) and gets no pings after it.
//
// Fails open: any parse trouble returns the input untouched.

// headTTLPaths are the arrays whose breakpoints sit in the hashed prefix ahead of every
// message — the head. `tools` and `system` only: a mark inside `messages` is the tail, and
// promoting it to 1h is both the losing blanket policy and the illegal ordering.
var headTTLPaths = [...]string{"tools", "system"}

// upgradeHeadTTL re-labels the head's existing cache breakpoints as one-hour entries and
// reports the token size of the prefix they cover.
//
// headTokens is the numerator of the head share f, and it is measured here because this is
// the only place that knows which marks were promoted. It is the honest size of the 1h
// entry: the tokens of `tools` plus the `system` blocks up to and including the LAST
// promoted mark. Everything after it stays on the 5m tier and is not part of the premium.
//
// minBytes gates it on the request's own size. A dollar filter, not a probability filter:
// gating this on the best available predictor of a long idle gap leaves the net unchanged
// (−$18.32 against −$18.34 blanket), because premium and benefit scale with the same
// `cache_write` on the same requests and multiplying both by a probability cannot change the
// sign. Gating on SIZE does change it (+$48.81 measured), because it excludes the
// small-prefix requests that pay a premium and can never produce a large miss.
//
// ponytail: the gate is evaluated per request, so a session growing across the threshold starts
// asking for 1h mid-conversation and a compaction can take it back — the head is then re-labelled
// and, because this never STRIPS an existing ttl, a request can carry 1h while its neighbours do
// not. Harmless while this is off or the provider refuses it (a differing ttl
// does not change the prefix hash, so neither direction costs a cache miss); if it is ever
// switched on for real, latch the decision per session instead of recomputing it.
//
// The gate is a size in BYTES of the request body, not an estimate of tokens. This runs before
// any byte offset into the body is taken and therefore before anything has been tokenized, and a
// BPE pass over a whole request to decide a coarse threshold would cost more than the policy
// earns. A size gate has no provider rule behind it, so it says what it measures. The default,
// 200,000 bytes, is the old 50,000 "tokens" at 4 bytes each.
func upgradeHeadTTL(body []byte, provider bschemas.ModelProvider, minBytes int) (out []byte, upgraded bool, headTokens int) {
	if !explicitBreakpointProvider(provider) {
		return body, false, 0 // no explicit breakpoints, so no TTL to state
	}
	if len(body) < minBytes {
		return body, false, 0
	}
	next := body
	for _, arr := range headTTLPaths {
		res := gjson.GetBytes(next, arr)
		if !res.Exists() || !res.IsArray() {
			continue
		}
		elems := res.Array()
		for i := range elems {
			// Only an EXISTING mark is promoted. Writing a `cache_control` where there was
			// none would add a breakpoint, and on the 16.1% of requests already at the cap
			// of four that is a 400 from the provider rather than a worse price.
			cc := elems[i].Get("cache_control")
			if !cc.IsObject() {
				continue
			}
			if cc.Get("ttl").String() == "1h" {
				// Already 1h — count it as head all the same, so the reported size matches
				// what the provider will bill at the 1h tier.
				upgraded = true
				continue
			}
			set, err := sjson.SetBytes(next, arr+"."+strconv.Itoa(i)+".cache_control.ttl", "1h")
			if err != nil {
				return body, false, 0 // fail open, whole-body: a half-labelled head is worse than none
			}
			next, upgraded = set, true
		}
	}
	if !upgraded {
		return body, false, 0
	}
	headTokens = headPrefixTokens(next)
	slog.Debug("context-guru: asked for the 1h cache tier on the head breakpoints",
		"provider", provider, "head_tokens", headTokens, "body_bytes", len(body))
	return next, true, headTokens
}

// headPrefixTokens counts the prefix the head's 1h entry covers: all of `tools`, plus the
// `system` blocks up to and including the last one carrying a breakpoint.
//
// Counted over the JSON of the tool declarations and the TEXT of the system blocks, which
// is what the provider hashes and bills. It is an estimate: BPE over our own
// reconstruction rather than the provider's block-granular accounting. So it is used for measuring f and never for
// pricing a request. The billed figure comes from `usage`.
//
// Only called when the upgrade actually fires, which is off by default and gated on size:
// a BPE pass over a ~48k-token head is not something to spend on every request.
func headPrefixTokens(body []byte) int {
	n := 0
	gjson.GetBytes(body, "tools").ForEach(func(_, v gjson.Result) bool {
		n += tokens.Count(v.Raw)
		return true
	})
	sys := gjson.GetBytes(body, "system")
	if !sys.Exists() {
		return n
	}
	if !sys.IsArray() {
		return n + tokens.Count(sys.String()) // a string system prompt is the whole head
	}
	blocks := sys.Array()
	last := -1
	for i := range blocks {
		if blocks[i].Get("cache_control").IsObject() {
			last = i
		}
	}
	for i := 0; i <= last && i < len(blocks); i++ {
		n += tokens.Count(blocks[i].Get("text").String())
	}
	return n
}

// RelabelAllTTL1h re-labels EVERY existing cache breakpoint of a body as a one-hour entry: tools,
// system and messages. BodyOpts uses it on a REAL main-thread request in the 1-hour modes D (1-hour-on-wait)
// and C (1-hour-always) (#1261): such a request writes at 1 hour, so nothing is switched. The keeper no
// longer uses it on a keep-alive ping (v0.7.12): a 5-minute to 1-hour READ keeps the entry on Haiku 5.5
// but not on Opus 5.5 (direct to the gateway, 2026-11-30), so the result depends on the model.
//
// The same three constraints as upgradeHeadTTL hold, and each is why this is safe:
//
//   - It adds no breakpoint. It only sets `ttl` on a mark the client already sent, so the cap of
//     four is not touched.
//   - The order rule (1h entries before 5m ones) holds because NO breakpoint is left at 5m: all
//     of them are 1h.
//   - It never strips an existing ttl and sets "1h" on every mark, so a second call changes
//     nothing (idempotent).
//
// A request with no breakpoint is returned untouched. It fails open: any edit error returns the
// input body whole, never half-labelled.
func RelabelAllTTL1h(body []byte, provider bschemas.ModelProvider) (out []byte, upgraded bool) {
	if !explicitBreakpointProvider(provider) || len(body) == 0 {
		return body, false
	}
	next := body
	// relabel sets ttl on the mark at path when it is an object that does not ask 1h yet. A mark
	// that already asks 1h counts as upgraded: the request is a 1h request all the same.
	relabel := func(path string, cc gjson.Result) bool {
		if !cc.IsObject() {
			return true
		}
		upgraded = true
		if cc.Get("ttl").String() == "1h" {
			return true
		}
		set, err := sjson.SetBytes(next, path+".ttl", "1h")
		if err != nil {
			return false
		}
		next = set
		return true
	}
	// The top-level mark of automatic caching is a mark too (#1279).
	if !relabel("cache_control", gjson.GetBytes(next, "cache_control")) {
		return body, false
	}
	for _, arr := range headTTLPaths {
		res := gjson.GetBytes(next, arr)
		if !res.IsArray() {
			continue
		}
		for i, el := range res.Array() {
			if !relabel(arr+"."+strconv.Itoa(i)+".cache_control", el.Get("cache_control")) {
				return body, false
			}
		}
	}
	msgs := gjson.GetBytes(next, "messages")
	if msgs.IsArray() {
		for i, m := range msgs.Array() {
			base := "messages." + strconv.Itoa(i)
			if !relabel(base+".cache_control", m.Get("cache_control")) {
				return body, false
			}
			content := m.Get("content")
			if !content.IsArray() {
				continue
			}
			for j, blk := range content.Array() {
				if !relabel(base+".content."+strconv.Itoa(j)+".cache_control", blk.Get("cache_control")) {
					return body, false
				}
			}
		}
	}
	if !upgraded {
		return body, false
	}
	return next, true
}

// RelabelPrefixBodyForAsk is the host's half of the 1-hour sweep question (#1561). A host PrefixAsker calls it
// on the stashed body before it appends the ask. When the caller asked for 1-hour markers
// (components.WithOneHourMarkers) it relabels every marker, as the 1-hour ping does, and reports what it did
// (components.NoteOneHour). The ask the host appends then copies a marker that is already at 1 hour. Without a
// request, or on a provider with no explicit marker, it returns body as it is. It never changes body in place.
// Deprecated: since v0.7.12 the keeper never asks for 1-hour markers on a prefix call, so this is inert. It
// stays so that a host (Cortex) that calls it still builds. Removed in the release after v0.7.12 (N+1).
//
// It stays as it is (not a pass-through): it relabels only for a context made by components.WithOneHourMarkers,
// and the keeper makes none, so it already returns its input unchanged. A host that still sets one keeps
// a working relabel until N+1.
func RelabelPrefixBodyForAsk(ctx context.Context, body []byte, provider bschemas.ModelProvider) []byte {
	if !components.OneHourRequested(ctx) {
		return body
	}
	out, relabelled := RelabelAllTTL1h(body, provider)
	components.NoteOneHour(ctx, relabelled)
	if relabelled {
		return out
	}
	return body
}

// relabelOps reports the relabel of RelabelAllTTL1h on the MESSAGES section, one rewrite
// per message whose bytes changed. before and after are the whole bodies. The tools and system
// sections are reported by the proxy, which diffs them (proxy/accountant_envelope.go); messages
// cannot be diffed there, because a pipeline component may have edited the same message.
//
// The ChangeID starts with "headttl:", the prefix the accountant library finds a held-longer
// entry by (design section 4.4): without it the library books no rescue for a gap past 5 minutes.
// It comes from the message as it was before the relabel, without its cache marks, so the same
// message has the same ChangeID on every request, whatever mark the client moved (#1595).
func relabelOps(before, after []byte) []accountant.Operation {
	b, a := gjson.GetBytes(before, "messages").Array(), gjson.GetBytes(after, "messages").Array()
	if len(b) != len(a) {
		return nil
	}
	var ops []accountant.Operation
	for i := range b {
		if b[i].Raw == a[i].Raw {
			continue
		}
		ops = append(ops, accountant.Operation{
			Kind:       accountant.KindRewrite,
			Operator:   accwire.Operator(accwire.OpHeadTTL),
			At:         accountant.Position{Section: accountant.SectionMessages, Index: i},
			SizeBefore: accountant.Size{Bytes: len(b[i].Raw)},
			SizeAfter:  accountant.Size{Bytes: len(a[i].Raw)},
			ChangeID:   accwire.ContentChangeID("headttl:", json.RawMessage(b[i].Raw)),
		})
	}
	return ops
}
