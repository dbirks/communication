package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dbirks/communication/internal/agent/acp"
	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/environment"
	"github.com/dbirks/communication/internal/sandbox/nono"
	wsgit "github.com/dbirks/communication/internal/workspace/git"
)

// ADR-0093: the repository's declared environment is prepared BEFORE the agent
// starts and BEFORE secrets are materialized, inside the chat's sandbox, with
// no credential anywhere near it — so a repository's hooks and plugin scripts
// run with no more power than the agent itself. This file is the worker half
// of that decision: it detects the kind (cheap, Lstat/read only), runs the
// worker's own `env-prepare` subcommand under the same sandbox discipline
// APMSandbox applies to a lock resolve, caches the normalized Result per
// conversation, and hands the result to the unit so the agent's launch gets
// the PATH/env and the read-only toolchain grants.

// EnvCommunicationEnvEgressAllow is the worker-owned environment-prepare
// egress allowlist: the comma-separated list of hostnames the setup profile
// publishes into `network.allow_domain` (a sibling of ADR-0054 §B.2's
// COMMUNICATION_APM_EGRESS_ALLOW, worker-level only — no pipeline document or
// agent profile ever names the hosts a preparation may fetch from).
const EnvCommunicationEnvEgressAllow = "COMMUNICATION_ENV_EGRESS_ALLOW"

// EnvCommunicationEnvTimeout is the worker-owned per-preparation timeout
// override (a Go duration). Unset means DefaultEnvPrepareTimeout.
const EnvCommunicationEnvTimeout = "COMMUNICATION_ENV_TIMEOUT"

// DefaultEnvPrepareTimeout bounds one preparation: the first use of a project
// costs 30 s – 3 min (ADR-0093), and a hung install would otherwise hold a
// lease doing nothing.
const DefaultEnvPrepareTimeout = 15 * time.Minute

// defaultEnvEgressHosts is the shipped setup egress allowlist: the union of
// the download hosts the mise kinds and the nix-based kinds need (ADR-0093's
// setup egress allowlist; the per-kind subsets are the subcommand's own
// knowledge, and the worker allowlists the union because the kind is not
// known until the subcommand runs).
var defaultEnvEgressHosts = []string{
	"github.com",
	"objects.githubusercontent.com",
	"release-assets.githubusercontent.com",
	"mise-versions.jdx.dev",
	// mise's core java backend reads its JDK index (vendor, version, URL,
	// checksum) from here; the JDK itself comes from the vendor's GitHub
	// releases (Temurin) through the github hosts above.
	"mise-java.jdx.dev",
	"nodejs.org",
	"go.dev",
	"dl.google.com",
	"registry.npmjs.org",
	"tuf-repo-cdn.sigstore.dev",
	"rekor.sigstore.dev",
	"cache.nixos.org",
	"api.github.com",
	"codeload.github.com",
	"channels.nixos.org",
	// devbox resolves `nodejs@24`-style package versions through this search
	// API before it touches Nix (environments run 48053728958).
	"www.nixsearch.com",
}

// envPrepareFixedPath is the PATH the preparation child sees: the nix
// profile, then the base system directories. Nothing from the worker's own
// environment rides along — no COMMUNICATION_*, no token, no credential.
const envPrepareFixedPath = "/nix/var/nix/profiles/default/bin:/usr/local/bin:/usr/bin:/bin"

// envPrepareIDEnv is the environment entry that names the preparation's pod
// under the kubernetes launcher (the same key sandbox/k8s.EnvPrepareID reads
// in PodKeyFromPlan). The id goes in Env ONLY, never argv: the preparation
// launch is the worker's own, and nothing re-binds its identity into argv the
// way nono does for a chat launch.
const envPrepareIDEnv = "COMMUNICATION_ENV_PREPARE_ID"

// envTransportStdoutCap bounds the preparation's stdout through a transport:
// the subcommand's contract is exactly one Result line, so anything larger is
// not an answer and is refused rather than buffered without bound.
const envTransportStdoutCap = 1 << 20 // 1 MiB

// EnvRequest is what a unit asks an EnvPreparer to prepare.
type EnvRequest struct {
	// ConversationID names the chat whose preparation this is; it is the
	// cache file's identity and the private profile slot's name.
	ConversationID string
	// RepoDir is the repository checkout to detect and prepare.
	RepoDir string
	// Home is the unit's agent HOME: rw, and the child's HOME.
	Home string
	// Scratch is the unit's scratch tree: rw, and the child's TMPDIR and XDG
	// cache/config roots.
	Scratch string
	// Override is the repository's environment override ("", "auto", "none"
	// or one kind). Empty means auto.
	Override string
}

// EnvOutcome is what a preparation run reports beyond the Result itself.
type EnvOutcome struct {
	// Ran is true only when a preparation process actually ran: a cache hit
	// and a none-kind repository both report false, and only a true Ran is
	// journaled as conversation.environment.prepared.
	Ran bool
	// LogTail is the last 40 lines of the preparation's log, already
	// "env: "-stripped. It is redacted like any other journal text before it
	// is journalled.
	LogTail []string
}

