package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/crier-dev/crier/config"
	"github.com/crier-dev/crier/internal/archive"
	"github.com/crier-dev/crier/internal/boardbridge"
	"github.com/crier-dev/crier/internal/buildinfo"
	"github.com/crier-dev/crier/internal/daggerctl"
	"github.com/crier-dev/crier/internal/detect"
	"github.com/crier-dev/crier/internal/dispatchlive"
	"github.com/crier-dev/crier/internal/federation"
	"github.com/crier-dev/crier/internal/guard"
	"github.com/crier-dev/crier/internal/hermesession"
	"github.com/crier-dev/crier/internal/ingest"
	"github.com/crier-dev/crier/internal/kanbanbridge"
	"github.com/crier-dev/crier/internal/mesh"
	"github.com/crier-dev/crier/internal/middleware"
	"github.com/crier-dev/crier/internal/pidfile"
	"github.com/crier-dev/crier/internal/protocol"
	"github.com/crier-dev/crier/internal/registry"
	"github.com/crier-dev/crier/internal/relay"
	"github.com/crier-dev/crier/internal/session"
	"github.com/crier-dev/crier/internal/tracing"
	"github.com/crier-dev/crier/internal/webhook"
	"github.com/gorilla/mux"
)

// The build identity printed by -version and served by GET /version lives in
// internal/buildinfo — one source for both binaries (DF-CRIER-127). The
// identity is stamped at link time by the Makefile
// (-X .../internal/buildinfo.Version=...) and otherwise falls back to the
// vcs.revision/vcs.time/vcs.modified metadata the Go toolchain records in
// every main package built inside a git checkout.

func main() {
	os.Exit(run(os.Args[1:]))
}

