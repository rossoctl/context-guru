package proxy

import (
	"context"
	"strings"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/bodystash"
	"github.com/rossoctl/context-guru/cheapmodel"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/schema"
)

// PREFIX ASKS — putting a question to the request's own model with the previous turn's SENT body as
// the prefix, so the provider reads its prompt cache instead of being re-sent the transcript.
//
// This file keeps the host glue: the askers that build a cheap-model call over a stashed body, and
// the per-request construction (prefixAskerFor, prefixAskerForAPI, chatPrefixAsker) that gates on
// the route's provider and dialect. The stash itself — the bounded, thread-keyed body cache — is the
// library package bodystash. See bodystash's own comment for WHY THE SENT BODY, the bounds, the two
// bodies (forwarded for the append, preBody for the coverage check) and the drift vs Cortex.
//
// ON BY DEFAULT, which is a deliberate inversion of how this shipped on the branch it comes from.
// There it was gated off behind CONTEXT_GURU_PREFIX_ASK, on the reasoning that "a feature whose
// benefit is a cache hit should not be on by default in a host that cannot verify the hit". We CAN
// verify it: PrefixUsage is returned rather than merely recorded, precisely so the caller can gate
// on it, and extract_llm_sweep declines when the read did not happen instead of falling back.

// PrefixStashOversized returns the count of bodies the stash refused as over its per-body cap, for
// /stats. It forwards bodystash's own counter so existing call sites keep one name.
func PrefixStashOversized() int64 { return bodystash.PrefixStashOversized() }

// AskCovered implements components.PrefixCoveredAsker: coverage check and ask on one snapshot.
func (p prefixAsker) AskCovered(ctx context.Context, session string, count int, hash, ask string) (string, components.PrefixUsage, error) {
	body, err := p.stash.SnapshotCovering(session, count, hash)
	if err != nil {
		return "", components.PrefixUsage{}, err
	}
	reply, u, err := p.cli.CompletePrefixed(ctx, body, ask)
	return reply, components.PrefixUsage(u), err
}

// readText renders the messages of a stashed forwarded body as one string, the way the sweep flattens a
// transcript to check a quote. It is the text the model read.
func readText(provider bschemas.ModelProvider, forwarded []byte) string {
	var b strings.Builder
	for _, m := range apply.NormalizeMessages(provider, forwarded) {
		b.WriteString(schema.MessageText(m))
		b.WriteByte('\n')
	}
	return b.String()
}

// AskRead implements components.PrefixReadAsker: one snapshot for the coverage check, the ask and the
// text the model read.
func (p prefixAsker) AskRead(ctx context.Context, session string, count int, hash, ask string) (string, components.PrefixUsage, string, error) {
	body, prov, err := p.stash.SnapshotRead(session, count, hash)
	if err != nil {
		return "", components.PrefixUsage{}, "", err
	}
	reply, u, err := p.cli.CompletePrefixed(ctx, body, ask)
	return reply, components.PrefixUsage(u), readText(prov, body), err
}

// AskCovered implements components.PrefixCoveredAsker for the Responses route.
func (p responsesPrefixAsker) AskCovered(ctx context.Context, session string, count int, hash, ask string) (string, components.PrefixUsage, error) {
	body, err := p.stash.SnapshotCovering(session, count, hash)
	if err != nil {
		return "", components.PrefixUsage{}, err
	}
	reply, u, err := p.cli.CompletePrefixedResponses(ctx, body, ask)
	return reply, components.PrefixUsage(u), err
}

// prefixAsker is the components.PrefixAsker the pipeline receives. Created per request and holds no
// lock; the stash owns its own.
type prefixAsker struct {
	stash *bodystash.Stash
	cli   cheapmodel.Anthropic
}

type responsesPrefixAsker struct {
	stash *bodystash.Stash
	cli   cheapmodel.OpenAI
}

func (p responsesPrefixAsker) Ask(ctx context.Context, session, ask string) (string, components.PrefixUsage, error) {
	body := p.stash.Get(session)
	if len(body) == 0 {
		return "", components.PrefixUsage{}, components.ErrNoPrefix
	}
	reply, u, err := p.cli.CompletePrefixedResponses(ctx, body, ask)
	return reply, components.PrefixUsage(u), err
}

// CoversSpan implements components.PrefixCoverage by delegating to the stash this asker reads
// through Ask — the asker value itself is what a caller type-asserts
// (c.PrefixAsk.(components.PrefixCoverage)), so the method has to live here, not only on
// *bodystash.Stash, or the assertion always fails and the stale-prefix guard never actually runs.
func (p responsesPrefixAsker) CoversSpan(session string, count int, hash string) bool {
	return p.stash.CoversSpan(session, count, hash)
}

// Ask appends the question to this session's last forwarded body and returns the model's text plus
// what it actually cost. A missing stash is an ERROR rather than a silent empty answer, so the caller
// can tell "there was no prefix to read" from "the model declined to act" — the distinction the
// counters exist to preserve.
func (p prefixAsker) Ask(ctx context.Context, session, ask string) (string, components.PrefixUsage, error) {
	body := p.stash.Get(session)
	if len(body) == 0 {
		return "", components.PrefixUsage{}, components.ErrNoPrefix
	}
	reply, u, err := p.cli.CompletePrefixed(ctx, body, ask)
	return reply, components.PrefixUsage(u), err
}

