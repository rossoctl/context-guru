// Package eventsexport starts the OpenTelemetry logs SDK and an OTLP/HTTP logs exporter that send a
// proxy's structural events (accountant/events, accountant#85) to a collector, and builds the
// events.Emitter the proxy emits through. One OTel log record is sent for each request and each
// keep-alive ping; every identifier in a record is a keyed hash (events §5), so the stream carries no
// raw session, thread or user id.
//
// It is the only package in context-guru that imports the OTel logs SDK and the events module's
// construction path, so the rest of the proxy stays free of those dependencies. Its Start/Shutdown
// shape mirrors proxyapp/metricspush's: a no-op when the stream is off, a bearer token for the
// collector, and resource attributes that carry the shared service.instance.id.
//
// SCOPE: this package builds the scaffold only (accountant's Sub-plan A). It constructs the Emitter;
// nothing here calls Emitter.Request/Ping/Signal yet. That wiring is a later sub-plan.
package eventsexport

import (
	"context"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/cgevents"
	"go.opentelemetry.io/otel"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
)

// loggerScope is the instrumentation scope the Emitter's records are emitted under (events §9).
const loggerScope = "accountant/events"

// Config is what the proxy gives [Start].
type Config struct {
	// Enabled turns the stream on. When false, Start makes no connection and returns a nil Emitter
	// and a no-op Shutdown.
	Enabled bool
	// Endpoint is the collector base URL for OTLP/HTTP logs. https, or http for a loopback host.
	Endpoint string
	// Token is the collector's bearer token, if any (sent as Authorization: Bearer).
	Token string
	// HashKeyFile is the path to the HMAC key (at least 32 bytes) that keys every id_hash (§5).
	HashKeyFile string
	// HashKeyID names the key in HashKeyFile (§6.1).
	HashKeyID string
	// PrefixAtMessages turns on events.WithPrefixAtMessages (accountant#243): one keyed hash plus
	// a cumulative byte count per message position, on the forwarded body only. Off by default.
	PrefixAtMessages bool
	// KeepAliveCalls turns on events.WithKeepAliveCalls (§6.15): a keep-alive goes out as an
	// accountant.call with reason keepalive, not as the deprecated accountant.ping. Off by default.
	KeepAliveCalls bool

	// InstanceID is the persisted service.instance.id (32 hex digits). It is the SAME id the metrics
	// push keeps (proxyapp/metricspush.MachineID): one process has one instance id, so the caller
	// passes the id it already made rather than this package keeping a second file.
	InstanceID string
	// Kind is service.name: the host's own name.
	Kind string
	// Version is service.version: the host build version. It must match events' version format
	// (\d+.\d+.\d+...); a build with a non-release version (for example "dev") cannot start the
	// stream, which Start reports and then runs without it.
	Version string

	// BuiltinTools is events.Names.BuiltinTools (§6.5.2, §8): every tool name the host may send
	// in clear on tools.decl[].name. accrec.BuildToolDecls's separate Kind="builtin" check reads
	// the same underlying list, but through agent.Client.IsBuiltinTool (agent/rules.go), not this
	// field -- the two decisions ("is this a builtin" and "may this name leave in clear") share
	// one source (today, claudecode.BuiltinTools) rather than one passed value, so they cannot
	// drift apart as long as both keep reading that source. Nil means no tool name is ever
	// allowlisted: every tools.decl[].name stays absent (safe, not wrong), only less informative
	// than once this is wired.
	BuiltinTools []string

	// Logger receives the one start line and any setup failure. Nil means slog.Default().
	Logger *slog.Logger
}

// Shutdown closes the Emitter (which emits its final stats snapshot) and then flushes and stops the
// logs exporter. Give it a short timeout.
type Shutdown func(context.Context) error