func registerWebhookIngestRoutes(r *mux.Router, webhookHandler *ingest.Handler, authToken string) {
	enabled := webhookHandler != nil
	var handler http.Handler = webhookHandler
	if !enabled {
		// Keep the route visible enough to explain the opt-in posture. The
		// deployment auth middleware deliberately bypasses this family so a
		// disabled deployment returns the named gate rather than a misleading
		// bearer or handler failure.
		handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"ingest disabled","gate":"CR_INGEST_WEBHOOK_ENABLED"}`))
		})
	}
	// Source registration is an operator API and keeps the deployment Bearer
	// gate. When ingest is disabled, the named-gate handler must remain visible
	// through the same authenticated router without being intercepted first.
	sourceHandler := handler
	if enabled {
		sourceHandler = middleware.AuthTokens(authToken, "")(handler)
	}
	r.Handle("/ingress/sources", sourceHandler).Methods(http.MethodGet, http.MethodPost)
	r.Handle("/ingress/webhooks/{source_id}", handler).Methods(http.MethodPost)
}

// The process-wide signal guard (CI-018 + QA-CRIER-17).
//
// QA-CRIER-17 arms the per-run SIGINT/SIGTERM handler at the TOP of run()
// precisely so that a caller which signals the process after an early return
// does not die from the default action. CI-018 stops that per-run registration
// when its run() returns — a returned run() must not keep consuming later
// process signals — and stopping the LAST registration would restore the
// default action, i.e. reopen the exact window QA-CRIER-17 closed. This one
// registration, armed once for the life of the process and never stopped,
// keeps the default action disabled no matter how many run() calls have come
// and gone.
//
// It is never read, and that is deliberate: a signal buffered here (size 1, so
// the runtime never blocks on a delivery) is meant to be DISCARDED — the guard
// exists to keep the process alive, not to trigger a shutdown; every live
// server listens on its own per-run channel instead. Measured both ways: with
// this guard armed TestSigtermAfterEarlyBootFailureIsNotFatal is green, and
// without it that fixture's child dies with "signal: terminated".
var (
	procSignalGuardOnce sync.Once
	procSignalGuard     chan os.Signal
)

// armProcSignalGuard registers the process-wide guard exactly once (see above).
func armProcSignalGuard() {
	procSignalGuardOnce.Do(func() {
		procSignalGuard = make(chan os.Signal, 1)
		signal.Notify(procSignalGuard, syscall.SIGINT, syscall.SIGTERM)
	})
}

// composeRegistryDelivery is the production composition seam used by run and
// by its policy-wiring test. Service identities must already exist: enabling a
// policy never turns the public registration API into a provisioning path.
func composeRegistryDelivery(cfg config.Config, store registry.Store) (registry.Store, *registry.Handler, error) {
	policy, err := registry.ParseServiceDeliveryAllowlist(cfg.ServiceDeliveryAllowlist)
	if err != nil {
		return nil, nil, err
	}
	if len(policy) > 0 {
		if cfg.ServiceDeliveryAudience == "" {
			return nil, nil, fmt.Errorf("CR_SERVICE_DELIVERY_AUDIENCE is required when CR_SERVICE_DELIVERY_ALLOWLIST is nonempty")
		}
		if err := registry.ValidateServiceIdentities(store, policy); err != nil {
			return nil, nil, err
		}
		store = registry.NewAuthorityStore(store, policy, cfg.ServiceDeliveryAudience)
	}
	h := registry.NewHandler(store)
	if err := h.SetServiceDelivery(cfg.ServiceDeliveryAllowlist, cfg.ServiceDeliveryAudience); err != nil {
		return nil, nil, err
	}
	return store, h, nil
}

func registerRegistryRoutes(r *mux.Router, h *registry.Handler) {
	r.HandleFunc("/agents", h.HandleRegister).Methods("POST")
	r.HandleFunc("/agents/{id}", h.HandleRegisterByID).Methods("POST")
	r.HandleFunc("/agents", h.HandleListAgents).Methods("GET")
	r.HandleFunc("/agents/{id}", h.HandleGetAgent).Methods("GET")
	r.HandleFunc("/agents/{id}", h.HandleUnregister).Methods("DELETE")
	r.HandleFunc("/agents/{id}", h.HandleUpdateAgent).Methods("PATCH")
	r.HandleFunc("/agents/{id}/inbox", h.HandleDeliver).Methods("POST")
	r.HandleFunc("/capabilities/{capability}/inbox", h.HandleDeliverByCapability).Methods("POST")
	r.HandleFunc("/agents/{id}/inbox", h.HandleRetrieve).Methods("GET")
	r.HandleFunc("/agents/{id}/inbox/ack", h.HandleAck).Methods("POST")
	r.HandleFunc("/agents/{id}/inbox/stats", h.HandleStats).Methods("GET")
	r.HandleFunc("/agents/{id}/inbox/transfer", h.HandleTransfer).Methods("POST")
	r.HandleFunc("/agents/{id}/inbox/dead-letters", h.HandleDeadLetters).Methods("GET")
	r.HandleFunc("/namespaces", h.HandleListNamespaces).Methods("GET")
	r.HandleFunc("/harness/consumer-census", h.HandleConsumerCensus).Methods("GET")
}

// run executes the server. It parses CLI flags first so --help/--version
// return immediately instead of starting the server, then falls through to
// the env-driven configuration and server startup. It returns a process
// exit code and is the testable entrypoint (main() is a thin wrapper), so
// TestServerHealth can invoke it without os.Args carrying go test's flags.
func run(args []string) int {
	// Arm the process-wide SIGINT/SIGTERM guard BEFORE anything else
	// (QA-CRIER-17). Production run() shuts a booted server down from an OS
	// signal; until some channel is registered, SIGTERM takes its default action
	// and kills the caller. Several paths in runWithSignals return early (bad
	// flags, configuration, database, guard URL, or hold-queue failures), so the
	// lifetime guard must exist before any of them. In-process test helpers call
	// runWithSignals with a private channel instead: their cleanup is scoped to
	// one server and cannot broadcast a process signal into a sibling or the next
	// boot (CI-019).
	//
	// CI-018 stops this production run's channel when run() returns, so a
	// completed invocation cannot keep consuming later process signals. The
	// process-lifetime guard remains registered to preserve QA-CRIER-17's early
	// failure protection.
	armProcSignalGuard()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	// Stop THIS run's registration the moment run() returns (CI-018): a
	// returned run() must not keep consuming process signals meant for a
	// later boot. The ordering is safe by construction on the serving path —
	// run() returns only after srv.Serve() returns, Serve() returns only once
	// srv.Shutdown() has closed the listener, and Shutdown() runs only in the
	// wait goroutine below AFTER that goroutine consumed sigCh — so by the
	// time this deferred Stop runs there is no remaining consumer on either
	// path. It is only safe because the process-wide guard above is armed
	// first: measured, this defer alone kills the QA-CRIER-17 fixture's child
	// with "signal: terminated", and with the guard it stays green.
	defer signal.Stop(sigCh)

	return runWithSignals(args, sigCh)
}

// runWithSignals owns one server invocation and stops it from the caller's
// signal channel. Production run() supplies a channel registered with os/signal;
// in-process callers can supply a private channel so one test server's cleanup
// cannot broadcast into a sibling or a later boot (CI-019).
func runWithSignals(args []string, sigCh <-chan os.Signal) int {
	return runWithEnv(args, sigCh, os.Getenv)
}

// runWithEnv is runWithSignals over an explicit environment-lookup function.
// Production passes os.Getenv; the in-process test harness passes an overlay
// map wrapped around os.Getenv so several servers can be booted in ONE test
// process with different configurations without racing process env (the
// env-driven default path is otherwise byte-identical, INT-CI-014).
func runWithEnv(args []string, sigCh <-chan os.Signal, getenv config.Getenv) int {
	if getenv == nil {
		getenv = os.Getenv
	}
	// Subcommands (CR-FEAT-027). `crier keygen` owns its own flag set and never
	// starts the server, so it is dispatched here — before parseArgs — and every
	// other argument shape keeps the pre-existing flag behaviour unchanged (a
	// bare `crier`, `crier -port 9001`, `crier -help` never lands here).
	if len(args) > 0 && args[0] == "keygen" {
		return runKeygen(args[1:], os.Stdout)
	}
	// `crier harness list|probe` is a read-only reporting surface
	// (CRIER-HARNESS §4.4): it probes binaries and never starts the server.
	if len(args) > 0 && args[0] == "harness" {
		return runHarness(args[1:], os.Stdout, os.Stderr, getenv)
	}
	// `crier a2a-client card|send|get|cancel` is crier's OUTBOUND A2A client
	// (INT-A2A-007, specs/A2A-OPTION.md §1). Like keygen it owns its own flag
	// set and never starts the server, so no pre-existing argument shape
	// reaches it. It needs no local A2A switch: CR_A2A_ENABLED gates this
	// server's A2A ROUTES, not its ability to address a foreign agent.
	if len(args) > 0 && args[0] == "a2a-client" {
		return runA2AClient(args[1:], os.Stdout, os.Stderr, getenv)
	}

	help, showVersion, stop, port, dbURL, pidfilePath, err := parseArgs(args, os.Stdout)
	if err != nil {
		// The flag package already printed the error and usage to stdout.
		return 2
	}
	if help {
		return 0
	}
	if showVersion {
		// The canonical build identity, e.g. "crier v1.2.3-1a2b3c4d" or, for
		// an unstamped build from a git checkout, "crier vdev-1a2b3c4d-dirty".
		fmt.Fprintf(os.Stdout, "crier %s\n", buildinfo.String())
		return 0
	}
	if stop {
		// -stop never starts the server: it resolves the pidfile (flag
		// wins over CR_PIDFILE), performs the safe stop, and exits.
		return stopServer(os.Stdout, resolvePidfile(getenv, pidfilePath))
	}

	// Flag overrides take precedence over the env-driven configuration.
	// Zero/empty values mean "not set" — the env vars win in that case.
	// The overrides land in the lookup overlay, not process env: same
	// precedence, no env mutation (INT-CI-014).
	if port > 0 {
		overlay := getenv
		getenv = func(key string) string {
			if key == "CRIER_PORT" {
				return strconv.Itoa(port)
			}
			return overlay(key)
		}
	}
	if dbURL != "" {
		overlay := getenv
		getenv = func(key string) string {
			if key == "CR_DATABASE_URL" {
				return dbURL
			}
			return overlay(key)
		}
	}
	pfPath := resolvePidfile(getenv, pidfilePath)

	// Bootstrap with a default info-level text logger so any pre-config
	// logging has a destination. Re-initialized with the user's choices
	// after cfg.Load() below.
	initLogger(config.Config{LogLevel: "info", LogFormat: "text"})

	cfg, err := config.LoadFrom(getenv)
	if err != nil {
		slog.Error("load configuration", "error", err)
		return 1
	}
	traceShutdown, err := tracing.Setup(context.Background(), tracing.Config{
		Enabled: cfg.Tracing.Enabled, Exporter: cfg.Tracing.Exporter,
		OTLPEndpoint: cfg.Tracing.OTLPEndpoint, SampleRatio: cfg.Tracing.SampleRatio,
		ServiceName: cfg.Tracing.ServiceName,
	})
	if err != nil {
		slog.Error("initialize tracing", "error", err)
		return 1
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := traceShutdown(shutdownCtx); err != nil {
			slog.Error("shutdown tracing", "error", err)
		}
	}()

	if cfg.Archive.Enabled {
		if err := archive.ValidateConfig(archive.Config{BaseURL: cfg.Archive.URL, KeyFile: cfg.Archive.KeyFile}); err != nil {
			slog.Error("DuckBrain archive configuration refused", "error", err)
			return 1
		}
	}
	var deadLetterArchiver archive.Archiver
	if cfg.Archive.Enabled {
		deadLetterArchiver = archive.NewDuckBrainArchiver(archive.Config{BaseURL: cfg.Archive.URL, Namespace: cfg.Archive.Namespace, KeyFile: cfg.Archive.KeyFile, MaxBodyBytes: cfg.Archive.MaxBodyBytes}, &http.Client{Timeout: 10 * time.Second})
	}

	// Re-install the logger now that we know the user's level/format.
	initLogger(cfg)

	// A harness name no adapter serves is refused HERE, before any route is
	// mounted: a config that loads and only fails at the first message looks
	// like a working deployment (CRIER-HARNESS-9/12). The accepted set travels
	// in the error so the fix does not need a doc lookup.
	if err := cfg.Harness.Validate(); err != nil {
		slog.Error("harness configuration refused", "error", err)
		return 1
	}

	// Which registry backend serves is decided ONCE, from the configuration,
	// by cfg.ResolvedRegistryBackend: store selection below and GET /status
	// body (DF-CRIER-113) both key off this value, so the backend it advertises
	// cannot drift from the store that actually answers.
	regBackend := cfg.ResolvedRegistryBackend()

	// A SQLite path is not a backend selection. Naming a file the resolved
	// backend never opens is the durability trap DF-CRIER-428 measured: the
	// operator set CR_REGISTRY_SQLITE_PATH, the process kept the in-memory
	// store, and nothing said so. The same sentence /status reports is warned
	// here, so a log-only reader is told too.
	if ignored := cfg.RegistrySQLitePathIgnored(); ignored != "" {
		slog.Warn("registry SQLite path is ignored — the resolved backend does not open it",
			"ignored", ignored,
			"registry_backend", regBackend,
			"hint", "set CR_REGISTRY_BACKEND=sqlite to use the configured file, or unset CR_REGISTRY_SQLITE_PATH")
	}

	// Configure the WebSocket origin check PER LANE (DF-CRIER-287). They are
	// different clients: the relay is subscribed to from browsers (whose
	// allowlist may reasonably require an Origin), while every mesh client is
	// an agent that sends no Origin header at all. CR_WS_ALLOWED_ORIGINS
	// therefore keeps its relay semantics and CR_MESH_ALLOWED_ORIGINS is the
	// mesh's own, explicit, opt-in policy — unset, the mesh allows every
	// origin exactly as before.
	wsCheck := config.BuildCheckOrigin(cfg.WSAllowedOrigins)
	relay.SetWSCheckOrigin(wsCheck)
	mesh.SetWSCheckOrigin(config.BuildMeshCheckOrigin(cfg.MeshAllowedOrigins))

	r := mux.NewRouter()

	// Tracing is the outermost matched-route middleware so the request context
	// carries the remote trace parent into all downstream work.
	r.Use(tracing.HTTPMiddleware(func(req *http.Request) string {
		route := mux.CurrentRoute(req)
		if route == nil {
			return "unrouted"
		}
		template, err := route.GetPathTemplate()
		if err != nil || template == "" {
			return "unrouted"
		}
		return template
	}))
	r.NotFoundHandler = tracing.HTTPMiddleware(func(*http.Request) string { return "unrouted" })(http.NotFoundHandler())
	// Middleware. RequestID is registered FIRST so it is the outermost
	// wrapper (gorilla/mux applies the first Use on the outside): every
	// request — including 401s and the public /health and /version routes —
	// gets a correlation id, echoed as X-Request-Id and carried in the
	// request context for the handler log lines (DF-CRIER-141).
	r.Use(middleware.RequestID)
	// AuthTokens, not Auth (DF-CRIER-297): the permissions management routes
	// carry a SECOND secret (CR_PERMISSIONS_ADMIN_TOKEN) whose gate lives in
	// the handlers (registry/principals_api.go), so with both tokens configured
	// the middleware must accept either one ON THOSE PATHS — requiring
	// CR_AUTH_TOKEN there made the whole surface unreachable, because one
	// Authorization header cannot equal two secrets. Everywhere else the message
	// token is still the only credential, and the admin token is refused with
	// 403, except GET /status (read-only, viewer-specific management posture).
	// middleware.AuthTokens' own predicate names the exempt routes.
	var fedRecordGate *federation.PeerStore
	r.Use(federation.DeliveryAuth(middleware.AuthTokensWithWebhookBypass(cfg.AuthToken, cfg.Permissions.AdminToken), func() *federation.PeerStore { return fedRecordGate }))
	// DF-CRIER-444: arm the human-readable 401 page for browser navigations.
	// The page is authored inside the embedded chat.html (inert template,
	// extracted once in chatclient.go) and the middleware decides when it is
	// served: only a missing-header refusal on an Accept header advertising
	// text/html, only while CR_AUTH_TOKEN is set. Status and every JSON
	// refusal are unchanged.
	middleware.SetBrowserRefusalPage("/chat", chatBrowserRefusalTemplate)
	// Federation peer authentication (CR-CHAT-024): when CR_FED_AUTH_FILE is
	// set, requests that announce a peer identity (X-Crier-Fed-Peer) must
	// prove it with a valid X-Fed-Ts/X-Fed-Sig signature over the request
	// transcript; a revoked peer is refused 403 before its signature is
	// even checked. Requests without the announcement — all local agent
	// traffic, and every deployment without the env var — pass untouched.
	var fedPeerAuth *federation.PeerAuth
	if cfg.Federation.AuthFile != "" {
		pa, err := federation.LoadPeerAuthFile(cfg.Federation.AuthFile)
		if err != nil {
			slog.Error("load federation peer auth file", "error", err)
			return 1
		}
		fedPeerAuth = pa
		r.Use(pa.Middleware)
		slog.Info("federation peer auth", "file", cfg.Federation.AuthFile)
	}
	_ = fedPeerAuth
	r.Use(middleware.Recovery)
	r.Use(middleware.Logging)

	// Router-default 404/405 answers (DF-CRIER-213). gorilla/mux applies the
	// Use chain above only to MATCHED route handlers, so its two defaults —
	// net/http's text/plain "404 page not found" and a body-less 405 — ran
	// with no X-Request-Id and no access-log line on an API that is JSON
	// everywhere else. The fallbacks replace both and carry their own
	// RequestID/Logging wrapping; see fallback.go for why Auth and Recovery
	// are deliberately not part of that wrapping.
	registerRouterFallbacks(r)

	// Health check. The body is JSON and docs/openapi.yaml declares the 200
	// response as application/json, so the header is set explicitly: without
	// it net/http sniffs the body and labels a documented JSON resource
	// "text/plain; charset=utf-8" (DF-CRIER-102).
	r.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"ok"}`))
	}).Methods("GET")

	// Build identity (DF-CRIER-101/127) — the running binary's version,
	// commit, build time and dirty flag as JSON. Exempt from auth like
	// /health so an operator can ask a live server what it is running
	// without holding a token.
	r.HandleFunc("/version", handleVersion).Methods("GET")

	// Effective runtime posture (DF-CRIER-113): auth, per-agent signing
	// requirement, guard switch, registry backend, federation/webhook modes
	// and the build identity as JSON — the operator's answer to "what is
	// actually in force on this live server?", with no secret value in it.
	// Deliberately NOT auth-exempt: unlike /health and /version (which stay
	// public so a token-less operator can ask what a server is) this one
	// reports whether auth is ENFORCED, so an unauthenticated caller must not
	// be able to read the posture of a server that has auth on. The exempt
	// list in internal/middleware/auth.go is unchanged.
	//
	// Its registration moved down to the registry-routes block (CR-FEAT-035):
	// the body now carries the live inbox queue depth, read from the serving
	// store, and the store does not exist yet at this point in the wiring.

	// OpenAPI spec (CR-GAP-049) — the spec is served live so spec-vs-code
	// drift is visible on the running server. These three paths plus
	// /health and /version are the five auth-exempt paths (the switch in
	// internal/middleware/auth.go) so a token-less curl works.
	r.HandleFunc("/openapi.json", handleOpenAPIJSON).Methods("GET")
	r.HandleFunc("/openapi.yaml", handleOpenAPIYAML).Methods("GET")
	r.HandleFunc("/docs", handleOpenAPIDocs).Methods("GET")
	// CR-CHAT-009: the web chat client MVP — a client of the public API,
	// served the same way /docs is (embedded, self-contained HTML). DF-CRIER-494:
	// the page is handed the boot's A2A switch so its posture sentence can report
	// it truthfully without a /status key (A2A-OPTION.md §6.1) and without a route.
	r.HandleFunc("/chat", handleChatClient(cfg.A2AEnabled)).Methods("GET")

	// Relay pub/sub
	relaySvc := relay.New(cfg.RateLimitPerMinute)
	// Realms (CR-FEAT-029): the namespace policy set built from
	// CR_NAMESPACES / CR_NAMESPACES_FILE, resolved ONCE here and shared by both
	// lanes that must agree about it (the relay's publish/subscribe scoping and
	// per-realm rate limits, and the registry's registration/delivery/guard/
	// retention rules). A broken document fails the boot — a realm that cannot
	// be read must never be served as a half-configured one.
	nsReg, err := buildNamespaces(cfg, getenv)
	if err != nil {
		slog.Error("initialize namespaces", "error", err)
		return 1
	}
	nsReg.LogPolicies()
	relaySvc.SetNamespacePolicies(nsReg)
	// The relay's routes are mounted by the relay protocol adapter
	// (cmd/server/protocols.go, the ONE registerProtocols loop — INT-007).

	// P2P mesh
	meshCfg := mesh.DefaultMeshConfig("crier")
	// Mesh connect authentication (DF-CRIER-287): with CR_REQUIRE_MESH_AUTH
	// set, /mesh/connect/{agentID} verifies an ed25519 challenge before the
	// connection becomes a peer. The key source is wired below, once the
	// registry store exists — see registryKeyProvider.
	meshCfg.Auth = mesh.MeshAuthConfig{
		Required: cfg.RequireMeshAuth,
		Timeout:  cfg.MeshAuthTimeout,
	}
	meshSvc := mesh.NewMesh(meshCfg)
	// The mesh's routes are mounted by the mesh protocol adapter
	// (cmd/server/protocols.go, the ONE registerProtocols loop — INT-007).

	// Agent registry + inboxes
	var regStore registry.Store

	if regBackend == registryBackendPostgres {
		startupCtx, cancelStartup := context.WithTimeout(context.Background(), cfg.Database.ConnectTimeout)
		defer cancelStartup()

		pgStore, err := registry.NewPostgresStoreWithPoolConfig(startupCtx, cfg.Database.URL, registry.PoolConfig{
			MaxConns:        cfg.Database.MaxConns,
			MinConns:        cfg.Database.MinConns,
			MaxConnLifetime: cfg.Database.MaxConnLifetime,
			MaxConnIdleTime: cfg.Database.MaxConnIdleTime,
		})
		if err != nil {
			slog.Error("initialize PostgreSQL registry store", "error", err)
			return 1
		}
		defer pgStore.Close()
		regStore = pgStore
		slog.Info("registry backend", "type", "postgres", "max_conns", cfg.Database.MaxConns)
	} else if regBackend == "sqlite" {
		sqliteStore, err := registry.NewSQLiteStore(cfg.Registry.SQLitePath)
		if err != nil {
			slog.Error("initialize SQLite registry store", "error", err)
			return 1
		}
		defer func() {
			if err := sqliteStore.Close(); err != nil {
				slog.Error("close SQLite registry store", "error", err)
			}
		}()
		regStore = sqliteStore
		slog.Info("registry backend", "type", "sqlite", "durable", true)
	} else {
		regStore = registry.NewMemoryStore()
		logMemoryBackendWarning()
	}
	// CR_REGISTRY_SEED_IDENTITIES (INT-021): an operator-declared identity is
	// what makes the allowlist's pre-provisioning requirement satisfiable on
	// the in-memory backend, whose store starts empty by definition. The
	// declaration is applied FIRST and the guard is then validated against the
	// resulting store, so a pair naming an identity the operator did not
	// declare still fails the boot with the same "not pre-provisioned" error.
	regStore, err = applyRegistrySeedIdentities(cfg, regStore)
	if err != nil {
		slog.Error("apply CR_REGISTRY_SEED_IDENTITIES", "error", err)
		return 1
	}
	regStore, registryHandler, err := composeRegistryDelivery(cfg, regStore)
	if err != nil {
		slog.Error("configure service delivery authorization", "error", err)
		return 1
	}
	registryHandler.SetArchiveHook(func(dl *registry.DeadLetter) bool {
		if deadLetterArchiver == nil {
			return true
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return archive.ArchiveDeadLetter(ctx, deadLetterArchiver, dl, cfg.Archive.MaxBodyBytes)
	})
	registryHandler.SetMaxInboxBodyBytes(cfg.InboxMaxBodyBytes)
	registryHandler.SetRequireAgentSig(cfg.RequireAgentSig)
	// Supplied relay signatures are checked even when A2A is disabled. Ordinary
	// unsigned relay traffic stays permissive; A2A installs its task-topic policy.
	relaySvc.SetPublishAuthorizer(func(w http.ResponseWriter, req *http.Request, _ string) (bool, bool) {
		return registryHandler.AuthorizePublisher(w, req, false)
	})
	// Global ingest budget (CR-FEAT-035): a shed on the delivery path itself,
	// so a runaway producer cannot push every inbox deeper without limit.
	// 0 (the default) installs nothing — the delivery path is then exactly what
	// it was before this feature existed, and the per-agent publish cap stays
	// the only backpressure. When set, an over-budget delivery is refused 429
	// with a named error and a Retry-After before any transport, guard call or
	// store write.
	registryHandler.SetGlobalRateLimit(cfg.GlobalRateLimitPerMinute)
	if cfg.GlobalRateLimitPerMinute > 0 {
		slog.Info("inbox ingest budget", "global_per_minute", cfg.GlobalRateLimitPerMinute,
			"shed", "429 RATE_LIMITED_GLOBAL + Retry-After, before any transport or store work")
	} else {
		slog.Info("inbox ingest budget", "global_per_minute", 0,
			"detail", "no global budget: the per-agent publish cap (CR_RATE_LIMIT_PER_MINUTE) remains the only backpressure, exactly as before CR-FEAT-035")
	}
	// Realms (CR-FEAT-029): the registry lane enforces the same policy set the
	// relay was given — registration validates the realm and its auth posture,
	// delivery pins every message to the TARGET's realm, and the realm supplies
	// the retention default and the guard settings for deliveries into it.
	registryHandler.SetNamespacePolicies(nsReg)
	// Delivery ACL (CR-CHAT-003, specs/CHAT-PERMISSIONS.md §6). OPT-IN: with
	// CR_PERMISSIONS_ENABLED unset no checker is wired and every delivery is
	// authorized exactly as it was before this feature existed. When armed, a
	// CLASSED agent target is default-deny: a delivery whose effective sender
	// holds no live grant, ownership rule or scope reach is refused with 403
	// DELIVERY_FORBIDDEN and a machine-readable reason. An unclassed target is
	// unchanged either way (§8.1).
	permsChecker, permsStore, permsGrantEvents, err := buildPermissions(cfg)
	if err != nil {
		slog.Error("initialize delivery acl", "error", err)
		return 1
	}
	if permsChecker != nil {
		registryHandler.SetPermissionsChecker(permsChecker)
		// CR-CHAT-007 phase 1: the management surface writes the SAME store
		// the checker reads (buildPermissions returns it as the fourth
		// value). The admin gate is CR_PERMISSIONS_ADMIN_TOKEN — distinct
		// from CR_AUTH_TOKEN so a leaked message token cannot mint
		// permissions; with no token armed the routes exist and refuse every
		// write 403 MANAGEMENT_FORBIDDEN (the gate closed is the default).
		registryHandler.SetPermissionsStore(permsStore)
		slog.Info("delivery acl armed",
			"store_dir", cfg.Permissions.StoreDir,
			"detail", "classed targets are default-deny; unclassed targets keep the shipped posture (CR-CHAT-003)")
	} else {
		slog.Info("delivery acl",
			"enabled", false,
			"detail", "no ACL deployed: deliveries are authorized exactly as before CR-CHAT-003")
	}
	// DF-CRIER-515: the admin token ALSO arms the registry's operator delete
	// (DELETE /agents/{id} with the admin Bearer) — the lost-key recovery the
	// 409 public_key_mismatch message names. Arming is deliberately
	// independent of the delivery ACL: a durable deployment that never enabled
	// CR_PERMISSIONS_ENABLED still needs an operator path to delete an
	// identity whose registered key was lost. An empty token keeps the gate
	// closed (the route then opens only by the agent's own signature).
	registryHandler.SetPermissionsAdminToken(cfg.Permissions.AdminToken)
	// Presence (CR-FEAT-024): the status every registry read reports is DERIVED
	// from the row's liveness evidence (`last_seen`) and this documented window,
	// so a crashed agent goes stale instead of reporting "online" forever. The
	// window is resolved once here from the packages' own default when the
	// environment sets none.
	presence := registry.NewPresence(cfg.PresenceStaleAfter)
	registryHandler.SetPresence(presence)
	// Idempotency window (CR-FEAT-025): how long a sender-supplied
	// idempotency_key deduplicates a delivery. Resolved from the registry
	// package's own default when the environment sets none.
	registryHandler.SetIdempotencyWindow(cfg.IdempotencyWindow)
	// INBOX-CRIER-001: the deployment default an agent's inbox consumer
	// contract inherits. Always set explicitly, including the 0 opt-out, so a
	// configured "no default bound" is not mistaken for "unconfigured".
	registryHandler.SetConsumerContractTTL(cfg.InboxContractTTL)
	// The evidence that feeds it: mesh sockets accepted for an agent and the
	// KEEPALIVE heartbeats on them (the sink is nil when the store cannot
	// touch — a remote proxy — in which case the mesh records nothing and this
	// is a no-op exactly as before).
	meshSvc.SetLivenessRecorder(registry.HeartbeatSink(regStore))
	if presence.StaleAfter() < meshCfg.KeepaliveInterval {
		// A window shorter than the heartbeat interval flips a HEALTHY agent
		// to stale between two beats. It is a legal configuration (a test or a
		// demo wants a tiny window), so it is a warning rather than a
		// rejection — but it is never a silent one, because the symptom
		// otherwise looks like agents dying on their own.
		slog.Warn("presence: staleness window is shorter than the mesh keepalive interval — a live agent will be reported stale between heartbeats",
			"stale_after", presence.StaleAfter(), "keepalive_interval", meshCfg.KeepaliveInterval)
	}
	slog.Info("presence", "stale_after", presence.StaleAfter(),
		"evidence", "mesh connect + KEEPALIVE heartbeat + signed PATCH; stored status is never rewritten (stale is derived per read)")
	// New-message ping (CR-FEAT-023): a delivery that lands in an agent's
	// durable inbox taps an agent that ASKED for it on its existing mesh
	// socket (/mesh/connect/{agentID}?inbox_notify=1). The long-poll
	// (?wait_seconds= on GET /agents/{id}/inbox) needs nothing wired — it is
	// internal to the handler.
	registryHandler.SetInboxPinger(meshSvc)

	// Mesh identity (DF-CRIER-287). The connect handshake verifies a peer
	// against the SAME registry row the inbox lane's signatures are checked
	// against, so both lanes answer "is this agent who it says it is?" from one
	// record. Wired here because the store only exists from this point on; with
	// CR_REQUIRE_MESH_AUTH set and no provider wired, the accept path refuses
	// every connect rather than admitting an unverified peer (fail closed), so
	// there is no window in which a required handshake is silently skipped.
	if cfg.RequireMeshAuth {
		meshSvc.SetAgentKeyProvider(registryKeyProvider{store: regStore})
	}
	meshAuthTimeout := cfg.MeshAuthTimeout
	if meshAuthTimeout <= 0 {
		meshAuthTimeout = mesh.DefaultMeshAuthTimeout()
	}
	if cfg.RequireMeshAuth {
		slog.Info("mesh authentication", "required", true,
			"origin_policy", config.MeshOriginPolicy(cfg.MeshAllowedOrigins),
			"challenge_timeout", meshAuthTimeout,
			"keys", "registry ed25519 public key per agent")
	} else {
		slog.Info("mesh authentication", "required", false,
			"origin_policy", config.MeshOriginPolicy(cfg.MeshAllowedOrigins),
			"detail", "the agent id in /mesh/connect/{agentID} is taken at face value: any client that can reach this port can speak as any registered agent. Set CR_REQUIRE_MESH_AUTH=true to require the ed25519 connect challenge (docs/mesh-protocol.md §Authentication)")
	}

	// LLM message guard (CR-FEAT-010) — the inbound choke point for every
	// delivery (webhook POST / inbox store). Constructed BEFORE the routes
	// are registered (spec §2.2). CR_GUARD_ENABLED=false skips the guard
	// entirely (nil filter = disabled).
	var guardFilter guard.Filter
	var guardHealth func() guard.ProviderHealth
	// MON-CRIER-003: the observability gauges read the same guard instance;
	// nil while disabled, which the gauge callbacks render as 0.
	var guardStats guardMetricsReader
	if cfg.Guard.Enabled {
		// CR-FEAT-014/009: the kanban card writer (fire-and-forget output
		// option, spec §8). Cards are only produced when a policy opts in via
		// policy.kanban.enabled; write failures are logged and counted, never
		// surfaced to the delivery path. CR_GUARD_KANBAN_URL switches the
		// writer to the HTTP sink (CR-FEAT-009); empty keeps the Hermes kanban
		// CLI writer — the working kanban write path on this machine.
		kanbanMode := "cli"
		var kanbanWriter guard.CardWriter
		if cfg.Guard.KanbanURL != "" {
			w := guard.NewHTTPKanbanWriter(cfg.Guard.KanbanURL)
			if w == nil {
				slog.Error("initialize message guard", "error", "invalid CR_GUARD_KANBAN_URL (http/https scheme required)")
				return 1
			}
			kanbanWriter = w
			kanbanMode = "http"
		} else {
			kanbanWriter = guard.NewHermesKanbanWriter("hermes")
		}
		gf, err := guard.New(guard.Options{
			Timeout:           cfg.Guard.Timeout,
			MaxConcurrent:     cfg.Guard.MaxConcurrent,
			CircuitThreshold:  cfg.Guard.CircuitThreshold,
			CircuitCooldown:   cfg.Guard.CircuitCooldown,
			MaxPayloadBytes:   cfg.Guard.MaxPayloadBytes,
			RenderMaxBytes:    cfg.Guard.RenderMaxBytes,
			DeepSeekBaseURL:   cfg.Guard.DeepSeekBaseURL,
			DefaultModel:      cfg.Guard.Model,
			ExtraPatterns:     cfg.Guard.ExtraPatterns,
			DefaultPolicyJSON: cfg.Guard.DefaultPolicy,
			KanbanWriter:      kanbanWriter,
			KanbanQueueSize:   cfg.Guard.KanbanQueueSize,
			// env:VAR api-key refs resolve at CALL time (router.go), so the
			// lookup must come from the same source the configuration did —
			// process env in production, the boot overlay in tests
			// (INT-CI-014). Without this an overlay-booted server would
			// resolve keys against the real process env and miss.
			LookupEnv: getenv,
		})
		if err != nil {
			slog.Error("initialize message guard", "error", err)
			return 1
		}
		defer gf.Close()
		guardFilter = gf
		guardHealth = gf.ProviderHealth
		guardStats = gf
		slog.Info("message guard", "enabled", true, "model", cfg.Guard.Model,
			"timeout", cfg.Guard.Timeout, "max_concurrent", cfg.Guard.MaxConcurrent,
			"circuit_threshold", cfg.Guard.CircuitThreshold, "kanban_queue", cfg.Guard.KanbanQueueSize,
			"kanban_writer", kanbanMode)
	} else {
		slog.Info("message guard", "enabled", false)
	}
	registryHandler.SetGuardFilter(guardFilter)

	// Relay-to-relay federation (CR-FEAT-006). When CR_FED_LINKS is set,
	// deliveries to agents unknown on this relay are forwarded to the linked
	// relays in order (first non-404 answer wins, relayed back verbatim),
	// and GET /fed/peers lists the local relay plus each linked relay with
	// its agents. The endpoint is always registered: with no links it
	// simply lists this relay alone.
	//
	// Hold queue (DF-CRIER-7, spec §8): a TRANSIENT link outage no longer
	// answers 404 — the delivery is held at the source and retried inside
	// CR_FED_MAX_HOLD_S, and only then is the sender told FEDERATION_FAILED
	// (written straight into its inbox, which cannot recurse). Hold state is
	// durable only when CR_FED_QUEUE_FILE is set; without it the queue is
	// process-lifetime, matching the in-memory registry backend.
	var (
		fedClient *federation.Client
		fedHold   *federation.HoldManager
		fedPeers  federation.PeerPolicies
	)
	// Per-peer policy document (CR-CHAT-023, spec §4/§6): each record admits
	// one peer — namespaces that may cross, agents it may reach inbound, the
	// identity this instance announces on a forward. A file that cannot be
	// read or parsed is a BOOT ERROR, never a silently policy-less relay:
	// an operator who wrote a policy must not get a relay that ignores it.
	if cfg.Federation.PeersFile != "" {
		pp, perr := federation.LoadPeerPoliciesFile(cfg.Federation.PeersFile)
		if perr != nil {
			slog.Error("federation: load peers file", "file", cfg.Federation.PeersFile, "error", perr)
			return 1
		}
		fedPeers = pp
		registryHandler.SetPeerPolicies(pp)
		names := make([]string, 0, len(pp))
		for id := range pp {
			names = append(names, id)
		}
		slog.Info("federation peer policies", "file", cfg.Federation.PeersFile, "peers", names)
	}
	peerService, peerErr := configureFederationPeers(cfg, r, registryHandler)
	if peerErr != nil {
		slog.Error("federation peers", "error", peerErr)
		return 1
	}
	if peerService != nil {
		fedRecordGate = peerService.Store
	}
	// Read the SAME live store the ingress middleware consults, never link URLs
	// or a second store. A requested requirement can be inert (including when
	// lifecycle storage is disabled); only the actual gate can report effect.
	readFedPosture := func() federation.InboundPosture {
		p := fedRecordGate.InboundPosture()
		p.RequirePeerConfigured = cfg.Federation.RequirePeer
		return p
	}
	inboundPosture := readFedPosture()
	slog.Info("federation inbound posture",
		"require_peer_configured", inboundPosture.RequirePeerConfigured,
		"require_peer_effective", inboundPosture.RequirePeerEffective,
		"peers", inboundPosture.Peers, "token_only_accepted", inboundPosture.TokenOnlyAccepted)
	if len(cfg.Federation.Links) > 0 {
		fedClient = federation.NewClient(cfg.Federation.Links, 0, cfg.Federation.Token)
		fedClient.SetPeerPolicies(fedPeers)
		if peerService != nil {
			fedClient.SetPeerRecords(peerService.Store, federationName(cfg))
		}
		// Mutual auth (CR-CHAT-024): sign every outbound forward when
		// CR_FED_SELF_KEY_FILE is set, so a destination running the peer
		// auth gate proves this relay's identity. A missing/invalid key
		// file is a startup failure, not a silent unsigned mode.
		if cfg.Federation.SelfKeyFile != "" {
			key, err := registry.LoadEd25519PrivateKeyFile(cfg.Federation.SelfKeyFile)
			if err != nil {
				slog.Error("load federation self key", "error", err)
				return 1
			}
			fedClient.SetSelfKey(key)
			slog.Info("federation outbound signing", "key_file", cfg.Federation.SelfKeyFile)
		}

		queueMode := "memory (process-lifetime)"
		var holdQueue federation.HoldQueue
		if cfg.Federation.QueueFile != "" {
			fq, qerr := federation.OpenFileHoldQueue(cfg.Federation.QueueFile)
			if qerr != nil {
				slog.Error("open federation hold queue", "error", qerr)
				return 1
			}
			holdQueue = fq
			queueMode = "file"
		} else {
			holdQueue = federation.NewMemoryHoldQueue()
		}
		fedHold = federation.NewHoldManager(fedClient, holdQueue, federation.HoldConfig{
			MaxHold: cfg.Federation.MaxHold,
		})
		fedHold.SetNotifier(registry.FederationFailureSink(regStore))
		fedClient.SetHoldManager(fedHold)
		fedHold.Start()
		defer fedHold.Stop()

		registryHandler.SetFederationClient(fedClient)
		// The relay's own identity for /fed/peers (DF-CRIER-12): a
		// CR_FED_LINKS entry that addresses this relay (its own port on a
		// local-spelling host) is not a remote peer, so it must not be
		// listed a second time. Report it once here, at startup, so an
		// operator can see why a configured link is absent from the
		// listing — the per-request skip is a Debug line.
		fedClient.SetSelf(cfg.Port)
		for _, self := range fedClient.SelfLinks() {
			slog.Warn("federation: configured link addresses this relay — omitted from /fed/peers (it is already the first entry)",
				"link", self.URL, "self_port", cfg.Port)
		}
		slog.Info("federation", "links", cfg.Federation.Links, "name", federationName(cfg),
			"auth", cfg.Federation.Token != "", "max_hold_s", int(cfg.Federation.MaxHold.Seconds()),
			"hold_queue", queueMode, "pending", fedHold.Pending())
	}
	localPeer := func() federation.Peer {
		agents := make([]federation.RemoteAgent, 0)
		for _, a := range regStore.List() {
			agents = append(agents, federation.RemoteAgent{ID: a.ID, Capabilities: a.Capabilities})
		}
		return federation.Peer{
			Name:   federationName(cfg),
			URL:    fmt.Sprintf("http://localhost:%d", cfg.Port),
			Agents: agents,
		}
	}
	// The /fed/peers listing is mounted by the federation protocol adapter
	// (cmd/server/protocols.go, the ONE registerProtocols loop — INT-007);
	// fedClient and localPeer travel to it through protocol.Deps. In
	// records mode (CR_FED_RECORDS_FILE set) the peer-records management
	// surface above owns /fed/* and the adapter mounts nothing.

	// Webhook push delivery (CR-FEAT-001) — active only for agents that
	// register a webhook endpoint.
	var secret []byte
	if cfg.Webhook.Secret != "" {
		secret = []byte(cfg.Webhook.Secret)
	}
	// Hermes-session delivery (specs/HERMES-SESSION-DELIVERY.md): active only
	// for agents that register a hermes_session config. The client holds no
	// credential of its own — each agent's token is read from its own file at
	// delivery time — so wiring it unconditionally costs nothing.
	hermesClient := hermesession.NewClient(hermesession.DefaultTimeoutMs * time.Millisecond)
	bridgeEnabled := false
	if raw := strings.ToLower(getenv("CR_BOARDCTL_BRIDGE_ENABLED")); raw != "" {
		switch raw {
		case "true", "1", "yes":
			bridgeEnabled = true
		case "false", "0", "no":
		default:
			slog.Error("invalid CR_BOARDCTL_BRIDGE_ENABLED", "value", raw)
			return 1
		}
	}
	if bridgeEnabled {
		bridge, bridgeErr := boardbridge.New(&boardbridge.Config{BoardDir: "."}, getenv("CR_BOARDCTL_BIN"))
		if bridgeErr != nil {
			slog.Error("boardctl startup failed", "error", bridgeErr)
			return 1
		}
		registryHandler.SetBoardctlBridge(bridge)
	}

	// Crier→Hermes kanban card bridge (specs/CRIER-HERMES-REMOTE-HTTP-V2.md):
	// opt-in via CR_KANBAN_BRIDGE_ENABLED plus a validated administrator
	// policy and a compliant crier-kanban-http/2 destination; disabled by
	// default, and an invalid value or destination refuses the boot instead
	// of arming a weaker bridge (stock destinations are refused).
	var kanbanBridge *kanbanbridge.Bridge
	if raw := strings.ToLower(getenv("CR_KANBAN_BRIDGE_ENABLED")); raw != "" {
		switch raw {
		case "true", "1", "yes":
			bridge, kbErr := composeKanbanBridge(getenv, registryHandler, regStore)
			if kbErr != nil {
				slog.Error("kanban bridge startup failed", "error", kbErr)
				return 1
			}
			kanbanBridge = bridge
		case "false", "0", "no":
		default:
			slog.Error("invalid CR_KANBAN_BRIDGE_ENABLED", "value", raw)
			return 1
		}
	}

	whClient := webhook.NewClient(cfg.Webhook.Timeout, secret)
	whDriver := webhook.NewDriver(whClient, webhook.NewMemoryQueue(), webhook.DriverConfig{
		MaxRetries:       cfg.Webhook.MaxRetries,
		RedeliverEvery:   cfg.Webhook.RedeliverEvery,
		ProbeEvery:       cfg.Webhook.ProbeEvery,
		CircuitThreshold: cfg.Webhook.CircuitThreshold,
	})
	whDriver.SetConfigResolver(func(agentID string) (*webhook.Config, error) {
		agent, err := regStore.Get(agentID)
		if err != nil {
			return nil, err
		}
		if agent.Webhook == nil {
			return nil, fmt.Errorf("agent %s has no webhook configured", agentID)
		}
		return agent.Webhook, nil
	})
	// DF-CRIER-8: when an async delivery exhausts its bounded retries, the
	// sender gets exactly one durable WEBHOOK_FAILED notification in its own
	// inbox. DF-CRIER-320: when the envelope carried NO sender (the
	// documented default for fire-and-forget callers), that same
	// notification goes to the TARGET agent's own inbox — the operator whose
	// endpoint failed — marked no_sender, instead of being dropped silently.
	// The sink is the Store's direct inbox Deliver path — it bypasses
	// webhook routing, so it cannot recurse.
	whDriver.SetFailureNotifier(registry.WebhookFailureSink(regStore))
	whDriver.Start()
	defer whDriver.Stop()
	registryHandler.SetWebhookDriver(whDriver)
	registryHandler.SetHermesSessionClient(hermesClient)
	slog.Info("webhook delivery", "enabled", true, "timeout", cfg.Webhook.Timeout,
		"retries", cfg.Webhook.MaxRetries, "signing", secret != nil)
	registerRegistryRoutes(r, registryHandler)
	// DF-CRIER-302: the id-in-path spelling of the same registration — POST
	// /agents/{id} — for a caller that has the id in the path (the same id the
	// endpoint's other methods take) and the key material in the body. It is one
	// code path with POST /agents, so the two spellings cannot disagree about
	// validation or about the 409 conflict contract. The path is already
	// registered for GET/DELETE/PATCH; this adds the method, not a path.
	// Capability-routed delivery (CR-FEAT-026): the registry's advertised
	// capabilities become a dialable worker pool. The path names the CAPABILITY
	// where the by-id route names an agent, and the holder is chosen from the
	// live holders by round-robin (registry/capability.go); everything after
	// that choice is the deliver path above, unchanged. A capability nobody
	// holds is refused with 404 NO_CAPABLE_AGENT, never dropped.
	// Task ownership (CR-FEAT-025): the transfer/reassign surface for a stuck
	// lease, and the dead-letter destination a TTL expiry feeds.
	// Realms (CR-FEAT-029): the policy set this server is actually enforcing,
	// with a live per-namespace agent census. Registered unconditionally — an
	// unconfigured deployment answers with the one implicit namespace — and
	// NOT auth-exempt: like /status it reports posture, so a token-less caller
	// must not be able to read it on a server that has auth on.
	// Permission management (CR-CHAT-007 phase 1, registry/principals_api.go):
	// mint a principal, create/revoke bindings and grants. The admin gate is
	// the handler's (SetPermissionsAdminToken) — these routes are registered
	// unconditionally so an unarmed deployment answers a NAMED 403
	// MANAGEMENT_FORBIDDEN rather than a 404 that reads as a missing route.
	// The shared auth middleware accepts either the message token or the admin
	// token on exactly these paths (middleware.AuthTokens'
	// isManagementPath, DF-CRIER-297) — keep the two lists in step.
	trustHandler := registry.NewTrustHandler(regStore, cfg.Permissions.AdminToken, cfg.AuthToken)
	slog.Info("signing trust tree enabled", "registry_backend", regBackend,
		"detail", "anchors and delegations supported on memory, sqlite and postgres; management requires a distinct CR_PERMISSIONS_ADMIN_TOKEN")
	r.HandleFunc("/trust/anchors", trustHandler.HandleCreateAnchor).Methods("POST")
	r.HandleFunc("/trust/anchors", trustHandler.HandleListAnchors).Methods("GET")
	r.HandleFunc("/trust/delegations", trustHandler.HandleCreateDelegation).Methods("POST")
	r.HandleFunc("/trust/delegations", trustHandler.HandleListDelegations).Methods("GET")
	r.HandleFunc("/trust/verify", trustHandler.HandleVerify).Methods("POST")

	r.HandleFunc("/principals", registryHandler.HandleListPrincipals).Methods("GET")
	r.HandleFunc("/bindings", registryHandler.HandleListBindings).Methods("GET")
	r.HandleFunc("/grants", registryHandler.HandleListGrants).Methods("GET")
	r.HandleFunc("/agents/{agentid}/class", registryHandler.HandleGetAgentClass).Methods("GET")
	r.HandleFunc("/principals", registryHandler.HandleMintPrincipal).Methods("POST")
	r.HandleFunc("/bindings", registryHandler.HandleCreateBinding).Methods("POST")
	r.HandleFunc("/grants", registryHandler.HandleCreateGrant).Methods("POST")
	r.HandleFunc("/grants/{grantid}/revoke", registryHandler.HandleRevokeGrant).Methods("POST")
	// Agent classing (CR-CHAT-007 phase 1): the record that ARMS the delivery
	// ACL for one agent (§3.1/§6.4 rule 2). An agent with no class record
	// keeps the shipped legacy posture.
	r.HandleFunc("/agents/{agentid}/class", registryHandler.HandleSetAgentClass).Methods("POST")

	// Session API (CR-CHAT-019) — the core object surfaces: the session list
	// and create (CHAT-INTERFACE.md §4 rows 8-10), the session object (rows
	// 11-13), the ordered cross-agent transcript (row 14), membership (rows
	// 24, 37) and fan-out into a session (row 31). It is a CLIENT of the
	// shipped primitives: the store is the CR-CHAT-002 data model selected by
	// CR_SESSION_BACKEND, and every fan-out write goes through the SAME
	// guarded registry dispatcher the inbox routes use — no second delivery path.
	// Every surface is realm-scoped on arrival (row 38). A store that cannot
	// open fails the boot rather than serving a deployment with no sessions.
	sessStore, sessHandler, readsHandler, err := openSessionAPI(cfg, regStore, registryHandler, nsReg, permsChecker, permsGrantEvents)
	if err != nil {
		slog.Error("initialize session api", "error", err)
		return 1
	}
	defer func() { _ = sessStore.Close() }()

	// Push ingress (CRIER-INGRESS-1): the three-destination push surface,
	// built over the SAME session store and registry dispatcher as the routes
	// above. It is always on; CR_INGRESS_MAX_BODY_BYTES and
	// CR_INGRESS_ALLOWED_MODES can bound it but cannot remove it.
	ingressHandler, err := openIngress(cfg, sessStore, registryHandler, nsReg, permsChecker)
	if err != nil {
		slog.Error("initialize ingress api", "error", err)
		return 1
	}
	var webhookIngest *ingest.Handler
	var rssCancel context.CancelFunc
	var rssDone <-chan struct{}
	rssHealth := func() ingest.PollHealth {
		return ingest.PollHealth{Enabled: false, FeedStatus: map[string]string{}}
	}
	// CR_INGEST_RSS_ENABLED is parsed by config.LoadFrom; false leaves the poller unstarted.
	if cfg.RSS.Enabled {
		feeds, feedErr := ingest.LoadFeeds(cfg.RSS.ConfigFile, func(id string) bool {
			_, getErr := regStore.Get(id)
			return getErr == nil
		})
		if feedErr != nil {
			slog.Error("initialize RSS feeds", "error", feedErr)
			return 1
		}
		for _, feed := range feeds {
			id := "feed-" + feed.ID
			if _, getErr := regStore.Get(id); getErr != nil {
				pub, _, keyErr := ed25519.GenerateKey(rand.Reader)
				if keyErr != nil {
					slog.Error("generate RSS agent key", "feed", feed.ID, "error", keyErr)
					return 1
				}
				if regErr := regStore.Register(&registry.Agent{ID: id, PublicKey: registry.HexKey(pub), Capabilities: []string{}}); regErr != nil {
					slog.Error("register RSS feed identity", "feed", feed.ID, "error", regErr)
					return 1
				}
			}
		}
		store, openErr := ingest.OpenStore(filepath.Join(cfg.Session.LogRoot, "rss-state.sqlite"))
		if openErr != nil {
			slog.Error("initialize RSS state store", "error", openErr)
			return 1
		}
		defer func() { _ = store.Close() }()
		rssPoller := &ingest.RSSPoller{Feeds: feeds, Store: store, Inbox: registryInbox{handler: registryHandler}, MaxItemBytes: cfg.RSS.MaxItemBytes}
		rssPoller.MarkEnabled()
		rssHealth = rssPoller.Health
		var pollCtx context.Context
		pollCtx, rssCancel = context.WithCancel(context.Background())
		defer rssCancel()
		done := make(chan struct{})
		rssDone = done
		go func() { rssPoller.Run(pollCtx); close(done) }()
	}
	if cfg.Ingest.Enabled {
		store, openErr := ingest.OpenStore(cfg.Ingest.StoreFile)
		if openErr != nil {
			slog.Error("initialize webhook ingest store", "error", openErr)
			return 1
		}
		defer func() { _ = store.Close() }()
		webhookIngest = &ingest.Handler{Store: store, Inbox: registryInbox{handler: registryHandler}, ReplayWindow: cfg.Ingest.ReplayWindow, MaxBodyBytes: cfg.Ingest.MaxBodyBytes, RatePerMinute: cfg.Ingest.SourceRatePerMinute}
	}
	// Reconciliation sweep (CRIER-GITHOOK-DISPATCH §10 amendment 1, INT-015):
	// the durable, hook-less intake path. CR_INGEST_SWEEP_ENABLED is parsed by
	// config.LoadFrom (fail-closed, requires the ingest surface above); false
	// leaves the sweep unstarted and the server behavior unchanged.
	var sweepCancel context.CancelFunc
	var sweepDone <-chan struct{}
	if cfg.Ingest.SweepEnabled {
		reconciler := &ingest.Reconciler{Handler: webhookIngest, BoardDir: cfg.Ingest.SweepBoardDir, SourceID: ingest.DefaultBoardctlSourceID, Interval: cfg.Ingest.SweepInterval}
		var sweepCtx context.Context
		sweepCtx, sweepCancel = context.WithCancel(context.Background())
		defer sweepCancel()
		done := make(chan struct{})
		sweepDone = done
		go func() { reconciler.Run(sweepCtx); close(done) }()
	}

	// DF-CRIER-414: feed the session handler's in-flight view from the webhook
	// driver's own per-attempt observations, so a composer can say "delivery in
	// flight, 2s of the 30s budget, target unreachable" instead of looking
	// frozen for the whole budget. The driver reports the attempt it made (with
	// the envelope's session and request/message id); the registry keeps only
	// attempts belonging to a fan-out pass THIS process is running, so a plain
	// inbox delivery to the same agent is never attributed to a session send.
	whDriver.SetAttemptObserver(func(o webhook.AttemptObservation) {
		sessHandler.LiveDispatch().Observe(dispatchlive.Attempt{
			SessionID: o.SessionID, MessageID: o.MessageID, AgentID: o.AgentID,
			Attempt: o.Attempt, At: o.At, Status: o.Status, Class: o.Class, Reason: o.Reason,
		})
	})
	// CR-CHAT-023: with peer policies configured, the session surface gains
	// the remote-participant behavior — a remote-qualified member joins only
	// through its peer's policy, and a message fanned out to it crosses to
	// its home instance through the SHIPPED federation client (§3.2/§3.4).
	// With no peers configured both setters are inert no-ops (§1.3).
	sessHandler.SetPeerPolicies(fedPeers)
	if fedClient != nil {
		sessHandler.SetFedClient(fedClient)
	}
	// The task-created DAG trigger (CR-CHAT-034). It is armed AFTER the
	// dagger surface itself is built further below (registerDaggerRoutes);
	// see the SetTaskTriggerArming there.
	r.HandleFunc("/sessions", sessHandler.HandleListSessions).Methods("GET")
	r.HandleFunc("/sessions", sessHandler.HandleCreateSession).Methods("POST")
	r.HandleFunc("/sessions/{id}/state", sessHandler.HandleSessionState).Methods("POST")
	r.HandleFunc("/sessions/{id}/messages", sessHandler.HandleTranscript).Methods("GET")
	r.HandleFunc("/sessions/{id}/messages", sessHandler.HandlePostMessage).Methods("POST")
	// CR-CHAT-030: the TASK kind and its lifecycle (CHAT-ADDRESSING §2.5).
	r.HandleFunc("/sessions/{id}/tasks", sessHandler.HandleCreateTask).Methods("POST")
	// DF-CRIER-304: the task READ surface — the current state of ONE task and
	// of every task in the session, so a caller can verify the claim/complete
	// it just made instead of firing and forgetting.
	r.HandleFunc("/sessions/{id}/tasks", sessHandler.HandleListTasks).Methods("GET")
	r.HandleFunc("/sessions/{id}/tasks/{task_id}", sessHandler.HandleGetTask).Methods("GET")
	r.HandleFunc("/sessions/{id}/tasks/{task_id}/claim", sessHandler.HandleClaimTask).Methods("POST")
	r.HandleFunc("/sessions/{id}/tasks/{task_id}/complete", sessHandler.HandleCompleteTask).Methods("POST")
	r.HandleFunc("/sessions/{id}/participants", sessHandler.HandleListParticipants).Methods("GET")
	r.HandleFunc("/sessions/{id}/participants", sessHandler.HandleAddParticipant).Methods("POST")
	// Late-join context share (CR-CHAT-016, §4.6 D10): the materialized view
	// (GET) and a later recorded mode change (PUT) per participant.
	r.HandleFunc("/sessions/{id}/participants/{member_type}/{member_id}/context", sessHandler.HandleMemberContextView).Methods("GET")
	r.HandleFunc("/sessions/{id}/participants/{member_type}/{member_id}/context", sessHandler.HandleSetMemberContext).Methods("PUT")
	// Compile / merge (CR-CHAT-028): gather N cited sources into ONE new
	// message (POST) and resolve a part's citation back to its original (GET).
	// Additive to CR-CHAT-019, over the same store, and the compiled message
	// rides the SAME fan-out path (no second delivery path).
	r.HandleFunc("/sessions/{id}/compile", sessHandler.HandleCompile).Methods("POST")
	r.HandleFunc("/sessions/{id}/messages/{mid}/expand", sessHandler.HandleExpandCompiledMessage).Methods("GET")
	// Thread navigability (CR-CHAT-017): the depth-collapse thread read, the
	// timeline rail and the per-thread generated summary, plus search that
	// returns a full LOCATION path per hit.
	r.HandleFunc("/sessions/{id}/threads/{thread_id}", sessHandler.HandleThreadRead).Methods("GET")
	r.HandleFunc("/sessions/{id}/threads/{thread_id}/messages", sessHandler.HandleThreadMessages).Methods("GET")
	r.HandleFunc("/sessions/{id}/threads/{thread_id}/timeline", sessHandler.HandleThreadTimeline).Methods("GET")
	r.HandleFunc("/sessions/{id}/threads/{thread_id}/summary", sessHandler.HandleThreadSummary).Methods("GET")
	// Dual output mode (CR-CHAT-031): one session-level read that toggles
	// between the ordered trace (the record, delegating to HandleTranscript)
	// and the generated summary (an index, never the record).
	r.HandleFunc("/sessions/{id}/output", sessHandler.HandleSessionOutput).Methods("GET")
	r.HandleFunc("/sessions/{id}/search", sessHandler.HandleSessionSearch).Methods("GET")
	// CRIER-TAGS (CRIER-TAGS-1) §2.3: the message-tag VOCABULARY — the tags
	// this caller may actually read, with a count and a last-used timestamp per
	// tag. A read surface, additive to the transcript: it reuses the sessions
	// handler's own realm and visibility gates, so it cannot become a side door
	// into a private room. The tag FILTERS (?tag= / ?tags_any=) ride the
	// existing read routes above rather than adding a second transcript route.
	r.HandleFunc("/tags", sessHandler.HandleListTags).Methods("GET")
	// Push ingress (CRIER-INGRESS-1, specs/CRIER-INGRESS.md §4): ONE call
	// that pushes a message to an existing session, a session created from a
	// template, or an agent inbox. Registered here, inside the authenticated
	// subrouter, so it inherits the same bearer check as /sessions and is NOT
	// part of the public path list. Its writes go through the same session
	// repository and the same inbox delivery path the routes above use.
	r.HandleFunc("/ingress/messages", ingressHandler.ServeHTTP).Methods("POST")
	// Crier→Hermes kanban card bridge (specs/CRIER-HERMES-REMOTE-HTTP-V2.md):
	// ONE authenticated card-create ingress. Registered only while
	// CR_KANBAN_BRIDGE_ENABLED is set — unset keeps the path on the router's
	// 404 naming the gate, the same opt-in posture as the A2A and dagger
	// surfaces. It inherits the bearer middleware like /ingress/messages; the
	// bridge's own mandatory body-bound agent proof is independent of
	// CR_REQUIRE_AGENT_SIG, and the destination is pinned to
	// crier-kanban-http/2 at composition (stock refused).
	if kanbanBridge != nil {
		r.HandleFunc("/kanban/v2/cards", kanbanBridge.ServeHTTP).Methods("POST")
	}
	registerWebhookIngestRoutes(r, webhookIngest, cfg.AuthToken)
	// Read cursors (CRIER-READS-1, specs/CRIER-READS.md §3.1): who has read
	// what, and what is unread for a member. A cursor is per (session, member)
	// and monotonic; `reads` is a read receipt, never a delivery guarantee and
	// never a claim about another agent. The handlers live in internal/reads
	// and hold this same session handler as their SessionAccess, so the realm
	// wall and the private-session rule are decided in exactly one place.
	r.HandleFunc("/sessions/{id}/reads", readsHandler.HandleMarkRead).Methods("POST")
	r.HandleFunc("/sessions/{id}/reads", readsHandler.HandleReadState).Methods("GET")
	r.HandleFunc("/sessions/{id}/reads/unread", readsHandler.HandleUnread).Methods("GET")
	// Named groups (CR-CHAT-013, D8): a curated roster addressed as @team:x
	// that ONE message fans out to — every current member, through the same
	// shipped fan-out path (no second delivery path). Distinct from a
	// capability target (@cap:y), which stays the dynamic round-robin pool.
	r.HandleFunc("/groups", sessHandler.HandleCreateGroup).Methods("POST")
	r.HandleFunc("/groups", sessHandler.HandleListGroups).Methods("GET")
	r.HandleFunc("/groups/{name}", sessHandler.HandleGetGroup).Methods("GET")
	r.HandleFunc("/groups/{name}/members", sessHandler.HandleUpdateGroupMembers).Methods("PATCH")
	// Audit + permission READS (CR-CHAT-021, CHAT-INTERFACE.md §4 rows 21-23):
	// the closed-vocabulary session/principal audit trail, the permission
	// matrix and the per-principal role badges. All three are READ-ONLY over
	// events already recorded (the session log and, when the ACL is armed,
	// its grant records) — the delivery-log opt-in precedent is answered by
	// not writing anything, not by gating a read behind a flag.
	session.RegisterAuditRoutes(r, sessHandler)
	slog.Info("session api enabled",
		"backend", cfg.ResolvedSessionBackend(),
		"detail", "GET/POST /sessions, GET/POST /sessions/{id}/messages, POST /sessions/{id}/tasks, POST /sessions/{id}/tasks/{task_id}/claim|complete, GET/POST /sessions/{id}/participants, GET/PUT /sessions/{id}/participants/{member_type}/{member_id}/context, POST /sessions/{id}/compile, GET /sessions/{id}/messages/{mid}/expand")
	// Same trap as the registry path above, on the session pair. The path is
	// legitimate to set (CR_SESSION_SQLITE_PATH), but it selects nothing on its
	// own: without CR_SESSION_BACKEND=sqlite the jsonl log stays the store.
	if ignored := cfg.SessionSQLitePathIgnored(); ignored != "" {
		slog.Warn("session SQLite path is ignored — the resolved backend does not open it",
			"ignored", ignored,
			"session_backend", cfg.ResolvedSessionBackend(),
			"hint", "set CR_SESSION_BACKEND=sqlite to use the configured file, or unset CR_SESSION_SQLITE_PATH")
	}
	slog.Info("named group api enabled",
		"store_dir", cfg.Session.GroupRoot,
		"detail", "POST/GET /groups, GET /groups/{name}, PATCH /groups/{name}/members — a curated roster (@team:x) ONE message fans out to; capability (@cap:y) stays the dynamic pool (D8)")

	// Dagger control surface (CR-CHAT-033) — OPT-IN and additive. The six
	// /dagger routes exist only when CR_DAGGER_URL names an executor: this is
	// a CLIENT of a surface crier does not own (decision D18), never a second
	// executor, and a terminal run is delivered to its requester through the
	// shipped inbox path (see cmd/server/daggerctl.go). With the variable
	// unset buildDaggerService returns (nil, nil) and the adapter mounts
	// nothing, so the served surface is unchanged.
	daggerSvc, err := buildDaggerService(cfg.Dagger, registryHandler)
	if err != nil {
		slog.Error("initialize dagger control", "error", err)
		return 1
	}
	if daggerSvc != nil {
		// Delivery waits resolve on ack (CR-CHAT-034): a successful inbox ack
		// of a message a wait delivered resolves that wait. Opt-in like the
		// rest of the surface — the hook exists only while CR_DAGGER_URL is
		// set, and the ack path is unchanged without it.
		registryHandler.SetAckHook(daggerSvc.NotifyAcked)
		// The task-created DAG trigger (CR-CHAT-034): armed only when
		// CR_DAGGER_TRIGGER_ON_TASK names a prompt. The hook fires once per
		// created task, records its own failures beside the run records, and
		// never fails the task creation.
		if trigger := daggerctl.NewTaskTrigger(daggerSvc, cfg.Dagger.TriggerOnTask,
			cfg.Dagger.TriggerAgent, cfg.Dagger.StoreDir); trigger != nil {
			sessHandler.SetTaskTrigger(trigger.OnTaskCreated)
			sessHandler.SetTaskEvidence(trigger.CompletionEvidence)
			slog.Info("dagger task trigger armed", "agent", cfg.Dagger.TriggerAgent, "store_dir", cfg.Dagger.StoreDir)
		}
		// The watcher STOPS when this invocation returns (serve ends,
		// shutdown completes), so a test server or a restart never leaves a
		// poller behind. A zero CR_DAGGER_POLL_S disables it entirely; the
		// poller only ever READS the executor.
		watchCtx, stopWatch := context.WithCancel(context.Background())
		defer stopWatch()
		go daggerSvc.Watch(watchCtx)
		slog.Info("dagger control surface enabled",
			"url", cfg.Dagger.URL,
			"store_dir", cfg.Dagger.StoreDir,
			"poll_interval_s", int(cfg.Dagger.PollInterval.Seconds()),
			"note", "crier holds run records only; the DAG runs on the dagger surface it calls")
	}

	// Protocol adapter layer (INT-007, specs/CRIER-PROTOCOLS.md): every wire
	// surface crier exposes — relay, mesh, a2a, dagger, federation — is
	// mounted through the ONE registerProtocols loop, after
	// registerRegistryRoutes and before the observability mount (§4). Core
	// surfaces (registry/inbox, ingress, trust, sessions, status, detection)
	// are NOT protocols (decision D-P1) and stay direct. An unknown protocol
	// name, a duplicate, or a RegisterRoutes error is a load-time hard
	// failure: the boot exits and the partial mux is never served (§5).
	protoDeps := protocol.Deps{
		RegistryHandler: registryHandler,
		Store:           regStore,
		Relay:           relaySvc,
		Config:          &cfg,
		Logger:          slog.Default(),
		Mesh:            meshSvc,
		Dagger:          daggerSvc,
		FedClient:       fedClient,
		LocalPeer:       localPeer,
		// The peer-records management surface (CR-CHAT-023) above owns
		// /fed/* in records mode; the federation adapter then mounts nothing.
		FederationRecords: peerService != nil,
	}
	if err := registerProtocols(r, protoDeps, getenv); err != nil {
		slog.Error("register protocols", "error", err)
		return 1
	}

	// Effective runtime posture + the LIVE queue depth (DF-CRIER-113,
	// CR-FEAT-035). Registered here rather than with /health, /version and the
	// spec-hosting routes above because its body now carries a measurement of
	// the serving store — how much is queued, how much of that is leased, how
	// old the oldest waiting message is — and this is the first point in the
	// wiring at which that store exists. Nothing else about the endpoint
	// changes: it is still authenticated, still not on the auth-exempt list
	// (internal/middleware/auth.go), and still reports booleans and modes for
	// every configuration fact.
	//
	// CR-CHAT-020: the same handler also derives the three read surfaces the
	// chat UI draws — the queue-depth history ring (sampled on each read,
	// from the SAME measurement the response reports), the graded health word
	// (a LIVE probe of the serving store's HealthReporter capability; nil
	// when the store cannot be probed, which degrades to "ok"), and the
	// fleet presence aggregate (counted through the registry Handler's
	// CountAgentsForStatus, the SAME Presence rule GET /agents reports
	// with).
	statusHealthProbe := func() (healthy, known bool) {
		if hp, ok := regStore.(registry.HealthReporter); ok {
			return hp.Healthy(), true
		}
		return false, false
	}
	r.HandleFunc("/status", newStatusHandlerFull(cfg, regBackend,
		newQueueDepthReader(regStore), newQueueHistory(), statusHealthProbe, registryHandler, readFedPosture, guardHealth, rssHealth)).Methods("GET")

	// The A2A surfaces (Agent Card discovery, INT-A2A-002 + JSON-RPC binding,
	// INT-A2A-003..005) are mounted by the a2a protocol adapter inside the
	// registerProtocols loop above — gated by the unchanged two-half opt-in
	// (CR_A2A_ENABLED default false + the per-agent `a2a` registry block,
	// A2A-OPTION §1): with the switch unset zero A2A routes exist.

	// Detection & containment (CR-FEAT-030, specs/DETECTION.md) — OPT-IN.
	//
	// The bus could always ATTRIBUTE a delivery after the fact (ed25519
	// identity, the single delivery choke point, the failure receipts). This
	// block is what lets an operator see an intrusion WHILE it happens and end
	// it in one call: an append-only signed delivery log, per-sender behaviour
	// baselines that raise alerts, a kill-switch and canary tokens.
	//
	// Off by default: with CR_DETECT_ENABLED unset nothing here runs — no
	// route is registered, no file is written, and the delivery path is
	// byte-identical to a build without this feature. When it IS on and the
	// configured log cannot be verified (a rewritten or torn record), startup
	// FAILS rather than appending to a history that no longer means anything.
	// MON-CRIER-004: the detector is declared OUTSIDE the opt-in block so the
	// composition layer can hand the live object to the metrics registration
	// below. It stays nil when detection is disabled — the quarantine gauge
	// then renders 0, exactly as the opt-in contract promises (no detector, no
	// state to report).
	var det *detect.Detector
	if cfg.Detection.Enabled {
		det, err = detect.New(detect.Config{
			LogPath:           cfg.Detection.LogPath,
			KeyPath:           cfg.Detection.KeyPath,
			FanoutWindow:      cfg.Detection.FanoutWindow,
			FanoutMinTargets:  cfg.Detection.FanoutMinTargets,
			NewPeerWindow:     cfg.Detection.NewPeerWindow,
			NewPeerMinTargets: cfg.Detection.NewPeerMinTargets,
			QuietStartHour:    cfg.Detection.QuietStartHour,
			QuietEndHour:      cfg.Detection.QuietEndHour,
			QuietMinMessages:  cfg.Detection.QuietMinMessages,
			CanaryTokens:      cfg.Detection.CanaryTokens,
		})
		if err != nil {
			slog.Error("initialize detection layer", "error", err)
			return 1
		}
		defer det.Close()
		det.SetStore(regStore)
		det.SetWebhooks(whDriver)
		registryHandler.SetDetector(det)
		dcfg := det.Config()
		var keyID string
		if a := det.Audit(); a != nil {
			keyID = a.KeyID()
		}
		slog.Info("detection enabled",
			"log", cfg.Detection.LogPath, "log_key_id", keyID,
			"fanout_window_s", int(dcfg.FanoutWindow.Seconds()), "fanout_targets", dcfg.FanoutMinTargets,
			"newpeer_window_s", int(dcfg.NewPeerWindow.Seconds()), "newpeer_targets", dcfg.NewPeerMinTargets,
			"quiet_hours_utc", fmt.Sprintf("%02d:00-%02d:00", dcfg.QuietStartHour, dcfg.QuietEndHour),
			"quiet_min_messages", dcfg.QuietMinMessages,
			"canaries", len(det.Canaries()))
		// The canary tokens are printed because they are PLANTED secrets: an
		// operator has to know them to put one where an exfiltrating agent
		// would find it. That is the feature, not a leak — but it is also why
		// the tokens rotate per boot unless CR_CANARY_TOKENS pins them.
		for _, c := range det.Canaries() {
			slog.Info("canary planted", "id", c.ID, "token", c.Token)
		}
		dh := &detectionHandlers{det: det}
		r.HandleFunc("/delivery-log", dh.HandleDeliveryLog).Methods("GET")
		r.HandleFunc("/delivery-log/verify", dh.HandleDeliveryLogVerify).Methods("GET")
		r.HandleFunc("/alerts", dh.HandleAlerts).Methods("GET")
		r.HandleFunc("/canaries", dh.HandleCanaries).Methods("GET")
		r.HandleFunc("/agents/{id}/kill-switch", dh.HandleKillSwitch).Methods("POST")
	}

	// Live-inspection surfaces (DF-CRIER-142): GET /metrics is registered by
	// default (MON-CRIER-001; CR_ENABLE_METRICS=false turns it off) and
	// GET /debug/pprof/* only when CR_ENABLE_PPROF is set; with both off the
	// paths are 404. Neither is auth-exempt. This must run after
	// relay/mesh/federation exist (the gauges read them) and returns the
	// handler the server serves (the metrics flag wraps the mux with the
	// request counter).
	srvHandler := registerObservability(r, observabilityFlags{
		EnableMetrics: cfg.Observability.EnableMetrics,
		EnablePProf:   cfg.Observability.EnablePProf,
	}, observabilityDeps{
		relaySvc: relaySvc,
		meshSvc:  meshSvc,
		fedHold:  fedHold,
		// MON-CRIER-004: the live subsystem objects behind the backlog, hold-age
		// and containment series. whDriver is always non-nil; det is nil when
		// detection is disabled.
		webhookDriver: whDriver,
		detector:      det,
		// The inbox queue gauges read the store that actually serves
		// (CR-FEAT-035). A store that cannot report a depth leaves them NaN.
		queueDepth: newQueueDepthReader(regStore),
		// MON-CRIER-001: crier_store_healthy reuses the SAME two things
		// GET /status already measures — the selected backend name and the
		// serving store's HealthReporter probe (nil when the backend has
		// none, which the gauge then grades through the depth read above).
		// MON-CRIER-004 reuses storeBackend as the bounded backend label on
		// the depth read-error counter: the resolved value /status advertises,
		// never a DSN.
		storeBackend: regBackend,
		storeHealth:  statusHealthProbe,
		// MON-CRIER-003: guard circuit/inflight state (nil when disabled).
		guardStats: guardStats,
	})

	// INT-CI-014: a CRIER_PORT of 0 binds an ephemeral port (" :0") — the
	// kernel picks a port nobody holds, which eliminates the freePort race
	// class for in-process test boots entirely (no release-then-rebind
	// window). The bound port is recorded in the pidfile; the test harness
	// reads it from there.
	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Port),
		Handler:      srvHandler,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 0,
		IdleTimeout:  60 * time.Second,
	}

	// Periodic expired message purging. The HANDLER's sweep, not the store's
	// bare PurgeExpired (CR-FEAT-025): it dead-letters every message it removes
	// and writes exactly one MESSAGE_EXPIRED receipt into each one's sender
	// inbox, so a TTL expiry is a reported outcome instead of a silent delete.
	// The store's count-only PurgeExpired remains the whole contract for a
	// backend that cannot report.
	purgeCtx, purgeCancel := context.WithCancel(context.Background())
	defer purgeCancel()
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-purgeCtx.Done():
				return
			case <-ticker.C:
				registryHandler.PurgeExpired()
			}
		}
	}()

	// Graceful shutdown. The signal handler was registered at the TOP of run
	// (QA-CRIER-17) so it is installed for every path that can return early,
	// not just the ones that get this far; the wait goroutine starts here,
	// after srv/regStore/fedHold exist, and the buffered channel holds a
	// signal that arrived while the server was still being wired up.
	//
	// The pidfile is REMOVED on this same graceful path (DF-CRIER-194): by
	// the time the shutdown finishes, the listener is gone, so the pidfile
	// must not outlive the server it names. It is written only after the
	// bind succeeded (see the listen call below).
	go func() {
		sig := <-sigCh
		logShutdownSignal(sig, cfg.Port)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		purgeCancel()
		if rssCancel != nil {
			rssCancel()
			if rssDone != nil {
				<-rssDone
			}
		}
		// The reconciliation sweep (INT-015) joins the same graceful path:
		// cancel first, then wait for the tick loop to observe it.
		if sweepCancel != nil {
			sweepCancel()
			if sweepDone != nil {
				<-sweepDone
			}
		}
		meshSvc.Stop()
		if fedHold != nil {
			// Stop the federation retry worker before the store closes: it
			// joins its goroutine, so shutdown leaks nothing. Pending items
			// stay in the queue (durable when CR_FED_QUEUE_FILE is set).
			fedHold.Stop()
		}
		if err := srv.Shutdown(ctx); err != nil {
			slog.Warn("http shutdown", "error", err)
		}
		if pfPath != "" {
			if err := pidfile.Remove(pfPath); err != nil {
				slog.Warn("remove pidfile", "error", err)
			}
		}
		if closer, ok := regStore.(interface{ Close() }); ok {
			closer.Close()
		}
	}()

	slog.Info("crier starting", "port", cfg.Port, "services", "relay+mesh+registry",
		"version", buildinfo.String())
	// Bind BEFORE serving: the pidfile must exist only once the port is
	// actually held, and a failed bind must leave no pidfile behind
	// (DF-CRIER-194). The existing logServeFailure diagnostic for the
	// shared-port dead end (DF-CRIER-154) keeps its shape and gains a
	// report of the pidfile already on disk at pfPath when there is one
	// (DF-CRIER-283) — a failed start leaves that file untouched, so the
	// operator has to be told whether it still names a live server.
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		logServeFailure(cfg.Port, err, pfPath)
		return 1
	}
	// An ephemeral bind (CRIER_PORT=0, INT-CI-014) reports its ACTUAL port
	// here; every consumer of cfg.Port below (log line, pidfile) reads the
	// bound truth, never the 0 placeholder.
	if tcp := ln.Addr().(*net.TCPAddr); tcp.Port != cfg.Port {
		cfg.Port = tcp.Port
		slog.Info("ephemeral port bound", "port", cfg.Port)
	}
	if pfPath != "" {
		self, exeErr := os.Executable()
		if exeErr != nil {
			slog.Warn("pidfile: resolve binary path", "error", exeErr)
		} else {
			if err := pidfile.Write(pfPath, pidfile.Record{PID: os.Getpid(), Port: cfg.Port, Binary: self}); err != nil {
				slog.Warn("pidfile: write", "path", pfPath, "error", err)
			} else {
				slog.Info("pidfile written", "path", pfPath)
			}
		}
	}
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		logServeFailure(cfg.Port, err, pfPath)
		return 1
	}
	return 0
}

