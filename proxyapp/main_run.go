// The standard proxy startup: flags, configuration, the dashboard, hosted mode, the handler and the
// server. cmd/context-guru-proxy calls Main with no hooks; a host with its own parts calls it with
// its Hooks (hooks.go).
//
// Config is loaded from --config (YAML); upstreams and listen address from
// flags/env. Fail open: on any pipeline trouble the original request is
// forwarded untouched.

package proxyapp

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"github.com/rossoctl/context-guru/accwire"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	acmetrics "github.com/rossoctl/accountant/metrics"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/agent/claudecode"
	"github.com/rossoctl/context-guru/components"
	_ "github.com/rossoctl/context-guru/components/all"
	"github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/dash"
	"github.com/rossoctl/context-guru/internal/buildinfo"
	"github.com/rossoctl/context-guru/internal/logging"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/internal/modelinfo/litellm"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/metrics"
	"github.com/rossoctl/context-guru/proxy"
	"github.com/rossoctl/context-guru/proxyapp/eventsexport"
	"github.com/rossoctl/context-guru/proxyapp/metricspush"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/tenant"
	"github.com/rossoctl/context-guru/tooldefer"
)

// listenAndAnnounce binds addr and, ONLY once the bind succeeded, logs the line an operator, a
// CI job, a container healthcheck or a systemd readiness probe watches for.
//
// The order is the whole function. ListenAndServe used to bind forty lines below the log call,
// so a bind failure — a port already owned by another instance being the ordinary one — logged
// "listening" and then exited: a green on the one failure it most needs to catch. Observed for
// real on this sweep, and the failure is worse than a missing process, because the sibling that
// owned the port answered /healthz with 200 and served ITS corpus to the agent whose own proxy
// had died: 51 sessions and 64 tools it had never created.
//
// The attrs are passed through unchanged so anything parsing the line keeps its fields and their
// order; only the moment it fires has moved.
func listenAndAnnounce(addr string, attrs ...any) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	slog.Info("context-guru-proxy listening", append([]any{"addr", addr}, attrs...)...)
	return ln, nil
}

