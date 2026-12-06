package m1kind

import (
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
)

// This file is owned by keepsmeta: its name starts with the stem "keepsmeta_".
func extra(st store.Store, m schemas.ChatMessage) {
	st.Put("k", []byte(schema.MessageText(m))) // want `component keepsmeta reads`
}
