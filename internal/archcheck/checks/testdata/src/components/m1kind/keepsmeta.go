package m1kind

import (
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
)

func init() { components.Register("keepsmeta", newKeepsMeta) } // row kind: metadata

func newKeepsMeta(raw []byte) (any, error) { return nil, nil }

func keepMeta(st store.Store, m schemas.ChatMessage) {
	st.Put("k", []byte(schema.MessageText(m))) // want `component keepsmeta reads .* says it keeps metadata only`
}