// Main runs the proxy until a signal or the idle watchdog stops it. It is the whole of
// cmd/context-guru-proxy's main; hooks adds a host's own parts at fixed points (see Hooks). Like a
// main, it reads os.Args and the global flag set, and a startup error ends the process.
func Main(hooks Hooks) {
	uiPath := "/dashboard/"
	if hooks.UIPath != "" {
		uiPath = hooks.UIPath
	}
	// SUBCOMMANDS, before any flag is defined: the release ships this one binary, so a one-off job the
	// installer runs has to live in it. Only an exact first argument dispatches; every flag form
	// (`-listen`, `--version`) still reaches the proxy's own parsing below.
	if len(os.Args) > 1 && os.Args[1] == "import-history" {
		// Removed: the history import is gone. Kept as a no-op that exits 0, because an older
		// install.sh still runs it, and without this the name would fall through and start serving.
		fmt.Fprintln(os.Stdout, "import-history was removed; it does nothing now")
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "strategies" {
		// Read-only: print the named cache strategy table as JSON, so a plugin keeps no copy.
		// All further arguments (`--json` too) are ignored: JSON is the only output.
		b, err := config.StrategiesJSON()
		if err != nil {
			fmt.Fprintln(os.Stderr, "strategies:", err)
			os.Exit(1)
		}
		fmt.Fprintln(os.Stdout, string(b))
		os.Exit(0)
	}
	// Option B (accountant#200): the library reports the hash of each changed item. On by default; CG_FINGERPRINTS=off
	// turns it off, and the accountant then keeps its size rules.
	accwire.SetFingerprints(os.Getenv("CG_FINGERPRINTS") != "off")
	var (
		// --listen, not just LISTEN_ADDR. Two reasons beyond taste: an operator reading `ps`
		// could not tell which port an instance held (the address reached it only through the
		// environment), and a supervisor that needs to stop ONE instance among several had
		// nothing in the command line to match on. Pattern-matching a process for shutdown is
		// still the wrong tool — but when it happens, the port must at least be visible.
		addrFlag  = flag.String("listen", envOr("LISTEN_ADDR", ":4000"), "address to listen on")
		showVer   = flag.Bool("version", false, "print version and exit")
		cfgPath   = flag.String("config", envOr("CONFIG", ""), "path to context-guru YAML config")
		preset    = flag.String("preset", envOr("PRESET", "conservative"), "preset to use when --config is absent. Current: off, conservative, medium, high, xhigh, ultrahigh. The default is conservative. The obsolete name house runs the same pipeline. Obsolete presets (safe, summarize, summarizer1509, house, housellm) still load and run as before. Retired presets (cache, balanced, aggressive, coding, mcp, agent, general, agentdiet, codesmart, codesafe) load, log a warning and run no components")
		openai    = flag.String("openai-upstream", envOr("OPENAI_UPSTREAM", "https://api.openai.com"), "OpenAI upstream base URL")
		anthropic = flag.String("anthropic-upstream", envOr("ANTHROPIC_UPSTREAM", "https://api.anthropic.com"), "Anthropic upstream base URL")
		// Not a whole-request timeout on purpose: a streaming turn that is still producing
		// tokens must never be cut off for taking a while. See proxy.upstreamTransport.
		upstreamHeaderTimeout = flag.Duration("upstream-header-timeout",
			envDuration("UPSTREAM_HEADER_TIMEOUT", 10*time.Minute),
			"how long an upstream may take to send its FIRST byte before we treat it as gone. "+
				"Not a cap on a streaming response's duration; it is the whole budget for a "+
				"non-streaming one, whose headers arrive only once it is generated")
		bob       = flag.String("bob-upstream", envOr("BOB_UPSTREAM", ""), "Bob (BobShell) backend base URL; enables the Bob gateway routes when set (e.g. https://api.us-east.bob.ibm.com)")
		storeFlag = flag.String("store", envOr("STORE", ""), "override state store: true|false (default: config store.enabled, else on)")
		modeFlag  = flag.String("mode", envOr("MODE", ""), "operating mode: sync (default) | observe (overrides the config's mode:)")
		// The tracker's records die with the process; the provider's cache entries do not.
		// Within the grace — this request's own cache lifetime, per thread — the first request
		// of an unknown thread is forwarded unchanged, so a live thread's cached prefix
		// survives a restart (#496). --restart-grace=false turns it off: for an eval that
		// sends whole transcripts to a fresh proxy and must measure compaction, not the grace.
		restartGrace = flag.Bool("restart-grace", envBool("RESTART_GRACE", true),
			"treat the first request of an unknown thread after startup as fully cached, for that request's cache lifetime; --restart-grace=false turns it off (for benchmark runs)")
		// OFF by default, and it must stay that way: a gateway or eval-containers deployment
		// that self-terminates is a much worse failure than a laptop process left running.
		//
		// It is meant to be paired with something that starts the proxy again on demand — the
		// Claude Code plugin's SessionStart hook does that, and self-kill without a
		// resurrection path is a footgun. That hook is NOT in this change: it ships with the
		// plugin. Until then, anyone setting this by hand is choosing a proxy that will exit
		// and stay exited, and the docs say so rather than implying a pairing that is not here.
		//
		// The floor and the gateway refusal are enforced in checkIdleExit, not documented.
		idleExit = flag.Duration("idle-exit", envDuration("IDLE_EXIT", 0),
			"exit after this long with no requests and no keep-alive ping pending (0 = never; "+
				"must be at least 2x store.ttl_seconds, see store.IdleExitFloor)")

		// Session state in the dashboard database (#769). ON whenever the dashboard is on, because
		// the dashboard database is the one file the proxy already keeps. Off without the
		// dashboard: the memory-only store, as before. --session-state=false is the one off switch.
		// The state has its own table there (session_state), kept by its own retention.
		sessionState = flag.Bool("session-state", envBool("SESSION_STATE", true),
			"with --dashboard: keep the session state (summary checkpoint, billed input, freeze decisions) in the dashboard database, so it survives a restart and a pause longer than store.ttl_seconds. Memory keeps it 24h and a returning session is loaded from the database. --session-state=false keeps today's memory-only store. Not encrypted. Ignored without --dashboard and with --upstreams")
		sessionStateMetaOnly = flag.Bool("session-state-metadata-only", envBool("SESSION_STATE_METADATA_ONLY", false),
			"with --session-state: write only metadata keys (counts, hashes, ids) to the file, never the summary text or other content keys")
		sessionStateRetention = flag.Duration("session-state-retention", envDuration("SESSION_STATE_RETENTION", store.DefaultDiskRetention),
			"with --session-state: delete a session's rows this long after its last write")

		// Dashboard. Off by default so an existing deployment's behavior and route
		// table are unchanged until asked for; on, it adds /dashboard/ + /api/*.
		// NOTE: deliberately NO "disable observability in production" gate — for a
		// tool whose value IS observability, that would be backwards.
		dashOn = flag.Bool("dashboard", envBool("DASHBOARD", false),
			"enable the persistent dashboard (embedded UI at "+uiPath+", JSON+SSE at /api/*)")
		dashDB = flag.String("dashboard-db", envOr("DASHBOARD_DB", "./context-guru-dashboard.db"),
			"dashboard SQLite path; ':memory:' keeps history in RAM only (lost on restart)")
		dashRetain = flag.Duration("dashboard-retention", envDuration("DASHBOARD_RETENTION", 7*24*time.Hour),
			"drop dashboard rows older than this (0 = no age limit)")
		dashMaxBytes = flag.Int64("dashboard-max-bytes", int64(envInt("DASHBOARD_MAX_BYTES", 512<<20)),
			"cap the dashboard database size, deleting whole idle sessions, oldest last activity first (0 = no size limit); sessions with a request in the last hour are kept unless one alone is over the limit; see --dashboard-max-bytes-floor")
		dashMaxBytesFloor = flag.Int64("dashboard-max-bytes-floor", int64(envInt("DASHBOARD_MAX_BYTES_FLOOR", 0)),
			"the size rule never makes the dashboard database smaller than this (0 = a quarter of --dashboard-max-bytes)")
		dashBackup = flag.Bool("dashboard-backup", envBool("DASHBOARD_BACKUP", true),
			"before the age, size or quota rule deletes rows, keep two copies of the dashboard database, <db>.bak and <db>.bak.1 (a new copy only when the newest is older than 24h); the copies take up to twice the database size on disk and hold stored data, content included")
		// Content capture is opt-IN, not opt-out. The before/after diff is the dashboard's
		// best view, but it is the one path that writes ARBITRARY agent output to disk, and
		// arbitrary output cannot be allowlisted the way headers and config keys are — it
		// gets pattern scrubbing, and a pattern denylist is always one unseen credential
		// shape behind reality (a review of 22 realistic shapes found 11 leaking). So the
		// default is the safe one and the operator turns it on for their own transcripts.
		dashContent = flag.Bool("dashboard-content", envBool("DASHBOARD_CONTENT", hooks.Defaults.DashboardContent),
			"capture before/after message text for the diff view; stores arbitrary agent output on disk (scrubbed of known credential shapes and size-capped first), so it is opt-in")
		dashContentCap = flag.Int("dashboard-content-cap", envInt("DASHBOARD_CONTENT_CAP", 16<<10),
			"maximum bytes stored per captured before/after blob")
		dashLifecycle = flag.Bool("dashboard-lifecycle-signals", envBool("DASHBOARD_LIFECYCLE_SIGNALS", true),
			"record into request_lifecycle the signals no other column holds: gap since the previous response ended, granted cache TTL tier, tool_result count/bytes/error flag, keep-alive ping ordinal (counts and sizes only)")
		dashQueue = flag.Int("dashboard-queue", envInt("DASHBOARD_QUEUE", 4096),
			"capture channel depth; a full channel DROPS events (counted, and shown in the UI) rather than delaying a request")
		dashCIDRs = flag.String("dashboard-trusted-cidrs", envOr("DASHBOARD_TRUSTED_CIDRS", ""),
			"comma-separated CIDRs allowed to view per-request CONTENT and the effective config (loopback always is; aggregates are open)")
		// --record / --record-otlp: record each proxied call, for replayable traces. --record is a
		// DIRECTORY of wire files, one per session: the raw request and response, redacted, in the
		// format Inference-Perf replays. --record-otlp is a collector URL (Phoenix, Jaeger, an OTel
		// collector) for a live view. Either or both. Both empty means off.
		//
		// The help text says "every request and response body" in as many words on purpose.
		// This writes MORE than --dashboard-content does -- the whole pristine request body
		// and every tool result, not a capped before/after blob -- and redaction is a pattern
		// denylist, which is always one unseen credential shape behind reality (the same
		// caveat --dashboard-content carries, and for the same reason). An operator must not
		// be able to turn this on without being told that.
		recordDir = flag.String("record", envOr("CG_RECORD_DIR", ""),
			"directory for *.wire.jsonl files, one per session, in Inference-Perf's wire format (empty = off); records every request and response body, redacted on a best-effort pattern denylist, so it is for corpus collection on traffic whose owners opted in")
		recordOTLP = flag.String("record-otlp", envOr("CG_RECORD_OTLP", ""),
			"OTLP/HTTP traces URL to export recorded spans to, e.g. http://localhost:6006/v1/traces for Phoenix (empty = off); same content as --record")
		recordBodyCap = flag.Int("record-body-cap", envInt("CG_RECORD_BODY_CAP", 1<<20),
			"maximum bytes PER BODY recorded, after redaction")
		recordTeeCap = flag.Int("record-tee-cap", envInt("CG_RECORD_TEE_CAP", 8<<20),
			"maximum bytes RETAINED PER IN-FLIGHT RESPONSE while streaming; the memory ceiling is roughly this times the number of concurrent requests")
		recordQueue = flag.Int("record-queue", envInt("CG_RECORD_QUEUE", 256),
			"turn channel depth; a full channel DROPS turns (counted, warned once) rather than delaying a request")
		// Hosted (multi-tenant) mode. Off by default: without --upstreams this binary
		// behaves exactly as it always has, which keeps every existing deployment and
		// every benchmark harness working unchanged.
		upstreamsPath = flag.String("upstreams", envOr("UPSTREAMS", ""),
			"path to the upstream allow-list YAML; SET THIS TO ENABLE HOSTED MULTI-TENANT MODE "+
				"(every request then needs a context-guru token, and each tenant's own config applies)")
		controlDB = flag.String("control-db", envOr("CONTROL_DB", "./context-guru-control.db"),
			"hosted mode: path to the control database (tenants, tokens, per-tenant config). "+
				"Kept separate from the dashboard DB, which is a derived view that may be rebuilt or pruned")
		managerEmail = flag.String("manager-email", envOr("MANAGER_EMAIL", ""),
			"hosted mode: the email that becomes the manager account on registration (sees and edits every tenant)")
		registerDomains = flag.String("register-domains", envOr("REGISTER_DOMAINS", ""),
			"hosted mode: comma-separated email domains allowed to self-register. Applies only "+
				"when CG_REGISTER=open or invite; registration is CLOSED unless CG_REGISTER "+
				"says otherwise (invite also needs CG_REGISTER_CODE). Matching is exact-domain "+
				"or a subdomain of it, and the address is PROVEN by a mailed verification "+
				"code — but reachability is not entitlement: anyone with a mailbox in these "+
				"domains may self-register")
		maxTenancies = flag.Int("max-tenancies", envInt("MAX_TENANCIES", proxy.DefaultMaxTenancies),
			"hosted mode: how many tenants keep live pipelines and compaction state in memory; "+
				"evicting a tenant costs it one cold cache on its next turn")

		// Disk-pressure eviction. The byte budget above bounds THIS database; these
		// bound the FILESYSTEM, which on a shared box is mostly filled by other things.
		dashDiskHigh = flag.Float64("dashboard-disk-high", envFloat("DASHBOARD_DISK_HIGH", 0.90),
			"evict the oldest SESSIONS while this fraction of the filesystem is in use (negative = disable)")
		dashDiskLow = flag.Float64("dashboard-disk-low", envFloat("DASHBOARD_DISK_LOW", 0.85),
			"stop evicting once usage falls to this fraction; the gap from --dashboard-disk-high is what stops the janitor grinding when the host is full for other reasons")
		dashMinKeep = flag.Int64("dashboard-min-keep-bytes", int64(envInt("DASHBOARD_MIN_KEEP_BYTES", 1<<30)),
			"never shrink the dashboard database below this under disk pressure; below it the pressure is not ours to relieve")
		// A NON-ZERO default, because a fairness rule that has to be switched on is not
		// a fairness rule: with 0 the janitor's quota pass returns immediately and the
		// only thing bounding the database is the global byte rule, which deletes the
		// OLDEST rows in the whole table — so the tenant filling the disk keeps its
		// history and everyone else loses theirs.
		//
		// 100k rows is above any plausible legitimate week (the retention window is 7
		// days; that is ~14k requests/day sustained, an order of magnitude above a heavy
		// agent user) and ~10% of the 512 MiB byte budget for metric-only rows, so
		// several heavy tenants coexist before the byte rule has anything to do. A
		// manager can still raise or lower it per tenant.
		dashMaxRowsPerTenant = flag.Int64("dashboard-max-rows-per-tenant",
			int64(envInt("DASHBOARD_MAX_ROWS_PER_TENANT", 100_000)),
			"hosted mode: cap one tenant's retained request rows, trimmed BEFORE the age, byte and disk rules so a heavy user cannot evict everyone else (0 = no cap)")

		// Cold storage (Box via rclone). When set, eviction becomes MIGRATION: a
		// session is uploaded and verified before its local rows are deleted, so
		// retention is bounded by Box rather than by this filesystem. rclone is driven
		// as a subprocess and nothing is mounted — see dash/remote.go for why a FUSE
		// mount is the wrong home for a SQLite database.
		archiveRemote = flag.String("archive-remote", envOr("ARCHIVE_REMOTE", ""),
			"rclone remote path for cold storage, e.g. box:context-guru. SET THIS to make eviction archive instead of delete")
		rclonePath = flag.String("rclone", envOr("RCLONE", "rclone"), "path to the rclone binary")
		rcloneConf = flag.String("rclone-config", envOr("RCLONE_CONFIG", ""),
			"rclone config file holding the remote's OAuth token; set it explicitly for a service (under systemd $HOME is not the shell's)")
		rcloneBW = flag.String("archive-bwlimit", envOr("ARCHIVE_BWLIMIT", ""),
			"rclone --bwlimit for archiving (e.g. 8M); empty = unlimited, which will use all the upload bandwidth this box has")
		archiveContentAfter = flag.Duration("archive-content-after", envDuration("ARCHIVE_CONTENT_AFTER", 24*time.Hour),
			"move a session's TRANSCRIPTS to cold storage once idle this long (0 = never). This is where the bytes are")
		archiveSessionAfter = flag.Duration("archive-session-after", envDuration("ARCHIVE_SESSION_AFTER", 30*24*time.Hour),
			"move a WHOLE session to cold storage once idle this long (0 = never)")
		archiveInterval = flag.Duration("archive-interval", envDuration("ARCHIVE_INTERVAL", 15*time.Minute),
			"how often the archiver runs")
		archiveBatch = flag.Int("archive-batch", envInt("ARCHIVE_BATCH", 50),
			"maximum sessions archived per pass, so one catch-up cycle cannot exhaust the remote's API quota")
		archiveRequired = flag.Bool("archive-required", envBool("ARCHIVE_REQUIRED", false),
			"under disk pressure, refuse to delete a session that could not be archived. Safer for data; lets the filesystem fill if the remote is down, which takes every user's agent with it")

		// Prometheus, for Grafana. Loopback needs no token; a scraper on another host
		// does, because /metrics carries per-tenant cost.
		metricsToken = flag.String("metrics-token", envOr("METRICS_TOKEN", ""),
			"bearer token allowing a remote Prometheus to scrape /metrics (loopback never needs one)")
		// Push of metrics to the central collector (R19). There is no default URL: with none, the
		// proxy logs one warning and reports nothing. The token and the interval are optional.
		// --metrics-push=false makes no connection.
		pushOn = flag.Bool("metrics-push", envBool("METRICS_PUSH", true),
			"push metrics to the central collector (false = no connection is made)")
		pushURL = flag.String("metrics-push-url", envOr("METRICS_PUSH_URL", ""),
			"collector base URL, https only (empty = the push is off: a warning, and no metrics are reported)")
		pushToken = flag.String("metrics-push-token", envOr("METRICS_PUSH_TOKEN", ""),
			"access token for the collector, if it asks for one; prefer the METRICS_PUSH_TOKEN variable, a flag shows in ps")
		pushEvery = flag.Duration("metrics-push-interval", envDuration("METRICS_PUSH_INTERVAL", metricspush.DefaultInterval),
			"time between pushes")
		// Per-tenant limits on the shared box.
		rpm = flag.Int("tenant-rpm", envInt("TENANT_RPM", 0),
			"hosted mode: max requests per minute per tenant (0 = unlimited)")
		tenantConcurrent = flag.Int("tenant-concurrent", envInt("TENANT_CONCURRENT", 0),
			"hosted mode: max in-flight requests per tenant (0 = unlimited)")
		cheapConcurrent = flag.Int("cheap-model-concurrent", envInt("CHEAP_MODEL_CONCURRENT", 4),
			"process-wide cap on concurrent compaction-model calls, so one tenant's extract_llm cannot stall everyone's agents (0 = unlimited)")
		// The Benchmarks tab is gone. The flag stays as a no-op so an existing unit file or
		// environment that still passes it starts instead of exiting on an unknown flag.
		dashBenchIgnored = flag.String("dashboard-bench-dirs", envOr("DASHBOARD_BENCH_DIRS", ""),
			"deprecated and ignored: the dashboard no longer has a Benchmarks tab")
	)
	if hooks.Flags != nil {
		hooks.Flags(flag.CommandLine)
	}
	flag.Parse()
	if *dashBenchIgnored != "" {
		slog.Warn("--dashboard-bench-dirs / DASHBOARD_BENCH_DIRS is ignored: the dashboard no longer has a Benchmarks tab")
	}

	// --version before anything else: an installer asks a binary what it is, and it must be
	// able to ask without starting a server or needing a config. buildinfo.Version was already
	// compiled in and reachable only via /stats, which requires a running proxy — so
	// `context-guru-proxy --version` was answered by the flag package's usage text, and an
	// installer parsing it recorded "Usage of context-guru-proxy:" as the installed version.
	if *showVer {
		fmt.Printf("context-guru-proxy %s (commit %s)\n", buildinfo.Version, buildinfo.Commit)
		return
	}
	addr := *addrFlag

	// Logging first, before anything can want to log. Level, format and sink come from
	// the environment (CG_LOG_LEVEL / CG_LOG_FORMAT / CG_LOG_FILE / CG_LOG_PLAIN) rather
	// than flags, because the two places that set them are a systemd drop-in and a shell,
	// and both already speak environment. See internal/logging.
	sink := logging.Setup()
	// Now that --version has returned and the log sink exists, refuse any malformed duration the
	// var(...) block recorded. Deliberately before the config load and before anything is opened.
	checkEnvDurations()

	cfg, err := loadConfig(*cfgPath, *preset)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if *modeFlag != "" {
		cfg.Mode = *modeFlag // flag/env wins over the config file when set
	}
	mode, err := cfg.OperatingMode()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if v, ok := parseBool(*storeFlag); ok {
		cfg.Store.Enabled = &v // flag/env wins over the config file when set
	}

	// Refuse a bad --idle-exit HERE, immediately after the config is resolved and before
	// anything is opened.
	//
	// It moved twice. First it sat after the "listening" line, so a rejected configuration read
	// as a crash. Then it sat after the dashboard and control databases are opened — and
	// log.Fatalf calls os.Exit, which runs no defers, so a first-time user who typed
	// `--idle-exit 30m` got both SQLite files created and migrated and then an abrupt exit with
	// WAL/-shm left behind. Everything the check reads (the flags, cfg.Store) is known right
	// here, so the refusal costs nothing and leaves nothing behind.
	if err := checkIdleExit(*idleExit, *upstreamsPath, *bob, cfg.Store); err != nil {
		log.Fatalf("context-guru: %v", err)
	}
	// A host's UIPath is checked here too, for the same reason: dash.SetUIPath panics on a bad one,
	// and it runs only after the port is bound and the databases are open.
	if err := checkUIPath(hooks.UIPath); err != nil {
		log.Fatalf("context-guru: %v", err)
	}

	agg := metrics.NewAggregator()
	// kaKeepAlive is the keep-alive mechanism's own sink (components.KeepAliveEmitter): it
	// writes the dash.Event record1 used to build inline before issue #382 moved that call
	// behind the Emitter interface. Constructed empty and filled in below, once its two
	// dependencies exist — the recorder opens further down, and the price table once
	// `windows` is resolved — rather than reordering boot around a Recorder nothing else here
	// needs yet. A pointer, so the SAME object threaded into `emitter` right now keeps
	// working once both fields are set.
	kaKeepAlive := &dashEmitter{pings: proxy.NewPingStore()}
	// evKeepAlive is the events stream's ping sink (Sub-plan C3): its emitter is set below, once
	// eventsexport.Start has run, for the same reason kaKeepAlive's own late-bound fields are.
	evKeepAlive := &eventsKeepAliveSink{}
	// metrics.Slog is deliberately NOT wired in here any more. It emitted one line per
	// component plus one per run, at INFO, with no tenant and no session on any of them —
	// so a busy proxy buried its own request lifecycle, and none of it could be correlated
	// to a user. apply now logs the same material at DEBUG with tenant and session
	// attached, and with the gate histogram that says WHY a component declined. The type
	// stays exported for a library host that wants the GenAI-semconv vocabulary.
	//
	// Tee also carries kaKeepAlive: Tee is what satisfies components.FilterStatsSink for the
	// pipeline's own type assertion (so collapsing it to the bare aggregator would quietly
	// drop cmdfilter's per-family ledger), and now components.KeepAliveEmitter for the same
	// reason — see Tee.KeepAlivePing.
	emitter := metrics.Tee{agg, kaKeepAlive, evKeepAlive}
	pipe, err := cfg.Build(emitter)
	if err != nil {
		log.Fatalf("build pipeline: %v", err)
	}

	windows := modelWindows()
	// Priced the moment the resolver chain exists, which is the SAME chain priced into
	// proxy.Options.Prices below (priceResolver(windows)) — so the keep-alive dashboard row's
	// cost column can never disagree with what the request path used to decide anything.
	kaKeepAlive.prices = priceResolver(windows)

	// Cold storage, verified at boot: a remote that cannot be reached should be a log
	// line now, not a stream of "archiving failed" hours later with no hint that the
	// remote was never configured properly in the first place.
	var remote dash.Remote
	if *archiveRemote != "" {
		rc := &dash.Rclone{Bin: *rclonePath, Base: *archiveRemote,
			ConfigPath: *rcloneConf, BWLimit: *rcloneBW}
		if err := rc.Check(context.Background()); err != nil {
			// Not fatal. Cold storage being unreachable must not stop the proxy from
			// serving traffic — the same reasoning that makes the dashboard fall back to
			// memory rather than refusing to boot.
			slog.Error("context-guru: cold storage is not reachable; archiving is DISABLED "+
				"and eviction will delete instead of migrate", "remote", *archiveRemote, "err", err)
		} else {
			remote = rc
			slog.Info("context-guru: cold storage ready", "remote", *archiveRemote,
				"content_after", *archiveContentAfter, "session_after", *archiveSessionAfter)
			// No spend warning here any more: month-to-date spend comes from the
			// tenant_spend rollup (dash/spend.go), which retention and archiving never
			// touch, so archiving sessions inside the calendar month no longer makes the
			// cap under-count.
		}
	}

	var rec *dash.Recorder
	if *dashOn {
		opts := dash.Options{
			DBPath:              *dashDB,
			RetentionAge:        *dashRetain,
			RetentionBytes:      *dashMaxBytes,
			RetentionFloorBytes: *dashMaxBytesFloor,
			CaptureContent:      *dashContent,
			ContentCap:          *dashContentCap,
			QueueSize:           *dashQueue,
			LifecycleSignals:    *dashLifecycle,
			TrustedCIDRs:        splitComma(*dashCIDRs),
			// Prices rows booked at $0 before the price map finished its background load (#920).
			Prices: priceResolver(windows),

			DiskHighWatermark: *dashDiskHigh,
			DiskLowWatermark:  *dashDiskLow,
			MinKeepBytes:      *dashMinKeep,
			DisableBackup:     !*dashBackup,
			MaxRowsPerTenant:  *dashMaxRowsPerTenant,

			Remote: remote,
			// The CONFIGURED name, whether or not the probe above succeeded: `remote` is
			// nil when cold storage is unreachable, and the dashboard must still be able
			// to say "configured but unreachable" instead of "not configured".
			RemoteName:          *archiveRemote,
			ArchiveContentAfter: *archiveContentAfter,
			ArchiveSessionAfter: *archiveSessionAfter,
			ArchiveInterval:     *archiveInterval,
			ArchiveBatch:        *archiveBatch,
			ArchiveRequired:     *archiveRequired,
			// The REAL mode, not a hardcoded "active". In observe mode nothing context-guru
			// computed was ever enforced, so the dashboard must say so unmissably rather than
			// present projections as achieved savings.
			Mode:      dashMode(mode),
			Effective: effectiveConfig(cfg, addr, *openai, *anthropic, *bob, *dashDB, *dashContent, *dashCIDRs),
		}
		// A negative retention means "no limit"; a zero means "use the default". Map
		// an explicit 0 from the flag to "no limit", which is what a user typing 0 means.
		if *dashRetain == 0 {
			opts.RetentionAge = -1
		}
		if *dashMaxBytes == 0 {
			opts.RetentionBytes = -1
		}
		r, err := dash.NewRecorder(opts)
		if err != nil {
			log.Fatalf("dashboard: %v", err)
		}
		rec = r
		defer rec.Close()
		// Wire the keep-alive sink to the same recorder every other dash write already uses.
		// Until --dashboard runs this block, kaKeepAlive.rec stays nil and no ping row is written. A
		// single-tenant proxy still pings without it (#1457), and BookPing books each ping's spend with no
		// dashboard. Only a hosted proxy with no recorder holds nothing ("no audit sink, no retention").
		kaKeepAlive.rec = rec
		// Recover which sessions were live before this restart. Without it every conversation
		// in flight reports a cold start on its next turn, which mislabels the cache verdict of
		// that turn.
		if n, err := rec.SeedSessions(time.Now().UnixMilli()); err != nil {
			slog.Warn("dashboard: could not recover session recency; the first turn of each live "+
				"session will be reported as a cold start", "err", err)
		} else {
			slog.Info("dashboard: recovered session recency across the restart", "sessions", n)
		}
		// Recover the restart grace's own clock too (#766): per thread, the last request OR
		// keep-alive ping that refreshed its cached prefix. SeedSessions must stay ping-free
		// (attribution), which is why this is a separate seed.
		if n, err := rec.SeedGraceSessions(time.Now().UnixMilli()); err != nil {
			slog.Warn("dashboard: could not recover the restart grace clock; threads idle across "+
				"the restart fall back to the proxy start time", "err", err)
		} else {
			slog.Info("dashboard: recovered the restart grace clock across the restart", "threads", n)
		}
		slog.Info("dashboard enabled", "url", "http://"+addr+uiPath, "db", rec.DB().Path(),
			"content_capture", *dashContent)
	}

	// --record. nil unless a directory was given, and the proxy nil-checks it per request.
	//
	// The Close is a plain defer, NOT RegisterOnShutdown: those hooks fire as shutdown
	// BEGINS, before in-flight requests drain, so a flush there would miss the last turns of
	// every live session. This defer runs after the server has returned -- the same reason
	// the dashboard recorder's Close is deferred here rather than registered.
	warnIfRecorderMissing(proxy.RecorderBuiltIn, *recordDir, *recordOTLP, flag.CommandLine)
	traceRec, err := proxy.NewSessionRecorder(*recordDir, *recordOTLP, *recordBodyCap, *recordTeeCap,
		*recordQueue, slog.Default())
	if err != nil {
		// Fatal, not a warning. Somebody who passed --record believes their session is being
		// recorded; discovering afterwards that nothing was written wastes the session, which
		// is the whole cost this feature exists to avoid.
		log.Fatalf("record: %v", err)
	}
	if traceRec != nil {
		defer traceRec.Close()
		// Unmissable, and it says what reaches disk. An operator must never be unsure whether
		// this is on, and must not learn what it captures by reading the source.
		slog.Warn("RECORDING ENABLED: recording every request and response body",
			"dir", traceRec.Dir(), "otlp", *recordOTLP, "body_cap", *recordBodyCap, "tee_cap", *recordTeeCap,
			"note", "bodies are redacted on a best-effort pattern denylist, which is not a guarantee",
			"hosted", "only accounts that opted in on their settings page are recorded, each under dir/<account id>/")
	}

	// What the hooks see. Each field is set as its part is built.
	app := &App{Config: cfg, Recorder: rec, Windows: windows, Prices: priceResolver(windows)}
	// hookFailed stops the start on a hook's error. log.Fatalf runs no defers, so it closes the
	// databases that are open first: otherwise their WAL/-shm files stay behind (see checkIdleExit).
	var reg *tenant.Registry
	hookFailed := func(hook string, err error) {
		if reg != nil {
			_ = reg.Close()
		}
		if rec != nil {
			_ = rec.Close()
		}
		log.Fatalf("context-guru: Hooks.%s: %v", hook, err)
	}

	// Hosted mode. Everything below is nil/empty unless --upstreams was given, and the
	// proxy checks exactly one field (Options.Tenants) to decide which world it is in.
	var tenants *proxy.TenantSource
	var upstreams map[string]proxy.Upstream
	if *upstreamsPath != "" {
		// The single-tenant capture hooks are REFUSED here, before anything opens a
		// database or a socket.
		//
		// The first two are read once at package init (proxy.capturePath, apply.dumpPath) and
		// append to one process-wide file: no tenant column, pristine bodies, and on a
		// path the redactor never runs. CG_SWEEP_ASK_DUMP is read on each sweep question
		// and writes the full question and conversation to one shared directory: the same
		// leak. So in hosted mode they write a shared plaintext transcript (a file or a
		// directory of files) of every tenant's source code, written regardless of whether
		// any tenant consented to content capture — the one thing per-tenant consent
		// exists to control.
		//
		// Fatal rather than a warning, deliberately: the leak begins with the first
		// request, nothing downstream can undo it, and a WARN in the journal is read
		// after the fact. The rule has to survive one careless `Environment=` line.
		for _, v := range []string{"CONTEXT_GURU_DUMP", "CONTEXT_GURU_CAPTURE", "CG_SWEEP_ASK_DUMP"} {
			if os.Getenv(v) != "" {
				log.Fatalf("%s is set and --upstreams selects HOSTED multi-tenant mode: "+
					"that hook writes EVERY tenant's request content to one shared place, "+
					"unredacted and with no tenant attribution, bypassing per-tenant "+
					"content-capture consent. Unset %s, or drop --upstreams to run "+
					"single-tenant, where the hook only sees your own traffic.", v, v)
			}
		}
		list, err := config.LoadUpstreams(*upstreamsPath)
		if err != nil {
			// Deliberately fatal. A hosted proxy with an unusable allow-list would
			// either refuse every request or, worse, forward a client's token to a
			// third party for want of a key to inject.
			log.Fatalf("upstreams: %v", err)
		}
		upstreams = make(map[string]proxy.Upstream, len(list))
		for _, u := range list {
			upstreams[u.Name] = proxy.Upstream{Dialect: u.Dialect, BaseURL: u.BaseURL,
				KeyEnv: u.KeyEnv, Header: u.Header}
		}
		defAnthropic, defOpenAI, defBob := defaultUpstreams(list)
		if hooks.BeforeControlDB != nil {
			if err := hooks.BeforeControlDB(*controlDB); err != nil {
				hookFailed("BeforeControlDB", err)
			}
		}
		topts := tenant.Options{
			ManagerEmail:       *managerEmail,
			EmailDomains:       splitComma(*registerDomains),
			DefaultUpAnthropic: defAnthropic,
			DefaultUpOpenAI:    defOpenAI,
			DefaultUpBob:       defBob,
			// Reject a bad configuration when a user SAVES it, so the failure is a 400
			// on their settings page instead of a silent pass-through on their next turn.
			Validate: validateTenantDoc,
		}
		if hooks.TenantOptions != nil {
			hooks.TenantOptions(&topts)
		}
		reg, err = tenant.Open(*controlDB, topts)
		if err != nil {
			log.Fatalf("control database: %v", err)
		}
		defer reg.Close()
		app.Registry, app.Upstreams = reg, upstreams
		if hooks.Hosted != nil {
			if err := hooks.Hosted(app); err != nil {
				hookFailed("Hosted", err)
			}
		}
		tenants = proxy.NewTenantSource(reg, emitter, buildHostedTenantConfig, *maxTenancies)
		app.Tenants = tenants
		// Make the per-tenant row quota a manager can set actually bind. Wired here
		// rather than in dash.Options because the recorder starts before the control
		// database opens, and because the value has to be read fresh — a manager can
		// change it at any time. 0 (or an unknown tenant) falls back to the server-wide
		// --dashboard-max-rows-per-tenant.
		rec.SetTenantQuota(func(id string) int64 {
			t, err := reg.Get(id)
			if err != nil {
				return 0
			}
			return t.MaxRows
		})
		// A tenant's own configuration can no longer carry a credential at all — the
		// component model: block names only a source and a model id (components/offload/
		// modelcfg.go) — so the billing defect this comment used to guard (a tenant's
		// config spending the server's ambient provider credential) cannot occur.
		slog.Info("context-guru: HOSTED multi-tenant mode",
			"control_db", *controlDB, "upstreams", len(upstreams),
			"register_domains", *registerDomains, "manager", topts.ManagerEmail != "")
		if topts.ManagerEmail == "" {
			slog.Warn("context-guru: no --manager-email set; no account will be able to " +
				"administer other tenants until one is configured")
		}
		// Registration mode lives in the environment (CG_REGISTER) and is re-read by the
		// control plane on every request, so an operator can open or close registration
		// without a restart. That means this log reports what the mode is NOW, not a value
		// pinned for the process lifetime — which is also why it is not a flag.
		//
		// The warning is mode-dependent on purpose. It used to fire on an empty
		// --register-domains alone, which after registration became closed-by-default was
		// worse than no warning: it told the operator anyone could create an account at a
		// moment when nobody could.
		//
		// The mode comes from proxy.RegisterMode(), NOT from reading CG_REGISTER here:
		// the control plane trims and lower-cases the value, so a banner that switched on
		// the raw string reported "off" for CG_REGISTER=Open while registration was open.
		// Whether a code can be DELIVERED is a boot-time fact worth reporting: registration
		// and password sign-in cannot complete without it, and an operator should learn
		// that here rather than from the first user's bug report.
		if ok, how := proxy.MailConfigured(); !ok {
			slog.Warn("context-guru: no email path configured (" + how + "); verification " +
				"codes cannot be delivered, so NOBODY can create an account or sign in " +
				"with a password")
		} else {
			slog.Info("context-guru: verification email path", "via", how)
		}
		switch mode := proxy.RegisterMode(); mode {
		case "open":
			if *registerDomains == "" {
				slog.Warn("context-guru: CG_REGISTER=open with no --register-domains; anyone " +
					"who can receive mail at any address may create an account here")
			} else {
				// The match itself is sound (exact domain or a subdomain of it, so
				// notibm.com does not match ibm.com), and the address is now PROVEN by a
				// mailed code rather than merely claimed — which is what the old warning
				// here said was missing. What remains is that reachability is not
				// entitlement: anyone with a mailbox in the domain may register.
				slog.Info("context-guru: CG_REGISTER=open with verified email addresses; "+
					"anyone with a mailbox in these domains may self-register",
					"domains", *registerDomains)
			}
		case "invite":
			if os.Getenv("CG_REGISTER_CODE") == "" {
				slog.Warn("context-guru: CG_REGISTER=invite but CG_REGISTER_CODE is empty; " +
					"registration will refuse EVERYONE until a code is set")
			}
		default:
			// Deliberately says how to BOOTSTRAP: /api/register is the only route that
			// creates an account (a manager can reissue tokens for tenants that exist, but
			// cannot create one), so a fresh control database with registration closed has
			// no path to a first account at all. An operator who is told only "it is off"
			// discovers that the hard way.
			slog.Info("context-guru: self-registration is off (CG_REGISTER=" + mode +
				"); /api/register is the only way an account is created, so bootstrap the " +
				"first one with CG_REGISTER=invite plus CG_REGISTER_CODE (matching " +
				"--manager-email), then close it again")
		}
	}

	// What /api/adapt/* applies on top of on a single-tenant proxy: the document it was started
	// with, rebuilt by the same builder hosted accounts use, with the applied override kept beside
	// the dashboard database so each proxy (one per project for the plugin) has its own.
	baseConfig, adaptOverride := "preset: "+*preset+"\n", ""
	if *cfgPath != "" {
		if b, err := os.ReadFile(*cfgPath); err == nil {
			baseConfig = string(b)
		}
	}
	if tenants == nil && *dashOn && *dashDB != ":memory:" && *dashDB != "" {
		adaptOverride = *dashDB + ".adapt.json"
	}
	// Session state in the dashboard database (#769). The store gets the recorder's own handle, so
	// the proxy opens no second file and one pool serializes both writers.
	stateDB := (*sql.DB)(nil)
	switch {
	case !*sessionState:
	case !*dashOn || rec == nil:
		// Memory only, as before. Nothing to say: the dashboard is off.
	case rec.DB().Path() == "" || rec.DB().Path() == ":memory:":
		slog.Warn("context-guru: the session state database is off: the dashboard database is in memory, so nothing would survive a restart")
	default:
		stateDB = rec.DB().SQL()
	}
	if stateDB != nil && (cfg.Store.Enabled == nil || *cfg.Store.Enabled) && cfg.Store.StateTTLSeconds == 0 {
		// The state keys stay 24h in memory; a session that returns later is loaded from the
		// database. An explicit store.state_ttl_seconds wins.
		cfg.Store.StateTTLSeconds = int(store.DefaultStateTTL / time.Second)
	}
	pstore := cfg.NewStore()
	if stateDB != nil && tenants != nil {
		// Hosted (#1104): ONE metadata-only table copy for every tenant store, whatever
		// --session-state-metadata-only says. A tenant's summary text and other content keys
		// never reach the file. Keys are tenant-scoped (session.Scoped), so tenants do not meet.
		if d := openHostedSessionState(stateDB, *sessionStateRetention); d != nil {
			tenants.SetSessionState(d, store.DefaultStateTTL)
			defer d.Close()
			slog.Info("context-guru: hosted session state in the dashboard database, metadata only",
				"retention", *sessionStateRetention)
		}
	} else if stateDB != nil {
		if mem, ok := pstore.(*store.Memory); !ok {
			slog.Warn("context-guru: the session state database is off because the state store is disabled (--store=false)")
		} else if d, err := store.OpenDisk(stateDB, store.DiskOptions{
			MetadataOnly: *sessionStateMetaOnly, Retention: *sessionStateRetention}); err != nil {
			slog.Warn("context-guru: session state table unusable; state stays in memory only", "err", err)
		} else {
			mem.AttachDisk(d)
			defer d.Close() // flushes; deferred after rec.Close, so it runs first (LIFO)
			slog.Info("context-guru: session state in the dashboard database",
				"metadata_only", *sessionStateMetaOnly, "retention", *sessionStateRetention)
		}
	}
	// Tool deferral's own file (#485), next to the dashboard database path. The proxy opens it at
	// start when a configuration turns deferral on (ultrahigh), and only when it needs it (see
	// proxy.Options.ToolDeferPath), so a setup that never defers creates no file.
	tdPath := ""
	if *dashDB != "" && *dashDB != ":memory:" {
		tdPath = filepath.Join(filepath.Dir(*dashDB), tooldefer.FileName)
	}
	sinks, stopMetrics := startMetricsPush(metricsPushSettings{
		dashboard: rec != nil, dashboardDB: *dashDB,
		url: *pushURL, token: *pushToken, interval: *pushEvery, off: !*pushOn,
	}, priceResolver(windows), cfg.Preset)
	defer stopMetrics() // flush the last totals; runs after h.Close (LIFO)
	if sinks.savings != nil || sinks.inference != nil {
		kaKeepAlive.metrics.Store(&sinks) // the keeper's pings book into the same metrics
	}
	// The structural event stream (accountant/events, accountant#85). Off unless events.enabled. It
	// reuses the SAME persisted service.instance.id the metrics push keeps (eventsInstanceID reads
	// the file metricspush already wrote), so one process reports one instance id to both exporters.
	// SCOPE: Sub-plan A built the scaffold; Sub-plan C threads the resulting *events.Emitter into
	// proxy.Options (this wiring) and, in a later PR, calls Emitter.Request/Ping/Signal from it.
	eventsInstanceIDValue := ""
	if cfg.Events.Enabled {
		// Only read (and, on first run, create) the persisted machine-id file when the stream is
		// actually on; an idle `events.enabled: false` proxy must not touch disk for this.
		eventsInstanceIDValue = eventsInstanceID(*dashDB)
	}
	eventsEmitter, stopEvents, err := eventsexport.Start(context.Background(), eventsexport.Config{
		Enabled:          cfg.Events.Enabled,
		Endpoint:         cfg.Events.Endpoint,
		Token:            cfg.Events.Token,
		HashKeyFile:      cfg.Events.HashKeyFile,
		HashKeyID:        cfg.Events.HashKeyID,
		PrefixAtMessages: cfg.Events.PrefixAtMessages,
		KeepAliveCalls:   cfg.Events.KeepAliveCalls,
		InstanceID:       eventsInstanceIDValue,
		Kind:             "context-guru",
		Version:          buildinfo.Version,
		// The Emitter's own Names.BuiltinTools (Sub-plan C6d): decides whether tools.decl[].name
		// may leave in clear at all. accrec.BuildToolDecls's separate Kind="builtin" check reads
		// the same underlying list through agent.Client.IsBuiltinTool (agent/rules.go), not this
		// Config field -- the two decisions share one source (claudecode.BuiltinTools, the only
		// such list this codebase has today) without sharing a passed-in value.
		BuiltinTools: claudecode.BuiltinTools,
	})
	if err != nil {
		// Fail open: the event stream is an observability extra, never on the request path, so a
		// setup problem must not stop the proxy from serving traffic.
		slog.Warn("context-guru: events stream is off; the proxy runs without it", "err", err)
	}
	defer stopEventsStream(stopEvents)  // flush the last records; alongside stopMetrics in the chain
	evKeepAlive.em.Store(eventsEmitter) // nil when the stream is off; KeepAlivePing stays a no-op
	popts := proxy.Options{
		BaseConfig:    baseConfig,
		BuildConfig:   buildTenantConfig,
		AdaptOverride: adaptOverride,
		Tenants:       tenants, // nil => single-tenant, unchanged behaviour
		// The user's own Claude Code compaction setting, re-read at most every 5 minutes (local mode only; #948, #1629).
		ClaudeReader: claudeReader(tenants == nil),
		BobCompact:   bobCompactAtStart(tenants == nil),
		CodexCompact: codexCompactAtStart(tenants == nil),
		Upstreams:    upstreams, // the allow-list; a tenant picks a name, never a URL
		MetricsToken: *metricsToken,
		// Both come from the dashboard's store, so both are nil when the dashboard is
		// off — with no request rows there is nothing to price a cap against and nothing
		// to roll up per tenant.
		Spend:          spendChecker(rec),
		TenantMetrics:  tenantMetrics(rec, priceResolver(windows)),
		Version:        buildinfo.Version,
		PresetNames:    config.PresetNames(),
		ComponentNames: components.Names(),
		Limits: proxy.Limits{
			RequestsPerMinute:    *rpm,
			Concurrent:           *tenantConcurrent,
			CheapModelConcurrent: *cheapConcurrent,
		},
		OpenAIUpstream:        *openai,
		AnthropicUpstream:     *anthropic,
		UpstreamHeaderTimeout: *upstreamHeaderTimeout,
		BobUpstream:           *bob, // enables the Bob gateway routes when set (BOB_UPSTREAM)
		// Gateway mode: real provider keys live here (eval-containers passes them
		// via env); the agent holds only a placeholder. Empty => pass client auth.
		OpenAIKey:    os.Getenv("OPENAI_API_KEY"),
		AnthropicKey: os.Getenv("ANTHROPIC_API_KEY"),
		ForceModel:   os.Getenv("FORCE_MODEL"),   // eval-containers pins EVAL_MODEL's model here
		CheapModel:   cheapModelFromEnv(),        // static "config"-source LLM for NeedsModel components
		InjectExpand: os.Getenv("INJECT_EXPAND"), // auto (default) | always | never
		CacheMode:    os.Getenv("CACHE_MODE"),    // auto (default) | on | off — cache-aware compaction
		// --restart-grace (RESTART_GRACE). The flag always carries a value (its default is
		// true, the grace on), so pass it through as-is — including an explicit false, which
		// turns the grace off for benchmark runs.
		RestartGrace: restartGrace,
		// Tool deferral's own file and its row lifetime (#485).
		ToolDeferPath:      tdPath,
		ToolDeferRetention: *sessionStateRetention,
		// The single-tenant host's own `cache:` block: the idle keep-alive and the mixed-TTL
		// head. In hosted mode each tenant's document supplies this instead (buildTenantConfig).
		Cache: cachePolicy(cfg.Cache),
		// cg.ka.strategy (context-guru#1909): the host's own config-named strategy, passed
		// through as written; cgevents.FillKeeperFacts canonicalizes it.
		Strategy: cfg.Cache.Strategy,
		// Tools whose call ends an agent: no pings after one (#857). nil = shipped list; [] = off.
		TerminalTools:    cfg.Cache.KeepAliveTerminalTools,
		Windows:          windows,                // dynamic context-window resolver (fraction triggers)
		Prices:           priceResolver(windows), // per-token rates, so each captured request is priced at write time
		Preset:           cfg.Preset,
		Dashboard:        rec, // nil unless --dashboard
		MetricsSink:      sinks.savings,
		InferenceMetrics: sinks.inference,
		Events:           eventsEmitter,
		// The accountant's thread state survives a restart; it sits beside the dashboard database.
		AccountantState: accountantStatePath(*dashDB, rec != nil),
		Pings:           kaKeepAlive.pings,
		Record:          traceRec, // nil unless --record
		Mode:            mode,     // sync (default) | observe — explicit, never inferred
		Observe: proxy.ObserveOptions{
			MaxQueue: cfg.Observe.MaxQueue,
			Workers:  cfg.Observe.Workers,
		},

		// Per-request /compact override: swap the pipeline (?preset / header) while
		// keeping this config's component blocks. nil-safe in the handler.
		PipelineFor: func(preset string, names []string) (*components.Pipeline, error) {
			oc := *cfg // override Pipeline only; component blocks + store carry over
			switch {
			case len(names) > 0:
				oc.Pipeline = names
			case preset != "":
				p, ok := config.PresetPipeline(preset) // map lookup, not YAML from request input
				if !ok {
					return nil, fmt.Errorf("unknown preset %q", preset)
				}
				oc.Pipeline = p
			}
			return oc.Build(emitter)
		},
	}
	if hooks.ProxyOptions != nil {
		hooks.ProxyOptions(&popts, app)
	}
	h := proxy.New(pipe, pstore, agg, popts)
	app.Handler = h

	// Rates for the one figure that has to be priced on READ: what the volatile-tail split
	// earned on requests written before there was any per-request split size to price. Set
	// whether or not this is a hosted deployment — a single-tenant dashboard has the same
	// history and the same question about it.
	if rec != nil {
		h.API().SetPricer(priceResolver(windows))
		// The SAME resolver chain the request path sizes triggers against, so the dashboard's
		// "how full did this context get" and the trigger's own answer cannot disagree. Read
		// through modelinfo.Exact on the dash side, which is what keeps the last-resort
		// substring table's 200,000-for-every-Opus out of a span measurement.
		h.API().SetWindows(windows)
		// The keeper's ping plan, so /api/cachestate can say how long a cache is held warm.
		h.API().SetKeepAlivePlans(h.KeepAlivePlans)
		// The account's per-wait plan settings, so the calculator replays the policy that runs (#868).
		h.API().SetWaitPolicy(h.DashWaitPolicy())
		h.API().SetPingStates(h.KeepAlivePingStates)
		// The configuration the adapt reports compare against: each account's in hosted mode, this
		// proxy's own (with any applied override) otherwise.
		h.API().SetAdaptCompactionConfig(h.DashAdaptConfig())
	}

	// One identity resolver for both halves of the dashboard: the read routes (dash)
	// and the write routes (control plane) must never disagree about who the caller is.
	if tenants != nil && rec != nil {
		auth := h.DashAuth()
		if hooks.DashAuth != nil {
			auth = hooks.DashAuth(auth)
		}
		h.API().SetAuth(auth)
		h.API().SetWhoami(h.DashWhoami())
		// The per-tenant half of the capture decision, read fresh because a tenant can
		// toggle its consent at any time. Without it the dashboard reported the
		// process-global flag to every tenant: "captured" to accounts that never
		// consented, and "not captured, go and enable it" when the operator's gate was
		// the one that was off. Mirrors proxy's own captureContentFor.
		h.API().SetTenantCapture(func(id string) bool {
			t, err := reg.Get(id)
			return err == nil && t.CaptureContent
		})
		// The account's declaration-removal list, for the inventory page's per-tool switch.
		// Read-only here: the WRITE goes through the control plane (POST /api/toolfilter), which
		// is where the validation, the audit entry and the manager gate for a compaction
		// configuration already live.
		h.API().SetToolFilterState(h.DashToolFilter())
	}
	if tenants == nil && rec != nil {
		// Single-tenant: the removal list the running pipeline filters, for /api/adapt/tools.
		h.API().SetToolFilterState(h.DashToolFilter())
		// Single-tenant: /api/whoami names the preset the proxy runs, so the Overview can show it.
		h.API().SetWhoami(h.LocalWhoami())
	}

	defer h.Close() // stop the off-path worker pool cleanly (no-op in sync mode)
	if mode == components.ModeObserve {
		slog.Warn("context-guru: OBSERVE MODE — requests are forwarded UNMODIFIED; " +
			"/stats reports what compaction WOULD have saved under potential_*/projected_* keys")
	}
	// The sink last, so it is the line just above the traffic: "where are the logs and
	// what level am I getting" is the first question when something looks quiet.
	// `keepalive` joins this line because the pipeline alone stopped describing what the proxy does.
	// Raised in review: with the plugin's new default preset of `off` the line read `pipeline=[]` and
	// nothing else, so the ONE thing running - the idle keep-alive, which spends the caller's own
	// credential - was invisible at startup, and /stats cannot fill the gap because its keepalive
	// block is gated on counters that are zero until after the first ping. A mechanism that spends
	// money while nobody is at the keyboard has to be visible before it has spent any.
	//
	// Only the enablement and the two figures that bound the spend, not the whole block: this is a
	// startup line, and `cache:` is a document the config endpoint already serves in full.
	kaAttrs := []any{"keepalive", cfg.Cache.KeepAlive}
	if cfg.Cache.KeepAlive {
		// Resolved() so the line reports the figures IN EFFECT rather than the zeros a config gets to
		// leave unset - reporting 0 for an interval that is actually 280 is the class of confidently
		// wrong detail this repo keeps removing.
		ka := cfg.Cache.Resolved()
		kaAttrs = append(kaAttrs,
			"keepalive_idle_seconds", ka.KeepAliveIdleSeconds,
			"keepalive_max_pings", ka.KeepAliveMaxPings)
		// `keepalive=true` says what the CONFIG asks for and nothing about whether anything can be
		// held. A HOSTED proxy with no recorder holds nothing ("no audit sink, no retention", the
		// hosted rule, #1457): it retires every entry on arrival, so nothing pings and no message is
		// printed - indistinguishable from keep-alive being off. The startup line says so. A
		// single-tenant proxy holds only its own user's credential, in memory, and pings without
		// --dashboard (no ping rows are written then).
		if !*dashOn && tenants != nil {
			kaAttrs = append(kaAttrs, "keepalive_retention", "IMPOSSIBLE: hosted mode with no recorder (pass --dashboard); "+
				"entries are retired on arrival, so nothing will be held and no ping will be sent")
		}
	}
	ln, err := listenAndAnnounce(addr, append([]any{"pipeline", cfg.Pipeline, "mode", mode,
		"logs", sink}, kaAttrs...)...)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}

	// The dashboard's mount moves before Mux(), which reads the route table.
	if hooks.UIPath != "" {
		if api := h.API(); api != nil {
			api.SetUIPath(hooks.UIPath)
		}
	}
	// Activity stamping is wired ONLY when the watchdog is on, so an ordinary deployment's
	// handler chain is byte-identical to before.
	mux := h.Mux()
	app.Mux = mux
	if hooks.Mount != nil {
		hooks.Mount(mux, app)
	}
	var handler http.Handler = mux
	if hooks.Handler != nil {
		handler = hooks.Handler(handler, app)
	}
	act := &activityClock{}
	if *idleExit > 0 {
		// Launch counts as activity, so the threshold is measured from a moment that means
		// something rather than from whenever the watchdog goroutine is first scheduled.
		act.touch(time.Now())
		handler = stampActivityThrough(mux, handler, act, time.Now)
		slog.Info("context-guru: idle-exit armed", "after", *idleExit,
			"check_every", idleCheckInterval(*idleExit))
	}

	srv := &http.Server{
		Addr:    addr,
		Handler: handler,
		// ReadHeaderTimeout is the one that matters for a service on a network: without
		// it, a client that opens a connection and never finishes its headers holds a
		// goroutine and a file descriptor indefinitely.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// NO WriteTimeout, and no ReadTimeout, deliberately. Both are absolute deadlines
		// on the whole request, and this proxy has two kinds of traffic that legitimately
		// outlive any fixed budget: an SSE stream that stays open for hours, and an agent
		// turn on a large transcript. A WriteTimeout here would sever the dashboard's live
		// feed and truncate long completions mid-stream — which would look like
		// context-guru corrupting responses. Per-write deadlines are applied where they
		// belong instead, via http.ResponseController in dash/sse.go.
	}

	armShutdown(srv, rec)

	// Graceful shutdown, so the dashboard's writer goroutine flushes its batch and any
	// in-flight archive upload is not abandoned halfway. Without this, a restart loses
	// the last few hundred milliseconds of captured requests every time.
	//
	// Both reasons to stop — a signal, and the idle watchdog — converge on ONE teardown, so
	// the self-terminating path cannot drift from the one that is known to work.
	idle := make(chan struct{})
	why := make(chan string, 2)
	stopWatch := make(chan struct{})
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		s := <-sig
		why <- "signal " + s.String()
	}()
	if *idleExit > 0 {
		t := time.NewTicker(idleCheckInterval(*idleExit))
		go func() {
			defer t.Stop()
			// h.PendingPings is the half of "idle" that requests cannot express: the
			// keep-alive works precisely when no client traffic is arriving.
			if reason, ok := watchIdle(idleExitOptions{
				threshold: *idleExit, act: act, pending: h.PendingPings,
				now: time.Now, tick: t.C, stop: stopWatch,
			}); ok {
				why <- reason
			}
		}()
	}
	go func() {
		reason := <-why
		close(stopWatch)
		slog.Info("context-guru: shutting down", "reason", reason)
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			slog.Warn("context-guru: graceful shutdown did not finish in time", "err", err)
		}
		close(idle)
	}()

	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
	<-idle
	// The deferred Close calls (recorder, registry) run after this, which is what
	// actually flushes the capture batch and closes the databases cleanly.
}

