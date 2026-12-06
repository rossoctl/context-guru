package m1kind

import (
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
)

// The longest stem wins: this file belongs to alpha_beta (content), not to alpha (none).
func alphaBetaX(st store.Store, m schemas.ChatMessage) {
	st.Put("k", []byte(schema.MessageText(m)))
}
