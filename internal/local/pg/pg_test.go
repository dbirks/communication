package pg

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/store/postgres"
)

// TestPasswordFileReuse is ungated: it starts no PostgreSQL and proves the
// secrets invariants that must hold even when the lifecycle test is skipped —
// the password file is created once, reused with restrictive permissions, and
// a corrupt file is refused rather than silently rotated.
func TestPasswordFileReuse(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	// An absent cluster directory: the divergence guard must not fire, so the
	// first call is allowed to create the password file.
	dataDir := filepath.Join(t.TempDir(), "pgdata")

	first, err := readOrCreatePassword(dir, dataDir)
	if err != nil {
		t.Fatalf("readOrCreatePassword: %v", err)
	}
	if !validPassword(first) {
		t.Fatalf("generated password %q is not in the accepted form", first)
	}
	raw, err := base64.RawURLEncoding.DecodeString(first)
	if err != nil {
		t.Fatalf("password is not base64url: %v", err)
	}
	if len(raw) != passwordBytes {
		t.Fatalf("password entropy = %d bytes, want %d", len(raw), passwordBytes)
	}

	info, err := os.Stat(filepath.Join(dir, passwordFile))
	if err != nil {
		t.Fatalf("stat password file: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("password file mode = %o, want 600", mode)
	}
	dinfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat secrets dir: %v", err)
	}
	if mode := dinfo.Mode().Perm(); mode != 0o700 {
		t.Errorf("secrets dir mode = %o, want 700", mode)
	}

	second, err := readOrCreatePassword(dir, dataDir)
	if err != nil {
		t.Fatalf("readOrCreatePassword (reuse): %v", err)
	}
	if second != first {
		t.Fatal("password file was regenerated instead of reused")
	}

	// A truncated/rotated file is refused: initdb already baked the original
	// password into the cluster, so silently replacing it would brick Start.
	if err := os.WriteFile(filepath.Join(dir, passwordFile), []byte("short\n"), 0o600); err != nil {
		t.Fatalf("write corrupt password: %v", err)
	}
	if _, err := readOrCreatePassword(dir, dataDir); err == nil {
		t.Error("want error for a corrupt password file, got nil")
	}
}

// TestReadOrCreatePasswordTightensMode covers finding 10: mode is enforced at
// creation only, so a file restored from a backup at 0644 must be chmodded back
// to 0600 on the next read rather than used world-readable.
func TestReadOrCreatePasswordTightensMode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	pw, err := readOrCreatePassword(dir, filepath.Join(t.TempDir(), "pgdata"))
	if err != nil {
		t.Fatalf("readOrCreatePassword: %v", err)
	}
	path := filepath.Join(dir, passwordFile)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("loosen mode: %v", err)
	}
	got, err := readOrCreatePassword(dir, filepath.Join(t.TempDir(), "pgdata"))
	if err != nil {
		t.Fatalf("readOrCreatePassword after restore: %v", err)
	}
	if got != pw {
		t.Error("password changed when only its mode did")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("restored password file mode = %o, want 600", mode)
	}
}

// TestReadOrCreatePasswordRetriesPartialFile covers finding 3: the O_EXCL winner
// creates the file before writing it, so a concurrent start can observe it
// present but empty. That window must be retried, not turned into a hard
// failure — while a file that stays invalid must still fail.
func TestReadOrCreatePasswordRetriesPartialFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	path := filepath.Join(dir, passwordFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("write empty password file: %v", err)
	}

	// A third party finishes the write shortly after: the retry must see it.
	want, err := generatePassword()
	if err != nil {
		t.Fatalf("generatePassword: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		time.Sleep(30 * time.Millisecond)
		done <- os.WriteFile(path, []byte(want+"\n"), 0o600)
	}()
	got, err := readOrCreatePassword(dir, filepath.Join(t.TempDir(), "pgdata"))
	if werr := <-done; werr != nil {
		t.Fatalf("finish the concurrent write: %v", werr)
	}
	if err != nil {
		t.Fatalf("readOrCreatePassword over a partial file: %v", err)
	}
	if got != want {
		t.Errorf("password = %q, want the one the other writer created", got)
	}

	// Still invalid after the retries: a bounded failure that never rotates the
	// password out from under an existing cluster.
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("write empty password file: %v", err)
	}
	if _, err := readOrCreatePassword(dir, filepath.Join(t.TempDir(), "pgdata")); err == nil {
		t.Error("want error for a password file that stays empty, got nil")
	} else if !strings.Contains(err.Error(), "not a valid password file") {
		t.Errorf("error should name the invalid file: %v", err)
	}
}