// logShutdownSignal records the signal that took this server down gracefully
// (CI-018).
//
// The graceful path was the ONLY silent early exit of run(): the wait
// goroutine calls srv.Shutdown, srv.Serve then returns http.ErrServerClosed,
// and run() returns 0 without a log line of its own. An in-process test whose
// server was signalled while it was still booting therefore failed with
// "server exited before answering /health" and a captured log holding ONLY the
// normal startup lines — the exit REASON was nowhere in the output. This one
// line is what makes that exit attributable: which signal, on which port, for
// which build. It is production diagnostics too (an operator reading a
// container's log sees why the process went away).
//
// The body is deliberately a one-liner over slog so a test can intercept
// slog.SetDefault and read the exact shape that ships.
func logShutdownSignal(sig os.Signal, port int) {
	slog.Info("shutdown signal received", "signal", sig.String(), "port", port, "version", buildinfo.String())
}

// logServeFailure reports a fatal ListenAndServe error. For the shared-host
// dead end (DF-CRIER-154) — the port already held by a leftover server from
// an earlier session — it turns the raw errno into the operator's next two
// commands instead: who holds the port, and how to start elsewhere. The
// build identity is repeated on the failure path so the log says WHICH
// binary failed, even when the "crier starting" line above scrolled away or
// was filtered out. The raw error stays in error= unchanged; any other
// failure keeps the one-line shape it always had.
//
// When a pidfile path is configured, the same failure also says what that
// pidfile now names (DF-CRIER-283). The file is written only after a bind
// SUCCEEDS, so a failed start leaves the previous one on disk — plausible,
// authoritative-looking, and impossible to read as a pid — and an operator
// who reads only the log cannot tell a still-serving predecessor from a
// stale record. The pidfile contributes attributes only when the file
// actually exists: no path configured, or nothing on disk, and the
// diagnostic keeps the exact shape DF-CRIER-154 established.
func logServeFailure(port int, err error, pfPath string) {
	if !errors.Is(err, syscall.EADDRINUSE) {
		slog.Error("server failed", "error", err)
		return
	}
	args := []any{
		"error", err,
		"port", port,
		"hint_holder", fmt.Sprintf("find it with: ss -tlnp | grep :%d", port),
		"hint_run_elsewhere", "start on a free port instead: -port <n> (or set CRIER_PORT=<n>)",
	}
	args = append(args, pidfileFailureAttrs(pfPath)...)
	args = append(args, "version", buildinfo.String())
	slog.Error("server failed: another process already holds this port "+
		"(bind: address already in use)", args...)
}

