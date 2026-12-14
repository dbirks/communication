package api

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"

	"github.com/dbirks/communication/internal/domain"
)

// Config configures an API replica.
type Config struct {
	// ReplicaName identifies this process; returned by /system/health and as
	// the X-Communication-Replica response header (COMMUNICATION_REPLICA_NAME).
	ReplicaName string
	// Version is the binary version, e.g. "0.1.0" or "dev".
	Version string
	// PublicURL is the browser-facing base URL of the deployment
	// (COMMUNICATION_PUBLIC_URL), used for strict origin checks.
	PublicURL string
	// PreviewOrigin is the origin the artifact preview iframe is framed from
	// (scheme://host[:port]); it is the one extra host the app CSP's frame-src
	// may name (ADR-0020 D6). When empty, New reads it from
	// COMMUNICATION_PREVIEW_BASE_URL; when that is unset too, no preview origin
	// exists and frame-src stays at 'self'.
	PreviewOrigin string
	// HSTS adds `Strict-Transport-Security: max-age=31536000` to app-origin
	// responses. Off by default (TLS terminates at the proxy); New also honours
	// COMMUNICATION_HSTS=1 so an operator can turn it on without a rebuild.
	HSTS bool
	// Limits configures the per-replica request throttles (ADR-0077). The
	// zero value disables every limit; production defaults are applied by
	// serve's environment parsing, so tests and the lab opt in explicitly.
	Limits RateLimits
	// AllowFileGitURLs (audit F6) admits `file:///` repository git_url values
	// on POST /projects/{id}/repos. Default false: a file:// URL makes the
	// worker read an arbitrary worker-readable path, which is only safe on a
	// single-user local development host. Sourced from
	// COMMUNICATION_ALLOW_FILE_GIT_URLS (see AllowFileGitURLsFromEnv).
	AllowFileGitURLs bool
	// LoopbackPort turns on the local profile's Host/remote-address guard
	// (ADR-0096 L-D4): when non-zero, every route of this server — the SPA shell,
	// health, /auth/*, everything — is refused with 421 Misdirected Request unless
	// the request arrived over a loopback address and its Host header names a
	// loopback host on exactly this port. It is not env-tunable: the only writer is
	// the local command, which binds 127.0.0.1 itself and therefore knows the port
	// it bound. Zero (team mode) is no guard at all, because a team replica sits
	// behind a proxy whose Host header is the deployment's public name.
	LoopbackPort int
	// LocalProfile marks this replica as the ADR-0096 local profile: the one
	// deployment whose single worker IS the machine the agent runs on, and so
	// the only one allowed to record an `os_user` agent profile (§ 2.4). It is a
	// Go value with exactly one writer — `communication local`, through
	// serveOverrides — and never an environment variable: a team operator who
	// could arm it from the environment could then have their shared runners run
	// agents as the operator's own OS account. The zero value is every team
	// replica, and it answers the profile create route's deployment seam with
	// ADR-0069's pair.
	LocalProfile bool
	// Logger receives access logs and panic traces; nil discards them.
	Logger *slog.Logger
}

// LocalProfileStore adapts a ProfileStore to ADR-0096 § 2.4's local deployment
// fact. The profile create route reads that fact through an OPTIONAL seam on
// the store it was mounted with (agent_profiles.go's profileDeploymentReporter),
// because the fact belongs to the deployment and to nothing in a request body;
// this is the one writer of that seam in production, applied by the serve stack
// when — and only when — api.Config.LocalProfile arrived from
// `communication local` through serveOverrides. A store that reports its own
// deployment keeps reporting it: the wrapper answers only for the fact the
// server knows better than the store, and the pair it resolves is the local
// profile's own — `os_user` beside `permissive-dev`, the axis the local worker
// registers with (cmd/communication/local.go's localEnv). The store's pair rule
// and migration 00044's CHECK are what keep that pair honest; neither is
// bypassed here.
func LocalProfileStore(store ProfileStore) ProfileStore {
	if store == nil {
		return nil
	}
	return localProfileStore{ProfileStore: store}
}

// localProfileStore is LocalProfileStore's adapter; embedding keeps every other
// ProfileStore answer identical to the wrapped store's.
type localProfileStore struct {
	ProfileStore
}

func (localProfileStore) ProfileDeployment() profileDeployment {
	return profileDeployment{
		Local:                true,
		NeverAsksMode:        ProfileModeOsUser,
		NeverAsksEnforcement: LocalProfileSandboxEnforcement,
	}
}

// LocalProfileSandboxEnforcement is the sandbox axis the local profile's one
// worker registers with, and so the axis its `os_user` profiles record beside
// it (ADR-0096 § 2.3: a verified local sandbox records its REAL enforcement).
// It is ONE constant because it is one fact with two readers — the serve stack
// that resolves a created profile's pair, and `communication local` writing its
// own worker's COMMUNICATION_SANDBOX_ENFORCEMENT (cmd/communication/local.go's
// localEnv). Two spellings of one axis is how a pair goes stale, and migration
// 00044's CHECK then refuses the row: `os_user` beside `required` is the
// contradiction constant drift would produce.
const LocalProfileSandboxEnforcement = string(domain.EnforcePermissiveDev)