// TestReadOrCreatePasswordRefusesDeletedPassword covers finding 4: with the
// cluster initialised and pg-password gone, the library skips initdb and Start
// dies on a raw "password authentication failed". The divergence is detected up
// front and says what to do about it.
func TestReadOrCreatePasswordRefusesDeletedPassword(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	dataDir := filepath.Join(t.TempDir(), "pgdata")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir cluster: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "PG_VERSION"), []byte("18\n"), 0o600); err != nil {
		t.Fatalf("write PG_VERSION: %v", err)
	}
	_, err := readOrCreatePassword(dir, dataDir)
	if err == nil {
		t.Fatal("want refusal when the password file is missing but the cluster exists")
	}
	want := fmt.Sprintf("the local database password file is missing; restore %s or start with a new --data-dir",
		filepath.Join(dir, passwordFile))
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want it to contain %q", err, want)
	}
	// The refusal must not have created a password file: that would destroy the
	// recovery path it just told the user about.
	if _, err := os.Stat(filepath.Join(dir, passwordFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("refusal created %s: %v", passwordFile, err)
	}

	// An absent or empty cluster directory is not an initialised one.
	if _, err := readOrCreatePassword(dir, filepath.Join(t.TempDir(), "empty")); err != nil {
		t.Errorf("fresh start over an absent cluster: %v", err)
	}
}

// TestValidPasswordAcceptsOnlyGeneratedForm covers finding 9: '+', '/' and '='
// passed the old loose check but appear percent-encoded in a connection URL, so
// neither our scrub nor the library's redact would match them there.
func TestValidPasswordAcceptsOnlyGeneratedForm(t *testing.T) {
	good, err := generatePassword()
	if err != nil {
		t.Fatalf("generatePassword: %v", err)
	}
	if !validPassword(good) {
		t.Errorf("generated password %q rejected", good)
	}
	for _, bad := range []string{
		"", "short", strings.Repeat("a", 42), strings.Repeat("a", 44),
		strings.Repeat("a", 41) + "=", strings.Repeat("a", 40) + "+/a",
		strings.Repeat("a", 43) + "\n",
		strings.Repeat("a", 21) + ":" + strings.Repeat("b", 21),
		strings.Repeat("a", 20) + " " + strings.Repeat("b", 22),
	} {
		if validPassword(bad) {
			t.Errorf("validPassword(%q) = true, want false", bad)
		}
	}
	// Every bit pattern that would emit '+' or '/' padded out still lands in the
	// accepted alphabet: base64url, unpadded, 43 chars.
	var b [passwordBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("rand: %v", err)
	}
	b[0], b[1], b[2] = 0xff, 0xff, 0xff
	enc := base64.RawURLEncoding.EncodeToString(b[:])
	if len(enc) != passwordLen || strings.ContainsAny(enc, "+=") {
		t.Errorf("base64url of 32 bytes = %q, want %d chars without + or =", enc, passwordLen)
	}
	if !validPassword(enc) {
		t.Errorf("validPassword(%q) = false, want true", enc)
	}
}

