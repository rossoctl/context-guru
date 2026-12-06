package m1kind

import (
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
)

func init() { components.Register("alpha_beta", newAlphaBeta) } // row kind: content

func newAlphaBeta(raw []byte) (any, error) { return nil, nil }

func alphaBeta(st store.Store, m schemas.ChatMessage) {
	st.Put("k", []byte(schema.MessageText(m)))
}