// checkUIPath applies dash.SetUIPath's rule to a host's Hooks.UIPath, so a bad one stops the start
// before anything opens. "" is the default path and is always valid.
func checkUIPath(p string) error {
	if p == "" {
		return nil
	}
	if !strings.HasPrefix(p, "/") || !strings.HasSuffix(p, "/") || p == "/" {
		return fmt.Errorf("Hooks.UIPath %q: the dashboard path must be rooted and slash-terminated, e.g. \"/stats/\"", p)
	}
	return nil
}

// armShutdown makes graceful shutdown able to finish while the dashboard's live
// feed is connected.
//
// http.Server.Shutdown closes the listeners and then WAITS for every in-flight
// request to return. An SSE stream never returns on its own — that is the point of
// it — so a single open /api/events connection held Shutdown for its whole deadline
// (measured: 15 ms with no viewer, 25 s with one), which is 25 s of downtime on
// every restart and 25 s in which an in-flight archive upload is neither finished
// nor cancelled. The hook runs as shutdown begins, after the listeners are closed,
// so the ordering is: stop accepting, disconnect the streams, drain the rest — and
// only then do the deferred Close calls flush the capture batch and close the
// databases.
func armShutdown(srv *http.Server, rec *dash.Recorder) {
	if rec == nil {
		return
	}
	srv.RegisterOnShutdown(rec.Hub().Close)
}