// TestNewLibConfigScrubsTheLibraryLog covers finding 5: the library redacts its
// own password, so replacing Logger(logw) with Logger(logger) changes almost
// nothing observable and every behavioural test stays green. This guard needs no
// server: it reads the writer the built config actually carries.
func TestNewLibConfigScrubsTheLibraryLog(t *testing.T) {
	const pw = "aB3-_cD4efG5hiJ6klM7noP8qrS9tuV0wxY1zA2bCdE"
	if !validPassword(pw) {
		t.Fatalf("test password %q is not in the accepted form", pw)
	}
	var buf strings.Builder
	libCfg := newLibConfig(Config{Logger: &buf, DataDir: "data", RuntimeDir: "run", CacheDir: "cache"}, pw, 4321)

	field := reflect.ValueOf(&libCfg).Elem().FieldByName("logger")
	if field.Kind() != reflect.Interface || field.IsNil() {
		t.Fatalf("library config logger is %#v, want a non-nil writer", field)
	}
	if got, want := field.Elem().Type(), reflect.TypeOf(&scrubWriter{}); got != want {
		t.Fatalf("library config logger holds %s, want %s: the caller's writer must"+
			" never reach the library unwrapped, because the library writes the server"+
			" log tail to it", got, want)
	}

	// A nil cfg.Logger still gets a scrubbing writer rather than nil.
	bare := newLibConfig(Config{}, pw, 1)
	bf := reflect.ValueOf(&bare).Elem().FieldByName("logger")
	if bf.Kind() != reflect.Interface || bf.IsNil() || bf.Elem().Type() != reflect.TypeOf(&scrubWriter{}) {
		t.Errorf("library config logger for a nil Config.Logger is %#v, want a *scrubWriter", bf)
	}
	var _ io.Writer = &scrubWriter{}
}

// TestScrubNeverLeaksPassword covers the error- and log-scrubbing helpers.
func TestScrubNeverLeaksPassword(t *testing.T) {
	const secret = "sEcReT-baSe64url-tokEn-0123456789abcdef"
	wrapped := fmt.Errorf("dial postgres: %w",
		errors.New("failed to connect to `user=communication password="+secret+"`: password authentication failed"))

	scrubbed := scrub(wrapped, secret)
	if strings.Contains(scrubbed.Error(), secret) {
		t.Fatalf("scrubbed error still contains the password: %v", scrubbed)
	}
	if !strings.Contains(scrubbed.Error(), redacted) {
		t.Errorf("scrubbed error lost the placeholder: %v", scrubbed)
	}
	if !errors.Is(scrubbed, wrapped) {
		t.Error("scrub must preserve the unwrap chain")
	}
	if scrub(nil, secret) != nil {
		t.Error("scrub(nil) must stay nil")
	}
	// An error that never mentioned the secret is returned untouched.
	plain := errors.New("context deadline exceeded")
	if scrub(plain, secret) != plain {
		t.Error("scrub must not wrap an error without the secret")
	}

	var buf strings.Builder
	w := &scrubWriter{w: &buf, secrets: []string{secret}}
	line := "FATAL: password authentication failed for user \"communication\" (password " + secret + ")\n"
	if n, err := w.Write([]byte(line)); err != nil || n != len(line) {
		t.Fatalf("scrubWriter.Write = %d, %v", n, err)
	}
	if strings.Contains(buf.String(), secret) {
		t.Fatalf("scrubWriter leaked the password: %q", buf.String())
	}
	if !strings.Contains(buf.String(), redacted) || !strings.Contains(buf.String(), "authentication failed") {
		t.Errorf("scrubWriter mangled the log line: %q", buf.String())
	}

	// The URL this package hands out is the one string that must contain the
	// password; the error scrubber is what keeps every other string clean.
	want := "postgres://communication:" + secret + "@127.0.0.1:4321/communication?sslmode=disable"
	if got := connectionURL(secret, 4321); got != want {
		t.Errorf("connectionURL() = %q, want %q", got, want)
	}
}

// TestRemoveStalePostmasterPID covers crash recovery without starting a server:
// a pid that is not a live postmaster serving this data directory is removed —
// including one that is alive, which is the PID-reuse case that would otherwise
// brick the data dir forever — while the command line confirmation itself is
// checked against both formats it has to parse.
func TestRemoveStalePostmasterPID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "postmaster.pid")

	// Our own pid is certainly alive but is not a postmaster serving dir, so it
	// must be treated as reuse and the file must go: refusing here would leave
	// the user with no recoverable path.
	if err := os.WriteFile(path, []byte(fmt.Sprintf("%d\n%s\n", os.Getpid(), dir)), 0o600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}
	if err := removeStalePostmasterPID(dir); err != nil {
		t.Fatalf("removeStalePostmasterPID (live, unrelated pid): %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("postmaster.pid held by a non-postgres pid survived: %v", err)
	}
	if postmasterServes(os.Getpid(), dir) {
		t.Error("postmasterServes accepted this test binary as a postmaster")
	}

	if err := os.WriteFile(path, []byte(fmt.Sprintf("%d\n%s\n", deadPID(t), dir)), 0o600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}
	if err := removeStalePostmasterPID(dir); err != nil {
		t.Fatalf("removeStalePostmasterPID: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale postmaster.pid still present: %v", err)
	}

	// Garbage content is removed too, and a missing file is not an error.
	if err := os.WriteFile(path, []byte("not-a-pid\n"), 0o600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}
	if err := removeStalePostmasterPID(dir); err != nil {
		t.Fatalf("removeStalePostmasterPID (garbage): %v", err)
	}
	if err := removeStalePostmasterPID(dir); err != nil {
		t.Fatalf("removeStalePostmasterPID (absent): %v", err)
	}
}