// stopCommandFor is the exact operator command that stops the server a
// pidfile names. It is spelled out on the failure path (DF-CRIER-283)
// because the pidfile itself cannot be fed to kill — it is a JSON document,
// not a pid, so `kill $(cat .crier.pid)` hands bash the literal "{". The same
// command is what `make stop` runs and what README's Stop / restart section
// documents.
func stopCommandFor(path string) string {
	return "./bin/crier -stop -pidfile " + path
}

// pidfileFailureAttrs inspects the pidfile at path after a failed bind and
// returns the attributes that tell the operator what the file names. The
// pidfile survives a failed start, so the four shapes below must not blur
// into each other — each one is a different next move for the operator:
//
//   - no path configured, or no file on disk: no attributes at all, because
//     there is nothing to explain (the DF-CRIER-154 diagnostic is unchanged);
//   - the recorded pid is alive and IS the recorded binary: this start did
//     not take the port over. That file is authoritative, so the message
//     names the pid and port and prints the exact stop command;
//   - the recorded pid is not running: the file is stale, and there is no
//     server of this pidfile to stop — saying so is required precisely
//     because suggesting -stop here would send the operator after a dead
//     process;
//   - the file cannot be read, or its pid is alive but runs a DIFFERENT
//     binary (or /proc cannot be read): the file cannot be acted on. It is
//     reported with both paths and no stop is suggested, the same fail-closed
//     stance pidfile.SafeToSignal takes for -stop.
func pidfileFailureAttrs(path string) []any {
	if path == "" {
		return nil
	}
	rec, err := pidfile.Read(path)
	if err != nil {
		if errors.Is(err, pidfile.ErrNoPidfile) {
			return nil // nothing on disk: nothing to explain
		}
		return []any{
			"pidfile", path,
			"pidfile_state", "unreadable",
			"hint_pidfile", fmt.Sprintf("the pidfile at %s could not be read (%v) — it is not usable state; inspect or remove it before trusting it", path, err),
		}
	}

	sigErr := pidfile.SafeToSignal(rec)
	switch {
	case sigErr == nil:
		return []any{
			"pidfile", path,
			"pidfile_state", "live",
			"pidfile_pid", rec.PID,
			"pidfile_port", rec.Port,
			"hint_takeover", fmt.Sprintf(
				"pidfile %s still names a LIVE server: pid %d (port %d) — this start did not take the port over and that process is still serving. Stop it with: %s",
				path, rec.PID, rec.Port, stopCommandFor(path)),
		}
	case errors.Is(sigErr, pidfile.ErrNotAlive):
		return []any{
			"pidfile", path,
			"pidfile_state", "stale",
			"pidfile_pid", rec.PID,
			"hint_stale_pidfile", fmt.Sprintf(
				"pidfile %s is STALE: pid %d (port %d) is not running — there is no server of this pidfile to stop, so do not signal that pid. The port is held by another process; find it with: ss -tlnp | grep :%d",
				path, rec.PID, rec.Port, rec.Port),
		}
	}

	var mismatch *pidfile.MismatchError
	if errors.As(sigErr, &mismatch) {
		return []any{
			"pidfile", path,
			"pidfile_state", "foreign",
			"pidfile_pid", rec.PID,
			"hint_pidfile", fmt.Sprintf(
				"pidfile %s names pid %d, which is running but is NOT the binary that file recorded — do not signal it (the -stop path refuses this case too). Recorded: %s — running: %s",
				path, rec.PID, mismatch.Recorded, mismatch.Live),
		}
	}
	return []any{
		"pidfile", path,
		"pidfile_state", "unverifiable",
		"pidfile_pid", rec.PID,
		"hint_pidfile", fmt.Sprintf(
			"pidfile %s names pid %d, which could not be verified against the kernel (%v) — do not signal it on this evidence; inspect %s",
			path, rec.PID, sigErr, path),
	}
}