// EnvPreparer prepares a repository's declared environment before the agent
// (ADR-0093). It mirrors APMSandbox's shape on purpose: the same N-a…N-d
// chain a resolve runs, applied to a setup step instead of a lock resolve —
// a sandboxed child with its own profile (its own egress allowlist), its own
// grants, a timeout, and no secrets.
type EnvPreparer struct {
	// Sandbox is the verify seam (nil is only reachable in non-required
	// modes, where nothing verifies because nothing may claim).
	Sandbox AgentSandbox
	// LauncherHome is nono's own HOME (probe C-H1: never a grant).
	LauncherHome string
	// PolicyDir is the root under which the preparation's own profile file is
	// materialized (ADR-0009 D4; profile_slot.go for the per-unit directory).
	PolicyDir string
	// SandboxPath is the nono executable, so argv and process agree.
	SandboxPath string
	// Enforcement is this worker's mode; a preparation may only run
	// sandboxed when it is required. Any other mode runs it plainly.
	Enforcement domain.EnforcementMode
	// EgressAllow overrides the setup egress allowlist. Empty means read the
	// environment, and an unset variable means the shipped union allowlist.
	// Operator configuration only: never pipeline or UI data.
	EgressAllow []string
	// Binary is the worker's own executable (the `communication env-prepare`
	// subcommand lives in it). Empty means os.Executable().
	Binary string
	// Timeout bounds one preparation. A hung install would otherwise hold a
	// lease doing nothing.
	Timeout time.Duration
	// CacheDir is the worker-only directory holds the per-conversation
	// Result cache. It is NEVER granted to any agent: it is worker state, a
	// sibling of the policy directory's parent, never inside a workspace.
	CacheDir string
	// NixGCRootDir is the directory of per-chat GC roots (ADR-0093 §5):
	// chat-<conversation id> under it is a nix profile root for the flake
	// kind, and chat-<conversation id>.used is the marker NixGC ages
	// profiles out by. Empty means the feature is off: no --gc-root flag on
	// the preparation, no marker.
	NixGCRootDir string
	// Transporter is the launcher seam (ADR-0082 §8, ADR-0093 Dogfood D3):
	// nil means the preparation is exec'd as a local child of the worker —
	// today's behaviour exactly. A non-nil one (the kubernetes PodTransporter)
	// starts the preparation as its own pod, because under that launcher the
	// agent runs in a pod and the preparation must run where the chat runs.
	// It is consulted only in the `required` enforcement mode and only when
	// the exec seam is not replaced.
	Transporter acp.Transporter
	// Logger replaces the preparation logger; nil keeps slog.Default.
	Logger *slog.Logger

	// exec is the exec seam: tests replace it to observe (and stub) the
	// launched process without a kernel. Nil means the real exec.
	exec func(ctx context.Context, execPath string, args, env []string) ([]byte, []string, error)

	binDigestOnce sync.Once
	binDigest     string
	binDigestErr  error
}

// envCacheEntry is one cached preparation: the key it was stored under and
// the normalized Result.
type envCacheEntry struct {
	Key    string             `json:"key"`
	Result environment.Result `json:"result"`
}

// envLogTailCap is how many preparation log lines travel with an outcome.
const envLogTailCap = 40

// Prepare detects the repository's declared kind and prepares its
// environment. KindNone is the base image: no process, no event, no cache.
// A preparation failure is returned as an error alongside the detected
// kind/file and whatever log tail the run produced — the unit records it and
// continues on the base image (ADR-0093: a failure names the file and error;
// it never fails the turn by itself).
func (p *EnvPreparer) Prepare(ctx context.Context, req EnvRequest) (environment.Result, EnvOutcome, error) {
	det, err := environment.Detect(req.RepoDir, req.Override)
	if err != nil {
		return environment.Result{}, EnvOutcome{}, fmt.Errorf("worker: environment prepare: %w", err)
	}
	if det.Kind == environment.KindNone {
		// The base image: nothing to prepare, nothing to journal, nothing to
		// cache.
		return environment.Result{Kind: environment.KindNone}, EnvOutcome{}, nil
	}
	if key, kerr := p.cacheKey(req, det); kerr == nil {
		start := time.Now()
		if res, ok := p.loadCache(req.ConversationID, key); ok {
			// A hit answers in the time of a file read. The stored grants are
			// NEVER trusted: ReadOnlyDirs is recomputed from PathEntries here
			// (ToolchainDirs keeps only entries under the toolchain roots), so
			// a tampered cache file cannot smuggle a grant into the plan.
			res.Cached = true
			res = environment.Sanitize(res, toolchainRoots()...)
			res.Kind, res.File = det.Kind, det.File
			res.DurationMS = time.Since(start).Milliseconds()
			// Every Prepare that detects a kind marks use — a cache hit counts
			// as use: the profile root stays out of the collector's reach while
			// the chat keeps turning.
			p.touchGCUsedMarker(req.ConversationID)
			return res, EnvOutcome{}, nil
		}
	} else {
		// A key that cannot be computed (e.g. the worker's own binary is
		// unreadable) means no caching this time; the preparation itself can
		// still run.
		p.logger().Warn("environment prepare: the cache key could not be computed; running uncached",
			slog.String("error", kerr.Error()))
	}

	if started, ok := ctx.Value(envStartedKey{}).(func(kind, file string)); ok && started != nil {
		started(string(det.Kind), det.File)
	}
	res, outcome, err := p.runEnvPrepare(ctx, req, det)
	if err != nil {
		return res, outcome, err
	}
	if key, kerr := p.cacheKey(req, det); kerr == nil {
		p.storeCache(req.ConversationID, key, res) // best effort: a cold cache costs time, never correctness
	}
	return res, outcome, nil
}