// TestCommandLineServesDataDir pins the one check that turns "pid is alive" into
// "cluster is in use": it has to parse the NUL-separated /proc form and the
// space-joined `ps` form, and it must not accept a postgres serving somewhere
// else, or an unrelated process that merely mentions a path.
func TestCommandLineServesDataDir(t *testing.T) {
	dir := "/home/u/.communication/local/pg/data"
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	ok := []string{
		// Linux /proc/<pid>/cmdline, NUL-separated; the library passes -D an
		// absolutised path.
		"/usr/lib/postgresql/18/bin/postgres\x00-D\x00" + abs + "\x00-p\x005432\x00",
		// macOS `ps -o command=` output, space-joined.
		"/usr/local/bin/postgres -D " + abs + " -p 5432 -h 127.0.0.1",
		// Relative -D is compared against the path as the caller configured it.
		"postgres\x00-D\x00" + dir,
	}
	for _, raw := range ok {
		if !commandLineServesDataDir(raw, dir) {
			t.Errorf("commandLineServesDataDir rejected a postmaster for the data dir: %q", raw)
		}
	}
	bad := []string{
		"", "\x00",
		// Alive, but a reused pid belonging to something else.
		"/bin/bash\x00--login\x00" + abs,
		// PostgreSQL, but a different cluster: nothing here is ours.
		"/usr/lib/postgresql/18/bin/postgres\x00-D\x00/var/lib/pgsql/18/data\x00",
		// The data dir only appears as an unrelated argument.
		"nginx\x00-c\x00" + abs,
		// A child backend is not the postmaster that owns the lock file.
		"postgres:\x00communication\x00u\x00127.0.0.1(45678)\x00idle\x00",
	}
	for _, raw := range bad {
		if commandLineServesDataDir(raw, dir) {
			t.Errorf("commandLineServesDataDir accepted a non-postmaster command line: %q", raw)
		}
	}
}

