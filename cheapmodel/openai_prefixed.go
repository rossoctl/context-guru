package cheapmodel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/rossoctl/context-guru/adjudicate"
)

// CompletePrefixedResponses asks the incoming Responses model one question over
// the exact request body previously accepted upstream. The only prompt change is
// one trailing user item, preserving the implicit-cache prefix and opaque input.
func (o OpenAI) CompletePrefixedResponses(ctx context.Context, prefixBody []byte, ask string) (string, PrefixUsage, error) {
	var usage PrefixUsage
	if !gjson.GetBytes(prefixBody, "input").IsArray() {
		return "", usage, fmt.Errorf("cheapmodel: Responses prefix has no input array")
	}
	body, err := sjson.SetBytes(prefixBody, "input.-1", map[string]any{"role": "user", "content": ask})
	if err != nil {
		return "", usage, err
	}
	maxTok := o.MaxTokens
	if maxTok == 0 {
		maxTok = PrefixAskMaxTokens
	}
	// Unlike anthropic.go's CompletePrefixed, no fix needed here: Responses' reasoning control is
	// a qualitative effort level, not a token budget, so there's no field max_output_tokens could contradict.
	if body, err = sjson.SetBytes(body, "max_output_tokens", maxTok); err != nil {
		return "", usage, err
	}
	body, _ = sjson.DeleteBytes(body, "stream")
	respBody, err := send(ctx, o.D, o.Ref, bschemas.OpenAI, "/v1/responses", "prefixed Responses ",
		http.Header{"Content-Type": {"application/json"}}, body)
	if err != nil {
		return "", usage, err
	}
	// Usage is read and filled into usage BEFORE the output decode, and returned with any decode
	// error below, for the same reason as CompletePrefixed in anthropic.go (#1880).
	tiers, usable := usageFromBody(respBody)
	usage.CacheRead, usage.CacheWrite = int(tiers.CacheRead), int(tiers.CacheWrite)
	usage.Fresh, usage.Output = int(tiers.FreshInput), int(tiers.Output)
	var out struct {
		Output []struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	decodeErr := json.Unmarshal(respBody, &out)
	if decodeErr == nil || usable {
		recordUsageCache(ctx, o.Model, usage.Fresh, usage.Output, usage.CacheWrite, usage.CacheRead)
	}
	if decodeErr != nil {
		return "", usage, decodeErr
	}
	// usage.Blocks and usage.OtherTool are filled BEFORE either return below -- see
	// cheapmodel.PrefixUsage's doc comments (context-guru#164).
	descs := make([]string, 0, len(out.Output))
	for _, item := range out.Output {
		if item.Type == "function_call" {
			descs = append(descs, "function_call:"+item.Name)
		} else {
			descs = append(descs, item.Type)
		}
	}
	usage.Blocks, usage.OtherTool = prefixReplyShape(descs)
	var text strings.Builder
	for _, item := range out.Output {
		if item.Type == "function_call" && item.Name == adjudicate.ToolName && item.Arguments != "" {
			usage.ViaTool = true
			return item.Arguments, usage, nil
		}
	}
	for _, item := range out.Output {
		if item.Type != "message" {
			continue
		}
		for _, block := range item.Content {
			if block.Type == "output_text" {
				text.WriteString(block.Text)
			}
		}
	}
	return text.String(), usage, nil
}

// CompletePrefixedChat asks the incoming Chat Completions model one question over the exact request
// body previously accepted upstream. The only prompt change is one trailing user message, so the
// provider's automatic prefix cache (it matches the longest shared prefix) is read, not re-written.
//
// tools and tool_choice stay exactly as the prefix had them: tools are part of the cache key, and the
// model may call context_guru_adjudicate when the request declares it. The reply is read from that
// call when present and from message.content otherwise, so the method works with or without the
// declaration. The cache READ is judged by the caller from the returned usage
// (prompt_tokens_details.cached_tokens).
//
// The path and credential are the incoming client's own (o.Ref and o.Path). A wrong path or auth
// scheme fails here with a non-200, and the caller fails open.
func (o OpenAI) CompletePrefixedChat(ctx context.Context, prefixBody []byte, ask string) (string, PrefixUsage, error) {
	var usage PrefixUsage
	if !gjson.GetBytes(prefixBody, "messages").IsArray() {
		return "", usage, fmt.Errorf("cheapmodel: Chat prefix has no messages array")
	}
	body, err := sjson.SetBytes(prefixBody, "messages.-1", map[string]any{"role": "user", "content": ask})
	if err != nil {
		return "", usage, err
	}
	maxTok := o.MaxTokens
	if maxTok == 0 {
		maxTok = PrefixAskMaxTokens
	}
	// Keep the field the client used. If it sent neither, use max_completion_tokens: reasoning
	// models reject max_tokens, and other Chat models accept max_completion_tokens.
	field := "max_completion_tokens"
	if gjson.GetBytes(prefixBody, "max_tokens").Exists() && !gjson.GetBytes(prefixBody, "max_completion_tokens").Exists() {
		field = "max_tokens"
	}
	if body, err = sjson.SetBytes(body, field, maxTok); err != nil {
		return "", usage, err
	}
	body, _ = sjson.DeleteBytes(body, "stream")
	body, _ = sjson.DeleteBytes(body, "stream_options")
	respBody, err := send(ctx, o.D, o.Ref, bschemas.OpenAI, o.chatPath(), "prefixed Chat ",
		http.Header{"Content-Type": {"application/json"}}, body)
	if err != nil {
		return "", usage, err
	}
	// Usage is read BEFORE the "is this JSON at all" gate below, and filled into usage
	// regardless of which way that gate goes: a reply gjson.ValidBytes rejects (say, truncated
	// mid-way through an unrelated trailing field) can still carry a complete, billed `usage`
	// object earlier in the body, and that object is what this call was for (#1880).
	tiers, usable := usageFromBody(respBody)
	usage.CacheRead, usage.CacheWrite = int(tiers.CacheRead), int(tiers.CacheWrite)
	usage.Fresh, usage.Output = int(tiers.FreshInput), int(tiers.Output)
	validJSON := gjson.ValidBytes(respBody)
	if validJSON || usable {
		recordUsageCache(ctx, o.Model, usage.Fresh, usage.Output, usage.CacheWrite, usage.CacheRead)
	}
	if !validJSON {
		return "", usage, fmt.Errorf("cheapmodel: prefixed Chat reply is not JSON")
	}
	msg := gjson.GetBytes(respBody, "choices.0.message")
	// usage.Blocks and usage.OtherTool are filled BEFORE either return below -- see
	// cheapmodel.PrefixUsage's doc comments (context-guru#164).
	//
	// NOT WIRE ORDER: tool_calls and content sit in separate JSON fields on one message, with no
	// shared order to read, so this always lists the tool calls first and the message second,
	// regardless of which the model "said" first. Anthropic and Responses report content blocks in
	// one array and so preserve real wire order; this path cannot.
	toolCalls := msg.Get("tool_calls").Array()
	descs := make([]string, 0, len(toolCalls)+1)
	for _, tc := range toolCalls {
		descs = append(descs, "tool_calls:"+tc.Get("function.name").String())
	}
	if content := chatContentText(msg.Get("content")); content != "" {
		descs = append(descs, "message")
	}
	usage.Blocks, usage.OtherTool = prefixReplyShape(descs)
	for _, tc := range toolCalls {
		if args := tc.Get("function.arguments").String(); tc.Get("function.name").String() == adjudicate.ToolName && args != "" {
			usage.ViaTool = true
			return args, usage, nil
		}
	}
	return chatContentText(msg.Get("content")), usage, nil
}

// chatContentText is message.content as text. It is a string, or a parts array whose text parts are
// joined (the same read as the Anthropic twin).
func chatContentText(c gjson.Result) string {
	if !c.IsArray() {
		return c.String()
	}
	var b strings.Builder
	for _, p := range c.Array() {
		if t := p.Get("text"); t.Exists() {
			b.WriteString(t.String())
		}
	}
	return b.String()
}
