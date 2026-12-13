// Package pg starts, health-checks and stops a private PostgreSQL 18 for one
// data directory, so `communication local` can run the real store without the
// user installing or administering a server (docs/goals L-D1).
//
// The server is a managed subprocess of github.com/fergusstrange/
// embedded-postgres/v2, bound to 127.0.0.1 on a port chosen at start, with a
// generated role and database both named "communication". Start returns a
// database URL that the existing postgres.Open / postgres.Migrate accept
// unchanged; nothing else in the tree learns that the database is embedded.
//
// The password we own lives in one 0600 file under Config.SecretsDir and never
// appears in an error message, a log line or argv — see scrub. The library
// writes two more copies of it while it runs: <WorkDir>/embedded-postgres-*/
// pgpass (0600 in a 0700 directory, removed at Close) and
// <WorkDir>/init-password while initdb runs (removed right after). It hands
// the secret to libpq through PGPASSFILE, never argv: the postmaster's argv is
// only -D, -p, -h and two -c settings.
package pg

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres/v2"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// dbName and dbUser are fixed: the local store is single-tenant and the
	// existing migration stream runs as this one role.
	dbName = "communication"
	dbUser = "communication"

	// passwordFile holds the generated role password (0600) inside
	// Config.SecretsDir. It is created once and reused, so a restart can
	// authenticate against the cluster initdb already wrote.
	passwordFile = "pg-password"

	// passwordBytes is the entropy of the generated password, stored
	// base64url-encoded.
	passwordBytes = 32

	// passwordLen is len(base64.RawURLEncoding.EncodeToString) of that many
	// bytes, and the only length validPassword accepts.
	passwordLen = 43

	// passwordAttempts and passwordBackoff bound how long readOrCreatePassword
	// waits for a concurrent start to finish writing the password file.
	passwordAttempts = 4
	passwordBackoff  = 25 * time.Millisecond

	// defaultStartTimeout bounds the first ever start, which downloads a
	// ~40 MB PostgreSQL bundle before initdb.
	defaultStartTimeout = 60 * time.Second

	// pingTimeout bounds the health check that gates Start's return.
	pingTimeout = 10 * time.Second

	// stopTimeout bounds the fast shutdown the library performs.
	stopTimeout = 30 * time.Second

	// redacted replaces the password in every string this package emits.
	redacted = "[redacted]"
)

// Config locates the directories this package may use and bounds its waits.
// All paths are plain strings: the caller owns the data-dir layout and the
// single-instance lock, not this package.
type Config struct {
	// DataDir is the persistent PostgreSQL cluster directory. The library keeps
	// one runtime entry beside it rather than inside it:
	// <DataDir>.embedded-postgres.lock, a 0600 file holding the flock that
	// serialises starts on the cluster. It is created by Start and unlocked (not
	// deleted) by Close, so it persists beside the cluster between runs. A caller
	// that audits directory contents around DataDir must therefore expect it:
	// internal/local's layout puts it at
	// <root>/pg/data.embedded-postgres.lock, next to the cluster.
	DataDir string
	// RuntimeDir is the parent directory the library unpacks binaries into.
	RuntimeDir string
	// CacheDir holds downloaded, verified PostgreSQL installations; point it
	// at a user-cache directory so restarts do not re-download.
	CacheDir string
	// SecretsDir is a 0700 directory for the password file "pg-password"
	// (0600), created once and reused.
	SecretsDir string
	// Logger receives the PostgreSQL server log; nil discards it. The
	// password and the database URL are never written here.
	Logger io.Writer
	// StartTimeout bounds startup; 0 means 60 seconds (the first run on a
	// machine downloads ~40 MB).
	StartTimeout time.Duration
}

// Server is a running embedded PostgreSQL instance. It is safe for concurrent
// use and Stop is idempotent.
type Server struct {
	mu       sync.Mutex
	ep       *embeddedpostgres.EmbeddedPostgres
	password string
	url      string
	port     int
	stopped  bool
}