// TestRefuseRoot documents the root policy: a root caller is refused with the
// product message, an ordinary caller passes.
func TestRefuseRoot(t *testing.T) {
	err := refuseRoot()
	if os.Geteuid() == 0 {
		if err == nil || err.Error() != "communication local must not run as root" {
			t.Fatalf("refuseRoot as uid 0 = %v", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("refuseRoot as uid %d = %v", os.Geteuid(), err)
	}
}

// TestStartConfigValidation checks the cheap guards run before anything is
// downloaded or started.
func TestStartConfigValidation(t *testing.T) {
	if _, err := Start(context.Background(), Config{SecretsDir: t.TempDir()}); err == nil {
		t.Error("want error for an empty DataDir, got nil")
	} else if strings.Contains(err.Error(), "password") {
		t.Errorf("error names a password: %v", err)
	}
	if _, err := Start(context.Background(), Config{DataDir: t.TempDir()}); err == nil {
		t.Error("want error for an empty SecretsDir, got nil")
	}
}

// TestLifecycleRunsEmbeddedPostgreSQL starts a real PostgreSQL 18, migrates it
// with the production migration stream, restarts it and checks the data
// survived. It is gated by COMMUNICATION_TEST_EMBEDDED_PG=1 because the first
// run downloads a ~40 MB PostgreSQL bundle.
func TestLifecycleRunsEmbeddedPostgreSQL(t *testing.T) {
	if os.Getenv("COMMUNICATION_TEST_EMBEDDED_PG") != "1" {
		t.Skip("set COMMUNICATION_TEST_EMBEDDED_PG=1 to run: downloads a ~40 MB PostgreSQL bundle on first use")
	}
	ctx := context.Background()
	base := scratchDir(t)
	// The bundle cache under base/cache is kept (re-downloading 40 MB per run
	// is exactly what a cache is for); everything under base/run is removed at
	// cleanup, so the cluster (≈47 MB) never lands in /tmp.
	cacheDir := filepath.Join(base, "cache")
	runtimeDir := filepath.Join(base, "run")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		t.Fatalf("create runtime dir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(runtimeDir); err != nil {
			t.Errorf("remove runtime dir: %v", err)
		}
	})

	cfg := Config{
		DataDir:    filepath.Join(runtimeDir, "pgdata"),
		RuntimeDir: runtimeDir,
		CacheDir:   cacheDir,
		SecretsDir: filepath.Join(runtimeDir, "secrets"),
		Logger:     os.Stderr,
	}

	started := time.Now()
	srv, err := Start(ctx, cfg)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Logf("cold start took %s on port %d", time.Since(started).Round(time.Millisecond), srv.Port())
	if srv.Port() <= 0 || srv.Port() > 65535 {
		t.Errorf("Port() = %d", srv.Port())
	}
	u := srv.URL()
	if !strings.HasPrefix(u, "postgres://communication:") {
		t.Errorf("URL() = %q, want postgres://communication:<pw>@127.0.0.1:<port>/communication", u)
	}
	if !strings.Contains(u, "@127.0.0.1:"+strconv.Itoa(srv.Port())+"/communication?sslmode=disable") {
		t.Errorf("URL() = %q, want the loopback endpoint with sslmode=disable", u)
	}

	// The URL must work unchanged through the production seam.
	pool, err := postgres.Open(ctx, srv.URL())
	if err != nil {
		t.Fatalf("postgres.Open: %v", err)
	}
	if err := postgres.Migrate(ctx, srv.URL()); err != nil {
		pool.Close()
		t.Fatalf("postgres.Migrate: %v", err)
	}
	version, err := postgres.SchemaVersion(ctx, srv.URL())
	if err != nil {
		pool.Close()
		t.Fatalf("postgres.SchemaVersion: %v", err)
	}
	if want := postgres.ExpectedSchemaVersion(); version != want {
		t.Errorf("schema version after migrate = %d, want expected %d", version, want)
	}
	t.Logf("migrated to schema version %d (expected %d)", version, postgres.ExpectedSchemaVersion())

	var serverVersion string
	if err := pool.QueryRow(ctx, "select version()").Scan(&serverVersion); err != nil {
		pool.Close()
		t.Fatalf("select version(): %v", err)
	}
	if !strings.Contains(serverVersion, "PostgreSQL 18") {
		t.Errorf("server version = %q, want PostgreSQL 18", serverVersion)
	}
	var listen string
	if err := pool.QueryRow(ctx, "show listen_addresses").Scan(&listen); err != nil {
		pool.Close()
		t.Fatalf("show listen_addresses: %v", err)
	}
	if listen != "127.0.0.1" {
		t.Errorf("listen_addresses = %q, want 127.0.0.1", listen)
	}

	// The library's serialising lock lives beside the cluster, not inside it —
	// the runtime sibling Config.DataDir's documentation discloses to the
	// data-dir owner. Its name is derived from the directory, so it must be
	// exactly this file.
	lockPath := cfg.DataDir + ".embedded-postgres.lock"
	if _, err := os.Stat(lockPath); err != nil {
		t.Errorf("while running, expected the library's lock at %s: %v", lockPath, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, filepath.Base(lockPath))); err == nil {
		t.Errorf("the lock file landed inside the cluster at %s, contradicting Config.DataDir's documentation", cfg.DataDir)
	}

	// The confirmation that gates a crash-recovery refusal, checked against a
	// real postmaster rather than a synthetic command line.
	running, err := os.ReadFile(filepath.Join(cfg.DataDir, "postmaster.pid"))
	if err != nil {
		t.Fatalf("read postmaster.pid while running: %v", err)
	}
	runningPID, perr := strconv.Atoi(strings.TrimSpace(strings.SplitN(string(running), "\n", 2)[0]))
	if perr != nil {
		t.Fatalf("postmaster.pid while running is %q", running)
	}
	if !postmasterServes(runningPID, cfg.DataDir) {
		t.Errorf("postmasterServes(%d, %q) = false for a live postmaster that owns this cluster", runningPID, cfg.DataDir)
	}
	// The same live pid recorded for a different data directory is PID reuse as
	// far as this directory is concerned, so it must be cleared, not refused.
	other := filepath.Join(runtimeDir, "other-data")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatalf("mkdir other: %v", err)
	}
	if err := os.WriteFile(filepath.Join(other, "postmaster.pid"), running, 0o600); err != nil {
		t.Fatalf("write other pid file: %v", err)
	}
	if err := removeStalePostmasterPID(other); err != nil {
		t.Errorf("a live postmaster for another data dir refused this one: %v", err)
	}
	if _, err := os.Stat(filepath.Join(other, "postmaster.pid")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale pid file in %s survived: %v", other, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "postmaster.pid")); err != nil {
		t.Errorf("clearing a foreign pid file disturbed the live cluster: %v", err)
	}
	if _, err := pool.Exec(ctx, "create table l1_pg_persist (id bigint primary key, note text)"); err != nil {
		pool.Close()
		t.Fatalf("create table: %v", err)
	}
	if _, err := pool.Exec(ctx, "insert into l1_pg_persist values (1, 'kept')"); err != nil {
		pool.Close()
		t.Fatalf("insert: %v", err)
	}
	pool.Close()

	stopped := time.Now()
	if err := srv.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	t.Logf("stop took %s", time.Since(stopped).Round(time.Millisecond))
	if err := srv.Stop(); err != nil {
		t.Errorf("second Stop: %v", err)
	}

	// A postmaster.pid left by a previous run whose supervisor died too (cgroup
	// or OOM kill, power loss) must not block the restart: Start clears it and
	// comes back against the same cluster with the same credentials. A plain
	// kill -9 of `communication local` does not leave one — see
	// removeStalePostmasterPID — but this is the same file and the same path.
	pidPath := filepath.Join(cfg.DataDir, "postmaster.pid")
	stale := deadPID(t)
	if err := os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n%s\n", stale, cfg.DataDir)), 0o600); err != nil {
		t.Fatalf("write stale pid file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "PG_VERSION")); err != nil {
		t.Fatalf("cluster was not initialised in DataDir: %v", err)
	}

	started = time.Now()
	srv2, err := Start(ctx, cfg)
	if err != nil {
		t.Fatalf("restart over a stale postmaster.pid: %v", err)
	}
	defer func() {
		if err := srv2.Stop(); err != nil {
			t.Errorf("Stop after restart: %v", err)
		}
	}()
	t.Logf("warm restart took %s", time.Since(started).Round(time.Millisecond))
	// The restarted postmaster writes its own pid file; what must be gone is
	// the stale entry (a running postmaster now owns the cluster again).
	b, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("read postmaster.pid after restart: %v", err)
	}
	livePID, perr := strconv.Atoi(strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0]))
	if perr != nil {
		t.Fatalf("postmaster.pid after restart is %q", b)
	}
	if livePID == stale {
		t.Errorf("postmaster.pid still holds the stale pid %d after restart", stale)
	}
	if !processAlive(livePID) {
		t.Errorf("postmaster.pid after restart names a dead pid %d", livePID)
	}
	if got := srv2.Port(); got == 0 {
		t.Errorf("Port() after restart = %d", got)
	}

	pool2, err := postgres.Open(ctx, srv2.URL())
	if err != nil {
		t.Fatalf("postgres.Open after restart: %v", err)
	}
	defer pool2.Close()
	var note string
	if err := pool2.QueryRow(ctx, "select note from l1_pg_persist where id = 1").Scan(&note); err != nil {
		t.Fatalf("data did not survive restart: %v", err)
	}
	if note != "kept" {
		t.Errorf("note = %q, want kept", note)
	}
	// The migration stream must report the same version against the existing
	// cluster: no second initdb, no re-run surprises.
	if err := postgres.Migrate(ctx, srv2.URL()); err != nil {
		t.Fatalf("Migrate after restart: %v", err)
	}
	restartVersion, err := postgres.SchemaVersion(ctx, srv2.URL())
	if err != nil {
		t.Fatalf("SchemaVersion after restart: %v", err)
	}
	if restartVersion != version {
		t.Errorf("schema version after restart = %d, want %d", restartVersion, version)
	}

	// The password file must be the only thing in SecretsDir, and it must be
	// the same credentials the cluster was initialised with (the restart just
	// authenticated with it).
	entries, err := os.ReadDir(cfg.SecretsDir)
	if err != nil {
		t.Fatalf("read secrets dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != passwordFile {
		t.Errorf("secrets dir contains %v, want only %s", entries, passwordFile)
	}

	// Give the cluster back before the lifetime-context case below: one cluster
	// may have one postmaster, and Start now refuses a live one it confirms.
	if err := srv2.Stop(); err != nil {
		t.Errorf("Stop after restart: %v", err)
	}

	// Cancelling the lifetime context shuts the instance down asynchronously,
	// after which Close has nothing left to do and reports nothing. Stop must
	// still surface what that shutdown achieved (finding 6), and a clean one
	// must report nil while leaving no cluster lock behind.
	lifeCtx, cancelLife := context.WithCancel(ctx)
	srv3, err := Start(lifeCtx, cfg)
	if err != nil {
		t.Fatalf("Start with a cancellable lifetime context: %v", err)
	}
	cancelLife()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(cfg.DataDir, "postmaster.pid")); errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "postmaster.pid")); err == nil {
		t.Error("cancelling the lifetime context left postmaster.pid in place")
	}
	if err := srv3.Stop(); err != nil {
		t.Errorf("Stop after a cancelled lifetime context = %v, want nil (a failed cleanup must be reported, a clean one must not)", err)
	}
	// The flock is what Close releases; the lock file itself persists, which is
	// what Config.DataDir's documentation promises the data-dir owner.
	if _, err := os.Stat(cfg.DataDir + ".embedded-postgres.lock"); err != nil {
		t.Logf("library lock file %s: %v", cfg.DataDir+".embedded-postgres.lock", err)
	}
}