// parseArgs parses crier's CLI flags, writing usage/error output to out.
// Return values:
//   - help: -help/--help (or -h) was requested; usage has already been
//     printed to out.
//   - showVersion: -version/--version was requested.
//   - stop: -stop was requested (perform the stop action and exit; the
//     server never starts).
//   - port/dbURL/pidfile: flag overrides; 0/"" mean the flag was not set
//     and the environment (or, for pidfile, nothing at all) wins.
//   - err: parse failure (unknown flag or bad value); the error message and
//     usage have already been printed to out.
func parseArgs(args []string, out io.Writer) (help, showVersion, stop bool, port int, dbURL, pidfile string, err error) {
	fs := flag.NewFlagSet("crier", flag.ContinueOnError)
	fs.SetOutput(out)
	versionFlag := fs.Bool("version", false, "print version and exit")
	portFlag := fs.Int("port", 0, "listen port (overrides CRIER_PORT)")
	dbURLFlag := fs.String("db-url", "", "PostgreSQL connection URL (overrides CR_DATABASE_URL)")
	stopFlag := fs.Bool("stop", false, "stop the server recorded in the pidfile (see -pidfile) and exit; never starts the server")
	pidfileFlag := fs.String("pidfile", "", "write a pidfile at this path once the port is bound, removed on graceful shutdown (overrides CR_PIDFILE; pairs with -stop)")
	fs.Usage = func() { printUsage(out, fs) }

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			// The flag package already printed usage. -h/-help must exit
			// 0 (the package's default ExitOnError path exits 2, which
			// violates the CR-GAP-005 acceptance criteria).
			return true, false, false, 0, "", "", nil
		}
		return false, false, false, 0, "", "", err
	}
	return false, *versionFlag, *stopFlag, *portFlag, *dbURLFlag, *pidfileFlag, nil
}