// runEnvPrepare runs one preparation: under `required` through the full
// verify chain like APMSandbox's resolve (its own profile with the setup
// allowlist, its own grants, the from-scratch environment), under any other
// mode plainly. The child's stdout is exactly one Result line; its stderr is
// the log tail.
func (p *EnvPreparer) runEnvPrepare(ctx context.Context, req EnvRequest, det environment.Detection) (environment.Result, EnvOutcome, error) {
	kindFile := environment.Result{Kind: det.Kind, File: det.File}
	childEnv := p.childEnv(req)
	args := envPrepareArgs(req)
	if root := p.envPrepGCRoot(req.ConversationID); root != "" {
		args = append(args, "--gc-root", root)
	}

	var execPath string
	var execArgs, execEnv []string
	var verified *acp.Verification
	var stdout []byte
	var lines []string
	var err error
	if p.enforcement() == domain.EnforceRequired {
		if p.Sandbox == nil {
			return kindFile, EnvOutcome{}, errors.New("worker: environment prepare could not be sandboxed: enforcement is required but no sandbox backend is configured (ADR-0019 D6, no fallback exists)")
		}
		var closePolicy func()
		execPath, execArgs, execEnv, verified, closePolicy, err = p.buildLaunch(ctx, req, childEnv)
		if err != nil {
			return kindFile, EnvOutcome{}, err
		}
		defer closePolicy()
		if p.Transporter != nil && p.exec == nil {
			// The launcher owns the preparation (ADR-0093 Dogfood D3): under the
			// kubernetes launcher the agent runs in a pod, so the preparation
			// runs in a pod of its own, named from the id in Env — never argv.
			plan := acp.LaunchPlan{
				Path:     execPath,
				Args:     execArgs,
				Env:      append(execEnv, envPrepareIDEnv+"="+req.ConversationID),
				Dir:      req.RepoDir,
				Verified: verified,
			}
			p.logger().Info("environment prepare via launcher",
				slog.String("conversation_id", req.ConversationID))
			stdout, lines, err = p.runTransport(ctx, plan)
		} else {
			stdout, lines, err = p.runExec(ctx, execPath, execArgs, execEnv)
		}
	} else {
		// The worker's mode does not demand a sandboxed preparation: answer
		// plainly, exactly as APMSandbox answers a non-required resolve.
		bin := p.binary()
		if bin == "" {
			return kindFile, EnvOutcome{}, errors.New("worker: environment prepare: the worker's own executable could not be located")
		}
		execPath, execArgs, execEnv = bin, args, childEnv
		stdout, lines, err = p.runExec(ctx, execPath, execArgs, execEnv)
	}
	// The run happened: mark the use now, success or failure — a preparation
	// that failed still substituted into /nix, and a half-built profile must
	// not be collectible while the chat lives.
	p.touchGCUsedMarker(req.ConversationID)
	outcome := EnvOutcome{Ran: true, LogTail: envLogTail(lines)}
	if err != nil {
		// The failure carries the log tail (bounded): the subcommand's
		// contract is exit 1 with stderr and no stdout.
		// The error names the failure in one readable line — the log's last
		// "error:" line when it has one — and the full tail travels as
		// LogTail (the failed card's Log). Joining the whole tail into the
		// error put a flattened Nix stack trace in the card's headline
		// (screenshot review of the malicious flake's failed card).
		return kindFile, outcome, &EnvFailure{Line: envFailureLine(outcome.LogTail), Err: err}
	}
	var res environment.Result
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &res); err != nil {
		return kindFile, outcome, fmt.Errorf("worker: environment prepare %s: the env-prepare answer is not one Result line: %w", det.Kind, err)
	}
	// The child ran repository code, so its answer is input, not truth: the
	// kind and file are the worker's own detection, and PATH, env and grants
	// pass the same rules a parser applies (grants recomputed, never taken).
	res = environment.Sanitize(res, toolchainRoots()...)
	res.Cached = false
	res.Kind, res.File = det.Kind, det.File
	return res, outcome, nil
}

