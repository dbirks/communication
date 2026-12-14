package main

// "communication local" is the local profile of ADR-0096: one command, one
// binary, no Docker, no PostgreSQL to install, no account, no sandbox to
// require. It brings up an embedded PostgreSQL 18 for the user's own data
// directory, migrates it, seeds the one principal and the one project, then runs
// the same serve + worker pair `communication dev` runs — configured with the
// table of r-l1-compose § 1 applied to this process's environment and restored
// afterwards, and with the identity configuration of ADR-0096 L-D4, which
// auth.ConfigFromEnv can never produce.
//
// Nothing here is a second product: the HTTP API, the store, the adapters and
// the shutdown semantics are production's. What is local is where the bytes
// live, who may talk to the listener (loopback only, Host-guarded), and how a
// browser gets a session — a one-use launch secret, printed once on stdout.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dbirks/communication/internal/api"
	"github.com/dbirks/communication/internal/api/auth"
	"github.com/dbirks/communication/internal/artifacts"
	"github.com/dbirks/communication/internal/local"
	"github.com/dbirks/communication/internal/local/pg"
	"github.com/dbirks/communication/internal/store/postgres"
)

const localUsage = `usage: communication local [--data-dir DIR] [--force] [--port N] [--no-open] [folder ...]

runs the whole product on this machine: an embedded PostgreSQL, one API replica
and one worker, in one process, on 127.0.0.1. The first run downloads the
PostgreSQL bundle, so that one run needs network.

  --data-dir DIR   where the installation lives (default: the platform user
                   data directory: $XDG_DATA_HOME/communication on Linux,
                   ~/Library/Application Support/Communication on macOS)
  --force          adopt a non-empty DIR that carries no Communication marker
  --port N         UI/API port (default: 0 = a free port chosen by the OS)
  --no-open        do not open the sign-in URL in a browser
  folder ...       folders to work in. Each one is bound IN PLACE to the Local
                   project (no clone, nothing uploaded, and Communication never
                   runs commit/push/stash/reset/clean against it) and needs the
                   execution policy "Runs as your OS user", which is what
                   binding a folder records. Re-running the command with the
                   same folders reuses the bindings it already made. Folders are
                   bound by the invocation that starts the instance: a second
                   invocation against a running one prints a fresh link and
                   refuses the folder arguments rather than dropping them.

The command refuses to run as root (ADR-0096 § 1.11). It prints the sign-in URL
once, on stdout only: it is a one-use login link. Run the command again against
the same data dir to get a fresh link from the instance that is already running.
Ctrl-C stops everything — both components, then PostgreSQL — and leaves no child
process behind.
`

// The local profile's identity constants (ADR-0096 L-D4, r-l1-auth § 3). They
// are fixed, not configurable: one install is one person, and the
// (issuer, subject) pair below is the idempotence key the existing OIDC upsert
// stores every principal under.
const (
	localSubject     = "local"
	localIssuer      = "local://communication"
	localDisplayName = "Local user"
	localProjectName = "Local"
	localProjectSlug = "local"
	localProjectDesc = "Your local workspace"

	localWorkerName  = "local"
	localReplicaName = "local"
	defaultGitName   = "Communication Local"
	defaultGitEmail  = "local@localhost"

	// localRunFile records the port of a live instance; localMintFile holds the
	// bearer token that lets a second invocation ask that instance for a fresh
	// sign-in link. Both are 0600 files under Secrets, both are this instance's
	// alone, and both are removed on shutdown.
	localRunFile  = "local-run.json"
	localMintFile = "mint-token"

	// localKeyringKey is the keyring's first generation, named the way the lab's
	// keyring-init job names it (secrets.LoadKeyring's master-key-vN rule).
	localKeyringKey = "master-key-v1"

	// localPGStartTimeout bounds the very first start of the cluster, which
	// downloads and unpacks a ~40 MB PostgreSQL bundle before initdb. Measured
	// cold on the research host: 15 s (ADR-0096 § 1.7); five minutes is a slow
	// network, not a hung machine.
	localPGStartTimeout = 5 * time.Minute

	// localReadyTimeout bounds the wait for the API's readiness — which includes
	// the first-ever start of the cluster: initdb plus the whole migration set
	// (44 migrations and one goose row at the time of writing).
	localReadyTimeout = 120 * time.Second

	// localAlreadyWait bounds how long a second invocation waits for the instance
	// that holds the lock but has not finished coming up. Its run file is written
	// only after initdb and every migration — 15.2 s cold on the research host
	// (ADR-0096 § 1.7) — so exiting 1 at t≈0.8 s with "stop it and start again"
	// blames an instance for the one thing it was asked to do.
	localAlreadyWait = 120 * time.Second

	// localDrainTimeout bounds how long shutdown waits for a component that
	// should already be leaving: serve and worker each drain within their own
	// budgets, and past this the parent exits regardless.
	localDrainTimeout = 60 * time.Second
)

// localOptions is the parsed command line.
type localOptions struct {
	dataDir string
	port    int
	force   bool
	noOpen  bool
	folders []string
}

// localGitID is the commit identity the worker needs the moment a profile grants
// commits (worker.go warns about its absence; no mode invents one silently).
type localGitID struct{ name, email string }

// localDeps is runLocal's injection seam: the things a unit test must not do
// (check the uid, launch a browser, read the operator's git config) and the two
// endpoints it may have to point somewhere else.
type localDeps struct {
	geteuid     func() int
	openBrowser func(ctx context.Context, url string) error
	gitIdentity func() localGitID
	client      *http.Client
	mintURL     func(port int) string
	readyURL    func(port int) string
	// alreadyWait bounds the second invocation's wait for a starting instance; zero
	// means localAlreadyWait. A unit test shortens it rather than sleeping two
	// minutes for the same assertion.
	alreadyWait time.Duration
	// bindFolders is the folder-binding step. It is a seam for one reason: binding
	// needs the database this command embeds, so it is the only startup step a unit
	// test cannot otherwise reach. The production value is bindLocalFolders.
	bindFolders func(ctx context.Context, databaseURL string, folders []localFolder, dataDir string, out io.Writer) error
}

func (d localDeps) withDefaults() localDeps {
	if d.geteuid == nil {
		d.geteuid = os.Geteuid
	}
	if d.openBrowser == nil {
		d.openBrowser = localOpenBrowser
	}
	if d.gitIdentity == nil {
		d.gitIdentity = discoverLocalGitIdentity
	}
	if d.client == nil {
		d.client = &http.Client{Timeout: 10 * time.Second}
	}
	if d.mintURL == nil {
		d.mintURL = func(port int) string {
			return fmt.Sprintf("http://127.0.0.1:%d/auth/local/mint", port)
		}
	}
	if d.readyURL == nil {
		d.readyURL = func(port int) string {
			return fmt.Sprintf("http://127.0.0.1:%d/api/v1/system/readiness", port)
		}
	}
	if d.alreadyWait == 0 {
		d.alreadyWait = localAlreadyWait
	}
	if d.bindFolders == nil {
		d.bindFolders = bindLocalFolders
	}
	return d
}