// Start brings up a private PostgreSQL 18 for cfg.DataDir and returns once it
// answers a pgx ping. It listens on 127.0.0.1 only, on a port chosen by
// listening on port 0 first, with database and role "communication" and a
// password stored under cfg.SecretsDir. If ctx is cancelled the server is shut
// down (the library binds the instance lifetime to it).
//
// A postmaster.pid left by a previous run is removed first when it does not
// belong to a live postmaster serving this data directory; a live one is a
// conflict. Running as root is refused outright rather than dropped to another
// account. Returned errors never contain the password.
func Start(ctx context.Context, cfg Config) (*Server, error) {
	if err := refuseRoot(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return nil, errors.New("local/pg: DataDir is required")
	}
	if strings.TrimSpace(cfg.SecretsDir) == "" {
		return nil, errors.New("local/pg: SecretsDir is required")
	}

	port, err := freePort()
	if err != nil {
		return nil, fmt.Errorf("local/pg: pick port: %w", err)
	}
	password, err := readOrCreatePassword(cfg.SecretsDir, cfg.DataDir)
	if err != nil {
		return nil, err
	}

	if err := removeStalePostmasterPID(cfg.DataDir); err != nil {
		return nil, scrub(err, password)
	}

	libCfg := newLibConfig(cfg, password, port)

	ep := embeddedpostgres.NewDatabase(libCfg)
	if err := ep.StartContext(ctx); err != nil {
		return nil, scrub(fmt.Errorf("local/pg: start postgres: %w", err), password)
	}
	s := &Server{ep: ep, password: password, url: connectionURL(password, port), port: port}
	if err := s.ping(ctx); err != nil {
		// Never leak a started-but-unhealthy server: shut it down and report
		// both failures, password-free.
		return nil, errors.Join(
			scrub(fmt.Errorf("local/pg: ping postgres: %w", err), password),
			s.Stop(),
		)
	}
	return s, nil
}

// newLibConfig builds the library configuration for one start. It lives apart
// from Start so an ungated test can pin the one line that protects the
// caller's writer: the library's Logger must be our scrubWriter, never the
// caller's io.Writer directly. The library redacts its own password from the
// log tail it hands over, so swapping the two keeps every behavioural test
// green while quietly sending the secret to a sink we do not control.
func newLibConfig(cfg Config, password string, port int) embeddedpostgres.Config {
	logger := cfg.Logger
	if logger == nil {
		logger = io.Discard
	}
	startTimeout := cfg.StartTimeout
	if startTimeout <= 0 {
		startTimeout = defaultStartTimeout
	}
	return embeddedpostgres.DefaultConfig().
		Version(embeddedpostgres.V18).
		Port(uint32(port)).
		Database(dbName).
		Username(dbUser).
		Password(password).
		Storage(embeddedpostgres.Storage{
			CacheDir: cfg.CacheDir,
			WorkDir:  cfg.RuntimeDir,
			DataDir:  cfg.DataDir,
		}).
		// Layer our own scrubbing on top of the library's redaction: nothing
		// this package hands to a caller's writer may contain the password.
		Logger(&scrubWriter{w: logger, secrets: []string{password}}).
		StartTimeout(startTimeout).
		StopTimeout(stopTimeout)
}

// URL is postgres://communication:<pw>@127.0.0.1:<port>/communication?
// sslmode=disable. It embeds the generated password: treat it as a secret and
// never log it.
func (s *Server) URL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.url
}

// Port is the TCP port PostgreSQL listens on (loopback only).
func (s *Server) Port() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.port
}

