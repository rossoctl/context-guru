package cheapmodel

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/dispatch/dispatchtest"
)

// usageFromBody must record exactly when a real provider would have billed the call, and never
// when the body is not JSON at all (#1880).
func TestUsageFromBody(t *testing.T) {
	for name, tc := range map[string]struct {
		body     string
		wantOK   bool
		wantIn   int64
		wantOut  int64
		wantRead int64
	}{
		"ordinary anthropic usage": {
			body: `{"content":[{"type":"text","text":"hi"}],` +
				`"usage":{"input_tokens":5,"output_tokens":2,"cache_read_input_tokens":3}}`,
			wantOK: true, wantIn: 5, wantOut: 2, wantRead: 3,
		},
		"usage complete, body truncated right after it": {
			// Mirrors the bug: the provider billed and wrote a complete usage object, then the
			// content that follows never finished arriving (or never decodes). The object
			// itself is intact, so it must still be read.
			body:   `{"usage":{"input_tokens":5,"output_tokens":1},"content":[{"text":4`,
			wantOK: true, wantIn: 5, wantOut: 1,
		},
		"non-JSON body that merely contains the word usage": {
			body:   `<html><body>error, see usage docs</body></html>`,
			wantOK: false,
		},
		"usage is a string, not an object": {
			body:   `{"usage":"not an object"}`,
			wantOK: false,
		},
		"usage is null": {
			body:   `{"usage":null}`,
			wantOK: false,
		},
		"usage is an empty object": {
			body:   `{"usage":{}}`,
			wantOK: false,
		},
		"no usage field at all": {
			body:   `{"content":[{"type":"text","text":"hi"}]}`,
			wantOK: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			tiers, ok := usageFromBody([]byte(tc.body))
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (tiers=%+v)", ok, tc.wantOK, tiers)
			}
			if ok && (tiers.FreshInput != tc.wantIn || tiers.Output != tc.wantOut || tiers.CacheRead != tc.wantRead) {
				t.Fatalf("tiers = %+v, want in=%d out=%d read=%d", tiers, tc.wantIn, tc.wantOut, tc.wantRead)
			}
		})
	}
}

// THE BUG ITSELF (#1880): a billed Anthropic reply whose content cannot be decoded must still
// have its usage recorded, and the decode error must still reach the caller.
func TestCompleteBlocksRecordsUsageOnContentDecodeFailure(t *testing.T) {
	resetUsage()
	resetPrefixCache()
	t.Cleanup(resetPrefixCache)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// "text":42 is valid JSON but not a string -- decoding into the struct fails, exactly
		// as the issue's own example does.
		_, _ = io.WriteString(w, `{"content":[{"text":42}],`+
			`"usage":{"input_tokens":11,"output_tokens":3,"cache_read_input_tokens":7}}`)
	}))
	defer srv.Close()
	d, ref := dispatchtest.HTTP(srv.URL, nil)
	sys := strings.Repeat("stable preamble ", 400) // long enough to try for a breakpoint
	_, err := Anthropic{D: d, Ref: ref, Model: "aws/claude-sonnet-5"}.
		CompleteSystem(context.Background(), sys, "ask")
	if err == nil {
		t.Fatal("expected the content decode failure to be returned as an error")
	}
	calls, in, out := Usage()
	_, read := CacheUsage()
	if calls != 1 || in != 11 || out != 3 || read != 7 {
		t.Fatalf("usage not recorded despite a billed, undecodable reply: calls=%d in=%d out=%d read=%d",
			calls, in, out, read)
	}
	// The write slot must still be released on this path, or the prefix can never be cached
	// again for the life of the process (mirrors TestAFailedCallReleasesTheWriteSlot).
	blocks, _ := systemBlocks([]string{sys}, "aws/claude-sonnet-5")
	if !marked(blocks) {
		t.Fatal("the write slot was still held after a decode failure")
	}
}

// When the reply has NO usable usage AND the content fails to decode, nothing is recorded, but
// the write slot is still released (the deferred releasePrefix(false, false) must run).
func TestCompleteBlocksRecordsNothingWhenNeitherDecodeNorUsageSucceed(t *testing.T) {
	resetUsage()
	resetPrefixCache()
	t.Cleanup(resetPrefixCache)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"content":[{"text":42}]}`) // no usage at all
	}))
	defer srv.Close()
	d, ref := dispatchtest.HTTP(srv.URL, nil)
	sys := strings.Repeat("stable preamble ", 400)
	_, err := Anthropic{D: d, Ref: ref, Model: "aws/claude-sonnet-5"}.
		CompleteSystem(context.Background(), sys, "ask")
	if err == nil {
		t.Fatal("expected a decode error")
	}
	calls, _, _ := Usage()
	if calls != 0 {
		t.Fatalf("a call with no usable usage and a decode failure must not be recorded, calls=%d", calls)
	}
	blocks, _ := systemBlocks([]string{sys}, "aws/claude-sonnet-5")
	if !marked(blocks) {
		t.Fatal("the write slot was still held after a decode failure with no usage")
	}
}

// CompletePrefixed must return the billed usage ALONGSIDE the decode error, so a caller gating
// on the cache read (the whole reason to ask a prefixed question) still sees it.
func TestCompletePrefixedReturnsUsageOnContentDecodeFailure(t *testing.T) {
	resetUsage()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"content":[{"text":42}],`+
			`"usage":{"input_tokens":9,"output_tokens":4,"cache_read_input_tokens":19595}}`)
	}))
	defer up.Close()
	prefixBody := []byte(`{"model":"claude-sonnet-5","max_tokens":100,` +
		`"messages":[{"role":"user","content":"carry on"}]}`)
	d, ref := dispatchtest.HTTP(up.URL, nil)
	cli := Anthropic{D: d, Ref: ref, Model: "claude-sonnet-5"}
	_, usage, err := cli.CompletePrefixed(context.Background(), prefixBody, "judge")
	if err == nil {
		t.Fatal("expected the content decode failure to be returned as an error")
	}
	if usage.CacheRead != 19595 || usage.Fresh != 9 || usage.Output != 4 {
		t.Fatalf("usage not filled on the error path: %+v", usage)
	}
	calls, in, out := Usage()
	_, read := CacheUsage()
	if calls != 1 || in != 9 || out != 4 || read != 19595 {
		t.Fatalf("usage not recorded despite a billed, undecodable reply: calls=%d in=%d out=%d read=%d",
			calls, in, out, read)
	}
}