// runLocal implements the "local" mode. Exit codes follow the rest of the
// binary: 0 clean, 2 a configuration refusal, 1 a runtime failure.
func runLocal(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runLocalWith(ctx, args, stdout, stderr, localDeps{})
}

func runLocalWith(ctx context.Context, args []string, stdout, stderr io.Writer, deps localDeps) int {
	deps = deps.withDefaults()

	opts, err := parseLocalArgs(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, localUsage)
			return 0
		}
		fmt.Fprintln(stderr, err)
		fmt.Fprint(stderr, localUsage)
		return 2
	}
	// ADR-0096 § 1.11: refuse to run as root rather than drop privileges with the
	// library's RunAs. A root-run local agent would see every user's files with no
	// boundary at all, and nothing else about the invocation matters if uid 0
	// typed it — which is why this is the first statement after the flags.
	if deps.geteuid() == 0 {
		fmt.Fprintln(stderr, "communication local must not run as root")
		return 2
	}

	// The layout resolves before the folders are checked, because the data dir is
	// one of the refusals a folder is checked against and only the layout knows it.
	// Resolve performs no write — it composes paths and refuses `/` and the home
	// directory — so a bad folder is still a refusal that touched nothing, which is
	// what TestRunLocalRefusesABadFolderBeforeTouchingAnything holds open.
	layout, err := local.Resolve(opts.dataDir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	// A data dir under the system temp tree is an argument refusal, and it is read
	// as one before anything boots — see refuseTempDataDir.
	if err := refuseTempDataDir(layout); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	folders, err := checkFolders(opts.folders, layout.Root)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	layout.Force = opts.force
	if err := layout.Prepare(); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	runFile := filepath.Join(layout.Secrets, localRunFile)
	mintFile := filepath.Join(layout.Secrets, localMintFile)

	release, err := layout.Lock()
	if err != nil {
		if errors.Is(err, local.ErrAlreadyRunning) {
			return localAlreadyRunning(ctx, runFile, mintFile, opts, deps, stdout, stderr)
		}
		fmt.Fprintln(stderr, err)
		return 2
	}
	// From here to the end of the function the defers are the shutdown path, and
	// they are registered in reverse order of how they run: the lock is released
	// last, after both components have exited, after PostgreSQL has been stopped
	// and its instance files retired (ADR-0096 § 1.2: the lifecycle context that
	// ends serve and worker is the one that stops PostgreSQL, and Ctrl-C must
	// leave no child behind).
	defer func() { _ = release() }()
	defer func() {
		// Both files describe this instance only, so both leave with it: a later
		// invocation never knocks on a dead port, and a retired mint token never
		// verifies again.
		_ = os.Remove(runFile)
		_ = os.Remove(mintFile)
	}()

	// One signal context above every moving part, the postmaster included.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	pgLog, err := os.OpenFile(filepath.Join(layout.Logs, "postgres.log"),
		os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer func() { _ = pgLog.Close() }()

	server, stopPG, err := startLocalPG(ctx, pg.Config{
		DataDir:      layout.PGData,
		RuntimeDir:   layout.PGRuntime,
		CacheDir:     layout.PGCache,
		SecretsDir:   layout.Secrets,
		Logger:       pgLog,
		StartTimeout: localPGStartTimeout,
	})
	if err != nil {
		// A cancellation here is Ctrl-C landing during startup, not a broken
		// installation: ADR-0096 § 1.2 asks for a clean stop wherever the signal
		// lands, so it must not be reported as a database failure (finding 11).
		if localInterrupted(ctx, err) {
			fmt.Fprintln(stderr, "communication local: stopped before the database finished starting")
			return 0
		}
		fmt.Fprintf(stderr, "communication local: cannot start the embedded database: %v\n", err)
		fmt.Fprintln(stderr, "the first run downloads the PostgreSQL bundle and needs network")
		return 1
	}
	defer stopPG()
	defer func() { _ = server.Stop() }()
	databaseURL := server.URL()

	if err := postgres.Migrate(ctx, databaseURL); err != nil {
		fmt.Fprintf(stderr, "communication local: migrate: %v\n", err)
		return 1
	}
	if err := seedLocal(ctx, databaseURL); err != nil {
		fmt.Fprintf(stderr, "communication local: %v\n", err)
		return 1
	}
	// The folders bind after the seed and before anything listens: a binding needs
	// the project the seed creates, and a folder the operator named that is not in
	// the UI by the time the browser opens is a command that silently dropped their
	// argument. Most failures here are runtime failures (exit 1) — the arguments
	// were already refused-or-accepted by checkFolders, before the cluster came up.
	// Two of them are not: a name that collides with a repository the project
	// already has, and a path that collides case-folded with one, are only knowable
	// once the database is answering (the filesystem cannot see the other project
	// rows), and they are refusals of the ARGUMENTS, which is what exit 2 means.
	if len(folders) > 0 {
		if err := deps.bindFolders(ctx, databaseURL, folders, layout.Root, stdout); err != nil {
			fmt.Fprintf(stderr, "communication local: %v\n", err)
			if errors.Is(err, errLocalFolderArgument) {
				return 2
			}
			return 1
		}
	}
	if err := ensureKeyringKey(layout.Keyring); err != nil {
		fmt.Fprintf(stderr, "communication local: %v\n", err)
		return 1
	}

	// The mint token is per start, and the launch secret is per start: the first
	// is dead the moment this process is gone, the second is dead the moment it
	// has been redeemed (auth.LocalConfig keeps only its sha256 either way).
	mintToken, err := randomLocalToken()
	if err != nil {
		fmt.Fprintf(stderr, "communication local: %v\n", err)
		return 1
	}
	if err := writeLocalSecret(mintFile, mintToken+"\n"); err != nil {
		fmt.Fprintf(stderr, "communication local: %v\n", err)
		return 1
	}

	apiPort := opts.port
	if apiPort == 0 {
		apiPort, err = freeLoopbackPort()
		if err != nil {
			fmt.Fprintf(stderr, "communication local: %v\n", err)
			return 1
		}
	}
	if err := writeLocalRunFile(runFile, apiPort); err != nil {
		fmt.Fprintf(stderr, "communication local: %v\n", err)
		return 1
	}

	secret, err := randomLocalToken()
	if err != nil {
		fmt.Fprintf(stderr, "communication local: %v\n", err)
		return 1
	}
	publicURL := fmt.Sprintf("http://127.0.0.1:%d", apiPort)

	set, unset := localEnv(layout, databaseURL, publicURL, apiPort, deps.gitIdentity())
	restoreEnv, err := applyLocalEnv(set, unset)
	if err != nil {
		restoreEnv()
		fmt.Fprintf(stderr, "communication local: %v\n", err)
		return 1
	}
	defer restoreEnv()

	// The identity configuration ADR-0096 L-D4 requires and no environment can
	// express: no OIDC at all, one org-admin principal, a one-use launch secret,
	// and the hash of the mint token that lets a second invocation ask for a new
	// link. Built in Go and handed to the serve stack through serveOverrides, so
	// `communication serve` keeps refusing to be talked out of OIDC.
	hash := sha256.Sum256([]byte(mintToken))
	authCfg := auth.Config{
		PublicURL:    publicURL,
		CookieSecure: false,
		Local: &auth.LocalConfig{
			Secret:        secret,
			Subject:       localSubject,
			Issuer:        localIssuer,
			DisplayName:   localDisplayName,
			MintTokenHash: hash[:],
		},
	}
	// The canonical builder of the sign-in link — the same auth.Config method the
	// mint route uses — so the printed URL and a re-minted one can never drift
	// apart. Built here, before anything is started: a configuration this one
	// cannot render is a refusal, not something to discover after the ports bound.
	signInURL, err := authCfg.LocalLoginURL(secret)
	if err != nil {
		fmt.Fprintf(stderr, "communication local: %v\n", err)
		return 2
	}

	// Two components, one serialized pair of streams — dev.go's shape exactly,
	// including "the first to die takes the other with it": a local stack with no
	// supervision is worth nothing half running.
	out, errOut := &lockedWriter{w: stdout}, &lockedWriter{w: stderr}
	codes := make(chan int, 2)
	// The two facts this command alone can state, carried as Go values and not
	// as environment: ADR-0096 § 4.3's local identity (through serveOverrides,
	// which auth.ConfigFromEnv can never produce) and § 2.4's local worker
	// (workerIsLocalProfile, which is what lets the in-process worker register
	// workers.local_profile = true and therefore claim the `os_user` turns this
	// profile exists to run). A team `communication worker` started against this
	// same data dir registers false and claims none of them.
	go func() {
		codes <- runServeWith(ctx, nil, out, errOut,
			serveOverrides{Auth: &authCfg, LoopbackPort: apiPort, LocalProfile: true})
	}()
	go func() { codes <- runWorker(ctx, nil, out, errOut, workerIsLocalProfile()) }()

	if err := waitForLocalReady(ctx, deps.client, deps.readyURL(apiPort), localReadyTimeout, codes); err != nil {
		// Read before stop(): localInterrupted looks at the context, and stopping it
		// here is what makes every later look at it answer "cancelled".
		interrupted := localInterrupted(ctx, err)
		stop()
		got, timedOut := localCollectCodes(codes, 2, localDrainTimeout)
		localWarnDrain(stderr, timedOut, len(got), 2)
		if interrupted && !timedOut {
			// Ctrl-C while the stack is still coming up is the same clean stop as
			// Ctrl-C after it (finding 11): say what happened, and let the component
			// codes decide the exit.
			fmt.Fprintln(stderr, "communication local: stopped before the API became ready")
			return localExitCode(got, timedOut)
		}
		fmt.Fprintln(stderr, err)
		if code := localExitCode(got, timedOut); code != 0 {
			return code
		}
		return 1
	}
	// The only place the launch secret is ever written: stdout, once. Never a log
	// file, and never the access log — internal/api logs paths, and `secret` is in
	// the auth package's redaction pattern (r-l1-auth R1).
	fmt.Fprintf(out, "Communication is running at %s\n", publicURL)
	fmt.Fprintf(out, "Sign in: %s\n", signInURL)
	fmt.Fprintf(out, "Data: %s\n", layout.Root)
	if !opts.noOpen {
		if err := deps.openBrowser(ctx, signInURL); err != nil {
			fmt.Fprintf(out, "Open the link above in your browser (%v)\n", err)
		}
	}

	first := <-codes
	// The first component to leave takes the other with it, unconditionally: an
	// exit 0 here can only mean the shared context is already going away, and a
	// half-running stack has nothing left to drain.
	stop()
	got, timedOut := localCollectCodes(codes, 1, localDrainTimeout)
	localWarnDrain(stderr, timedOut, len(got), 1)
	return localExitCode(append(got, first), timedOut)
}