// Stop shuts PostgreSQL down (fast shutdown) and waits for it, then releases
// the library's resources. Calling it twice, or after the server died, is a
// no-op. Errors never contain the password.
func (s *Server) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return nil
	}
	s.stopped = true
	if s.ep == nil {
		return nil
	}
	err := s.ep.Close() // idempotent; writes the redacted log tail to Logger
	// A cancelled lifetime context makes the library shut the instance down
	// asynchronously; Close then finds nothing to do and returns nil, so the
	// outcome of that shutdown — including a postmaster that had to be
	// force-terminated — is only visible through Err. Join it in rather than
	// drop the instance with the failure unsurfaced. When Close itself failed, Err
	// echoes the same failure, so it is only taken when Close was silent.
	if async := s.ep.Err(); async != nil && (err == nil || async.Error() != err.Error()) {
		err = errors.Join(err, async)
	}
	s.ep = nil
	return scrub(err, s.password)
}

// ping opens a pgx pool against URL, verifies the server accepts connections,
// and closes the pool before returning.
func (s *Server) ping(ctx context.Context) error {
	poolCtx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	pool, err := pgxpool.New(poolCtx, s.URL())
	if err != nil {
		return err
	}
	defer pool.Close()
	return pool.Ping(poolCtx)
}

// connectionURL builds the caller-facing DSN. net/url percent-encodes the
// userinfo, so base64url characters need no further escaping.
func connectionURL(password string, port int) string {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(dbUser, password),
		Host:     net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
		Path:     "/" + dbName,
		RawQuery: "sslmode=disable",
	}
	return u.String()
}

// refuseRoot keeps `communication local` from running PostgreSQL as uid 0. The
// library can RunAs a non-root account, but a single-user local command has no
// reason to be root and the ownership bookkeeping is not worth the surface.
func refuseRoot() error {
	if runtime.GOOS == "windows" {
		return nil
	}
	if os.Geteuid() == 0 {
		return errors.New("communication local must not run as root")
	}
	return nil
}

// freePort reserves a loopback TCP port by listening on port 0 and closing
// immediately. The race this leaves is accepted: PostgreSQL binds the port
// microseconds later and a collision surfaces as a start error.
func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("listen 127.0.0.1:0: %w", err)
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || addr.Port <= 0 {
		return 0, errors.New("listen 127.0.0.1:0: no port")
	}
	return addr.Port, nil
}

// readOrCreatePassword returns the cluster password, creating the 0700
// SecretsDir and the 0600 password file on first use. The file is written with
// O_EXCL so two concurrent starts cannot both generate a password and one win
// silently; on that race the file on disk is re-read, and the read is retried
// a bounded number of times because both an absent file (another start had not
// created it yet) and a present-but-empty one (another start created it and is
// still writing it) are transient.
//
// A missing file next to an already initialised cluster is not transient and is
// refused: the library skips initdb for a non-empty DataDir, so generating a
// fresh password here would end in "password authentication failed" with no
// hint at what went wrong.
func readOrCreatePassword(secretsDir, dataDir string) (string, error) {
	if err := os.MkdirAll(secretsDir, 0o700); err != nil {
		return "", scrub(fmt.Errorf("local/pg: create secrets dir: %w", err))
	}
	// MkdirAll applies the umask; insist on 0700 regardless.
	if err := os.Chmod(secretsDir, 0o700); err != nil {
		return "", scrub(fmt.Errorf("local/pg: chmod secrets dir: %w", err))
	}
	path := filepath.Join(secretsDir, passwordFile)
	var staleErr error
	for attempt := 0; attempt < passwordAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * passwordBackoff)
		}
		pw, err := readPasswordFile(path)
		if err == nil {
			return pw, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			// Exists but unusable — empty, truncated or edited. Retry in case a
			// concurrent start is mid-write; never rotate over it, because an
			// existing cluster has the original password baked in by initdb.
			staleErr = err
			continue
		}
		if clusterInitialised(dataDir) {
			return "", scrub(fmt.Errorf("local/pg: the local database password file is missing; restore %s or start with a new --data-dir", path))
		}
		pw, err = generatePassword()
		if err != nil {
			return "", err
		}
		if err := writePasswordFile(path, pw); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", scrub(err, pw)
		}
		return pw, nil
	}
	if staleErr != nil {
		return "", scrub(fmt.Errorf("local/pg: password file unusable after %d attempts: %w", passwordAttempts, staleErr))
	}
	return "", scrub(errors.New("local/pg: password file contention"))
}

