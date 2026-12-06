// Package schemas is a stub of the bifrost chat schema for the m1 testdata.
package schemas

type ChatMessageRole string

type ChatContentBlock struct {
	Type    string
	Text    *string
	Refusal *string
}

type ChatMessageContent struct {
	ContentStr    *string
	ContentBlocks []ChatContentBlock
}

type ChatToolMessage struct {
	ToolCallID *string
}

type ChatAssistantMessageToolCallFunction struct {
	Name      *string
	Arguments string
}

type ChatAssistantMessageToolCall struct {
	ID       *string
	Function ChatAssistantMessageToolCallFunction
}

type ChatAssistantMessage struct {
	Reasoning *string
	ToolCalls []ChatAssistantMessageToolCall
}

type ChatMessage struct {
	Name    *string
	Role    ChatMessageRole
	Content *ChatMessageContent
	*ChatToolMessage
	*ChatAssistantMessage
}

type BifrostChatRequest struct {
	Model string
	Input []ChatMessage
}