// errLocalShutdown is the cause recorded when this command ends its PostgreSQL:
// a deliberate stop by the process that owns the cluster, never a failure.
var errLocalShutdown = errors.New("communication local: stopping the embedded database")

// refuseTempDataDir is ADR-0019 P9 at the command line rather than at the boot of
// a component. The local profile derives its artifact root from the data dir, and
// internal/artifacts refuses an artifact root under the system temp tree, because
// probes C-TMP1/C-TMP3 (docs/compatibility/M3-PROBES.md) measured that a sandboxed
// agent writes there — a root under it is a root the agent could have planted.
// The rule itself stays where it lives: this calls `artifacts.RejectTempRoot` on
// the derived root and rephrases nothing about it.
//
// What moved is when the person hears about it. The refusal used to arrive as
// `artifacts: invalid input: …/artifacts is under /tmp …` on a component's stderr,
// followed by "a component exited before the API became ready" — after the
// PostgreSQL bundle had been fetched, initdb had run and 44 migrations had been
// applied — which reads as a broken installation rather than as the refusal of one
// argument it is. It now sits beside the other argument refusals: exit 2, one
// line, no write, no boot.
//
// The traversal case is passed through as the artifacts package words it, because
// a directory whose NAME contains ".." is not under the temp tree and must not be
// reported as if it were.
func refuseTempDataDir(layout local.Layout) error {
	err := artifacts.RejectTempRoot(layout.Artifacts)
	if err == nil {
		return nil
	}
	if strings.Contains(layout.Root, "..") {
		return fmt.Errorf("communication local: --data-dir %s: %w", layout.Root, err)
	}
	return fmt.Errorf("communication local: --data-dir %s is under the system temp directory, "+
		"which a sandboxed agent can write; choose a directory outside it", layout.Root)
}

// startLocalPG brings the embedded cluster up on a context of its own rather
// than the signal context, because the shutdown order ADR-0096 § 1.2 asks for is
// components-then-database: pg.Server would otherwise be killed the instant
// SIGINT lands, under a worker that is still draining, and that worker's own
// offline write dies with it (observed in L1's manual run as
// `mark offline failed: terminating connection due to administrator command`).
//
// The one moment at which there IS nothing to drain is while the stack is still
// coming up, so a cancellation during the start gives up on it, waits for the
// starter to finish whatever it began, and stops that instead of leaking it.
//
// The returned func releases the context once the caller has stopped the server:
// it is meant to be deferred BEFORE the Stop, so that Stop is the first thing to
// run and the postmaster is never signalled by a context this command chose not
// to tie to the signal.
func startLocalPG(ctx context.Context, cfg pg.Config) (*pg.Server, func(), error) {
	pgCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	release := func() { cancel(errLocalShutdown) }
	type result struct {
		server *pg.Server
		err    error
	}
	started := make(chan result, 1)
	go func() {
		s, err := pg.Start(pgCtx, cfg)
		started <- result{server: s, err: err}
	}()

	var out result
	select {
	case out = <-started:
	case <-ctx.Done():
		release()
		out = <-started
		if out.server != nil {
			_ = out.server.Stop()
		}
		return nil, func() {}, context.Cause(ctx)
	}
	if out.err != nil {
		release()
		return nil, func() {}, out.err
	}
	return out.server, release, nil
}