// post (OpenAI's shared transport) must record usage even when choices fails to decode.
func TestOpenAIPostRecordsUsageOnChoicesDecodeFailure(t *testing.T) {
	resetUsage()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":42}}],`+
			`"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":1}}}`)
	}))
	defer srv.Close()
	d, ref := dispatchtest.HTTP(srv.URL, nil)
	_, err := OpenAI{D: d, Ref: ref, Model: "m"}.Complete(context.Background(), "p")
	if err == nil {
		t.Fatal("expected the choices decode failure to be returned as an error")
	}
	calls, in, out := Usage()
	_, read := CacheUsage()
	if calls != 1 || in != 9 || out != 2 || read != 1 {
		t.Fatalf("usage not recorded despite a billed, undecodable reply: calls=%d in=%d out=%d read=%d",
			calls, in, out, read)
	}
}

// CompletePrefixedResponses must return usage alongside an output decode failure.
func TestOpenAIPrefixedResponsesReturnsUsageOnOutputDecodeFailure(t *testing.T) {
	resetUsage()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"output":[{"type":"function_call","name":"x","arguments":42}],`+
			`"usage":{"input_tokens":6,"input_tokens_details":{"cached_tokens":1},"output_tokens":3}}`)
	}))
	defer up.Close()
	d, ref := dispatchtest.HTTP(up.URL, dispatchtest.BearerAuth("k"))
	cli := OpenAI{D: d, Ref: ref, Model: "gpt-5.6"}
	_, usage, err := cli.CompletePrefixedResponses(context.Background(),
		[]byte(`{"model":"gpt-5.6","input":[{"role":"user","content":"task"}]}`), "judge")
	if err == nil {
		t.Fatal("expected the output decode failure to be returned as an error")
	}
	if usage.Fresh != 5 || usage.CacheRead != 1 || usage.Output != 3 {
		t.Fatalf("usage not filled on the error path: %+v", usage)
	}
	calls, _, _ := Usage()
	if calls != 1 {
		t.Fatalf("usage not recorded despite a billed, undecodable reply: calls=%d", calls)
	}
}

// CompletePrefixedChat has no struct decode step; its gate is gjson.ValidBytes. A body whose
// usage is complete but which is truncated afterward is exactly the same bug shape: the gate
// must not suppress a usage that already parsed.
func TestCompletePrefixedChatRecordsUsageEvenWhenBodyIsNotFullyValidJSON(t *testing.T) {
	resetUsage()
	var got []byte
	// The handler writes a body that is truncated right after a complete usage object -- the
	// provider billed, then the rest of the reply never finished (or is malformed).
	up := chatServer(t, 200, `{"usage":{"prompt_tokens":10,"completion_tokens":2},"choices":[`, &got)
	defer up.Close()
	d, ref := dispatchtest.HTTP(up.URL, dispatchtest.BearerAuth("k"))
	_, usage, err := OpenAI{D: d, Ref: ref, Model: "m"}.CompletePrefixedChat(context.Background(),
		[]byte(`{"messages":[{"role":"user","content":"t"}]}`), "q")
	if err == nil {
		t.Fatal("expected the not-fully-valid-JSON reply to be returned as an error")
	}
	if usage.Fresh != 10 || usage.Output != 2 {
		t.Fatalf("usage not filled on the error path: %+v", usage)
	}
	calls, _, _ := Usage()
	if calls != 1 {
		t.Fatalf("usage not recorded despite a billed, truncated reply: calls=%d", calls)
	}
}

// The converse: a reply with no usage at all and invalid JSON must record nothing (already
// partly covered by TestCompletePrefixedChatRefusals, which does not check usage).
func TestCompletePrefixedChatRecordsNothingWhenBodyIsInvalidAndHasNoUsage(t *testing.T) {
	resetUsage()
	var got []byte
	up := chatServer(t, 200, `<html>`, &got)
	defer up.Close()
	d, ref := dispatchtest.HTTP(up.URL, dispatchtest.BearerAuth("k"))
	_, _, err := OpenAI{D: d, Ref: ref, Model: "m"}.CompletePrefixedChat(context.Background(),
		[]byte(`{"messages":[{"role":"user","content":"t"}]}`), "q")
	if err == nil {
		t.Fatal("expected an error for a non-JSON reply")
	}
	calls, _, _ := Usage()
	if calls != 0 {
		t.Fatalf("a non-JSON reply with no usage must not be recorded, calls=%d", calls)
	}
}
