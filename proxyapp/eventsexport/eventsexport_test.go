package eventsexport

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/internal/testutil"
)

// TestStartDisabledIsNoop: with Enabled false, Start makes no connection, returns a nil Emitter and a
// non-nil Shutdown that is safe to call.
func TestStartDisabledIsNoop(t *testing.T) {
	emitter, shutdown, err := Start(context.Background(), Config{Enabled: false})
	if err != nil {
		t.Fatalf("disabled Start must not error: %v", err)
	}
	if emitter != nil {
		t.Fatalf("disabled Start must return a nil Emitter, got %v", emitter)
	}
	if shutdown == nil {
		t.Fatalf("disabled Start must return a non-nil Shutdown")
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("no-op Shutdown must not error: %v", err)
	}
}

// TestStartEnabledFailsOpenOnMissingKeyFile: a missing hash key file does not stop the proxy. Start
// logs and returns a nil Emitter and a no-op Shutdown, never an error.
func TestStartEnabledFailsOpenOnMissingKeyFile(t *testing.T) {
	emitter, shutdown, err := Start(context.Background(), Config{
		Enabled:     true,
		Endpoint:    "https://collector.example:4318",
		HashKeyFile: filepath.Join(t.TempDir(), "does-not-exist"),
		HashKeyID:   "k1",
		InstanceID:  "0123456789abcdef0123456789abcdef",
		Kind:        "context-guru",
		Version:     "1.2.3",
	})
	if err != nil {
		t.Fatalf("Start must fail open, not error: %v", err)
	}
	if emitter != nil {
		t.Fatalf("a bad key file must yield a nil Emitter, got %v", emitter)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("no-op Shutdown must not error: %v", err)
	}
}

// TestStartEnabledFailsOpenOnBadVersion: a non-release version (for example a "dev" build) cannot
// match the events version format, so Start fails open rather than refusing to start.
func TestStartEnabledFailsOpenOnBadVersion(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "hash.key")
	if err := os.WriteFile(keyFile, []byte(strings.Repeat("x", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	emitter, _, err := Start(context.Background(), Config{
		Enabled:     true,
		Endpoint:    "https://collector.example:4318",
		HashKeyFile: keyFile,
		HashKeyID:   "k1",
		InstanceID:  "0123456789abcdef0123456789abcdef",
		Kind:        "context-guru",
		Version:     "dev",
	})
	if err != nil {
		t.Fatalf("Start must fail open on a bad version: %v", err)
	}
	if emitter != nil {
		t.Fatalf("a bad version must yield a nil Emitter, got %v", emitter)
	}
}

// TestStartEnabledBuildsEmitterAndExports: a complete, valid config builds a real Emitter whose
// shutdown emits the final accountant.stats record through the OTLP/JSON exporter. A test collector
// receives one POST to /v1/logs, with the bearer token and a parseable OTLP/JSON body that carries
// the resource's service.instance.id and the stats event name. This exercises the whole export path.
func TestStartEnabledBuildsEmitterAndExports(t *testing.T) {
	type capture struct {
		path, auth, contentType string
		body                    []byte
	}
	got := make(chan capture, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		select {
		case got <- capture{path: r.URL.Path, auth: r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"), body: b}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	keyFile := filepath.Join(t.TempDir(), "hash.key")
	if err := os.WriteFile(keyFile, []byte(strings.Repeat("x", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	emitter, shutdown, err := Start(context.Background(), Config{
		Enabled:     true,
		Endpoint:    srv.URL,
		Token:       "secret",
		HashKeyFile: keyFile,
		HashKeyID:   "k1",
		InstanceID:  "0123456789abcdef0123456789abcdef",
		Kind:        "context-guru",
		Version:     "1.2.3",
	})
	if err != nil {
		t.Fatalf("valid Start: %v", err)
	}
	if emitter == nil {
		t.Fatalf("valid config must build an Emitter")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown export failed: %v", err)
	}

	var c capture
	testutil.WaitFor(t, "collector received an export on shutdown", func() bool {
		select {
		case c = <-got:
			return true
		default:
			return false
		}
	})
	if c.path != "/v1/logs" {
		t.Errorf("path = %q, want /v1/logs", c.path)
	}
	if c.auth != "Bearer secret" {
		t.Errorf("auth = %q, want Bearer secret", c.auth)
	}
	if c.contentType != "application/json" {
		t.Errorf("content-type = %q, want application/json", c.contentType)
	}
	var payload struct {
		ResourceLogs []struct {
			Resource struct {
				Attributes []struct {
					Key   string                 `json:"key"`
					Value map[string]interface{} `json:"value"`
				} `json:"attributes"`
			} `json:"resource"`
			ScopeLogs []struct {
				Scope      struct{ Name string } `json:"scope"`
				LogRecords []struct {
					EventName string `json:"eventName"`
				} `json:"logRecords"`
			} `json:"scopeLogs"`
		} `json:"resourceLogs"`
	}
	if err := json.Unmarshal(c.body, &payload); err != nil {
		t.Fatalf("body is not OTLP/JSON: %v\n%s", err, c.body)
	}
	if len(payload.ResourceLogs) == 0 || len(payload.ResourceLogs[0].ScopeLogs) == 0 {
		t.Fatalf("no resourceLogs/scopeLogs in body: %s", c.body)
	}
	if name := payload.ResourceLogs[0].ScopeLogs[0].Scope.Name; name != loggerScope {
		t.Errorf("scope name = %q, want %q", name, loggerScope)
	}
	var sawInstanceID, sawStats bool
	for _, a := range payload.ResourceLogs[0].Resource.Attributes {
		if a.Key == "service.instance.id" {
			sawInstanceID = true
		}
	}
	for _, rec := range payload.ResourceLogs[0].ScopeLogs[0].LogRecords {
		if rec.EventName == "accountant.stats" {
			sawStats = true
		}
	}
	if !sawInstanceID {
		t.Errorf("resource did not carry service.instance.id: %s", c.body)
	}
	if !sawStats {
		t.Errorf("the final stats record was not exported: %s", c.body)
	}
}

// TestStartPrefixAtMessagesBuildsEmitter: with PrefixAtMessages and KeepAliveCalls true, Start still builds
// a valid Emitter (events.WithPrefixAtMessages, accountant#243; events.WithKeepAliveCalls, #1844). The Option's own wire-level effect on a
// real request/response is accountant's to test; this only checks the Option is passed and Start
// does not fail because of it.
func TestStartPrefixAtMessagesBuildsEmitter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	keyFile := filepath.Join(t.TempDir(), "hash.key")
	if err := os.WriteFile(keyFile, []byte(strings.Repeat("x", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	emitter, shutdown, err := Start(context.Background(), Config{
		Enabled:          true,
		Endpoint:         srv.URL,
		HashKeyFile:      keyFile,
		HashKeyID:        "k1",
		InstanceID:       "0123456789abcdef0123456789abcdef",
		Kind:             "context-guru",
		Version:          "1.2.3",
		PrefixAtMessages: true,
		KeepAliveCalls:   true,
	})
	if err != nil {
		t.Fatalf("valid Start: %v", err)
	}
	if emitter == nil {
		t.Fatalf("valid config must build an Emitter")
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
}

// TestRedactURL drops the path and query so a log line carries no secret.
func TestRedactURL(t *testing.T) {
	if got := redactURL("https://c.example:4318/v1/logs?token=abc"); got != "https://c.example:4318" {
		t.Fatalf("redactURL dropped too little: %q", got)
	}
}