// buildLaunch builds the sandboxed preparation launch the APMSandbox way: the
// setup profile (its own egress allowlist), the repository/home/scratch grants
// plus the optional toolchain roots, the worker binary's directory as a read
// grant, and the from-scratch environment. It returns the exec tuple the
// preparation execs, the verification the chain earned for this launch (nil
// only if the chain produced none), and the releaser for the private profile
// slot.
func (p *EnvPreparer) buildLaunch(ctx context.Context, req EnvRequest, childEnv []string) (string, []string, []string, *acp.Verification, func(), error) {
	noop := func() {}
	hosts, err := p.egressAllow()
	if err != nil {
		return "", nil, nil, nil, noop, err
	}
	unitID := "env-" + req.ConversationID
	up, err := openUnitProfile(p.PolicyDir, unitID, nono.ProfileAPMResolve, nono.NetworkAllowlisted, hosts)
	if err != nil {
		return "", nil, nil, nil, noop, fmt.Errorf("worker: environment prepare could not be sandboxed: materializing the setup profile: %w", err)
	}
	closePolicy := func() { closeUnitProfile(p.logger(), "env_prepare", unitID, up) }

	bin := p.binary()
	if bin == "" {
		closePolicy()
		return "", nil, nil, nil, noop, errors.New("worker: environment prepare could not be sandboxed: the worker's own executable could not be located")
	}
	binPath, err := exec.LookPath(bin)
	if err != nil {
		closePolicy()
		return "", nil, nil, nil, noop, fmt.Errorf("worker: environment prepare could not be sandboxed: the worker's own executable %q is not runnable: %w", bin, err)
	}
	// Resolve before the launch is built, the same way the apm resolve does:
	// Landlock checks exec/read on the RESOLVED target, so the read grant must
	// cover the resolved binary's directory, not a symlink's own.
	if resolved, rerr := filepath.EvalSymlinks(binPath); rerr == nil {
		binPath = filepath.Clean(resolved)
	}

	grants := []wsgit.Grant{
		{Role: wsgit.RoleCheckout, Path: req.RepoDir},
		{Role: wsgit.RoleAgentHome, Path: req.Home},
		{Role: wsgit.RoleScratch, Path: req.Scratch},
	}
	// The preparation's own argv, including the per-chat GC root when the
	// feature is on — the same args the plain path runs.
	launchArgs := envPrepareArgs(req)
	if root := p.envPrepGCRoot(req.ConversationID); root != "" {
		launchArgs = append(launchArgs, "--gc-root", root)
	}
	// The toolchain roots are optional (ADR-0093: /toolchains and /nix may not
	// exist on a node that has no toolchain volume yet): a grant on an absent
	// path is refused by the plan check, so absent roots are skipped, not
	// forced.
	for _, root := range []string{"/toolchains", "/nix"} {
		if st, serr := os.Stat(root); serr == nil && st.IsDir() {
			grants = append(grants, wsgit.Grant{Role: wsgit.RoleScratch, Path: root})
		}
	}
	// A chat clone is `git clone --shared` (ADR-0091): its objects live in the
	// project mirror, named by objects/info/alternates. Nix fetches a flake in
	// a git repository as git+file through libgit2, which follows the
	// alternates, so the preparation reads them too — without the grant,
	// production's flake preparation failed with "getting Git object ...:
	// object not found" (chat 01a255ee).
	for _, dir := range cloneAlternates(req.RepoDir) {
		grants = append(grants, wsgit.Grant{Role: wsgit.RoleMirrorRead, Path: dir, AccessLevel: wsgit.AccessReadOnly})
	}

	spec := nono.LaunchSpec{
		Profile: up.Profile(),
		Plan: wsgit.LaunchPlan{
			// The preparation has no run workspace to bind: the grants it asks
			// for are the repository, the unit's home and scratch alone.
			Grants:        grants,
			LauncherHome:  p.LauncherHome,
			AgentHome:     req.Home,
			Cwd:           req.RepoDir,
			CommitGranted: false,
		},
		LauncherHome: p.LauncherHome,
		AdapterPath:  binPath,
		AdapterArgs:  launchArgs,
		// HOME is applied by the launcher's env hop (BuildLaunchArgv appends
		// HOME=<agent home> and refuses a caller-supplied HOME), so the child
		// env's HOME entry is dropped here — the same hop APMSandbox uses.
		AdapterEnv: adapterEnvForLaunch(childEnv),
		ToolReads:  []string{filepath.Dir(binPath)},
		BlockNet:   false, // a preparation must fetch: never --block-net (ADR-0093)
	}
	if err := spec.Plan.Check(); err != nil {
		closePolicy()
		return "", nil, nil, nil, noop, fmt.Errorf("worker: environment prepare could not be sandboxed: the preparation launch plan is not grantable: %w", err)
	}
	vres, err := p.Sandbox.Verify(ctx, spec)
	if err != nil {
		closePolicy()
		return "", nil, nil, nil, noop, fmt.Errorf("worker: environment prepare could not be sandboxed: the sandbox verification refused the preparation launch: %w", err)
	}
	launchArgv, err := spec.BuildLaunchArgv()
	if err != nil {
		closePolicy()
		return "", nil, nil, nil, noop, fmt.Errorf("worker: environment prepare could not be sandboxed: the preparation launch argv: %w", err)
	}
	// The chain's output travels with the plan in the same shape the turn
	// loop attaches to an agent launch (verification(res, plan)): what the
	// journal says and what the kernel saw are the same object.
	return p.sandboxBinary(), launchArgv, p.launcherEnv(), verification(vres, spec.Plan), closePolicy, nil
}

// childEnv builds the preparation child's environment from scratch: the fixed
// passlist plus the kind's own settings when the worker has them. NOTHING
// else from os.Environ() reaches the child — no credentials, no
// COMMUNICATION_* values (ADR-0093 Decision 2).
func (p *EnvPreparer) childEnv(req EnvRequest) []string {
	env := []string{
		"PATH=" + envPrepareFixedPath,
		"HOME=" + req.Home,
		"TMPDIR=" + req.Scratch,
		"XDG_CACHE_HOME=" + filepath.Join(req.Scratch, "xdg-cache"),
		"XDG_CONFIG_HOME=" + filepath.Join(req.Scratch, "xdg-config"),
	}
	for _, name := range []string{"MISE_DATA_DIR", "MISE_CACHE_DIR", "NIX_CONFIG"} {
		v, ok := os.LookupEnv(name)
		if !ok || v == "" {
			continue
		}
		// The image points mise at the node toolchain volume (/toolchains/…),
		// which is a runtime mount: where it is absent (the lab, a plain
		// docker run) mise could not create it and failed the preparation
		// ("create_dir_all: /toolchains/mise/shims: Permission denied",
		// Acceptance 48164324481). Without the setting mise keeps its data
		// under the chat's own HOME, which is writable and lives as long as
		// the chat.
		if name != "NIX_CONFIG" && !toolchainParentExists(v) {
			continue
		}
		env = append(env, name+"="+v)
	}
	return env
}