// localCollectCodes drains want component codes, giving up on a component that
// outlives timeout: its goroutine is orphaned by returning here, which is why the
// caller has already cancelled the shared context, and why the deferred
// Stop/lock-release still run. The bool says so — a partial set is a broken
// shutdown, not a clean one, because the defers that follow restore the
// environment and stop PostgreSQL under a worker that is still live (the exact
// failure startLocalPG's comment exists to prevent).
func localCollectCodes(codes chan int, want int, timeout time.Duration) (got []int, timedOut bool) {
	deadline := time.After(timeout)
	for len(got) < want {
		select {
		case c := <-codes:
			got = append(got, c)
		case <-deadline:
			return got, true
		}
	}
	return got, false
}

// localWarnDrain is the part of a timed-out shutdown the operator has to see: the
// command is leaving a component behind, and it is leaving it live.
func localWarnDrain(stderr io.Writer, timedOut bool, got, want int) {
	if !timedOut {
		return
	}
	fmt.Fprintf(stderr, "communication local: %d of %d components were still running after %s; "+
		"they were left behind, and their database and environment were restored anyway\n",
		want-got, want, localDrainTimeout)
}

// localWorst is dev.go's exit rule: the worst code of the components that ran.
func localWorst(codes []int) int {
	worst := 0
	for _, c := range codes {
		if c > worst {
			worst = c
		}
	}
	return worst
}

// localExitCode is localWorst plus the honesty rule: an incomplete set is never a
// clean exit, whatever the components that did report said.
func localExitCode(got []int, timedOut bool) int {
	worst := localWorst(got)
	if timedOut || len(got) == 0 {
		if worst < 1 {
			worst = 1
		}
	}
	return worst
}

// localInterrupted reports whether a failure was this command being told to stop —
// a signal, or the end of an embedded run's context — rather than anything going
// wrong. ADR-0096 § 1.2 asks for one shutdown semantics wherever the signal lands;
// before readiness the command reported "cannot start the embedded database: \
// interrupt signal received" plus a hint about the network and exited 1, where the
// same Ctrl-C after readiness exits 0.
//
// The cancelled context is the question, not the error's text or its value:
// signal.NotifyContext names its cause with an unexported os/signal error (" \
// interrupt signal received"), which errors.Is answers no to for os.Interrupt and
// syscall.SIGTERM alike.
func localInterrupted(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled)
}

// parseLocalArgs reads the local mode's flags. Unknown flags are an error: a
// mistyped --no-open that launched a browser anyway is exactly the surprise a
// one-command trial cannot afford.
func parseLocalArgs(args []string) (localOptions, error) {
	var opts localOptions
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "help" {
			return opts, flag.ErrHelp
		}
	}
	fs := flag.NewFlagSet("local", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.dataDir, "data-dir", "", "data directory")
	fs.BoolVar(&opts.force, "force", false, "adopt a non-empty data dir")
	fs.IntVar(&opts.port, "port", 0, "UI/API port (0 = pick a free one)")
	fs.BoolVar(&opts.noOpen, "no-open", false, "do not open the browser")
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	opts.folders = append([]string(nil), fs.Args()...)
	// A port the listener cannot bind is a command-line error, and finding it must
	// not cost the user a bundle download, an initdb and 44 migrations: `local
	// --port 70000` used to get as far as `listen tcp: address 70000: invalid port`
	// and exit 1, which reads like a broken install.
	if opts.port < 0 || opts.port > 65535 {
		return opts, fmt.Errorf("communication local: --port %d is not a port (use 0 for a free one, or 1-65535)", opts.port)
	}
	return opts, nil
}

// localFolder is one positional folder argument, resolved before anything starts:
// the argument as the operator typed it (which is what a refusal names back) and
// the checked folder the bind records.
type localFolder struct {
	arg     string
	checked postgres.CheckedFolder
}

// checkFolders runs ADR-0096 § 3's whole bind rule over the positional arguments
// and returns the folders the command will bind. It is the FIRST thing that reads
// the operator's filesystem after the root refusal, and it is deliberately not a
// warning list: a typo'd or unreadable or forbidden folder is a configuration
// refusal (exit 2), because a trial whose folders were silently dropped is a
// command that did not do what it was told, and because a folder that resolves
// inside the data dir it is about to write would put an agent's working tree over
// the cluster, the keyring and the artifact store.
//
// The rules themselves are the store's (postgres.CheckLocalFolder), for one reason:
// the same contract has two writers — this command and POST
// /api/v1/projects/{id}/repos — and two copies of "what is a bindable folder" is
// how one of them starts accepting a path the other refuses. dataDir is the
// installation's own root, which this command resolved and nobody else can state.
func checkFolders(args []string, dataDir string) ([]localFolder, error) {
	if len(args) == 0 {
		return nil, nil
	}
	out := make([]localFolder, 0, len(args))
	seen := make(map[string]string, len(args))
	// The same map of first-argument-by-name, for the collision the operator CAN be
	// told about before the cluster boots: two directories with the same base name
	// (`communication local ~/work/app ~/side/app`) are two rows wanting the name
	// `app`, and repositories are named uniquely within a project (migration 00001,
	// older than this ADR and unmoved by it). Nothing about the database is needed to
	// see it, so nothing about the database is waited for: ADR-0096's verification
	// item is that a bad folder argument is a refusal before the run, and a
	// name-on-name collision is exactly that.
	seenName := make(map[string]string, len(args))
	for _, arg := range args {
		if strings.TrimSpace(arg) == "" {
			return nil, errors.New("communication local: an empty folder argument")
		}
		abs, err := filepath.Abs(arg)
		if err != nil {
			return nil, fmt.Errorf("communication local: folder %s: %w", arg, err)
		}
		checked, err := postgres.CheckLocalFolder(abs, dataDir)
		if err != nil {
			return nil, fmt.Errorf("communication local: %w", err)
		}
		if first, dup := seen[checked.Path]; dup {
			return nil, fmt.Errorf("communication local: folder %s is the same directory as %s (%s is bound once per project)",
				arg, first, checked.Path)
		}
		seen[checked.Path] = arg
		if first, dup := seenName[checked.Name]; dup {
			return nil, fmt.Errorf("communication local: folder %s would be named %q, which %s already took "+
				"(one project names its repositories once); pass a different name in the app after the run starts",
				arg, checked.Name, first)
		}
		seenName[checked.Name] = arg
		out = append(out, localFolder{arg: arg, checked: checked})
	}
	return out, nil
}