// deadPID returns a pid that is certainly not in use on this host.
func deadPID(t *testing.T) int {
	t.Helper()
	for _, cand := range []int{4194302, 4194301, 4000000, 3000000, 2000000, 999999, 65535} {
		if cand > os.Getpid() && !processAlive(cand) {
			return cand
		}
	}
	t.Skip("no provably dead pid available on this host")
	return 0
}

// embeddedPGScratchBase is the scratch base for the gated tests, per test name.
// COMMUNICATION_TEST_EMBEDDED_PG_CACHE overrides it — CI points it at a
// directory an actions/cache step warms, so the ~40 MB PostgreSQL bundle is
// fetched once per cache key instead of once per run. The default is the pi-orch
// scratch path, so a local run is unchanged. The override must stay outside the
// temp tree like the default is: it doubles as the ancestor of the L1 command
// test's data dir, and internal/artifacts refuses an artifact root under /tmp
// (RejectTempRoot, ADR-0019 P9). It is a base directory, never a data dir: each
// gated test gets its own subdirectory under it.
func embeddedPGScratchBase(t *testing.T, name string) string {
	t.Helper()
	if base := strings.TrimSpace(os.Getenv("COMMUNICATION_TEST_EMBEDDED_PG_CACHE")); base != "" {
		if !filepath.IsAbs(base) {
			t.Fatalf("COMMUNICATION_TEST_EMBEDDED_PG_CACHE=%q is not an absolute path", base)
		}
		return filepath.Join(base, name)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home directory for the scratch cache: %v", err)
	}
	return filepath.Join(home, ".cache", "pi-orch", "communication", "scratch", name)
}

// scratchDir is the gated test's scratch base, outside /tmp (shared per-user
// quota). The PostgreSQL bundle cache under it is deliberately left behind.
func scratchDir(t *testing.T) string {
	t.Helper()
	dir := embeddedPGScratchBase(t, "l1-pg")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create scratch dir: %v", err)
	}
	return dir
}