// toolchainParentExists reports whether dir's parent is an existing
// directory: the toolchain volume is mounted (the data dir itself may still
// be created by the tool on first use).
var toolchainParentExists = func(dir string) bool {
	st, err := os.Stat(filepath.Dir(filepath.Clean(dir)))
	return err == nil && st.IsDir()
}

// runTransport starts the preparation through the launcher seam (ADR-0082 §8,
// ADR-0093 Dogfood D3) and collects exactly what runExec collects: the
// bounded stdout and the stderr lines with the "env: " prefix stripped. The
// timeout applies exactly as the local path's: when the deadline passes the
// transport is signalled (the same kill exec.CommandContext applies) and the
// run answers with the timeout error. A non-nil Wait error is the failure
// shape runExec's error produces, so the caller's handling is shared.
func (p *EnvPreparer) runTransport(ctx context.Context, plan acp.LaunchPlan) ([]byte, []string, error) {
	cctx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()

	t, err := p.Transporter.Start(cctx, plan)
	if err != nil {
		return nil, nil, fmt.Errorf("worker: environment prepare: the launcher refused the preparation: %w", err)
	}
	// The subcommand reads no stdin: hang the pipe up at once.
	_ = t.Stdin().Close()

	// The timeout watchdog: the local path's exec.CommandContext kills the
	// child when its context is done; this is the same kill for a transport.
	finished := make(chan struct{})
	go func() {
		select {
		case <-cctx.Done():
			_ = t.Signal(syscall.SIGKILL)
		case <-finished:
		}
	}()

	// Transports keep stderr in a bounded buffer (never a pipe the child can
	// fill and block on), so stdout is read alone here and stderr after Wait.
	// Stderr is a bounded snapshot on every transport, safe to read while
	// the process runs: the progress watcher samples it.
	stopProgress := watchEnvProgress(ctx, func() string {
		var b bytes.Buffer
		if r := t.Stderr(); r != nil {
			_, _ = io.Copy(&b, r)
		}
		return b.String()
	})
	stdout, rerr := io.ReadAll(io.LimitReader(t.Stdout(), envTransportStdoutCap+1))
	if rerr != nil || len(stdout) > envTransportStdoutCap {
		_ = t.Signal(syscall.SIGKILL)
	}
	werr := t.Wait()
	stopProgress()
	close(finished)
	// Stderr after Wait: a transport's Stderr is a bounded snapshot of what
	// the process wrote so far (the pod transport's is exactly that), so
	// reading it at launch returned nothing — production's failed flake
	// preparation reported "no output" (chat 01a255ee).
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, t.Stderr())
	lines := envStripLines(buf.String())
	_ = t.Close()

	if len(stdout) > envTransportStdoutCap {
		return nil, lines, fmt.Errorf("worker: environment prepare: the preparation's stdout exceeded the %d-byte cap: it is not one Result line", envTransportStdoutCap)
	}
	if rerr != nil {
		return stdout, lines, fmt.Errorf("worker: environment prepare: reading the preparation's stdout: %w", rerr)
	}
	if werr != nil {
		return stdout, lines, werr
	}
	if ctx.Err() == nil && cctx.Err() != nil {
		return stdout, lines, fmt.Errorf("worker: environment prepare: timed out after %s", p.timeout())
	}
	return stdout, lines, nil
}

// runExec execs the preparation (the real exec, or the seam a test replaced)
// and collects the child's stderr into log lines with the "env: " prefix
// stripped. The timeout kills the whole process.
func (p *EnvPreparer) runExec(ctx context.Context, execPath string, args, env []string) ([]byte, []string, error) {
	if p.exec != nil {
		return p.exec(ctx, execPath, args, env)
	}
	cctx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()

	cmd := exec.CommandContext(cctx, execPath, args...) //nolint:gosec // argv only
	cmd.Env = env
	var stdout bytes.Buffer
	var stderr lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	stopProgress := watchEnvProgress(ctx, stderr.String)
	err := cmd.Run()
	stopProgress()
	lines := envStripLines(stderr.String())
	if err != nil {
		return stdout.Bytes(), lines, err
	}
	return stdout.Bytes(), lines, nil
}

// envStripLines splits a stream into lines and strips the "env: " prefix the
// subcommand puts on every forwarded line, keeping the last envLogTailCap.
func envStripLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		out = append(out, strings.TrimPrefix(line, "env: "))
	}
	if len(out) > envLogTailCap {
		out = out[len(out)-envLogTailCap:]
	}
	return out
}

// EnvFailure is a preparation that ran and failed. Error() keeps the whole
// chain for the worker's log; Line is the one sentence a person reads on the
// failed card (conversation.environment.failed's error): the log's own
// "error:" line, without the pod and exit-code plumbing in front of it.
type EnvFailure struct {
	Line string
	Err  error
}

func (e *EnvFailure) Error() string {
	return fmt.Sprintf("worker: environment prepare: %v: %s", e.Err, e.Line)
}

func (e *EnvFailure) Unwrap() error { return e.Err }

