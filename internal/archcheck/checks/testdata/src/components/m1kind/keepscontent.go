package m1kind

import (
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
)

func init() { components.Register("keepscontent", newKeepsContent) } // row kind: content, and it keeps

func newKeepsContent(raw []byte) (any, error) { return nil, nil }

func kc(st store.Store, m schemas.ChatMessage) {
	store.PutStash(st, "k", []byte(schema.MessageText(m)))
}