// localFolderBinder is the write bindLocalFolders performs, as small as the step
// that needs it: *postgres.ProjectStore is the real value, and a test hands a
// recorder to watch what one start does with the folders it was given.
type localFolderBinder interface {
	BindLocalFolder(ctx context.Context, c postgres.Caller, projectID string, in postgres.LocalFolderInput) (postgres.Repository, bool, error)
}

// bindLocalFolders binds each checked folder to the one local project, in the one
// database this command owns, and prints one line per folder. The principal and the
// project are re-resolved through the same idempotent upserts the seed used rather
// than carried over from it, so the seed and the bind can be read, and fail,
// independently.
func bindLocalFolders(ctx context.Context, databaseURL string, folders []localFolder, dataDir string, out io.Writer) error {
	pool, err := postgres.Open(ctx, databaseURL)
	if err != nil {
		return fmt.Errorf("open the embedded database: %w", err)
	}
	defer pool.Close()

	identity := &postgres.IdentityStore{Pool: pool}
	org, err := identity.DefaultOrganization(ctx)
	if err != nil {
		return fmt.Errorf("default organization: %w", err)
	}
	user, err := identity.UpsertOIDCUser(ctx, org.ID, localIssuer, localSubject,
		localDisplayName, "", "", true)
	if err != nil {
		return fmt.Errorf("local user: %w", err)
	}
	projects := &postgres.ProjectStore{Pool: pool}
	caller := postgres.Caller{UserID: user.ID, OrganizationID: org.ID, IsOrgAdmin: true}
	project, err := localReadProject(ctx, projects, caller)
	if err != nil {
		return fmt.Errorf("local project: %w", err)
	}
	return bindFoldersTo(ctx, projects, caller, project.ID, dataDir, folders, out)
}

// errLocalFolderArgument marks a folder bind that the store refused because of the
// ARGUMENT rather than because of anything broken: the name the bind derived is
// already a repository of the Local project, or the path it resolved to collides
// case-folded with one that is. Those two cannot be seen before the cluster answers
// (they are facts about rows), so the pre-boot refusal in checkFolders cannot cover
// them; runLocal's bind step maps the mark to exit 2 so an unusable argument stays
// the configuration refusal the rest of this command treats it as.
var errLocalFolderArgument = errors.New("communication local: folder argument refused")

// bindFoldersTo is the loop, split out so the printing and the reuse rule are
// testable without an embedded cluster.
//
// Binding is idempotent by construction rather than by a check here: the store's
// BindLocalFolder answers an existing binding for that real path with the row that
// already carries it, which is the whole reason a restart of
// `communication local ~/code/app` is the same command as the first run. The
// created flag is deliberately not printed as a distinction — "Folder ready" is
// true either way, and whether this start wrote the row or found it there is a fact
// about the database, not the answer to the operator's next question (which folder
// did I just hand an agent). What IS printed as a distinction is the path: the line
// names the directory the ROW binds, which after a case-folded restart is the
// canonical spelling rather than the argument's.
func bindFoldersTo(ctx context.Context, binder localFolderBinder, c postgres.Caller, projectID, dataDir string, folders []localFolder, out io.Writer) error {
	for _, f := range folders {
		repo, _, err := binder.BindLocalFolder(ctx, c, projectID, postgres.LocalFolderInput{
			Path: f.checked.Path,
			// No Name: the folder's own base name is the binding's name, which is what
			// makes the line the operator reads match the directory on disk. A project
			// that wants a different label renames the repository row, as it would for
			// any other repository.
			ExecutionPolicy: postgres.LocalFolderExecutionPolicy,
			// The two facts a bind needs that this command alone can state: the
			// deployment IS local (it is the process that embedded the database), and
			// the data dir IS the one it just prepared.
			Local:   true,
			DataDir: dataDir,
		})
		if err != nil {
			// The two argument-shaped refusals get the sentence the operator can act
			// on, and the exit-2 mark, instead of the driver's constraint name — which
			// is what finding 3 reproduced: `bind folder /home/u/side/app: postgres:
			// unique constraint violation`, printed AFTER the cluster had booted.
			var taken *postgres.LocalFolderNameConflict
			if errors.As(err, &taken) {
				return fmt.Errorf("%w: %s is already a repository of the Local project, so %s was not bound; "+
					"rename the folder, or add it in the app under a label of your own",
					fmt.Errorf("%w (%w)", errLocalFolderArgument, err), taken.Name, f.arg)
			}
			var casing *postgres.LocalFolderBoundCasing
			if errors.As(err, &casing) {
				return fmt.Errorf("%w: this project already binds %s, which differs from %s in casing alone; "+
					"name the directory the project binds",
					fmt.Errorf("%w (%w)", errLocalFolderArgument, err), casing.BoundPath, f.arg)
			}
			return fmt.Errorf("bind folder %s: %w", f.arg, err)
		}
		fmt.Fprintf(out, "Folder ready: %s (%s)\n", repo.Name, repo.Path)
	}
	return nil
}

// localAlreadyRunning is the second-invocation path: the lock is held, so an
// instance already lives here. Ask it for a fresh sign-in link with the mint
// token the first invocation wrote, print it, and leave. Exit 0: what the
// operator wanted — Communication running and reachable — is already true, and
// more so than if this invocation had started a competing server.
//
// The lock being held does not mean that instance is ready: its run file appears
// only after the bundle download, initdb and every migration, and the mint bearer
// is read from the secrets tree in between. So a missing or unusable run file is
// waited for (deps.alreadyWait, with one plain "still starting" line rather than
// the two-line "stop it and start again" an instance that was mid-boot had been
// given), not reported as a failure — and the mint request is retried while the
// window lasts, because a port can be recorded before the listener is up.
func localAlreadyRunning(ctx context.Context, runFile, mintFile string, opts localOptions, deps localDeps, stdout, stderr io.Writer) int {
	// ADR-0096 § 1.4's second invocation authorises ONE thing: the bearer in
	// secrets/ is the credential of POST /auth/local/mint, and the answer it returns
	// is a one-use browser link, not an API token. Binding folders lives behind the
	// session cookie and the CSRF echo (internal/api/middleware.go RequireCSRF), so
	// the token that gets the operator a link cannot get their arguments bound. What
	// it can do is refuse out loud: `communication local ~/a ~/b` against a running
	// instance used to exit 0 with a fresh link and no word about ~/b, which ADR-0096
	// § 3's verification forbids — a folder the command silently did not bind is a
	// command that did something other than what it was told.
	if len(opts.folders) > 0 {
		fmt.Fprintln(stderr, "communication is already running; add folders in the app or restart it")
		fmt.Fprintf(stderr, "communication local: nothing was bound; the running instance keeps: %s\n",
			strings.Join(opts.folders, ", "))
		return 2
	}
	announced := false
	announce := func() {
		if announced {
			return
		}
		announced = true
		fmt.Fprintln(stderr, "communication local: Communication is still starting; waiting for its port…")
	}
	deadline := time.Now().Add(deps.alreadyWait)
	var port int
	for {
		p, err := readLocalRunPort(runFile)
		if err != nil {
			announce()
			if time.Now().After(deadline) || ctx.Err() != nil {
				fmt.Fprintf(stderr, "communication local: %v\n", err)
				fmt.Fprintln(stderr, "the instance holding this data dir never became usable; stop it and start communication local again")
				return 1
			}
			select {
			case <-ctx.Done():
				return 1
			case <-time.After(250 * time.Millisecond):
			}
			continue
		}
		port = p
		break
	}

	token, err := os.ReadFile(mintFile)
	if err != nil {
		fmt.Fprintf(stderr, "communication local: cannot read the mint token: %v\n", err)
		fmt.Fprintln(stderr, "stop the running instance and start communication local again")
		return 1
	}
	body, code := localMintRequest(ctx, port, strings.TrimSpace(string(token)), deps, announce, deadline, stderr)
	if code != 0 {
		return code
	}

	link, err := localMintURL(body.URL, port)
	if err != nil {
		// Nothing is printed and nothing is opened: the mint bearer is a login
		// credential, so whoever answered may not be this product, and a link from
		// them is a link to them.
		fmt.Fprintf(stderr, "communication local: %v\n", err)
		fmt.Fprintln(stderr, "nothing was printed or opened; stop the running instance and start communication local again")
		return 1
	}
	fmt.Fprintf(stdout, "Communication is already running. Open: %s\n", link)
	if !opts.noOpen {
		if err := deps.openBrowser(ctx, link); err != nil {
			fmt.Fprintf(stdout, "Open the link above in your browser (%v)\n", err)
		}
	}
	return 0
}

