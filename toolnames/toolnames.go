// Package toolnames holds the fixed names of the host's own tool-search tools, so a package that
// only needs to recognize or declare one of them does not have to import tooldefer (and, with it,
// tooldefer's own dependencies, store included).
//
// tooldefer re-exports these as tooldefer.ClientSearchName/SearchName/SearchType, unchanged, so an
// existing caller of those names does not break. eventfacts (accountant#85's tool-decl/message-
// shape event builders) imports this package directly instead, since it must stay a dependency-
// light leaf: see eventfacts's own package comment.
package toolnames

// ClientSearchName is the host's own cross-wire search tool (tooldefer/clientsearch.go's "option
// B"): added as an ordinary function tool on Chat Completions and Responses, for a model that
// ignores defer_loading.
const ClientSearchName = "context_guru_tools"

// SearchType and SearchName are Anthropic's own provider-hosted tool search (tool_search_tool_
// bm25), the one tooldefer adds when it defers a tool on the Anthropic wire. The version in
// SearchType is pinned: an unknown date is a 400.
const (
	SearchType = "tool_search_tool_bm25_20251119"
	SearchName = "tool_search_tool_bm25"
)
