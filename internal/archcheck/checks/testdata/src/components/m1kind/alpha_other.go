package m1kind

import (
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
)

func alphaOther(st store.Store, m schemas.ChatMessage) {
	st.Put("k", []byte(schema.MessageText(m))) // want `component alpha reads .* says it keeps nothing`
}
