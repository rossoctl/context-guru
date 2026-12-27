package accrec

import "testing"

// Each body below is a real shape. The source of each one is named beside it. No wording was made up for this test.
func TestClassifyProviderError(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   ProviderError
	}{
		{
			// Observed from the Anthropic API: components/offload/summarize_async.go, "400 prompt is too long: 203,705 > 200,000".
			// The envelope is the Anthropic error shape of proxy/effortoffer_test.go.
			name: "anthropic prompt too long, pair", status: 400,
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 203,705 > 200,000"}}`,
			want: ProviderError{Type: "invalid_request_error", Class: ErrClassPromptTooLong, PromptTokens: 203705, Limit: 200000},
		},
		{
			// Same wording with "tokens" and "maximum" spelled out. A variant of the observed form: the pair and the
			// word order are the observed ones.
			name: "pair with the word tokens", status: 400,
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 203705 tokens > 200000 maximum"}}`,
			want: ProviderError{Type: "invalid_request_error", Class: ErrClassPromptTooLong, PromptTokens: 203705, Limit: 200000},
		},
		{
			// dynamo lib/frontend/llm/src/http/service/anthropic.rs, test at line 1905 (Anthropic-compatible frontend).
			name: "context length sentence", status: 400,
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: this model's maximum context length is 8192 tokens, but the prompt contains 9000 tokens. Please reduce the length of the messages."}}`,
			want: ProviderError{Type: "invalid_request_error", Class: ErrClassPromptTooLong, PromptTokens: 9000, Limit: 8192},
		},
		{
			// dynamo lib/error/src/http.rs: a prompt exactly at the limit.
			name: "no room for output", status: 400,
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: this model's maximum context length is 8192 tokens and the prompt contains 8192 tokens, which leaves no room for output. Please reduce the length of the messages."}}`,
			want: ProviderError{Type: "invalid_request_error", Class: ErrClassPromptTooLong, PromptTokens: 8192, Limit: 8192},
		},
		{
			// dynamo lib/frontend/llm/src/http/service/anthropic.rs, test at line 1956: the prompt fits, max_tokens does not.
			name: "max_tokens too large", status: 400,
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"this model's maximum context length is 8192 tokens. However, the request would use 4000 prompt tokens plus 5000 requested output tokens (9000 tokens total). Please reduce the length of the messages or the requested output."}}`,
			want: ProviderError{Type: "invalid_request_error", Class: ErrClassMaxTokensTooLarge, PromptTokens: 4000, MaxTokens: 5000, Limit: 8192},
		},
		{
			// The OpenAI-style flat shape of the vLLM test in llm-d-router pkg/common/request/errors_test.go:118.
			// The message has no numbers, so it has no class, and the flat shape has no error.type.
			name: "flat shape, no numbers", status: 400,
			body: `{"object":"error","message":"prompt is too long","type":"BadRequestError","param":null,"code":400}`,
			want: ProviderError{},
		},
		{
			// proxy/effortoffer_test.go:170: the message without numbers. Only the type stays.
			name: "message without numbers", status: 400,
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`,
			want: ProviderError{Type: "invalid_request_error"},
		},
		{
			// proxy/proxy.go: the proxy's own request_too_large refusal, with a free-text message. Only the type stays.
			name: "unknown message keeps only the type", status: 413,
			body: `{"type":"error","error":{"type":"request_too_large","message":"tool search_orders field items[3].sku is bad: SECRET-INPUT-TEXT","limit_bytes":33554432}}`,
			want: ProviderError{Type: "request_too_large"},
		},
		{name: "a 5xx has no class", status: 529, body: `{"type":"error","error":{"type":"overloaded_error","message":"prompt is too long: 9 > 8"}}`, want: ProviderError{}},
		{name: "a 2xx has no class", status: 200, body: `{"error":{"type":"x"}}`, want: ProviderError{}},
		{name: "not JSON", status: 400, body: `<html>prompt is too long: 9 > 8</html>`, want: ProviderError{}},
		{name: "empty body", status: 400, body: ``, want: ProviderError{}},
		{
			// A type that holds text, not an identifier, is dropped.
			name: "type with text is dropped", status: 400,
			body: `{"error":{"type":"bad request: secret value 42","message":"x"}}`,
			want: ProviderError{},
		},
		{
			// A limit of 16 or more digits is not read as its first 15 digits.
			name: "huge limit", status: 400,
			body: `{"error":{"type":"invalid_request_error","message":"prompt is too long: 5 > 12345678901234567890123"}}`,
			want: ProviderError{Type: "invalid_request_error"},
		},
		{
			// The limit may end a sentence.
			name: "limit before a full stop", status: 400,
			body: `{"error":{"type":"invalid_request_error","message":"prompt is too long: 203,705 > 200,000."}}`,
			want: ProviderError{Type: "invalid_request_error", Class: ErrClassPromptTooLong, PromptTokens: 203705, Limit: 200000},
		},
		{
			// Numbers too long to be a token count do not match.
			name: "huge number", status: 400,
			body: `{"error":{"type":"invalid_request_error","message":"prompt is too long: 99999999999999999999999 > 5"}}`,
			want: ProviderError{Type: "invalid_request_error"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyProviderError(tc.status, []byte(tc.body)); got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The result type holds no free text: the only strings are Type (a plain identifier) and Class (a fixed value).
func TestClassifyProviderErrorKeepsNoMessageText(t *testing.T) {
	body := `{"error":{"type":"invalid_request_error","message":"prompt is too long: 10 > 5 and tool SECRET-NAME is bad"}}`
	got := ClassifyProviderError(400, []byte(body))
	if got.Class != ErrClassPromptTooLong || got.PromptTokens != 10 || got.Limit != 5 {
		t.Fatalf("got %+v", got)
	}
	for _, s := range []string{got.Type, got.Class} {
		if len(s) > 0 && (s == "SECRET-NAME" || len(s) > 64) {
			t.Errorf("a field holds message text: %q", s)
		}
	}
}