// envFailureLine picks the line that says why a preparation failed: the last
// line carrying "error:" (Nix, devenv, mise and devbox all print one), else
// the last line; bounded to 400 bytes.
func envFailureLine(lines []string) string {
	pick := ""
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if pick == "" {
			pick = line
		}
		if strings.Contains(strings.ToLower(line), "error:") {
			pick = line
			break
		}
	}
	if pick == "" {
		return "no output"
	}
	if len(pick) > 400 {
		pick = pick[:400]
	}
	return pick
}

// boundedEnvText renders a failure's log tail into one bounded line for the
// error message: the last lines joined, capped, never a secret value (the
// subcommand never logs values, and this caps what is left).
func boundedEnvText(lines []string) string {
	if len(lines) == 0 {
		return "no output"
	}
	joined := strings.Join(lines, "; ")
	if len(joined) > 400 {
		joined = joined[len(joined)-400:]
	}
	return joined
}

// cacheKey is kind + sha256(the declaration file's bytes) + sha256(the
// env-prepare binary's own bytes): a preparation is valid only for the exact
// declaration and the exact code that read it.
func (p *EnvPreparer) cacheKey(req EnvRequest, det environment.Detection) (string, error) {
	binSum, err := p.binarySHA()
	if err != nil {
		return "", err
	}
	fileSum := ""
	if det.File != "" {
		b, rerr := os.ReadFile(filepath.Join(req.RepoDir, filepath.FromSlash(det.File)))
		if rerr != nil {
			// The declaration file vanished between detection and keying: the
			// file digest is simply unknown, and the binary digest still
			// pins the reading code.
			fileSum = "missing"
		} else {
			sum := sha256.Sum256(b)
			fileSum = hex.EncodeToString(sum[:])
		}
	}
	return string(det.Kind) + ":" + fileSum + ":" + binSum, nil
}

// binarySHA is the sha256 of the worker's own executable, computed once.
func (p *EnvPreparer) binarySHA() (string, error) {
	p.binDigestOnce.Do(func() {
		path := p.binary()
		if path == "" {
			p.binDigestErr = errors.New("worker: the worker's own executable could not be located")
			return
		}
		b, err := os.ReadFile(path)
		if err != nil {
			p.binDigestErr = fmt.Errorf("worker: read the worker's own executable for the cache key: %w", err)
			return
		}
		sum := sha256.Sum256(b)
		p.binDigest = hex.EncodeToString(sum[:])
	})
	return p.binDigest, p.binDigestErr
}

// cachePath is the per-conversation cache file. The conversation id is a
// uuid the control plane minted; the clean keeps a stray separator from ever
// turning the name into a path walk.
func (p *EnvPreparer) cachePath(conversationID string) string {
	return filepath.Join(p.CacheDir, filepath.Clean(conversationID)+".json")
}

// loadCache answers a warm preparation for this conversation under this key.
// A missing, unreadable, malformed or stale-key file is a miss, never an
// error: a cold cache costs time, it does not fail the turn.
func (p *EnvPreparer) loadCache(conversationID, key string) (environment.Result, bool) {
	if p.CacheDir == "" || conversationID == "" {
		return environment.Result{}, false
	}
	b, err := os.ReadFile(p.cachePath(conversationID))
	if err != nil {
		return environment.Result{}, false
	}
	var entry envCacheEntry
	if json.Unmarshal(b, &entry) != nil || entry.Key != key {
		return environment.Result{}, false
	}
	if entry.Result.Kind == environment.KindNone {
		return environment.Result{}, false
	}
	return entry.Result, true
}

// storeCache writes the preparation for the next turn. Best effort: a write
// failure is logged, never returned — the next preparation simply runs cold.
func (p *EnvPreparer) storeCache(conversationID, key string, res environment.Result) {
	if p.CacheDir == "" || conversationID == "" {
		return
	}
	if err := os.MkdirAll(p.CacheDir, 0o700); err != nil {
		p.logger().Warn("environment prepare: the cache directory could not be created",
			slog.String("error", err.Error()))
		return
	}
	b, err := json.Marshal(envCacheEntry{Key: key, Result: res})
	if err != nil {
		return
	}
	path := p.cachePath(conversationID)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		if err := os.Rename(tmp, path); err != nil {
			p.logger().Warn("environment prepare: the cache file could not be published",
				slog.String("error", err.Error()))
		}
	}
}

// envPrepGCRoot is the per-conversation GC root path the preparation carries
// in its argv, or "" when the feature is off or the conversation id is empty.
// The conversation id is a control-plane-minted uuid; Clean keeps a stray
// separator from turning the name into a path walk.
func (p *EnvPreparer) envPrepGCRoot(conversationID string) string {
	if p.NixGCRootDir == "" || conversationID == "" {
		return ""
	}
	return filepath.Join(p.NixGCRootDir, "chat-"+filepath.Clean(conversationID))
}

// touchGCUsedMarker writes or refreshes the per-chat use marker (ADR-0093
// §5): chat-<conversation id>.used under NixGCRootDir, mode 0644, mtime now.
// NixGC collects a chat's profile root when the marker is older than MaxAge;
// every Prepare that detects a kind (cache hit or cold run, success or
// failure) refreshes it. Best effort: a failure is a warning, never a
// preparation failure — an unrootable path costs a GC cycle, not a turn.
func (p *EnvPreparer) touchGCUsedMarker(conversationID string) {
	if p.NixGCRootDir == "" || conversationID == "" {
		return
	}
	path := filepath.Join(p.NixGCRootDir, "chat-"+filepath.Clean(conversationID)+".used")
	if err := os.MkdirAll(p.NixGCRootDir, 0o755); err != nil {
		p.logger().Warn("environment prepare: the nix gc root directory could not be created",
			slog.String("path", p.NixGCRootDir), slog.String("error", err.Error()))
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		_ = f.Close()
	} else {
		p.logger().Warn("environment prepare: the nix gc use marker could not be created",
			slog.String("path", path), slog.String("error", err.Error()))
		return
	}
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		p.logger().Warn("environment prepare: the nix gc use marker could not be refreshed",
			slog.String("path", path), slog.String("error", err.Error()))
	}
}

