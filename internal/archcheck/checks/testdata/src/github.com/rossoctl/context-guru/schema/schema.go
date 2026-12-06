// Package schema is a stub of the schema package of this repo for the m1 testdata.
package schema

import "github.com/maximhq/bifrost/core/schemas"

func MessageText(m schemas.ChatMessage) string         { return "" }
func BlockText(b schemas.ChatContentBlock) string      { return "" }
func TextTokens(s string) int                          { return 0 }
func MessagesTokens(r *schemas.BifrostChatRequest) int { return 0 }

type ToolCall struct {
	Name string
	Args string
}

func (t ToolCall) Command() string { return t.Name }
