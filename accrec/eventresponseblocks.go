package accrec

import "github.com/rossoctl/accountant/host/thinkcount"

// BuildResponseBlocks fills §6.6's resp.bytes/resp.blk.thinking (events.md §6.6): bytes is the
// response body's own size, thinking is the response's own thinking/redacted_thinking block count
// (thinking.Opaques, one entry per such block the host read off it — the same table thinkcount
// already keeps to price a returned block at its own count).
//
// resp.blk.text stays unfilled by this function: counting text blocks by type needs a new,
// per-dialect read of the response's own content blocks (Anthropic's "content" array, Responses'
// "output" items, Chat's message.content), which nothing on the request path builds today — left
// for a later sub-plan, the same way C8 left resp.bytes/.blk.* entirely absent.
func BuildResponseBlocks(bytes int64, thinking thinkcount.Response) (respBytes *int, blkThinking *int) {
	b := int(bytes)
	t := len(thinking.Opaques)
	return &b, &t
}