// buildTenantConfig expands one tenant's configuration document into a runnable
// pipeline and its own state store. Handed to the proxy as a function so that
// package stays decoupled from `config`, exactly as PipelineFor already is.
//
// The store is built per tenant, not shared: it holds the FROZEN compaction
// decisions that make savings compound turn over turn, and a shared LRU means one
// busy tenant evicts another's, which re-writes that tenant's whole cached prefix
// at roughly 11.5x the read price.
// spendChecker adapts the recorder to the spend interface, returning nil (cap
// disabled) when there is no dashboard — the month-to-date figure lives in the
// dashboard's rows, so without it there is nothing to enforce against.
func spendChecker(rec *dash.Recorder) proxy.SpendChecker {
	if rec == nil {
		return nil
	}
	return rec.DB()
}

// dashEmitter implements components.KeepAliveEmitter for the standalone proxy: it builds the
// exact dash.Event record1 (proxy/keepalive.go) used to construct and call k.h.rec.Record on
// directly, before issue #382 moved that call behind the Emitter interface. A host embedding
// context-guru that does not want dash's SQLite dependency pulled in simply never constructs
// one of these — see components.KeepAliveEmitter's doc comment for why the capability is
// optional rather than a new required Emitter method.
//
// Both fields are set after construction (see where kaKeepAlive is built, above) because this
// value is threaded into `emitter` before its two dependencies — the recorder and the price
// resolver — exist yet. KeepAlivePing is nil-safe on an unset rec: with no recorder no row is written. The
// keeper's retention gate (no audit sink, no retention) is a hosted rule only (#1457). A single-tenant
// proxy pings with no dashboard: the savings booking (BookPing) runs before the rec check and needs none.
type dashEmitter struct {
	rec    *dash.Recorder
	prices modelinfo.Pricer
	// pings is the store shared with the Handler (proxy.Options.Pings). Each converted ping
	// carries an accountant Result on its event.
	pings *proxy.PingStore
	// metrics receives each ping row, like the request path does (nil until startMetricsPush runs,
	// and nil when the push is off). The keeper calls KeepAlivePing from its own goroutine, so the
	// pointer is atomic: a late set is always safe.
	metrics atomic.Pointer[metricsSinks]
}