// clusterInitialised reports whether dataDir already holds a cluster, using the
// same marker the library checks before deciding to skip initdb. A stat that
// fails for any reason other than "absent" counts as not initialised: the
// library then inspects the directory itself and reports the real problem.
func clusterInitialised(dataDir string) bool {
	_, err := os.Stat(filepath.Join(dataDir, "PG_VERSION"))
	return err == nil
}

// readPasswordFile loads and validates a stored password, then tightens its
// mode back to 0600: mode is otherwise only enforced at creation, and a file
// restored from a backup or a copy can arrive group- or world-readable.
func readPasswordFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", scrub(fmt.Errorf("local/pg: read password: %w", err))
	}
	pw := strings.TrimSpace(string(b))
	if !validPassword(pw) {
		return "", scrub(fmt.Errorf("local/pg: %s is not a valid password file", path))
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return "", scrub(fmt.Errorf("local/pg: chmod password file: %w", err))
	}
	return pw, nil
}

// writePasswordFile creates the password file exclusively with mode 0600.
func writePasswordFile(path, password string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := io.WriteString(f, password+"\n")
	cerr := f.Close()
	if werr != nil {
		return scrub(fmt.Errorf("local/pg: write password: %w", werr), password)
	}
	if cerr != nil {
		return scrub(fmt.Errorf("local/pg: write password: %w", cerr), password)
	}
	return nil
}

// generatePassword returns passwordBytes random bytes, base64url-encoded
// without padding: exactly the 43 characters of [A-Za-z0-9_-] that
// validPassword accepts.
func generatePassword() (string, error) {
	var b [passwordBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", scrub(errors.New("local/pg: generate password"))
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// validPassword reports whether s is a password this package could have
// written: 43 characters of base64url without padding, which is what
// generatePassword emits. Accepting anything looser would let a stored
// password through that this package's scrubbing, and the library's redaction,
// would not recognise in a percent-encoded URL — '+', '/', '=' can be escaped
// in a DSN while the file holds them raw, so a leak through an error message
// would survive both scrubbers. Requiring the generated shape makes scrub and
// redact exact.
func validPassword(s string) bool {
	if len(s) != passwordLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// removeStalePostmasterPID deletes a postmaster.pid that no live postmaster
// serving this data directory owns.
//
// Do not read this guard as unnecessary and delete it: the ordinary crash path
// is already handled by the library. Its supervisor watches an owner pipe, so
// kill -9 of `communication local` makes the supervisor run `pg_ctl stop -m
// fast` and the pid file goes away with the server. What that does not cover is
// the supervisor itself dying — a cgroup kill or OOM kill of the whole process
// tree, a kernel panic, or a power loss leaves a postmaster.pid (and often the
// postmaster) behind, and PostgreSQL then refuses to start on the stale lock.
// This guard is what makes the next Start recover instead of failing forever.
//
// A recorded pid that is alive is only a conflict once it is confirmed to be a
// postmaster serving dataDir: pids are reused, and a same-numbered process of
// another user answers signal 0 with EPERM, which looks alive. Without that
// confirmation such a collision would brick the data directory with no way for
// the user to start it again, so anything else is treated as stale.
func removeStalePostmasterPID(dataDir string) error {
	path := filepath.Join(dataDir, "postmaster.pid")
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return scrub(fmt.Errorf("local/pg: read postmaster.pid: %w", err))
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0]))
	if perr != nil {
		// Unparseable: PostgreSQL could not have used it either.
		pid = 0
	}
	if processAlive(pid) && postmasterServes(pid, dataDir) {
		return scrub(fmt.Errorf("local/pg: refusing to start: postmaster %d is still running (data dir %s)", pid, dataDir))
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return scrub(fmt.Errorf("local/pg: remove stale postmaster.pid: %w", err))
	}
	return nil
}