// localMintBody is the answer to POST /auth/local/mint: one field, and this
// command reads it as little more than a string — see localMintURL.
type localMintBody struct {
	URL string `json:"url"`
}

// localMintRequest asks the running instance for a fresh link, retrying transport
// failures inside the window the caller already used for the run file: the port is
// recorded before the listener is ready to answer. A refusal (any non-200) is
// final — the server answered, and said no.
func localMintRequest(ctx context.Context, port int, token string, deps localDeps, announce func(), deadline time.Time, stderr io.Writer) (localMintBody, int) {
	var out localMintBody
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, deps.mintURL(port), nil)
		if err != nil {
			fmt.Fprintf(stderr, "communication local: %v\n", err)
			return out, 1
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := deps.client.Do(req)
		if err == nil {
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				fmt.Fprintf(stderr, "communication local: the running instance refused to mint a sign-in link (HTTP %d)\n", resp.StatusCode)
				return out, 1
			}
			if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
				fmt.Fprintf(stderr, "communication local: unreadable mint response: %v\n", err)
				return out, 1
			}
			if out.URL == "" {
				fmt.Fprintln(stderr, "communication local: the running instance minted no URL")
				return out, 1
			}
			return out, 0
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			fmt.Fprintf(stderr, "communication local: cannot reach the running instance on port %d: %v\n", port, err)
			return out, 1
		}
		announce()
		select {
		case <-ctx.Done():
			return out, 1
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// localMintURL is the guard on the mint response. The URL is only ever opened as
// the operator's own login link, so it must be the login link of the instance this
// invocation just authorized against: plain http, loopback by name, the port from
// the run file, the /auth/local path and a secret. Anything else — another host, a
// wider path, another port, https (which this server cannot serve), a redirect —
// is an error, and the caller prints nothing and opens nothing (finding 2).
func localMintURL(raw string, port int) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("the running instance minted an unreadable URL: %w", err)
	}
	if u.Scheme != "http" {
		return "", fmt.Errorf("the running instance minted a %q URL; only http on loopback is accepted", u.Scheme)
	}
	if h := u.Hostname(); h != "127.0.0.1" && h != "localhost" {
		return "", fmt.Errorf("the running instance minted a URL for host %q; only 127.0.0.1 or localhost is accepted", h)
	}
	if p := u.Port(); p != "" && p != strconv.Itoa(port) {
		return "", fmt.Errorf("the running instance minted a URL for port %s, not the port %d it recorded", p, port)
	}
	if u.Path != "/auth/local" || u.Query().Get("secret") == "" {
		return "", fmt.Errorf("the running instance minted %q, which is not a sign-in link", u.Path)
	}
	return raw, nil
}

// waitForLocalReady polls the same readiness endpoint every other client of this
// process uses, bounded, and stops early when a component has already exited: a
// serve that died on its configuration must surface as that failure, not as a
// two-minute timeout.
func waitForLocalReady(ctx context.Context, client *http.Client, url string, timeout time.Duration, codes chan int) error {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	lastStatus := "no response yet"
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case code := <-codes:
			// Hand the code back to the buffered channel rather than swallowing it:
			// the caller drains every component it started, and a worst-of-two exit
			// rule needs both numbers.
			select {
			case codes <- code:
			default:
			}
			return fmt.Errorf("a component exited before the API became ready (exit code %d)", code)
		case <-ticker.C:
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			if time.Now().After(deadline) {
				return fmt.Errorf("the API did not become ready: %w", err)
			}
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return nil
		}
		lastStatus = resp.Status
		if time.Now().After(deadline) {
			return fmt.Errorf("the API did not become ready in %s (last status %s)", timeout, lastStatus)
		}
	}
}