// Start builds the Emitter and its LoggerProvider. It returns a nil Emitter and a no-op Shutdown when
// the stream is off, so a caller never needs a nil check on the Shutdown. It fails open: a bad key
// file or a bad version is logged and the proxy runs without the stream, rather than refusing to
// start, because the event stream is an observability extra and never on the request path.
func Start(ctx context.Context, cfg Config) (*events.Emitter, Shutdown, error) {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	noop := func(context.Context) error { return nil }
	if !cfg.Enabled {
		log.Info("context-guru: events stream is off (events.enabled is false); no connection is made")
		return nil, noop, nil
	}

	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		// Config.validate already rejects this when enabled; guard anyway so a hand-built Config
		// cannot connect to nothing.
		log.Warn("context-guru: events stream is off: no collector endpoint is set")
		return nil, noop, nil
	}

	key, err := os.ReadFile(cfg.HashKeyFile)
	if err != nil {
		log.Warn("context-guru: events stream is off; the hash key file could not be read", "err", err)
		return nil, noop, nil
	}
	hasher, err := events.NewHasher(key, cfg.HashKeyID)
	if err != nil {
		log.Warn("context-guru: events stream is off; the hasher could not be built", "err", err)
		return nil, noop, nil
	}

	producer, err := events.NewProducer(cfg.InstanceID, cfg.Kind, cfg.Version)
	if err != nil {
		log.Warn("context-guru: events stream is off; the producer could not be built", "err", err)
		return nil, noop, nil
	}

	// A hand-rolled OTLP/JSON exporter, not the standard otlploghttp one: the standard exporter links
	// gRPC and protobuf, which the default build must not (see proxyapp/depguard_test.go and
	// otlpjsonlog.go). This mirrors how the metrics push sends OTLP as JSON.
	exp := newJSONLogExporter(strings.TrimRight(endpoint, "/"), cfg.Token, exportTimeout)

	provider := newLoggerProvider(resource.NewSchemaless(events.ResourceAttributes(producer)...), sdklog.NewBatchProcessor(exp))
	logger := provider.Logger(loggerScope)

	// names is cgevents.Names() (the engine's own component/preset/operator registries and its
	// cg.* enum value lists) plus BuiltinTools, the one field this package already owned before
	// this engine's own cg.* facts were wired in (accountant#85/#150).
	names := cgevents.Names()
	names.BuiltinTools = cfg.BuiltinTools
	// cgevents.ThreadKindExtra declares x.<service.name>.thread_kind (context-guru#1916): both
	// hosts that emit this engine's cg.* facts call the same function, so the extra's key and
	// type have one home.
	opts := []events.Option{events.WithNames(names), cgevents.ThreadKindExtra()}
	if cfg.PrefixAtMessages {
		opts = append(opts, events.WithPrefixAtMessages())
	}
	if cfg.KeepAliveCalls {
		opts = append(opts, events.WithKeepAliveCalls())
	}
	emitter, err := events.New(logger, hasher, producer, opts...)
	if err != nil {
		// Give the exporter back before returning: it holds a goroutine and a connection.
		_ = provider.Shutdown(ctx)
		log.Warn("context-guru: events stream is off; the emitter could not be built", "err", err)
		return nil, noop, nil
	}

	// otel.SetErrorHandler is process-global, so this also counts export errors of the process's
	// other OTel exporters: the metrics push (proxyapp/metricspush, via the SDK's periodic reader)
	// and, in a cg_record build, the session recorder's trace exporter. So stats.export_errors
	// counts events, metrics-push and (in cg_record builds) trace export errors together. This is
	// why events' stats.export_errors (docs/events/events.md §6.11 in rossoctl/accountant) says to
	// read it as a signal, not as an exact loss figure.
	//
	// Before this handler existed, a failed export fell through to OTel's default ErrDelegator,
	// which logs every failure with the standard library's log.Print (go.opentelemetry.io/otel's
	// internal/errorhandler). Registering our own handler replaces that delegate, so we must keep
	// logging ourselves or a collector outage becomes silent (rossoctl/cortex#2632). The log is
	// rate-limited to at most once a minute, because every export failure reaches here, and a
	// down collector can fail every batch. None of the exporters in this process (events, metrics
	// push, cg_record's trace exporter) ever put a token or other credential in the endpoint URL
	// -- each sends its token as an Authorization header, or (cg_record) has none -- so logging
	// the error's own text is safe.
	count := emitter.ExportErrorHandler()
	warn := newRateLimitedWarn(log, time.Minute, time.Now)
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		count.Handle(err)
		warn.logWarn("context-guru: an OTel export failed; stats.export_errors counts it", "err", err)
	}))

	shutdown := func(ctx context.Context) error {
		// Close first so the Emitter's final stats snapshot is written into the batch, then flush and
		// stop the provider.
		emitter.Close()
		return provider.Shutdown(ctx)
	}
	log.Info("context-guru: events stream is on", "collector", redactURL(endpoint), "hash_key_id", cfg.HashKeyID)
	return emitter, shutdown, nil
}

// redactURL drops the path and query so a log line never carries a secret.
func redactURL(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Scheme + "://" + u.Host
	}
	return ""
}

// rateLimitedWarn logs a slog.Warn at most once per limit. now is time.Now in production, and a
// fake clock in a test, so a test can assert the throttling without a real sleep.
type rateLimitedWarn struct {
	log   *slog.Logger
	limit time.Duration
	now   func() time.Time

	mu   sync.Mutex
	last time.Time // zero until the first call
}

func newRateLimitedWarn(log *slog.Logger, limit time.Duration, now func() time.Time) *rateLimitedWarn {
	return &rateLimitedWarn{log: log, limit: limit, now: now}
}

// logWarn logs msg and args at WARN, unless the previous call was less than limit ago.
func (r *rateLimitedWarn) logWarn(msg string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if !r.last.IsZero() && now.Sub(r.last) < r.limit {
		return
	}
	r.last = now
	r.log.Warn(msg, args...)
}

// newLoggerProvider has no attribute count limit. The SDK default of 128 silently dropped every
// attribute after the 128th, so cg.ka.* and cg.expand.* never reached the collector (#1783,
// #1784). The collector's allowlist bounds what is stored.
func newLoggerProvider(res *resource.Resource, proc sdklog.Processor) *sdklog.LoggerProvider {
	return sdklog.NewLoggerProvider(
		sdklog.WithResource(res),
		sdklog.WithProcessor(proc),
		sdklog.WithAttributeCountLimit(-1),
	)
}