// postmasterServes reports whether pid is a postmaster serving dataDir, so that
// a reused pid cannot be mistaken for a live cluster (see
// removeStalePostmasterPID). Unreadable processes and command lines that are not
// PostgreSQL for this directory both answer false: a process owned by another
// user cannot be serving dataDir anyway, because the cluster directory is 0700
// and ours, so "cannot read it" means "not ours" rather than "in use". The one
// conservative answer is a platform with neither /proc nor ps (Windows, where
// Process.Signal is unimplemented too), where refusing stays the safe call and
// the user removes postmaster.pid by hand.
func postmasterServes(pid int, dataDir string) bool {
	if pid <= 0 {
		return false
	}
	var raw []byte
	var err error
	switch runtime.GOOS {
	case "linux":
		raw, err = os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	case "darwin":
		// -ww because the command column is otherwise truncated to the terminal
		// width and the -D path is at the far end of it.
		raw, err = exec.Command("ps", "-o", "command=", "-ww", "-p", strconv.Itoa(pid)).Output()
	default:
		return true
	}
	if err != nil {
		// The process vanished, or its command line is not ours to read: not our
		// postmaster, so the lock file is stale.
		return false
	}
	return commandLineServesDataDir(string(raw), dataDir)
}

// commandLineServesDataDir reports whether a postmaster command line names
// PostgreSQL and references dataDir. Substring matching is deliberate: /proc
// separates argv with NUL while `ps` joins it with spaces, so only containment
// is common to both formats. The path is matched both as given and absolute,
// because the library starts PostgreSQL with an absolutised -D.
func commandLineServesDataDir(raw, dataDir string) bool {
	argv0 := raw
	if i := strings.IndexAny(raw, " \x00\n\t"); i >= 0 {
		argv0 = raw[:i]
	}
	if !strings.Contains(filepath.Base(argv0), "postgres") {
		return false
	}
	seen := map[string]bool{}
	for _, dir := range []string{dataDir, filepath.Clean(dataDir)} {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		if strings.Contains(raw, dir) {
			return true
		}
	}
	return false
}

// processAlive reports whether a process with pid exists. Signal 0 performs the
// existence check without delivering anything; EPERM means it exists but
// belongs to another user. On platforms without signalling (Windows, where
// Process.Signal is unimplemented) we assume it is alive, the conservative
// answer: the caller then reports a conflict instead of deleting a live lock
// file. pid <= 0 is never alive.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	if err == nil {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) && errno == syscall.EPERM {
		return true
	}
	return false
}

// scrub returns err with every secret replaced by "[redacted]" in its message,
// keeping the original as the unwrap target so errors.Is/As still work. It is
// the single choke point for the invariant "no error from this package carries
// the password": every error Start can return goes through it.
func scrub(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, s := range secrets {
		if s == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, s, redacted)
	}
	if msg == err.Error() {
		return err
	}
	return &scrubbedError{msg: msg, cause: err}
}

// scrubbedError carries a sanitized message while preserving the cause.
type scrubbedError struct {
	msg   string
	cause error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.cause }

// scrubWriter is an io.Writer that redacts secrets before forwarding. The
// library already redacts its own password from the log tail it hands us, but
// the caller's writer is a sink we do not control, so the package redacts a
// second time rather than trusting it.
type scrubWriter struct {
	w       io.Writer
	secrets []string
}

func (s *scrubWriter) Write(p []byte) (int, error) {
	out := string(p)
	for _, sec := range s.secrets {
		if sec == "" {
			continue
		}
		out = strings.ReplaceAll(out, sec, redacted)
	}
	if _, err := io.WriteString(s.w, out); err != nil {
		return 0, err
	}
	return len(p), nil
}