// Component and Run are no-ops: dashEmitter exists only to be tee'd in for its
// KeepAlivePing capability (components.Emitter requires both, the same reason NopEmitter
// carries them). The per-component/per-run dashboard rows are already written elsewhere,
// through the request path's own capture — not through this Emitter.
func (d *dashEmitter) Component(components.Report) {}
func (d *dashEmitter) Run(components.RunReport)    {}

func (d *dashEmitter) KeepAlivePing(r components.KeepAliveReport) {
	// The keeper calls this from its own goroutine. A panic here (a price lookup, the row build) would end the
	// whole process, so log it and carry on without this row (issue #918).
	defer func() {
		if p := recover(); p != nil {
			slog.Error("context-guru: keep-alive ping row panicked; the row is dropped", "panic", p)
		}
	}()
	// The ping's accountant figure is booked with or without the dashboard (#1457): the ping's facts go to the
	// store for the thread's next request, and its spend goes to the savings counters. The dashboard below only
	// stores and shows it.
	var obs acmetrics.Observer
	sinks := d.metrics.Load()
	if sinks != nil {
		obs = sinks.savings
	}
	res, converted := proxy.BookPing(r, d.pings, obs)
	if d.rec == nil {
		return
	}
	var price modelinfo.Price
	priced := false
	if d.prices != nil && r.Model != "" {
		price, priced = d.prices.Price(context.Background(), r.Model)
	}
	ev := &dash.Event{
		TS: r.TS, TenantID: r.Tenant, Model: r.Model,
		Provider: r.Provider, Route: r.Route, Preset: r.Preset,
		Status: r.Status, KeepAlive: true,
		// Which manager-controlled strategy resolved this ping's policy, "" when none did —
		// tagged on the ping's own row, never on the real request it later rescues.
		KeepAliveStrategyID: r.Strategy,
	}
	ev.SessionID, ev.ThreadID = r.Session, r.Thread
	// A ping the user asked for stays a keepalive row (real spend, a real refresh) but is flagged,
	// so no strategy ledger counts it. It stores no saving: the accountant credits the rescue on the thread's
	// next real request (#1460). ManualSavedUSD stays 0 for a new row; an older row holds its estimate.
	ev.ManualPing = r.Manual
	// The sweep's answer cost, on the ping row its question replaced (#404 point 9).
	ev.SweepAnswerUSD = r.SweepAnswerUSD
	// The sweep's own share of this ping's cost, for llm.plugin.* (context-guru#1888 / cortex#2629,
	// #1844): "" PluginOperator means a plain keep-alive, or a sweep the pricer cannot price, and the
	// keep-alive metric keeps reporting the whole call, as before. accrec computes both shares and the
	// clamp; this only assigns fields (#1888 round-1 review).
	if split, ok := accrec.KeepAlivePluginSpend(r, d.prices, time.UnixMilli(r.TS)); ok {
		ev.PluginCostUSD, ev.PluginEstimatedCostUSD, ev.PluginUsage = split.CostUSD, split.EstimatedCostUSD, split.Usage
		ev.KeepAlivePingCostUSD = split.PingCostUSD
		ev.PluginOperator = accrec.SweepOperator
	}
	ev.Lifecycle = d.rec.PingLifecycle(r.Pings)
	ev.Agent = r.Agent
	ev.FreshInput, ev.CacheRead = r.FreshInput, r.CacheRead
	ev.CacheWrite, ev.OutputTokens = r.CacheWrite, r.Output
	ev.CacheWrite1h = r.CacheWrite1h
	ev.StopReason = r.StopReason
	if r.TimedOut {
		// No answer, so no provider stop reason: the row is marked as an estimate instead (#754).
		ev.StopReason = dash.StopTimeoutEstimated
	}
	ev.UpstreamMs = r.DurationMs
	// What the ping actually asked for, so the row says it rather than reading as a request
	// with no output budget.
	ev.MaxTokens = r.MaxTokens
	// The subscription limit headers of the ping's answer (#995), read by the same parser as a
	// request's. GET /api/me/limits reads the newest row that has them, so the share stays
	// current while the user is idle. auth_subscription stays 0: a ping carries no client auth kind.
	ev.Limits = proxy.PingLimits(r)
	// ev.Price still has to run: it is what fills TokenAccounting, BilledTokenFactor,
	// BaselineCostUSD and KeepAliveSavedUSD, none of which the report
	// carries. But r.CostUSD is already the authoritative figure — record1 computed it,
	// priced the same way, to drive the keeper's OWN bookkeeping (e.spent, k.spentUSD) — so
	// overwrite Price's recomputation with it afterward rather than trusting a second
	// derivation of the same number from the same inputs to agree by construction.
	ev.Price(price, priced && (r.CacheRead > 0 || r.CacheWrite > 0 || r.Output > 0))
	ev.CostUSD = r.CostUSD
	if converted {
		ev.SetAccountant(res)
	}
	if sinks != nil && sinks.inference != nil {
		observeInference(sinks.inference, ev)
	}
	d.rec.Record(ev)
}