// localEnv is r-l1-compose § 1's right-hand column: every variable serve and
// worker need to start on a laptop instead of in the lab, plus the variables a
// team deployment would otherwise inherit through this process's environment.
// The unset list is not decoration — ADR-0096 § 4.5 disables previews locally,
// and withSecurityEnvDefaults reads COMMUNICATION_PREVIEW_BASE_URL from wherever
// a Server is built, so a stray exported variable would re-arm the preview
// surface on a loopback server (r-l1-auth R7).
func localEnv(layout local.Layout, databaseURL, publicURL string, apiPort int, git localGitID) (set map[string]string, unset []string) {
	set = map[string]string{
		"COMMUNICATION_DATABASE_URL":         databaseURL,
		"COMMUNICATION_PUBLIC_URL":           publicURL,
		"COMMUNICATION_LISTEN_ADDR":          fmt.Sprintf("127.0.0.1:%d", apiPort),
		"COMMUNICATION_REPLICA_NAME":         localReplicaName,
		"COMMUNICATION_COOKIE_SECURE":        "false",
		"COMMUNICATION_SECRET_KEYRING":       layout.Keyring,
		"COMMUNICATION_ARTIFACT_BACKEND":     "local",
		"COMMUNICATION_ARTIFACT_ROOT":        layout.Artifacts,
		"COMMUNICATION_WORKSPACE_ROOT":       layout.Workspaces,
		"COMMUNICATION_REPOS_ROOT":           layout.Repos,
		"COMMUNICATION_SANDBOX_ENFORCEMENT":  api.LocalProfileSandboxEnforcement,
		"COMMUNICATION_SANDBOX_HOME":         layout.SandboxHome,
		"COMMUNICATION_SANDBOX_POLICY_DIR":   layout.SandboxPolicy,
		"COMMUNICATION_SANDBOX_SELFTEST_DIR": filepath.Join(layout.Root, "sandbox-selftest"),
		"COMMUNICATION_ALLOW_FILE_GIT_URLS":  "true",
		"COMMUNICATION_WORKER_NAME":          localWorkerName,
		// ADR-0097 § 2: the in-process worker reaches serve over loopback, so the
		// local profile names that address the moment it applies its own
		// environment. Without it the embedded worker's visuals wiring reads an
		// empty URL and answers "off" — the tool the local profile seeds on for
		// every profile would silently never be delivered. Same value as the
		// public URL: on this machine they are the same server.
		"COMMUNICATION_VISUALS_URL":     publicURL,
		"COMMUNICATION_AGENT_GIT_NAME":  git.name,
		"COMMUNICATION_AGENT_GIT_EMAIL": git.email,
		// One browser drives many SSE streams from one IP and one principal;
		// the lab sets the same family to 0 for the same reason.
		"COMMUNICATION_RATE_AUTH_PER_MIN":      "0",
		"COMMUNICATION_RATE_AUTH_BURST":        "0",
		"COMMUNICATION_RATE_ASSISTANT_PER_MIN": "0",
		"COMMUNICATION_RATE_ASSISTANT_BURST":   "0",
		"COMMUNICATION_RATE_ISSUES_PER_MIN":    "0",
		"COMMUNICATION_RATE_ISSUES_BURST":      "0",
		"COMMUNICATION_RATE_MAX_STREAMS":       "0",
		"COMMUNICATION_TRUSTED_PROXY_HOPS":     "0",
		"COMMUNICATION_WORKER_HEARTBEAT":       "10s",
		"COMMUNICATION_WORKER_CAPACITY":        "1",
	}
	unset = []string{
		// The whole single-issuer contract and ADR-0083's provider list: local
		// mode has no identity provider, so an inherited issuer or providers
		// file would only make serve attempt discovery against something that
		// is not there. Local identity is the Go value, never the environment.
		//
		// COMMUNICATION_BOOTSTRAP_ADMIN_SUBJECTS is UNSET here, not set to the
		// `default:local` r-l1-compose § 1's right column names: the one principal
		// is made an org admin by the seed that creates it (seedLocal's
		// UpsertOIDCUser, ADR-0096 § 4.7), and a bootstrap entry qualified to a
		// `default` OIDC provider that is not mounted here could only ever be a
		// dead entry — or, worse, the grant an inherited environment turned up.
		// ADR-0096 § 4.7 records the deviation.
		auth.EnvIssuer, auth.EnvBrowserIssuer, auth.EnvClientID, auth.EnvClientSecret,
		auth.EnvProvidersFile, auth.EnvBootstrapAdminSubjects,
		// Previews off, and off completely: half a preview configuration is a
		// startup refusal (r-l1-compose § 2 row 6).
		"COMMUNICATION_PREVIEW_HOST", api.EnvPreviewBaseURL,
		"COMMUNICATION_PREVIEW_TOKEN_SECRET", "COMMUNICATION_PREVIEW_TOKEN_SECRET_FILE",
		"COMMUNICATION_PREVIEW_TOKEN_TTL",
		// The kubernetes launcher needs in-cluster credentials this process has
		// none of; `local` is the child-process default.
		"COMMUNICATION_WORKER_LAUNCHER",
		// HSTS on a plain-http loopback origin is nonsense.
		api.EnvHSTS,
	}
	return set, unset
}

// applyLocalEnv sets and unsets the whole local configuration on THIS process
// and returns the undo (dev.go's devDefaultAllowFileGitURLs is the same rule,
// widened to the union of both modes' settings). An embedded run — a test —
// therefore leaks nothing into whatever follows it, and a shell that ran the
// command keeps its own environment.
func applyLocalEnv(set map[string]string, unset []string) (func(), error) {
	var undo []func()
	add := func(name string) {
		if v, ok := os.LookupEnv(name); ok {
			prev := v
			undo = append(undo, func() { _ = os.Setenv(name, prev) })
		} else {
			undo = append(undo, func() { _ = os.Unsetenv(name) })
		}
	}
	var errs []error
	for _, name := range unset {
		add(name)
		if err := os.Unsetenv(name); err != nil {
			errs = append(errs, err)
		}
	}
	for name, value := range set {
		add(name)
		if err := os.Setenv(name, value); err != nil {
			errs = append(errs, err)
		}
	}
	return composeUndo(undo), errors.Join(errs...)
}

// composeUndo is the recorded undoes in reverse order, once each.
func composeUndo(undo []func()) func() {
	return func() {
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
	}
}

// seedLocal is r-l1-auth § 3's idempotent bootstrap: the organization migration
// 00001 already seeded, the one principal under the synthetic local issuer, and
// one project named Local owned by that principal. It runs after Migrate and
// before the listener serves, so a launch-secret redemption never races it.
func seedLocal(ctx context.Context, databaseURL string) error {
	pool, err := postgres.Open(ctx, databaseURL)
	if err != nil {
		return fmt.Errorf("open the embedded database: %w", err)
	}
	defer pool.Close()

	identity := &postgres.IdentityStore{Pool: pool}
	org, err := identity.DefaultOrganization(ctx)
	if err != nil {
		return fmt.Errorf("default organization: %w", err)
	}
	user, err := identity.UpsertOIDCUser(ctx, org.ID, localIssuer, localSubject,
		localDisplayName, "", "", true)
	if err != nil {
		return fmt.Errorf("local user: %w", err)
	}
	projects := &postgres.ProjectStore{Pool: pool}
	caller := postgres.Caller{UserID: user.ID, OrganizationID: org.ID, IsOrgAdmin: true}
	if _, err := localReadProject(ctx, projects, caller); err == nil {
		return nil
	} else if !errors.Is(err, postgres.ErrNotFound) {
		return fmt.Errorf("local project: %w", err)
	}
	if _, err := projects.CreateProject(ctx, caller, localProjectName, localProjectSlug, localProjectDesc); err != nil {
		if errors.Is(err, postgres.ErrConflict) {
			// A lost race with an earlier start: the row exists, which is the
			// outcome wanted. Re-read it and move on.
			_, err = localReadProject(ctx, projects, caller)
		}
		if err != nil {
			return fmt.Errorf("local project: %w", err)
		}
	}
	// ADR-0097 § 2 (V-enable): the migration-seeded profiles exist once the
	// bootstrap organization exists, so the opt-in rides the same first-run
	// branch as the project. See seedLocalVisuals for why exactly here.
	return seedLocalVisuals(ctx, &postgres.CnvStore{Pool: pool}, caller)
}

