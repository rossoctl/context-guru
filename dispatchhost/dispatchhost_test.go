package dispatchhost

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/credmask"
)

const fakeSecret = "sk-test-SECRET-123"

// Send sets Content-Length rather than letting the body go out chunked, and builds a GetBody that
// returns the original bytes, so net/http can retry a failed write on a reused connection.
func TestSendSetsContentLengthAndGetBody(t *testing.T) {
	var gotCL string
	var captured *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCL = r.Header.Get("Content-Length")
		_, _ = io.ReadAll(r.Body)
	}))
	defer srv.Close()

	client := srv.Client()
	client.Transport = captureTransport{inner: client.Transport, capture: func(r *http.Request) { captured = r }}
	body := []byte(`{"model":"m","max_tokens":1}`)
	resp, err := Send(context.Background(), client, Outgoing{URL: srv.URL + "/v1/messages", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.Status)
	}
	if gotCL == "" {
		t.Fatal("request went out with no Content-Length (chunked instead)")
	}
	if captured == nil || captured.GetBody == nil {
		t.Fatal("Send built a request with no GetBody")
	}
	rc, err := captured.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	got, _ := io.ReadAll(rc)
	if string(got) != string(body) {
		t.Fatalf("GetBody returned %q, want %q", got, body)
	}
}

// Send unmasks the held credential onto the wire, wipes its own copy afterward, and leaves no
// plaintext in the caller's masked slice (Send masks it back / zeroes it). The default method is
// POST.
func TestSendAppliesAndWipesTheCredential(t *testing.T) {
	var gotAuth, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotMethod = r.Method
	}))
	defer srv.Close()

	auth := credmask.MaskHeaders(http.Header{"Authorization": {"Bearer " + fakeSecret}})
	clone := make([]credmask.HeldHeader, len(auth))
	for i, a := range auth {
		clone[i] = a.Clone()
	}
	if _, err := Send(context.Background(), srv.Client(), Outgoing{URL: srv.URL, Auth: clone}); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer "+fakeSecret {
		t.Fatalf("upstream saw Authorization %q, want the unmasked credential", gotAuth)
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("method = %q, want POST (the default)", gotMethod)
	}
	// Send wiped its working copy: the clone's value is all zero, never the plaintext.
	if bytes.Contains(clone[0].Val, []byte(fakeSecret)) {
		t.Error("Send left the plaintext credential in the passed slice")
	}
}

// SetHeaders runs after the credential is applied, so a host can override or scrub a header the
// credential loop added. req.Header values the core set are copied through.
func TestSendRunsSetHeadersAfterAuthAndCopiesHeader(t *testing.T) {
	var gotAuth, gotHook, gotCore string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotHook = r.Header.Get("X-Hook")
		gotCore = r.Header.Get("X-Core")
	}))
	defer srv.Close()

	auth := credmask.MaskHeaders(http.Header{"Authorization": {"Bearer " + fakeSecret}})
	out := Outgoing{
		URL:    srv.URL,
		Header: http.Header{"X-Core": {"core"}},
		Auth:   auth,
		SetHeaders: func(h http.Header) {
			// Proof the hook runs after the auth loop: it can see and replace the credential.
			if h.Get("Authorization") != "Bearer "+fakeSecret {
				t.Error("SetHeaders ran before the credential was applied")
			}
			h.Set("Authorization", "Bearer overridden")
			h.Set("X-Hook", "hook")
		},
	}
	if _, err := Send(context.Background(), srv.Client(), out); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer overridden" {
		t.Fatalf("Authorization = %q, want the hook's override", gotAuth)
	}
	if gotHook != "hook" {
		t.Error("the hook's header did not reach the upstream")
	}
	if gotCore != "core" {
		t.Error("a core-set header was not copied through")
	}
}

type captureTransport struct {
	inner   http.RoundTripper
	capture func(*http.Request)
}

func (c captureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.capture(r)
	return c.inner.RoundTrip(r)
}

// DedupKey is order-independent over header names and values, and differs for a different base or
// a different credential.
func TestDedupKey(t *testing.T) {
	a := DedupKey("http://up", http.Header{"Authorization": {"Bearer k"}, "X-Api-Key": {"k2"}})
	b := DedupKey("http://up", http.Header{"X-Api-Key": {"k2"}, "Authorization": {"Bearer k"}})
	if a != b {
		t.Error("DedupKey depends on header order")
	}
	if a == DedupKey("http://other", http.Header{"Authorization": {"Bearer k"}, "X-Api-Key": {"k2"}}) {
		t.Error("DedupKey collided for a different base")
	}
	if a == DedupKey("http://up", http.Header{"Authorization": {"Bearer other"}, "X-Api-Key": {"k2"}}) {
		t.Error("DedupKey collided for a different credential")
	}
}

// Get dedups by key and refreshes last-use on a hit; Put stores a fresh entry. A miss does not call
// onEvict.
func TestIdleHolderGetPutDedupAndRefresh(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	h := NewIdleHolder[string, int](time.Hour, func() time.Time { return now })

	if _, ok := h.Get("k", func(int) { t.Fatal("onEvict on a miss") }); ok {
		t.Fatal("Get on an empty holder returned ok")
	}
	h.Put("k", 7)
	now = now.Add(59 * time.Minute) // still fresh, and this refreshes last-use
	v, ok := h.Get("k", nil)
	if !ok || v != 7 {
		t.Fatalf("Get = (%d, %v), want (7, true)", v, ok)
	}
	now = now.Add(59 * time.Minute) // only 59m since the refresh, so still live
	if _, ok := h.Get("k", nil); !ok {
		t.Fatal("Get did not refresh last-use on the earlier hit")
	}
}

// A value idle past TTL is evicted on Get, with onEvict called once, and the key is gone.
func TestIdleHolderGetEvictsIdle(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	h := NewIdleHolder[string, string](time.Hour, func() time.Time { return now })
	h.Put("k", "ref1")
	now = now.Add(time.Hour + time.Second)
	var evicted []string
	if _, ok := h.Get("k", func(v string) { evicted = append(evicted, v) }); ok {
		t.Fatal("Get returned a value idle past TTL")
	}
	if len(evicted) != 1 || evicted[0] != "ref1" {
		t.Fatalf("onEvict got %v, want [ref1]", evicted)
	}
	if h.Len() != 0 {
		t.Fatalf("holder still has %d entries after eviction", h.Len())
	}
}

// Sweep drops every entry idle past TTL as of its explicit now, evicting each, and leaves the fresh
// ones. The sweep clock is independent of the Get clock.
func TestIdleHolderSweep(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	h := NewIdleHolder[string, string](time.Hour, func() time.Time { return now })
	h.Put("stale", "r1")
	now = now.Add(30 * time.Minute)
	h.Put("fresh", "r2")

	var evicted []string
	h.Sweep(now.Add(31*time.Minute), func(v string) { evicted = append(evicted, v) }) // stale is 61m idle
	if len(evicted) != 1 || evicted[0] != "r1" {
		t.Fatalf("Sweep evicted %v, want [r1]", evicted)
	}
	if h.Len() != 1 {
		t.Fatalf("holder has %d entries after sweep, want 1 (fresh)", h.Len())
	}
	if _, ok := h.Get("fresh", nil); !ok {
		t.Error("Sweep dropped the fresh entry")
	}
}