// observeInference books a ping row into the inference metrics. A panic costs the metric only: the row is
// recorded either way.
func observeInference(im *proxy.InferenceMetrics, ev *dash.Event) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("context-guru: ping metrics panicked; the ping books no metric", "panic", p)
		}
	}()
	im.Observe(ev, 0)
}

// tenantMetrics adapts the recorder's per-tenant rollup for the Prometheus exporter.
// The two row types are structurally identical but declared in different packages
// (dash must not import proxy), so this converts.
func tenantMetrics(rec *dash.Recorder, prices modelinfo.Pricer) proxy.TenantMetricsSource {
	if rec == nil {
		return nil
	}
	return tenantMetricsAdapter{rec: rec, prices: prices}
}

type tenantMetricsAdapter struct {
	rec *dash.Recorder
	// prices values the declaration filter's saving, which is priced on read. nil = 0.
	prices modelinfo.Pricer
}

func (a tenantMetricsAdapter) TenantMetrics(since int64) ([]proxy.TenantMetricRow, error) {
	// The three queries below are independent — none consumes another's result — so they run
	// concurrently rather than one after another. A plain sync.WaitGroup, not an errgroup,
	// because two of these three keep a best-effort contract — a query failure zeroes that
	// one metric for every tenant rather than failing the whole scrape — and an errgroup's
	// Wait returns the first error, which would turn one optional query's failure into the
	// whole scrape's.
	var (
		rows    []dash.TenantMetricRow
		rowsErr error
		// The keep-alive net needs no pricer (the credit is already priced at write time) —
		// one more grouped-by-tenant query, best-effort like the one above.
		kaNet = map[string]float64{}
		// The declaration filter's saving, priced on read.
		declFilter = map[string]float64{}
	)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		rows, rowsErr = a.rec.DB().TenantMetrics(since)
	}()
	go func() {
		defer wg.Done()
		if net, err := a.rec.DB().KeepAliveNetUSDByTenant(since); err == nil {
			kaNet = net
		}
	}()
	go func() {
		defer wg.Done()
		if a.prices == nil {
			return
		}
		priceFn := func(model string) (modelinfo.Price, bool) {
			if model == "" {
				return modelinfo.Price{}, false
			}
			return a.prices.Price(context.Background(), model)
		}
		if byTenant, err := a.rec.DB().DeclFilterSavingsByTenant(since, priceFn); err == nil {
			for tid, s := range byTenant {
				declFilter[tid] = s.USD
			}
		}
	}()
	wg.Wait()
	if rowsErr != nil {
		return nil, rowsErr
	}
	out := make([]proxy.TenantMetricRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, proxy.TenantMetricRow{
			TenantID: r.TenantID, Label: r.Label, Requests: r.Requests,
			TokensBefore: r.TokensBefore, TokensAfter: r.TokensAfter,
			SavedUnique: r.SavedUnique, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite,
			FreshInput: r.FreshInput, OutputTokens: r.OutputTokens,
			CostUSD: r.CostUSD, BaselineUSD: r.BaselineUSD, CGLLMCostUSD: r.CGLLMCostUSD,
			CacheSavedUSD:   r.CacheSavedUSD,
			KeepAliveNetUSD: kaNet[r.TenantID], DeclFilterUSD: declFilter[r.TenantID],
			CGLatencyMs: r.CGLatencyMs, UpstreamMs: r.UpstreamMs, Sessions: r.Sessions,
			ArchivedCount: r.ArchivedCount, ArchivedBytes: r.ArchivedBytes,
		})
	}
	return out, nil
}

