package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/metrics"
	"github.com/rossoctl/context-guru/store"
)

// lastRequestAt reads the top-level last_request_at of /stats. It fails when the field is missing:
// a plugin that reads a missing field would see 0 and restart the proxy mid-request.
func lastRequestAt(t *testing.T, h *Handler) int64 {
	t.Helper()
	w := httptest.NewRecorder()
	h.stats(w, httptest.NewRequest(http.MethodGet, "/stats", nil))
	var st map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	raw, ok := st["last_request_at"]
	if !ok {
		t.Fatalf("/stats has no last_request_at: %s", w.Body)
	}
	var ms int64
	if err := json.Unmarshal(raw, &ms); err != nil {
		t.Fatalf("last_request_at = %s: %v", raw, err)
	}
	return ms
}

func lastRequestHandler(t *testing.T) (*Handler, *testClock) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	t.Cleanup(up.Close)
	h := New(nil, store.NewMemory(store.Options{}), metrics.NewAggregator(), Options{AnthropicUpstream: up.URL, Prices: fixedPricer{}})
	t.Cleanup(h.Close)
	clock := &testClock{at: time.UnixMilli(1_700_000_000_000)}
	h.now = clock.now
	return h, clock
}

func postLastRequestChat(t *testing.T, h *Handler) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages",
		strings.NewReader(`{"model":"claude-sonnet-5","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("x-api-key", "sk-test")
	w := httptest.NewRecorder()
	h.Mux().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("chat = %d %s", w.Code, w.Body)
	}
}

func TestStatsReportsLastRequestAt(t *testing.T) {
	h, clock := lastRequestHandler(t)
	t1 := clock.now()
	postLastRequestChat(t, h)
	t2 := clock.advance(90 * time.Second)
	postLastRequestChat(t, h)

	if got, want := lastRequestAt(t, h), t2.UnixMilli(); got != want {
		t.Fatalf("last_request_at = %d, want %d (t1 = %d)", got, want, t1.UnixMilli())
	}
}

func TestStatsLastRequestAtZeroBeforeFirstRequest(t *testing.T) {
	h, _ := lastRequestHandler(t)
	if got := lastRequestAt(t, h); got != 0 {
		t.Fatalf("last_request_at = %d, want 0 before any request", got)
	}
}

func TestStatsLastRequestAtIgnoresKeepAlivePings(t *testing.T) {
	m := newManualHost(t)
	m.h.now = m.clock.now
	m.hold(t, "", "sess-a", "", 100*time.Second)

	w, _ := m.post(`{"session":"sess-a"}`)
	if w.Code != http.StatusOK || m.fs.n() != 1 {
		t.Fatalf("ping = %d, upstream saw %d requests, want 200 and 1", w.Code, m.fs.n())
	}
	if got := lastRequestAt(t, m.h); got != 0 {
		t.Fatalf("last_request_at = %d after a keep-alive ping, want 0", got)
	}
}

// statsInt reads a top-level integer field of /stats, and fails when the field is missing.
func statsInt(t *testing.T, h *Handler, key string) int64 {
	t.Helper()
	w := httptest.NewRecorder()
	h.stats(w, httptest.NewRequest(http.MethodGet, "/stats", nil))
	var st map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	raw, ok := st[key]
	if !ok {
		t.Fatalf("/stats has no %s: %s", key, w.Body)
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		t.Fatalf("%s = %s: %v", key, raw, err)
	}
	return n
}

func TestStatsShowsOpenChatRequestAndStampsItsEnd(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	t.Cleanup(up.Close)
	t.Cleanup(unblock) // runs before up.Close: a failed assertion must not leave the upstream blocked
	h := New(nil, store.NewMemory(store.Options{}), metrics.NewAggregator(), Options{AnthropicUpstream: up.URL, Prices: fixedPricer{}})
	t.Cleanup(h.Close)
	clock := &testClock{at: time.UnixMilli(1_700_000_000_000)}
	h.now = clock.now

	done := make(chan struct{})
	go func() {
		defer close(done)
		postLastRequestChat(t, h)
	}()
	<-entered
	clock.advance(120 * time.Second)

	if got := statsInt(t, h, "requests_in_flight"); got != 1 {
		t.Fatalf("requests_in_flight = %d while a chat is open, want 1", got)
	}
	end := clock.advance(60 * time.Second)
	unblock()
	<-done

	if got := statsInt(t, h, "requests_in_flight"); got != 0 {
		t.Fatalf("requests_in_flight = %d after the chat ended, want 0", got)
	}
	if got, want := lastRequestAt(t, h), end.UnixMilli(); got != want {
		t.Fatalf("last_request_at = %d, want the end time %d", got, want)
	}
}
