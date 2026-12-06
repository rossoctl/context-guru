package m1kind

import (
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
)

// "keepsmeta2" is not "keepsmeta" and not "keepsmeta_...": no component owns this file.
func unowned(st store.Store, m schemas.ChatMessage) {
	st.Put("k", []byte(schema.MessageText(m)))
}