// CoversSpan implements components.PrefixCoverage by delegating to the stash this asker reads
// through Ask — see responsesPrefixAsker.CoversSpan's own comment for why this cannot live only
// on *bodystash.Stash.
func (p prefixAsker) CoversSpan(session string, count int, hash string) bool {
	return p.stash.CoversSpan(session, count, hash)
}

// prefixAskerFor builds the asker for one request, or nil when a precondition is missing.
//
// ANTHROPIC ONLY: the appended-message construction and the tool_choice/tools cache-key facts were
// measured on that dialect, and guessing at another provider's cache semantics is how a claimed
// cache read becomes a silent 10x bill.
//
// NO PRE-FLIGHT STASH CHECK. The first turn of a session has nothing stashed, and that case must
// surface as an error from Ask — counted, and declined — rather than as a nil asker. A nil asker is
// indistinguishable from "the route cannot support this at all", which is exactly how a session-key
// mismatch would stay invisible.
func (h *Handler) prefixAskerFor(provider bschemas.ModelProvider, models components.ModelSpec) components.PrefixAsker {
	if provider != bschemas.Anthropic {
		return nil
	}
	cli, ok := models.Incoming.(cheapmodel.Anthropic)
	if !ok {
		// No incoming client means the component would get the STATIC cheap model, which lives in a
		// different cache namespace and could not read this prefix anyway.
		return nil
	}
	// THE REPLY BUDGET, set here because this is where the prefix-ask client is built and the default
	// is sized for something else entirely. Without it the reply is capped at DefaultMaxTokens and a
	// verdict array over a long candidate list is cut off mid-flight — which parses as nothing and is
	// indistinguishable from a model that declined to act. See PrefixAskMaxTokens.
	cli.MaxTokens = cheapmodel.PrefixAskMaxTokens
	return prefixAsker{stash: h.sent, cli: cli}
}

// Responses differs only in the request/response wire shape: the sweep's
// selection, read-verification and fallback decisions remain in the component.
func (h *Handler) prefixAskerForAPI(provider bschemas.ModelProvider, api string, models components.ModelSpec) components.PrefixAsker {
	wire := schema.WireFor(string(provider), api)
	if !schema.IsResponses(wire) {
		if provider == bschemas.OpenAI && wire == schema.WireOpenAI {
			return h.chatPrefixAsker(models)
		}
		return h.prefixAskerFor(provider, models)
	}
	cli, ok := models.Incoming.(cheapmodel.OpenAI)
	if !ok {
		return nil
	}
	cli.MaxTokens = cheapmodel.PrefixAskMaxTokens
	return responsesPrefixAsker{stash: h.sent, cli: cli}
}

// chatPrefixAsker is the asker for the OpenAI Chat Completions wire. It is shared core and holds no
// route-specific code.
//
// THE CLIENT is the incoming one as built, so its path and auth scheme are the route agent's
// ModelTarget (IBM Bob: /inference/v1/chat/completions and Apikey), or /v1/chat/completions and
// Bearer by default. A wrong target gets a non-200, the sweep declines, and the request goes on
// unchanged (fail open).
//
// THE CACHE CHECK stays the sweep's: prefixAskCacheOK reads prompt_tokens_details.cached_tokens and
// refuses a read of 0 (#725). Both IBM Bob backends report cache reads (#975 captures).
func (h *Handler) chatPrefixAsker(models components.ModelSpec) components.PrefixAsker {
	cli, ok := models.Incoming.(cheapmodel.OpenAI)
	if !ok {
		return nil
	}
	cli.MaxTokens = cheapmodel.PrefixAskMaxTokens
	return chatPrefixAsker{stash: h.sent, cli: cli}
}

type chatPrefixAsker struct {
	stash *bodystash.Stash
	cli   cheapmodel.OpenAI
}

func (p chatPrefixAsker) Ask(ctx context.Context, session, ask string) (string, components.PrefixUsage, error) {
	body := p.stash.Get(session)
	if len(body) == 0 {
		return "", components.PrefixUsage{}, components.ErrNoPrefix
	}
	reply, u, err := p.cli.CompletePrefixedChat(ctx, body, ask)
	return reply, components.PrefixUsage(u), err
}

func (p chatPrefixAsker) AskCovered(ctx context.Context, session string, count int, hash, ask string) (string, components.PrefixUsage, error) {
	body, err := p.stash.SnapshotCovering(session, count, hash)
	if err != nil {
		return "", components.PrefixUsage{}, err
	}
	reply, u, err := p.cli.CompletePrefixedChat(ctx, body, ask)
	return reply, components.PrefixUsage(u), err
}

func (p chatPrefixAsker) CoversSpan(session string, count int, hash string) bool {
	return p.stash.CoversSpan(session, count, hash)
}
