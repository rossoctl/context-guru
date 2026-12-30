package eventsexport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/internal/testutil"
	"go.opentelemetry.io/otel"
)

// capturingHandler is a slog.Handler that stores each record's message, so a test can check what
// Start logged.
type capturingHandler struct {
	mu   sync.Mutex
	msgs []string
}

func (h *capturingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *capturingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.msgs = append(h.msgs, r.Message)
	return nil
}

func (h *capturingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *capturingHandler) WithGroup(string) slog.Handler      { return h }

func (h *capturingHandler) messages() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, len(h.msgs))
	copy(out, h.msgs)
	return out
}

// saveErrorHandler saves the current global OTel error handler and restores it in t.Cleanup. A
// test that enables the events stream makes Start call otel.SetErrorHandler; without this, that
// change would leak into tests that run after it.
func saveErrorHandler(t *testing.T) {
	t.Helper()
	prev := otel.GetErrorHandler()
	t.Cleanup(func() { otel.SetErrorHandler(prev) })
}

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
	saveErrorHandler(t)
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
	saveErrorHandler(t)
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
	saveErrorHandler(t)
	type capture struct {
		path, auth, contentType string
		body                    []byte
	}
	// got holds only the latest request: an early batch export must not hide the shutdown stats
	// record behind a stale, already-buffered one.
	got := make(chan capture, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c := capture{path: r.URL.Path, auth: r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"), body: b}
		select {
		case <-got:
		default:
		}
		got <- c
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
	saveErrorHandler(t)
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

// TestStartRegistersExportErrorHandler: Start registers the Emitter's ExportErrorHandler as the
// process-global OTel error handler (otel#2630). After Start, an error given to otel.Handle must
// raise stats.export_errors in the next stats record the Emitter exports.
func TestStartRegistersExportErrorHandler(t *testing.T) {
	saveErrorHandler(t)

	type capture struct{ body []byte }
	// got holds only the latest request, the same way as in TestStartEnabledBuildsEmitterAndExports:
	// an early batch export must not hide the shutdown stats record.
	got := make(chan capture, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c := capture{body: b}
		select {
		case <-got:
		default:
		}
		got <- c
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

	// Simulate an export failure, the way an OTel exporter reports one: through the global handler.
	otel.Handle(errors.New("simulated export failure"))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown export failed: %v", err)
	}

	var c capture
	testutil.WaitFor(t, "collector received the final stats export", func() bool {
		select {
		case c = <-got:
			return true
		default:
			return false
		}
	})

	var payload struct {
		ResourceLogs []struct {
			ScopeLogs []struct {
				LogRecords []struct {
					EventName  string `json:"eventName"`
					Attributes []struct {
						Key   string `json:"key"`
						Value struct {
							IntValue string `json:"intValue"`
						} `json:"value"`
					} `json:"attributes"`
				} `json:"logRecords"`
			} `json:"scopeLogs"`
		} `json:"resourceLogs"`
	}
	if err := json.Unmarshal(c.body, &payload); err != nil {
		t.Fatalf("body is not OTLP/JSON: %v\n%s", err, c.body)
	}

	var sawExportErrors bool
	for _, rl := range payload.ResourceLogs {
		for _, sl := range rl.ScopeLogs {
			for _, rec := range sl.LogRecords {
				if rec.EventName != "accountant.stats" {
					continue
				}
				for _, a := range rec.Attributes {
					if a.Key == "stats.export_errors" && a.Value.IntValue != "" && a.Value.IntValue != "0" {
						sawExportErrors = true
					}
				}
			}
		}
	}
	if !sawExportErrors {
		t.Errorf("stats.export_errors did not rise after otel.Handle; registering ExportErrorHandler as the global OTel handler may be missing. body: %s", c.body)
	}
}

// warnMsg is the message Start's error handler logs for a failed OTel export.
const warnMsg = "context-guru: an OTel export failed; stats.export_errors counts it"

// TestStartLogsAnExportErrorAndCountsIt: replacing the OTel default error handler (otel#2632,
// cortex#2632) must not make a collector outage silent. Start's handler must still log a WARN for
// a failed export, in addition to counting it, and a second failure inside the same minute must
// not log a second line.
func TestStartLogsAnExportErrorAndCountsIt(t *testing.T) {
	saveErrorHandler(t)
	h := &capturingHandler{}
	logger := slog.New(h)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		HashKeyFile: keyFile,
		HashKeyID:   "k1",
		InstanceID:  "0123456789abcdef0123456789abcdef",
		Kind:        "context-guru",
		Version:     "1.2.3",
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("valid Start: %v", err)
	}
	if emitter == nil {
		t.Fatalf("valid config must build an Emitter")
	}
	defer func() {
		if err := shutdown(context.Background()); err != nil {
			t.Errorf("shutdown failed: %v", err)
		}
	}()

	// Two failures inside the same minute: both must be counted, only the first logged.
	otel.Handle(errors.New("export failure one"))
	otel.Handle(errors.New("export failure two"))

	var got int
	testutil.WaitFor(t, "the export failure was logged", func() bool {
		got = 0
		for _, m := range h.messages() {
			if m == warnMsg {
				got++
			}
		}
		return got > 0
	})
	if got != 1 {
		t.Errorf("WARN logged %d times for two failures inside the rate limit, want 1", got)
	}
}

// TestRateLimitedWarnThrottles: rateLimitedWarn logs at most once per limit, using an injected
// clock so the test needs no real sleep.
func TestRateLimitedWarnThrottles(t *testing.T) {
	h := &capturingHandler{}
	logger := slog.New(h)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	w := newRateLimitedWarn(logger, time.Minute, clock)

	w.logWarn("first")
	w.logWarn("second") // same instant: still inside the limit
	if got := len(h.messages()); got != 1 {
		t.Fatalf("messages after two calls at the same instant = %d, want 1", got)
	}

	now = now.Add(2 * time.Minute) // past the limit
	w.logWarn("third")
	if got := len(h.messages()); got != 2 {
		t.Fatalf("messages after advancing the clock past the limit = %d, want 2", got)
	}
}

// TestRedactURL drops the path and query so a log line carries no secret.
func TestRedactURL(t *testing.T) {
	if got := redactURL("https://c.example:4318/v1/logs?token=abc"); got != "https://c.example:4318" {
		t.Fatalf("redactURL dropped too little: %q", got)
	}
}