// resolvePidfile picks the pidfile path: an explicit -pidfile flag wins,
// then the CR_PIDFILE env var; empty means "no pidfile" and the server
// writes nothing (the default — behaviour only changes for operators who
// ask for it, DF-CRIER-194).
func resolvePidfile(getenv config.Getenv, flagPath string) string {
	if flagPath != "" {
		return flagPath
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	return getenv("CR_PIDFILE")
}

// stopServer performs the -stop action against path and returns a process
// exit code. It is the safe half of DF-CRIER-194: no pidfile is a clean
// no-op, a stale pidfile is cleaned up, a live pid whose /proc exe does
// not match the recorded binary is REFUSED without any signal, and the
// happy path sends one SIGTERM (which triggers the existing graceful
// shutdown), waits up to 10s, then removes the pidfile. It never
// SIGKILLs and never falls back to matching by port or process name — an
// unrelated process must not be reachable through this command.
func stopServer(out io.Writer, path string) int {
	if path == "" {
		fmt.Fprintln(out, "crier: -stop needs a pidfile: pass -pidfile <path> or set CR_PIDFILE")
		return 2
	}
	rec, err := pidfile.Read(path)
	if errors.Is(err, pidfile.ErrNoPidfile) {
		fmt.Fprintf(out, "crier: nothing to stop — no pidfile at %s\n", path)
		return 0
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "crier: cannot read pidfile: %v\n", err)
		return 1
	}

	if err := pidfile.SafeToSignal(rec); err != nil {
		if errors.Is(err, pidfile.ErrNotAlive) {
			// Stale pidfile: the server it named is already gone.
			fmt.Fprintf(out, "crier: pid %d (port %d) is not running — removing stale pidfile %s\n",
				rec.PID, rec.Port, path)
			if rmErr := pidfile.Remove(path); rmErr != nil {
				fmt.Fprintf(os.Stderr, "crier: removing stale pidfile: %v\n", rmErr)
				return 1
			}
			return 0
		}
		var mismatch *pidfile.MismatchError
		if errors.As(err, &mismatch) {
			fmt.Fprintf(os.Stderr, "crier: REFUSING to stop pid %d: it is not the server this pidfile recorded\n", rec.PID)
			fmt.Fprintf(os.Stderr, "  pidfile %s recorded binary: %s\n", path, mismatch.Recorded)
			fmt.Fprintf(os.Stderr, "  pid %d is actually running:  %s\n", rec.PID, mismatch.Live)
			fmt.Fprintf(os.Stderr, "  (the pid was likely recycled by the OS; nothing was signalled)\n")
		} else {
			fmt.Fprintf(os.Stderr, "crier: REFUSING to stop pid %d: %v (nothing was signalled)\n", rec.PID, err)
		}
		return 1
	}

	proc, findErr := os.FindProcess(rec.PID)
	if findErr != nil {
		fmt.Fprintf(os.Stderr, "crier: find pid %d: %v\n", rec.PID, findErr)
		return 1
	}
	fmt.Fprintf(out, "crier: stopping pid %d (SIGTERM)\n", rec.PID)
	if sigErr := proc.Signal(syscall.SIGTERM); sigErr != nil {
		// The process may have exited between the ownership check and
		// the signal; treat "already gone" as success, anything else
		// as a failure.
		if errors.Is(sigErr, syscall.ESRCH) || errors.Is(sigErr, os.ErrProcessDone) {
			fmt.Fprintf(out, "crier: pid %d already exited\n", rec.PID)
			_ = pidfile.Remove(path)
			return 0
		}
		fmt.Fprintf(os.Stderr, "crier: signal pid %d: %v\n", rec.PID, sigErr)
		return 1
	}

	// Poll for exit: killed-but-unreaped children (and processes whose
	// parent is not us) drop their /proc entry promptly on exit, and
	// pidfile.Alive also treats zombies as gone. Graceful shutdown takes
	// a moment (open connections drain), so allow 10s.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !pidfile.Alive(rec.PID) {
			fmt.Fprintf(out, "crier: pid %d stopped\n", rec.PID)
			if rmErr := pidfile.Remove(path); rmErr != nil {
				fmt.Fprintf(os.Stderr, "crier: removing pidfile: %v\n", rmErr)
				return 1
			}
			return 0
		}
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Fprintf(os.Stderr, "crier: pid %d is still running after 10s — not removing %s; inspect it (ss -tlnp | grep :%d) and stop it manually if needed\n",
		rec.PID, path, rec.Port)
	return 1
}