func buildTenantConfig(doc []byte, e components.Emitter) (proxy.BuiltConfig, error) {
	cfg, err := config.LoadBytes(doc)
	if err != nil {
		return proxy.BuiltConfig{}, err
	}
	mode, err := cfg.OperatingMode()
	if err != nil {
		return proxy.BuiltConfig{}, err
	}
	pipe, err := cfg.Build(e)
	if err != nil {
		return proxy.BuiltConfig{}, err
	}
	preset := cfg.Preset
	if preset == "" {
		preset = "custom" // an explicit pipeline list; labelled so the dashboard can group it
	}
	return proxy.BuiltConfig{Pipe: pipe, Store: cfg.NewStore(), Mode: mode, Preset: preset,
		Cache: cachePolicy(cfg.Cache), Strategy: cfg.Cache.Strategy}, nil
}

// errTerminalToolsHostOnly is the refusal for a tenant document that sets the host-wide
// terminal-tool list (#857). The list is read once for the whole process, so a tenant's copy
// would be ignored.
var errTerminalToolsHostOnly = fmt.Errorf("cache.keepalive_terminal_tools is host configuration; a tenant document cannot set it")

// refuseTenantHostKeys rejects keys that only the host's own config file may set.
func refuseTenantHostKeys(doc []byte) error {
	cfg, err := config.LoadBytes(doc)
	if err != nil {
		return nil // not this check's job: the caller's own parse reports it
	}
	if cfg.Cache.KeepAliveTerminalTools != nil {
		return errTerminalToolsHostOnly
	}
	return nil
}

// validateTenantDoc is the save-time check for a TENANT document: config.Validate plus the
// host-only keys. Wired to the tenant registry only (hosted mode), never to the host's own file.
func validateTenantDoc(doc []byte) error {
	if err := config.Validate(doc); err != nil {
		return err
	}
	return refuseTenantHostKeys(doc)
}

// buildHostedTenantConfig builds a stored TENANT document. buildTenantConfig itself also builds
// the host's own config on a single-tenant proxy (adapt applies and reverts), where the key is
// allowed.
func buildHostedTenantConfig(doc []byte, e components.Emitter) (proxy.BuiltConfig, error) {
	if err := refuseTenantHostKeys(doc); err != nil {
		return proxy.BuiltConfig{}, err
	}
	return buildTenantConfig(doc, e)
}

// cachePolicy maps the configuration document's `cache:` block onto the proxy's own type. The
// mapping is keepalive.FromConfig, so every host resolves the same defaults. It is called here
// because the proxy package does not depend on the configuration loader.
func cachePolicy(c config.CacheConfig) proxy.CachePolicy {
	return keepalive.FromConfig(c)
}

// defaultUpstreams picks the first entry of each dialect as the default a newly
// registered tenant starts on, so registration needs no choices and the common case
// (one gateway, one Bob region) needs no configuration at all.
//
// Once a deployment lists MORE than one gateway of a dialect — two regions, an internal and
// an external hostname for the same service — "the first one" becomes an accident of file
// order that silently decides where every new account's traffic goes. CG_DEFAULT_*_UPSTREAM
// names it instead, so changing the default for future registrations is an environment
// change rather than a reshuffle of the allow-list. An unknown name is ignored rather than
// fatal: the allow-list is the authority on what exists, and a typo in an optional default
// must not stop the service from starting.
func defaultUpstreams(list []config.Upstream) (anthropic, openai, bob string) {
	for _, u := range list {
		switch u.Dialect {
		case config.DialectAnthropic:
			if anthropic == "" {
				anthropic = u.Name
			}
		case config.DialectOpenAI:
			if openai == "" {
				openai = u.Name
			}
		case config.DialectBob:
			if bob == "" {
				bob = u.Name
			}
		}
	}
	// An explicit preference wins over file order, when it names an entry of the right dialect.
	pin := func(env, dialect string, cur *string) {
		want := os.Getenv(env)
		if want == "" {
			return
		}
		for _, u := range list {
			if u.Name == want && u.Dialect == dialect {
				*cur = want
				return
			}
		}
		slog.Warn("context-guru: ignoring "+env+": no upstream of that name and dialect in "+
			"the allow-list", "wanted", want, "dialect", dialect)
	}
	pin("CG_DEFAULT_ANTHROPIC_UPSTREAM", config.DialectAnthropic, &anthropic)
	pin("CG_DEFAULT_OPENAI_UPSTREAM", config.DialectOpenAI, &openai)
	pin("CG_DEFAULT_BOB_UPSTREAM", config.DialectBob, &bob)
	return
}

func loadConfig(path, preset string) (*config.Config, error) {
	if path != "" {
		return config.Load(path)
	}
	return config.LoadBytes([]byte("preset: " + preset + "\n"))
}

