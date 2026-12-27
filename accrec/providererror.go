package accrec

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

// Classes of a provider 4xx answer. The list is fixed. A message that matches none of them has no class.
const (
	// ErrClassPromptTooLong: the prompt alone is over the model's window (PromptTokens, Limit).
	ErrClassPromptTooLong = "prompt_too_long"
	// ErrClassMaxTokensTooLarge: the prompt fits, but the prompt plus the requested output does not
	// (PromptTokens, MaxTokens, and Limit when the message names it). Lowering max_tokens is enough.
	ErrClassMaxTokensTooLarge = "max_tokens_too_large"
)

// ProviderError is what a host may keep of a provider 4xx answer. Every field is a fixed class, a number or
// the provider's own error type. It holds no part of the message text.
//
// The message can quote tool names, field paths and parts of the input, so it is never kept (the events
// spec says resp.error_kind is "never the error text"). A known message is mapped to a Class, and only the
// numbers in it are kept.
type ProviderError struct {
	// Type is the provider's error.type (for example invalid_request_error), or "" when the body names none or
	// the value is not a plain lower-case identifier.
	Type string
	// Class is one of the ErrClass* values, or "" for an unknown message.
	Class string
	// PromptTokens, MaxTokens and Limit are the numbers of the message. 0 means the message did not give it.
	PromptTokens, MaxTokens, Limit int64
}

// ClassifyProviderError reads the body of an upstream answer. status outside 400-499 gives the zero value.
// An unknown 4xx message gives only Type. It reads error.type and error.message of the Anthropic
// error shape, and the flat message of the OpenAI-style shape. It never returns the message.
//
// The wordings it knows, each with its source:
//
//   - `prompt is too long: 203,705 > 200,000`: observed from the Anthropic API on a 400
//     (components/offload/summarize_async.go, "Why waiting on a later turn IS worth it"). A variant with the word
//     "tokens" after the first number is read the same way.
//   - `prompt is too long: this model's maximum context length is 8192 tokens, but the prompt contains 9000 tokens.`
//     and the variant `... and the prompt contains N tokens, which leaves no room for output.`: the wording of
//     an Anthropic-compatible frontend (dynamo, lib/frontend/llm/src/http/service/anthropic.rs and
//     lib/error/src/http.rs, kept under ~/git/upstream-src at 2574d4f7).
//   - `... maximum context length is 8192 tokens. However, the request would use 4000 prompt tokens plus 5000
//     requested output tokens (9000 tokens total).`: same source, for a prompt that fits and a max_tokens that
//     does not.
//
// Anthropic's own wording for the last case ("input length and max_tokens exceed context limit") is not in this
// repository or in the upstream sources we keep, so it is not parsed: it has only Type until a real sample exists.
func ClassifyProviderError(status int, body []byte) ProviderError {
	if status < 400 || status > 499 || !gjson.ValidBytes(body) {
		return ProviderError{}
	}
	var pe ProviderError
	if t := gjson.GetBytes(body, "error.type").String(); plainIdent.MatchString(t) {
		pe.Type = t
	}
	msg := gjson.GetBytes(body, "error.message").String()
	if msg == "" {
		msg = gjson.GetBytes(body, "message").String()
	}
	classifyMessage(&pe, msg)
	return pe
}

// plainIdent bounds Type to a short lower-case identifier, so a body that puts text in the type field leaks none.
var plainIdent = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

var (
	// A number is read up to 15 characters, commas included. A digits-only limit of 16 or more characters does
	// not match, so the result has only the type. A comma-grouped one matches in part, its first 15 characters
	// (the comma after them satisfies the end of the pattern), so the limit reads truncated. No real provider
	// message has either.
	// prompt is too long: 203,705 > 200,000   |   prompt is too long: 203,705 tokens > 200,000 maximum
	reTooLongPair = regexp.MustCompile(`prompt is too long: ([0-9][0-9,]{0,14}) (?:tokens )?> ([0-9][0-9,]{0,14})(?:[^0-9]|$)`)
	// prompt is too long: this model's maximum context length is L tokens, but the prompt contains N tokens
	// ... and the prompt contains N tokens, which leaves no room for output
	reTooLongCtx = regexp.MustCompile(`^prompt is too long: this model's maximum context length is ([0-9]{1,12}) tokens(?:, but| and) the prompt contains ([0-9]{1,12}) tokens`)
	// ... maximum context length is L tokens. However, the request would use P prompt tokens plus O requested output tokens (T tokens total)
	reMaxTokens = regexp.MustCompile(`maximum context length is ([0-9]{1,12}) tokens\. However, the request would use ([0-9]{1,12}) prompt tokens plus ([0-9]{1,12}) requested output tokens`)
)

// classifyMessage sets Class and the numbers of pe from a known message. It keeps nothing else of msg.
func classifyMessage(pe *ProviderError, msg string) {
	if m := reTooLongPair.FindStringSubmatch(msg); m != nil {
		pe.Class, pe.PromptTokens, pe.Limit = ErrClassPromptTooLong, num(m[1]), num(m[2])
		return
	}
	if m := reTooLongCtx.FindStringSubmatch(msg); m != nil {
		pe.Class, pe.Limit, pe.PromptTokens = ErrClassPromptTooLong, num(m[1]), num(m[2])
		return
	}
	if m := reMaxTokens.FindStringSubmatch(msg); m != nil {
		pe.Class, pe.Limit, pe.PromptTokens, pe.MaxTokens = ErrClassMaxTokensTooLarge, num(m[1]), num(m[2]), num(m[3])
	}
}

// num parses a number with optional thousands commas. A value that does not parse is 0 (unknown).
func num(s string) int64 {
	n, err := strconv.ParseInt(strings.ReplaceAll(s, ",", ""), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}