// profileLocalRestorer is the optional seam the local profile's version restore
// rides (ADR-0096 § 2.4). A restore MOVES the permission axis — it writes a
// frozen snapshot as the profile's next version — so it is guard 1's subject
// exactly as a create is, and the store needs the same deployment fact the
// create route reads. That fact has no request body to ride in on, so the
// wrapper that already answers it for creates answers it here; a store with no
// such seam keeps its own team refusal, which is the fail-closed arm.
type profileLocalRestorer interface {
	RestoreAgentProfileVersionLocal(ctx context.Context, c Caller, profileID string, version int, local bool) (AgentProfileView, int, error)
}

// RestoreAgentProfileVersion overrides the wrapped store's team restore for the
// one deployment entitled to admit an `os_user` snapshot. A store that carries
// no such seam keeps its own answer, which is the team refusal — fail closed,
// never fail open.
func (s localProfileStore) RestoreAgentProfileVersion(ctx context.Context, c Caller, profileID string, version int) (AgentProfileView, int, error) {
	if restorer, ok := s.ProfileStore.(profileLocalRestorer); ok {
		return restorer.RestoreAgentProfileVersionLocal(ctx, c, profileID, version, true)
	}
	return s.ProfileStore.RestoreAgentProfileVersion(ctx, c, profileID, version)
}

// Readiness is the datastore view required by GET /api/v1/system/readiness.
// internal/store/postgres implements it; the API package never imports a
// driver, so tests use a fake.
type Readiness interface {
	// Ping reports whether the datastore is reachable.
	Ping(ctx context.Context) error
	// SchemaVersion returns the migration version currently applied.
	SchemaVersion(ctx context.Context) (int64, error)
	// ExpectedSchemaVersion returns the version this binary requires.
	ExpectedSchemaVersion() int64
}

// Server is one stateless API replica. All state lives in PostgreSQL, so any
// request may land on any replica.
type Server struct {
	cfg     Config
	logger  *slog.Logger
	mux     *http.ServeMux
	ready   Readiness
	auth    Authenticator
	ui      fs.FS
	handler http.Handler
	limits  limiters

	// orchestrator resolves ADR-0095 bearer tokens for HandleOrchestrator
	// routes; nil answers 401 on all of them.
	orchestrator OrchestratorResolver
}

// New builds a Server with the system routes registered. ready may be nil
// (readiness then reports not_ready) and ui may be nil (the SPA falls back to
// a "UI not built" notice).
func New(cfg Config, ready Readiness, auth Authenticator, ui fs.FS) *Server {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	cfg = withSecurityEnvDefaults(cfg)
	s := &Server{cfg: cfg, logger: log, ready: ready, auth: auth, ui: ui}
	s.limits = newLimiters(cfg.Limits)
	s.mux = http.NewServeMux()

	// Unknown API and auth endpoints are problem+json 404s: they must never
	// fall through to the SPA shell.
	notFound := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WriteProblem(w, http.StatusNotFound, "Not Found",
			fmt.Sprintf("no endpoint %s %s", r.Method, r.URL.Path))
	})
	s.mux.Handle("/api/", notFound)
	s.mux.Handle("/api", notFound)
	s.mux.Handle("/auth/", notFound)
	s.mux.Handle("/auth", notFound)

	// Everything else is the single-page app.
	s.mux.Handle("/", newSPA(ui))

	// Liveness and readiness need no session.
	s.Handle("GET /api/v1/system/health", http.HandlerFunc(s.handleHealth))
	s.Handle("GET /api/v1/system/readiness", http.HandlerFunc(s.handleReadiness))

	// Local-profile-only routes: on a team replica this mounts nothing (ADR-0096 L-D5).
	s.mountLocalAgents()

	// The innermost-to-outermost chain: request id, replica, access log, security
	// headers, mux. The local profile's Host guard goes outside all of them but
	// inside recovery, so a refused request is never logged (a rebinding probe is
	// free to send), never gets an id header, and cannot reach a handler that would
	// trust the Host it was given.
	chain := http.Handler(s.requestIDMiddleware(
		s.replicaMiddleware(s.accessLogMiddleware(s.securityHeaders(s.mux)))))
	if cfg.LoopbackPort > 0 {
		chain = restrictLoopback(cfg.LoopbackPort, chain)
	}
	s.handler = s.recoverMiddleware(chain)
	return s
}

// Handle registers a public handler on the internal mux. Patterns use
// net/http.ServeMux method+wildcard syntax, e.g. "GET /api/v1/projects/{projectId}".
func (s *Server) Handle(pattern string, h http.Handler) {
	s.mux.Handle(pattern, h)
}

// HandleAuthed registers a handler that requires a valid session. Mutations
// are additionally CSRF-checked; the method is taken from the pattern prefix
// and, when the pattern names no method, CSRF is still applied (RequireCSRF
// passes safe methods through, so this is defense-in-depth rather than a
// restriction).
func (s *Server) HandleAuthed(pattern string, h http.Handler) {
	if needsCSRF(patternMethod(pattern)) {
		h = RequireCSRF(s.cfg.PublicURL)(h)
	}
	s.Handle(pattern, RequireAuth(s.auth)(h))
}

// ServeHTTP implements http.Handler: the middleware chain in front of the mux.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// patternMethod returns the method prefix of a ServeMux pattern ("" if none).
func patternMethod(pattern string) string {
	i := strings.IndexByte(pattern, ' ')
	if i <= 0 {
		return ""
	}
	return strings.ToUpper(strings.TrimSpace(pattern[:i]))
}

// needsCSRF reports whether a method must carry the CSRF token. Empty means
// "any method", so the guard is installed and decides per request.
func needsCSRF(method string) bool {
	switch method {
	case "", http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}