type envStartedKey struct{}

// WithEnvStarted carries a callback Prepare calls when a cold preparation is
// about to run (never for a cached hit or a none-kind repository), so the
// turn loop can journal conversation.environment.preparing first.
func WithEnvStarted(ctx context.Context, fn func(kind, file string)) context.Context {
	return context.WithValue(ctx, envStartedKey{}, fn)
}

type envProgressKey struct{}

// WithEnvProgress carries a callback Prepare calls while a cold preparation
// runs: every envProgressEvery, when the log moved, with its last
// envProgressTailCap lines ("env: " prefix stripped, not yet redacted — the
// turn loop redacts before journalling). Never called for a cached hit.
func WithEnvProgress(ctx context.Context, fn func(tail []string)) context.Context {
	return context.WithValue(ctx, envProgressKey{}, fn)
}

// envProgressEvery is a var so tests can tick fast.
var envProgressEvery = 3 * time.Second

const envProgressTailCap = 8

// watchEnvProgress polls snap until stop is called and hands fn each new
// tail. A nil fn watches nothing.
func watchEnvProgress(ctx context.Context, snap func() string) (stop func()) {
	fn, _ := ctx.Value(envProgressKey{}).(func(tail []string))
	if fn == nil {
		return func() {}
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		tick := time.NewTicker(envProgressEvery)
		defer tick.Stop()
		last := ""
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			lines := envStripLines(snap())
			if len(lines) > envProgressTailCap {
				lines = lines[len(lines)-envProgressTailCap:]
			}
			key := strings.Join(lines, "\n")
			if len(lines) == 0 || key == last {
				continue
			}
			last = key
			fn(lines)
		}
	}()
	return func() { close(done); <-finished }
}

// lockedBuffer is a bytes.Buffer the exec path's stderr writes into while
// the progress watcher reads snapshots of it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// toolchainRoots are the directories a prepared environment may be granted
// read access under (besides /nix/store): the node toolchain volume and the
// worker's own mise data dir when it lives elsewhere.
func toolchainRoots() []string {
	roots := []string{"/toolchains"}
	if d := strings.TrimSpace(os.Getenv("MISE_DATA_DIR")); d != "" && filepath.IsAbs(d) {
		roots = append(roots, d)
	}
	return roots
}

// maxAlternates bounds how many alternate object directories one clone may
// name (and how deep the chain is followed).
const maxAlternates = 8

// cloneAlternates returns the absolute, existing object directories a
// repository's objects/info/alternates names, following an alternate's own
// alternates once more (a mirror may borrow too). A repository without the
// file, or a .git that is not a directory, has none.
func cloneAlternates(repoDir string) []string {
	var out []string
	seen := map[string]bool{}
	var walk func(objectsDir string, depth int)
	walk = func(objectsDir string, depth int) {
		raw, err := os.ReadFile(filepath.Join(objectsDir, "info", "alternates"))
		if err != nil {
			return
		}
		for _, line := range strings.Split(string(raw), "\n") {
			dir := strings.TrimSpace(line)
			if dir == "" || strings.HasPrefix(dir, "#") {
				continue
			}
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(objectsDir, dir)
			}
			dir = filepath.Clean(dir)
			if seen[dir] || len(out) >= maxAlternates {
				continue
			}
			if st, err := os.Stat(dir); err != nil || !st.IsDir() {
				continue
			}
			seen[dir] = true
			out = append(out, dir)
			if depth < 1 {
				walk(dir, depth+1)
			}
		}
	}
	walk(filepath.Join(repoDir, ".git", "objects"), 0)
	return out
}

// toolchainGrants is the read-only grant set ADR-0093 adds to a unit's plan:
// each prepared ReadOnlyDirs entry as a read grant. The role is the plan's
// existing read-only role (mirror_read) narrowed explicitly — a dedicated
// "toolchain" role would have to travel through the wire vocabulary in
// api/openapi.yaml and the generated UI schema, which is a contract change of
// its own.
//
// Each directory is granted by its resolved path: nono resolves symlinks before
// it asserts the grant list, so a mise alias (installs/node/24 ->
// installs/node/24.23.0) granted as written was refused as a rule the plan
// never asked for (production chat 01a2563a, grant_mismatch). The preparation
// can write the toolchain cache, so a resolved target must still lie under a
// toolchain root or the store; one that escapes is dropped, never granted.
func toolchainGrants(res environment.Result) []wsgit.Grant {
	roots := append(toolchainRoots(), nixStorePath)
	var out []wsgit.Grant
	seen := map[string]bool{}
	for _, dir := range res.ReadOnlyDirs {
		if dir == "" {
			continue
		}
		resolved, ok := resolveUnder(dir, roots)
		if !ok || seen[resolved] {
			continue
		}
		seen[resolved] = true
		out = append(out, wsgit.Grant{Role: wsgit.RoleMirrorRead, Path: resolved, AccessLevel: wsgit.AccessReadOnly})
	}
	return out
}