// federationName returns this relay's display name for the /fed/peers
// listing: CR_FED_NAME when set, else localhost:<port>.
func federationName(cfg config.Config) string {
	if cfg.Federation.Name != "" {
		return cfg.Federation.Name
	}
	return fmt.Sprintf("localhost:%d", cfg.Port)
}

// logMemoryBackendWarning announces the non-durable backend at a level nobody
// can miss (CR-FEAT-034: make the durable path the documented default; pairs
// with CR-FEAT-031's startup warning).
//
// The in-memory store keeps agents and undelivered messages in process memory,
// so a restart eats the queue — while crier's product promise is a DURABLE
// inbox. Measured against the external review (DISPATCH · CRI-001): the
// first-run experience demonstrated "durability" on a backend that keeps
// nothing, and the only startup signal was an INFO line carrying a hint, read
// like every other startup line. This is a WARN that names the consequence, the
// fix and a machine-readable `durable=false`; it changes no behaviour, and
// GET /status still reports registry_backend=memory for a programmatic check.
func logMemoryBackendWarning() {
	slog.Warn("registry backend is the in-memory store — DEMO-ONLY and non-durable: agents and undelivered inbox messages are lost when this process exits. Set CR_REGISTRY_BACKEND=sqlite with CR_REGISTRY_SQLITE_PATH, or CR_DATABASE_URL (docker compose up -d postgres), for durable agents and inboxes",
		"type", "memory",
		"durable", false,
		"hint", "set CR_REGISTRY_BACKEND=sqlite and CR_REGISTRY_SQLITE_PATH, or CR_DATABASE_URL for PostgreSQL",
	)
}