// seedLocalVisuals opts the local organization's profiles into visuals — the
// one place the ADR's team default is deliberately inverted, and only for the
// single-user profile of a machine the operator owns.
//
// `communication local` seeds no profiles of its own: the two rows a fresh
// local launch shows are migration 00003's ("Claude Code", "Codex"), inserted
// into the same default organization this bootstrap adopts. They default OFF
// (00043's column default, ADR-0097's team posture), which on the shared
// deployment is the point — but on a single-user local box it only hides a
// capability the same ADR already grants unconditionally via the worker's
// file-based token bootstrap. An operator who opens a fresh `communication
// local` and does not see "Can show diagrams" working has to conclude the
// feature does not exist.
//
// The write goes through the production profile-write path, not a raw UPDATE:
// each opted-in profile lands a new version whose snapshot freezes the flag,
// and each enablement journals its own `agent_profile.visuals.changed` row
// false→true with the local principal as actor — so even the deliberate
// inversion leaves the audit trail the ADR demands.
//
// First run only, and only profiles currently OFF: this runs in the branch
// that creates the Local project, which exists exactly once per database, so a
// later opt-out made through the UI is never steamrolled by the next launch.
func seedLocalVisuals(ctx context.Context, cnv *postgres.CnvStore, caller postgres.Caller) error {
	profiles, err := cnv.ListAgentProfiles(ctx, caller)
	if err != nil {
		return fmt.Errorf("local visuals: list profiles: %w", err)
	}
	on := true
	for _, p := range profiles {
		if p.VisualsEnabled {
			continue
		}
		if _, err := cnv.PatchAgentProfileAPMPinned(ctx, caller, p.ID,
			nil, nil, nil, nil, nil, nil, &on); err != nil {
			return fmt.Errorf("local visuals: opt in %q: %w", p.Name, err)
		}
	}
	return nil
}

// localReadProject finds the Local project by slug through the one read that can
// (ListProjects is scoped to what the caller may see, and this caller is the org
// admin of the single organization).
func localReadProject(ctx context.Context, s *postgres.ProjectStore, c postgres.Caller) (postgres.Project, error) {
	list, err := s.ListProjects(ctx, c)
	if err != nil {
		return postgres.Project{}, err
	}
	for _, p := range list {
		if p.Slug == localProjectSlug {
			return p, nil
		}
	}
	return postgres.Project{}, postgres.ErrNotFound
}

// ensureKeyringKey creates the keyring's first generation once, exactly as the
// lab's keyring-init job writes it: 32 random bytes in hex, in a 0600 file named
// master-key-v1, inside a 0700 directory. An existing key is never touched —
// replacing it would make every stored secret unreadable, and rotation is
// deliberately not part of the local profile's first run.
func ensureKeyringKey(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("keyring: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("keyring: %w", err)
	}
	path := filepath.Join(dir, localKeyringKey)
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("keyring: %w", err)
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Errorf("keyring: %w", err)
	}
	if err := writeLocalSecret(path, hex.EncodeToString(raw[:])+"\n"); err != nil {
		return fmt.Errorf("keyring: %w", err)
	}
	return nil
}

// writeLocalSecret writes a 0600 file inside the data dir's secrets tree, which
// Prepare made 0700, atomically: a temp file in the same directory renamed over
// the target. A truncate-and-write would leave the run file and the mint token
// readable half-written, and a second invocation that read the truncated bytes
// reported "not readable" for an instance that was perfectly healthy.
func writeLocalSecret(path, value string) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	tmpName := tmp.Name()
	defer func() {
		// A leftover temp file is never readable as the real thing, but it is
		// garbage in a directory the user may inspect.
		_ = os.Remove(tmpName)
	}()
	if _, err := tmp.WriteString(value); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	// Chmod before the rename: CreateTemp made it 0600 already, and os.Rename
	// preserves the source mode, but the mode of a secret is not something to
	// inherit from whichever library call created it.
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	return nil
}

// writeLocalRunFile records the API port of a live instance. It is 0600 for the
// same reason the secrets next to it are: the directory is the user's own, and a
// stranger who can read it can at least see which port to poke.
func writeLocalRunFile(path string, port int) error {
	body, err := json.Marshal(map[string]int{"port": port})
	if err != nil {
		return err
	}
	return writeLocalSecret(path, string(body)+"\n")
}

func readLocalRunPort(path string) (int, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		// The path once. *PathError carries it, so wrapping the error as it is
		// printed the same file twice in one line — and the line below this one
		// named the data dir a third time.
		return 0, fmt.Errorf("cannot read %s: %w", path, localReadCause(err))
	}
	var info struct {
		Port int `json:"port"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return 0, fmt.Errorf("%s is not readable: %w", path, err)
	}
	if info.Port < 1 || info.Port > 65535 {
		return 0, fmt.Errorf("%s names no usable port", path)
	}
	return info.Port, nil
}

// localReadCause strips the path out of an os read error, so a message that names
// the file itself does not name it twice.
func localReadCause(err error) error {
	var perr *fs.PathError
	if errors.As(err, &perr) {
		return perr.Err
	}
	return err
}

// randomLocalToken is 32 random bytes as unpadded base64url — the launch secret
// and the mint token, each of which exists only in this form or as its sha256.
func randomLocalToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("communication local: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// freeLoopbackPort asks the OS for a port by listening and closing: the same
// trade pg.freePort makes, where the race is microseconds wide and a collision
// surfaces as a listen failure rather than a silently different port.
func freeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	_ = ln.Close()
	if !ok || addr.Port <= 0 {
		return 0, errors.New("no free loopback port")
	}
	return addr.Port, nil
}

// discoverLocalGitIdentity asks the operator's own git for a commit identity, and
// falls back to a name that says what it was. The worker only warns when these
// are unset, so the fallback is about honest attribution, not a startup refusal.
func discoverLocalGitIdentity() localGitID {
	out := localGitID{name: defaultGitName, email: defaultGitEmail}
	if v, err := gitConfig("user.name"); err == nil && v != "" {
		out.name = v
	}
	if v, err := gitConfig("user.email"); err == nil && v != "" {
		out.email = v
	}
	return out
}

func gitConfig(key string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "config", "--get", key).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// localOpenBrowser hands the sign-in URL to the desktop. A failure is not the
// command's failure — the URL was printed, and the operator can paste it — which
// is why the caller prints "open the link above" rather than exiting.
func localOpenBrowser(ctx context.Context, url string) error {
	bin := "xdg-open"
	if runtime.GOOS == "darwin" {
		bin = "open"
	}
	if _, err := exec.LookPath(bin); err != nil {
		return fmt.Errorf("%s is not available: %w", bin, err)
	}
	cmd := exec.CommandContext(ctx, bin, url)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return err
	}
	// The launcher exits once the browser has the URL; reaping it in the
	// background is what keeps this process from ever holding a zombie.
	go func() { _ = cmd.Wait() }()
	return nil
}