// nixStorePath is the Nix store the agent reads its toolchain from.
const nixStorePath = "/nix/store"

// resolveUnder resolves dir's symlinks and reports the result when it lies
// under one of roots. A directory that cannot be resolved (not present on
// this worker) is kept as written: nono resolves nothing there either.
func resolveUnder(dir string, roots []string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return dir, true
	}
	for _, r := range roots {
		if resolved == r || strings.HasPrefix(resolved, strings.TrimSuffix(r, "/")+"/") {
			return resolved, true
		}
	}
	return "", false
}

// applyEnvResult applies a prepared environment to the agent's launch env:
// Result.PathEntries are PREPENDED to PATH (in order), and Result.Env's
// entries are added only when the worker has not already set the name — the
// worker's values win (ADR-0093 Decision 3). Result.Env never contains PATH,
// and a PATH entry in it would be dropped anyway.
func applyEnvResult(env []string, res environment.Result) []string {
	if len(res.PathEntries) == 0 && len(res.Env) == 0 {
		return env
	}
	prefix := strings.Join(res.PathEntries, ":")
	out := make([]string, 0, len(env)+len(res.Env))
	seen := map[string]bool{}
	for _, kv := range env {
		name, value, ok := strings.Cut(kv, "=")
		if !ok {
			out = append(out, kv)
			continue
		}
		seen[name] = true
		if name == "PATH" && prefix != "" {
			if value == "" {
				kv = "PATH=" + prefix
			} else {
				kv = "PATH=" + prefix + ":" + value
			}
		}
		out = append(out, kv)
	}
	names := make([]string, 0, len(res.Env))
	for name := range res.Env {
		names = append(names, name)
	}
	sort.Strings(names) // deterministic order: the launch env is reproducible
	for _, name := range names {
		if name == "PATH" || name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name+"="+res.Env[name])
	}
	return out
}

// egressAllow resolves the setup egress allowlist: the field if it was set,
// else the environment, else the shipped union allowlist.
func (p *EnvPreparer) egressAllow() ([]string, error) {
	configured := p.EgressAllow
	if len(configured) == 0 {
		if raw, ok := os.LookupEnv(EnvCommunicationEnvEgressAllow); ok && strings.TrimSpace(raw) != "" {
			configured = strings.Split(raw, ",")
		}
	}
	if len(configured) == 0 {
		return append([]string(nil), defaultEnvEgressHosts...), nil
	}
	hosts, err := nono.NormalizeEgressHosts(configured)
	if err != nil {
		return nil, fmt.Errorf("worker: %s: %w", EnvCommunicationEnvEgressAllow, err)
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("worker: %s names no host: a preparation must allowlist the download hosts", EnvCommunicationEnvEgressAllow)
	}
	return hosts, nil
}

// timeout resolves the per-preparation timeout: the field if set, else the
// environment, else the default.
func (p *EnvPreparer) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	if raw, ok := os.LookupEnv(EnvCommunicationEnvTimeout); ok {
		if d, err := time.ParseDuration(strings.TrimSpace(raw)); err == nil && d > 0 {
			return d
		}
	}
	return DefaultEnvPrepareTimeout
}

// binary is the worker's own executable: the configured path, else this
// process's executable.
func (p *EnvPreparer) binary() string {
	if p.Binary != "" {
		return p.Binary
	}
	if exe, err := os.Executable(); err == nil {
		return exe
	}
	return ""
}

func (p *EnvPreparer) enforcement() domain.EnforcementMode {
	if p.Enforcement == "" {
		return domain.EnforceRequired
	}
	return p.Enforcement
}

func (p *EnvPreparer) logger() *slog.Logger {
	if p.Logger != nil {
		return p.Logger
	}
	return slog.Default()
}

// sandboxBinary is the nono executable the preparation's launch runs under.
func (p *EnvPreparer) sandboxBinary() string {
	if p.SandboxPath != "" {
		return p.SandboxPath
	}
	return "nono"
}

// launcherEnv is nono's own environment for the preparation's launch — never
// the child env and never os.Environ(): the HOME here is what nono derives
// its protected state root from (probe C-H1), and the child gets
// HOME=<unit home> through the launcher's env hop.
func (p *EnvPreparer) launcherEnv() []string {
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	home := p.LauncherHome
	if home == "" {
		return []string{"PATH=" + path}
	}
	return []string{
		"PATH=" + path,
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
	}
}

// envLogTail keeps the outcome's log tail bounded.
func envLogTail(lines []string) []string {
	if len(lines) <= envLogTailCap {
		return lines
	}
	return lines[len(lines)-envLogTailCap:]
}

// envPrepareArgs is the subcommand's argv: the repository, the chat's own home
// (inside the sandbox the process HOME is nono's launcher home, which is not
// granted, so the tools could not create ~/.local), and the repository's
// override — without it the subcommand re-detected on its own and prepared
// mise.toml for a repository set to flake.
func envPrepareArgs(req EnvRequest) []string {
	args := []string{"env-prepare", "--repo", req.RepoDir}
	if req.Home != "" {
		args = append(args, "--home", req.Home)
	}
	if req.Scratch != "" {
		args = append(args, "--tmpdir", req.Scratch)
	}
	if o := strings.TrimSpace(req.Override); o != "" {
		args = append(args, "--override", o)
	}
	return args
}
