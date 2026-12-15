package accrec

import (
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/internal/tokens"
	"github.com/tidwall/gjson"
)

// This file builds the H-sourced half of §6.5 Request structure (docs/events/events.md):
// <copy>.S.tokens for each section (tools/system/messages) and one <copy>.tokens_basis per body
// copy. accountant's own Body (A, Sub-plan C6a) hashes bytes and positions only -- never tokens,
// and never keeps the position's own bytes once hashed (PosHash's own comment, "holds hashes and
// sizes only", R2) -- so this is a second, independent read of the same raw body, for the events
// record alone, counted with this repo's own tokenizer (internal/tokens.Count, o200k_base; see its
// own doc for what that under/over-counts against a real provider tokenizer). tokens_basis is
// always "estimate" here: context-guru makes no provider token-count call on the request path, so
// "provider" (an exact figure) never applies; a later sub-plan that adds one can set it.
//
// accwire.For(raw).Sections gives the SAME tools/system/messages split Body's own A-sourced byte
// counts use (accwire's own scan, the Responses instructions/input fallback included) -- not a
// second guess at where one section ends and the next begins, so a researcher's tokens-per-byte
// ratio for one section is a ratio of the SAME bytes on both sides.

// BuildTokenCounts counts §6.5's per-section tokens of one body copy (client or forwarded).
// toolsTokens/systemTokens/messagesTokens are nil only when raw has no messages (or input)
// array at all -- accwire.For's own signal that there is no conversation to hash, mirrored here as
// absent (E4: unknown, not a false zero) rather than copying Body's own all-zero answer for that
// case (a known, separately documented gap on the A side, docs/data-dependence's own C6a note).
// Once a conversation exists, an EMPTY section (no tools declared, no system prompt) is a real 0,
// not absent: the host did count it, and found nothing there.
func BuildTokenCounts(raw []byte) (toolsTokens, systemTokens, messagesTokens *int, basis string) {
	if !gjson.ValidBytes(raw) {
		return nil, nil, nil, ""
	}
	toolsSec, systemSec, messagesSec := accwire.For(raw).Sections(raw)
	if !messagesSec.IsArray() {
		return nil, nil, nil, ""
	}
	t := sumSectionTokens(toolsSec)
	var s int
	switch {
	case systemSec.IsArray():
		s = sumSectionTokens(systemSec)
	case systemSec.Exists():
		s = tokens.Count(systemSec.Raw)
	}
	m := sumSectionTokens(messagesSec)
	return &t, &s, &m, "estimate"
}

// sumSectionTokens sums each position's own raw JSON text (the whole element: braces, keys and
// all), the same text accwire.body.go's own "add" measures for Bytes/PosHash -- a token count a
// researcher can set against the A-sourced S.bytes of the identical position, not a count of some
// decoded subset of it.
func sumSectionTokens(sec gjson.Result) int {
	var n int
	sec.ForEach(func(_, v gjson.Result) bool {
		n += tokens.Count(v.Raw)
		return true
	})
	return n
}