// splitComma splits a comma-separated flag value into trimmed, non-empty items.
func splitComma(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// priceResolver returns the Pricer side of the window resolver, when it has one.
// A nil Pricer means "no rates known", and every captured row is then marked
// partially accounted rather than priced as free.
func priceResolver(r modelinfo.Resolver) modelinfo.Pricer {
	p, _ := r.(modelinfo.Pricer)
	return p
}

// effectiveConfig assembles the RESOLVED configuration for the dashboard's config
// view — preset expanded, pipeline as actually built, upstream bases and dashboard
// settings included. It is key-allowlisted by dash.RedactConfig before serving, and
// deliberately carries no credential: keys are read from the environment at use
// time and never copied into this map.
func effectiveConfig(cfg *config.Config, addr, openai, anthropic, bob, dbPath string, content bool, cidrs string) map[string]any {
	comps := map[string]any{}
	for name, node := range cfg.Components {
		var v any
		if err := node.Decode(&v); err == nil {
			comps[name] = v
		}
	}
	return map[string]any{
		"preset":               cfg.Preset,
		"pipeline":             cfg.Pipeline,
		"components":           comps,
		"listen_addr":          addr,
		"openai_upstream":      openai,
		"anthropic_upstream":   anthropic,
		"bob_upstream":         bob,
		"force_model":          os.Getenv("FORCE_MODEL"),
		"cache_mode":           envOr("CACHE_MODE", "auto"),
		"inject_expand":        envOr("INJECT_EXPAND", "auto"),
		"cheap_model":          os.Getenv("CHEAP_MODEL"),
		"cheap_model_provider": envOr("CHEAP_MODEL_PROVIDER", "anthropic"),
		// stash_ttl_seconds is the EFFECTIVE value, not the configured one: it is capped at
		// ttl_seconds, silently, so publishing the raw field showed 20000 on the dashboard while
		// the store used 10000. A config surface that disagrees with the running store is the same
		// silent divergence #200 is about. The other three need no such treatment — their defaults
		// are filled in but nothing overrides an explicit value.
		"store": map[string]any{"ttl_seconds": cfg.Store.TTLSeconds,
			"max_entries": cfg.Store.MaxEntries, "stash_max_bytes": cfg.Store.StashMaxBytes,
			"stash_ttl_seconds": store.EffectiveStashTTLSeconds(cfg.Store)},
		"dashboard":     map[string]any{"db_path": dbPath, "capture_content": content, "trusted_cidrs": cidrs},
		"build_version": buildinfo.Version,
		"build_commit":  buildinfo.Commit,
	}
}

// envBool reads a permissive boolean environment variable.
func envBool(key string, def bool) bool {
	if v, ok := parseBool(os.Getenv(key)); ok {
		return v
	}
	return def
}

// envInt reads an integer environment variable, falling back on anything unparseable.
func envFloat(key string, def float64) float64 {
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(key)), 64); err == nil {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key))); err == nil {
		return v
	}
	return def
}

// badDurations collects environment variables whose value is not a duration, so the refusal can
// happen at a moment where it is safe to refuse. See checkEnvDurations.
var badDurations []string

// envDuration reads a duration from the environment, falling back to def.
//
// A NON-EMPTY value that does not parse is REFUSED — but not here, and that distinction is the
// whole point. Every call site is a default expression in main's var(...) block, which Go evaluates
// before flag.Parse, so exiting from inside this function ran before the --version short-circuit
// existed to be reached: `IDLE_EXIT=86400 context-guru-proxy --version` died with a parse error
// instead of printing the version, which is exactly what an installer asks for and what the release
// workflow greps. It also ran before logging.Setup(), so the message never reached CG_LOG_FILE.
//
// So the value is recorded and checkEnvDurations refuses later, past --version and past the log
// sink. Refusing at all — rather than silently falling back, which is what this used to do — is
// still the right behaviour: every caller is a timeout, a retention window or a process lifetime,
// and `IDLE_EXIT=86400` meant "never exit" with no output whose absence anyone would notice.
func envDuration(key string, def time.Duration) time.Duration {
	d, err := parseEnvDuration(os.Getenv(key), def)
	if err != nil {
		badDurations = append(badDurations,
			fmt.Sprintf("%s=%q (%v)", key, strings.TrimSpace(os.Getenv(key)), err))
		return def
	}
	return d
}

// checkEnvDurations refuses every malformed duration at once, or returns.
//
// All of them, not the first: an operator fixing a typo should not have to restart to discover the
// next one. Called after flag.Parse and after the log sink is up, so `--version` and `--help` still
// work and the message lands wherever the logs go.
func checkEnvDurations() {
	if len(badDurations) == 0 {
		return
	}
	log.Fatalf("context-guru: not a duration: %s. Use a unit — 24h, 30m, 1500ms — or unset it to "+
		"accept the default.", strings.Join(badDurations, "; "))
}

// parseEnvDuration is envDuration's decision, split out so it can be tested without a process
// that calls os.Exit. Empty means "not set" and yields the default; anything else must parse.
func parseEnvDuration(raw string, def time.Duration) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, nil
	}
	return time.ParseDuration(raw)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// parseBool reads a permissive bool override; ok=false for an empty/unknown
// value so the config file's setting is left untouched.
func parseBool(s string) (v, ok bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1", "on", "yes":
		return true, true
	case "false", "0", "off", "no":
		return false, true
	}
	return false, false
}

// dashMode maps the operating mode onto the dashboard's own label. Two vocabularies
// exist because they answer different questions: `components.Mode` is "what does the
// pipeline do", while the dashboard's per-row mode also has to express `bypass`, which
// is a property of one request rather than of the deployment.
func dashMode(m components.Mode) string {
	if m == components.ModeObserve {
		return dash.ModeObserve
	}
	return dash.ModeActive
}

// modelWindows builds the dynamic context-window resolver used for fraction-based
// triggers. Default chain: LiteLLM's public prices map (cached) -> small embedded
// fallback. MODEL_INFO_URL overrides the map source; MODEL_INFO=off disables it
// (windows unknown => fraction triggers ignored, absolutes apply).
func modelWindows() modelinfo.Resolver {
	chain := modelinfo.Chain{}
	// MODEL_PRICES first: an operator's own price list beats the public map, which prices the
	// public API and not this gateway. A file that fails to load is FATAL rather than skipped
	// — a silently-absent price list is indistinguishable from "these models are free", and
	// every cost on the dashboard would be wrong by whatever margin the gateway's rates
	// differ by. See deploy/service/prices.example.yaml.
	//
	// Loaded ABOVE the MODEL_INFO=off check, and outside it. `off` turns off the fetched
	// public map — a network dependency, which is what an operator disables — and it must not
	// also discard a local file they explicitly configured. With the check first, MODEL_PRICES
	// was never even opened, so the fatal-on-malformed promise did not hold either and every
	// row priced as `partial`: exactly the silent failure the promise exists to prevent.
	if path := os.Getenv("MODEL_PRICES"); strings.TrimSpace(path) != "" {
		t, err := modelinfo.LoadTable(path)
		if err != nil {
			log.Fatalf("MODEL_PRICES: %v", err)
		}
		slog.Info("model price list loaded", "path", path, "entries", t.Len())
		chain = append(chain, t)
	}
	if strings.EqualFold(os.Getenv("MODEL_INFO"), "off") {
		if len(chain) == 0 {
			return nil // no local list either: windows and prices are both unknown, as asked
		}
		return chain
	}
	url := strings.TrimSpace(os.Getenv("MODEL_INFO_URL"))
	live := litellm.NewLiteLLM(url, nil, 0)
	if url == "" {
		// The public map. A fetch failure here is a network inconvenience, not a misconfiguration, so
		// the embedded table remains the right answer and the chain keeps its fallback.
		// Builtin sits between the map and the table so a listed model stays exact while the map is
		// not loaded (#515). It is NOT added behind an explicit MODEL_INFO_URL below: that document
		// is the operator's authority, and a built-in figure must not answer past it.
		return append(chain, modelinfo.NewChain(live)...)
	}
	// AN EXPLICIT MODEL_INFO_URL IS AN AUTHORITY THE OPERATOR NAMED, and guessing past it is wrong for
	// the same reason MODEL_PRICES is fatal rather than skipped a few lines up: a silently-absent
	// document is indistinguishable from one that says something different, and every fraction-based
	// threshold in the pipeline would then be evaluated against a window nobody chose. Probed
	// SYNCHRONOUSLY here because the resolver's own fetch is a background refresh — by the time it
	// fails, requests are already being served against DefaultStatic's 1,000,000 for a claude model.
	//
	// This is the check that would have stopped iteration 024. Its rig passed a correct 64k document on
	// a URL the proxy could not reach; the proxy resolved 1,000,000 on all 2,207 requests, summarize's
	// 0.78 trigger became 780,000 and never fired once in either arm, the econ trigger's horizon came
	// out 16x too long and authorised 626 asks, and the run completed with every counter healthy. Six
	// hours of benchmark time and $207 per arm bought numbers that described no configuration.
	if err := live.Load(context.Background()); err != nil {
		log.Fatalf("MODEL_INFO_URL %s: no context window could be resolved from it (%v). Refusing to "+
			"start: every fraction-based trigger would be evaluated against a built-in default instead "+
			"of the document you configured, and nothing downstream can tell the difference.", url, err)
	}
	// The fallback stays BEHIND the probed document, for models the document does not list.
	return append(chain, live, modelinfo.DefaultStatic())
}

// cheapModelFromEnv builds the static "config"-source LLM client for NeedsModel
// components (extract code/rlm, summarize with model.source=config). Returns nil
// when CHEAP_MODEL is unset, so those components fall back / no-op.
//
//	CHEAP_MODEL           model id (e.g. claude-haiku-4-5); unset => no client
//	CHEAP_MODEL_PROVIDER  anthropic (default) | openai
//	CHEAP_MODEL_BASE      upstream base URL (default: the matching provider default)
//	CHEAP_MODEL_KEY       API key (default: ANTHROPIC_API_KEY / OPENAI_API_KEY)
//	CHEAP_MODEL_AUTH      anthropic auth scheme: x-api-key (default) | bearer
func cheapModelFromEnv() *proxy.CheapModelConfig {
	model := os.Getenv("CHEAP_MODEL")
	if model == "" {
		return nil
	}
	provider := envOr("CHEAP_MODEL_PROVIDER", "anthropic")
	key := os.Getenv("CHEAP_MODEL_KEY")
	if provider == "openai" {
		return &proxy.CheapModelConfig{Provider: "openai", BaseURL: os.Getenv("CHEAP_MODEL_BASE"),
			Model: model, APIKey: envOr0(key, os.Getenv("OPENAI_API_KEY"))}
	}
	return &proxy.CheapModelConfig{Provider: "anthropic", BaseURL: os.Getenv("CHEAP_MODEL_BASE"),
		Model: model, APIKey: envOr0(key, os.Getenv("ANTHROPIC_API_KEY")), Auth: os.Getenv("CHEAP_MODEL_AUTH")}
}

// envOr0 is envOr for a value already read rather than an env var name, so cheapModelFromEnv does
// not read CHEAP_MODEL_KEY twice.
func envOr0(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

// accountantStatePath is where the savings tracker saves its thread state: next to the dashboard database,
// or empty when there is no dashboard (the tracker does not run then) or the database is in memory.
func accountantStatePath(dashDB string, dashboard bool) string {
	if !dashboard || dashDB == "" || strings.HasPrefix(dashDB, ":memory:") || strings.HasPrefix(dashDB, "file::memory:") {
		return ""
	}
	return dashDB + ".accountant-state.json"
}

// openHostedSessionState opens the session-state table for a hosted proxy (#1104). It is ALWAYS
// metadata-only, whatever --session-state-metadata-only says: a tenant's summary text and other
// content keys must never reach the file. It also refuses the keys that carry no session id (cg:swx:, cg:xres:): tenants would share a row. It returns nil, after a warning, when the table is
// unusable; hosted state then stays in memory.
func openHostedSessionState(db *sql.DB, retention time.Duration) *store.Disk {
	d, err := store.OpenDisk(db, store.DiskOptions{MetadataOnly: true, Hosted: true, Retention: retention})
	if err != nil {
		slog.Warn("context-guru: session state table unusable; hosted state stays in memory only", "err", err)
		return nil
	}
	return d
}