// printUsage writes the full usage text: the flag summary plus the
// environment variables crier reads for configuration.
func printUsage(out io.Writer, fs *flag.FlagSet) {
	fmt.Fprintln(out, "crier — pub/sub relay + mesh + registry server")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Usage:")
	fmt.Fprintln(out, "  crier [flags]")
	fmt.Fprintln(out, "  crier keygen [flags]        generate an ed25519 keypair + the agent config (no openssl, no xxd)")
	_, _ = fmt.Fprintln(out, "  crier harness list|probe    probe the configured harness adapters (read-only; no delivery)")
	_, _ = fmt.Fprintln(out, "  crier a2a-client <verb>     card|send|get|cancel against a foreign A2A agent (outbound; no local switch needed)")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Flags:")
	fs.PrintDefaults()
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Configuration is read from environment variables; the")
	fmt.Fprintln(out, "-port and -db-url flags override them when set:")
	fmt.Fprintln(out, "  CRIER_PORT                  listen port (default 8767)")
	fmt.Fprintln(out, "  CR_PIDFILE                  pidfile path; set to pair the server with -stop / make stop (default: none)")
	fmt.Fprintln(out, "  CR_DATABASE_URL             PostgreSQL URL — the durable backend the docs document; unset = demo-only in-memory store (fallbacks: DATABASE_URL, CRIER_DATABASE_URL)")
	fmt.Fprintln(out, "  CR_AUTH_TOKEN               bearer token required on all requests (empty = auth disabled)")
	fmt.Fprintln(out, "  CR_REQUIRE_AGENT_SIG        require per-agent ed25519 signatures (default true)")
	fmt.Fprintln(out, "  CR_PRESENCE_STALE_AFTER_S   how long a registry row may go without liveness evidence before its status reports stale (default 90 = three missed mesh heartbeats)")
	fmt.Fprintln(out, "  CR_LOG_LEVEL                debug|info|warn|error (default info)")
	fmt.Fprintln(out, "  CR_LOG_FORMAT               text|json (default text)")
	fmt.Fprintln(out, "  CR_RATE_LIMIT_PER_MINUTE    relay publish rate limit (default 100)")
	fmt.Fprintln(out, "  CR_INBOX_MAX_BODY_BYTES     maximum raw body for inbox deliveries (default 1048576; invalid values fail startup; over-cap requests return 413 REQUEST_BODY_TOO_LARGE)")
	_, _ = fmt.Fprintln(out, "  CR_INBOX_CONTRACT_TTL_S     default inbox consumer-contract TTL in seconds (default 86400; 0 = no default bound, only each message's own TTL expires it; negative fails startup)")
	fmt.Fprintln(out, "  CR_WS_ALLOWED_ORIGINS       comma-separated WebSocket origins, \"*\" = allow all")
	fmt.Fprintln(out, "  CR_FED_LINKS                comma-separated base URLs of linked relays (relay federation)")
	_, _ = fmt.Fprintln(out, "  CR_FED_RECORDS_FILE         operator peer records (auto = beside hold queue/self key; unset = legacy)")
	fmt.Fprintln(out, "  CR_FED_NAME                 optional local relay name for the /fed/peers listing")
	fmt.Fprintln(out, "  CR_FED_TOKEN                shared secret for link auth: sent as Bearer to linked relays; must equal the destination's CR_AUTH_TOKEN (empty = no link auth)")
	fmt.Fprintln(out, "  CR_FED_MAX_HOLD_S           how long a delivery is held and retried when every link is down, before the sender is told FEDERATION_FAILED (default 300)")
	fmt.Fprintln(out, "  CR_FED_QUEUE_FILE           durable hold-queue document path; unset = held deliveries are process-lifetime only (lost on restart)")
	_, _ = fmt.Fprintln(out, "  CR_FED_PEERS_FILE           per-peer policy document path (CR-CHAT-023); unset = no peers, federation exactly as before")
	fmt.Fprintln(out, "  CR_GUARD_ENABLED            LLM message guard master switch (default true)")
	fmt.Fprintln(out, "  CR_GUARD_TIMEOUT_MS         per-message guard budget incl. retries (default 10000)")
	fmt.Fprintln(out, "  CR_GUARD_MAX_CONCURRENT     concurrent guard LLM calls (default 8)")
	fmt.Fprintln(out, "  CR_GUARD_CIRCUIT_THRESHOLD  consecutive provider failures to open the circuit (default 10)")
	fmt.Fprintln(out, "  CR_GUARD_CIRCUIT_COOLDOWN_S circuit open duration (default 300)")
	fmt.Fprintln(out, "  CR_GUARD_MAX_PAYLOAD_BYTES  payloads above this skip the LLM (default 65536)")
	fmt.Fprintln(out, "  CR_GUARD_RENDER_MAX_BYTES   projection cap fed to the LLM (default 32768)")
	fmt.Fprintln(out, "  CR_GUARD_DEEPSEEK_BASE_URL  deepseek preset base URL override (default https://api.deepseek.com/v1)")
	fmt.Fprintln(out, "  CR_GUARD_MODEL              deepseek preset default model override (default deepseek-v4-flash)")
	fmt.Fprintln(out, "  CR_GUARD_PATTERNS_EXTRA     JSON array of extra prematch patterns (append/replace)")
	fmt.Fprintln(out, "  CR_GUARD_DEFAULT_POLICY     JSON Policy — server-wide default when the agent has none (fail-fast)")
	fmt.Fprintln(out, "  CR_GUARD_KANBAN_QUEUE       kanban worker queue capacity, opt-in per policy.kanban (default 100)")
	fmt.Fprintln(out, "  CR_GUARD_KANBAN_URL         HTTP kanban sink base URL; empty = hermes kanban CLI writer (default empty)")
	fmt.Fprintln(out, "  CR_ENABLE_PPROF             opt-in: register GET /debug/pprof/* (default false = 404; not auth-exempt)")
	fmt.Fprintln(out, "  CR_ENABLE_METRICS           opt-in: register GET /metrics, Prometheus text format (default false = 404; not auth-exempt)")
	fmt.Fprintln(out, "  CR_DETECT_ENABLED           opt-in: signed delivery log + behaviour alerts + kill-switch + canaries, and the five detection routes (default false = 404; not auth-exempt)")
	fmt.Fprintln(out, "  CR_DETECT_LOG               append-only signed delivery log path (empty = no log; alerts and containment still work)")
	fmt.Fprintln(out, "  CR_DETECT_KEY               ed25519 signing key file for the log (default <CR_DETECT_LOG>.key, created 0600)")
	fmt.Fprintln(out, "  CR_DETECT_FANOUT_WINDOW_S   fan-out signal window (default 60)")
	fmt.Fprintln(out, "  CR_DETECT_FANOUT_MIN_TARGETS distinct targets in that window to trip fanout_spike (default 5)")
	fmt.Fprintln(out, "  CR_DETECT_NEWPEER_WINDOW_S  new-peer signal window (default 60)")
	fmt.Fprintln(out, "  CR_DETECT_NEWPEER_MIN_TARGETS first-ever conversations in that window to trip new_peer_burst (default 3)")
	fmt.Fprintln(out, "  CR_DETECT_QUIET_HOURS       UTC quiet window S-E, start inclusive end exclusive, may wrap (default 1-5)")
	fmt.Fprintln(out, "  CR_DETECT_QUIET_MIN_MESSAGES messages from one sender in the quiet window to trip odd_hour_volume (default 3)")
	fmt.Fprintln(out, "  CR_CANARY_TOKENS            comma-separated canary tokens to plant; empty = the server generates them at boot and logs them")
	fmt.Fprintln(out, "  DEEPSEEK_API_KEY            deepseek preset API key (env:DEEPSEEK_API_KEY ref)")
	fmt.Fprintln(out, "  CR_DATABASE_*               PostgreSQL pool tuning (MAX_CONNS, MIN_CONNS, ...)")
	_, _ = fmt.Fprintln(out, "  CR_REGISTRY_BACKEND         memory | sqlite | postgres (unset: URL selects postgres, else memory)")
	_, _ = fmt.Fprintln(out, "  CR_REGISTRY_SQLITE_PATH     SQLite registry file (required for sqlite)")
	_, _ = fmt.Fprintln(out, "  CR_REGISTRY_SEED_IDENTITIES id=<hex ed25519 public key>,... identities seeded at boot into the EMPTY in-memory store, before CR_SERVICE_DELIVERY_ALLOWLIST is validated (default: none seeded; refused on a durable backend)")
}
