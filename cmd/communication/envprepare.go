package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/dbirks/communication/internal/environment"
)

// env-prepare is the subcommand the worker runs INSIDE a chat sandbox (nono, or
// the chat pod under ADR-0092) before the agent starts: it detects the
// repository's declared toolchain (ADR-0093), runs the matching tool under a
// scrubbed environment, and prints one normalized Result line on stdout.
//
// The security rules this carries:
//   - the tool runs with an environment built from scratch — a fixed passlist
//     plus the kind's own settings — so no COMMUNICATION_* variable, token or
//     harness credential ever reaches repository hooks or plugin scripts;
//   - the tool's stdout is parsed, never echoed; its stderr is forwarded with
//     an "env: " prefix, capped, and variable VALUES are never logged;
//   - stdout is exactly one machine-readable line, and on any failure there is
//     no stdout at all.

// envPrepareDefaultTimeout is the default per-tool timeout; --timeout overrides
// it.
const envPrepareDefaultTimeout = 15 * time.Minute

// miseEgressHosts are the download hosts the mise kinds need (ADR-0093 setup
// egress allowlist).
var miseEgressHosts = []string{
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
	// mise verifies aqua-installed tools' attestations against the sigstore
	// TUF root (environments run 48055274632: "tuf-repo-cdn.sigstore.dev ...
	// tunnel error").
	"tuf-repo-cdn.sigstore.dev",
	"rekor.sigstore.dev",
}

// nixEgressHosts are the download hosts the nix-based kinds need.
var nixEgressHosts = []string{
	"cache.nixos.org",
	"github.com",
	"api.github.com",
	"codeload.github.com",
	"channels.nixos.org",
	// devbox resolves `nodejs@24`-style package versions through this search
	// API before it touches Nix (environments run 48053728958).
	"www.nixsearch.com",
}

// envPreparePassThrough are the only variables carried from the process
// environment into the tool's scrubbed environment, and only when set.
//
// The proxy variables are the sandbox's own: under an allowlisted network nono
// blocks direct connects and hands the child HTTPS_PROXY (a CONNECT proxy that
// enforces the setup allowlist), plus a CA file only when it intercepts TLS.
// Dropping them made every download a direct connect, which Landlock refuses
// (production chat 01a2555f: mise's go and node installs, "tcp connect error:
// Permission denied"). They are set by the launcher, not by the repository, so
// passing them on is not the repository's environment reaching the tool.
var envPreparePassThrough = []string{
	"PATH", "HOME", "TMPDIR",
	"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
	"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY",
	"https_proxy", "http_proxy", "all_proxy", "no_proxy",
	"SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS",
}

// runEnvPrepare is the `communication env-prepare` entry point.
func runEnvPrepare(args []string, stdout, stderr io.Writer) int {
	args, err := applyEnvPrepareHome(args)
	if err != nil {
		fmt.Fprintf(stderr, "env-prepare: %v\n", err)
		return 2
	}
	repo, override, timeout, gcRoot, err := parseEnvPrepareArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "env-prepare: %v\n", err)
		return 2
	}
	return envPrepare(context.Background(), repo, override, timeout, gcRoot, stdout, stderr)
}

// parseEnvPrepareArgs reads --repo <dir> [--override auto|none|<kind>]
// [--timeout <dur>] [--gc-root <abs path>]. Both --flag value and
// --flag=value are accepted. --gc-root is ADR-0093 §5: the optional absolute,
// clean path under the node's GC roots the flake kind turns into a profile
// (see prepareKind); every other kind ignores it.
func parseEnvPrepareArgs(args []string) (repo, override string, timeout time.Duration, gcRoot string, err error) {
	override = "auto"
	timeout = envPrepareDefaultTimeout
	repo = ""
	fail := func(e error) (string, string, time.Duration, string, error) {
		return "", "", 0, "", e
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, value := arg, ""
		hasValue := false
		if strings.HasPrefix(arg, "--") {
			if eq := strings.IndexByte(arg, '='); eq >= 0 {
				name, value, hasValue = arg[:eq], arg[eq+1:], true
			}
		}
		get := func() (string, error) {
			if hasValue {
				return value, nil
			}
			if i+1 >= len(args) {
				return "", fmt.Errorf("flag %s needs a value", name)
			}
			i++
			return args[i], nil
		}
		switch name {
		case "--repo":
			v, e := get()
			if e != nil {
				return fail(e)
			}
			repo = v
		case "--override":
			v, e := get()
			if e != nil {
				return fail(e)
			}
			override = v
		case "--timeout":
			v, e := get()
			if e != nil {
				return fail(e)
			}
			d, e := time.ParseDuration(v)
			if e != nil {
				return fail(fmt.Errorf("invalid --timeout %q", v))
			}
			timeout = d
		case "--gc-root":
			v, e := get()
			if e != nil {
				return fail(e)
			}
			gcRoot = v
		default:
			return fail(fmt.Errorf("unknown flag %q", arg))
		}
	}
	if repo == "" {
		return fail(fmt.Errorf("--repo is required"))
	}
	return repo, override, timeout, gcRoot, nil
}

// envPrepare detects the repository's kind and prepares its environment. It
// returns the process exit code: 0 with one Result line on stdout, or 1 with
// the failure on stderr and NO stdout.
func envPrepare(ctx context.Context, repo, override string, timeout time.Duration, gcRoot string, stdout, stderr io.Writer) int {
	if gcRoot != "" {
		// The worker passes the per-chat root under the node's GC roots; a
		// relative or unclean path would land the profile anywhere, so it is
		// refused before anything runs.
		if !filepath.IsAbs(gcRoot) || gcRoot != filepath.Clean(gcRoot) {
			fmt.Fprintf(stderr, "env-prepare: --gc-root must be an absolute, clean path, got %q\n", gcRoot)
			return 1
		}
	}
	start := time.Now()
	det, err := environment.Detect(repo, override)
	if err != nil {
		fmt.Fprintf(stderr, "env-prepare: %v\n", err)
		return 1
	}
	if det.Kind == environment.KindNone {
		return writeEnvResult(stdout, emptyEnvResult())
	}
	res, err := prepareKind(ctx, repo, det, timeout, gcRoot, start, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "env-prepare: %s %s: %v\n", det.Kind, det.File, err)
		return 1
	}
	return writeEnvResult(stdout, res)
}

// emptyEnvResult is the normalized result for a repository that declares no
// environment: the base image, nothing prepended, nothing granted.
func emptyEnvResult() environment.Result {
	return environment.Result{
		Kind:           environment.KindNone,
		Versions:       map[string]string{},
		PathEntries:    []string{},
		Env:            map[string]string{},
		ReadOnlyDirs:   []string{},
		WritableCaches: []string{},
		EgressHosts:    []string{},
	}
}

// writeEnvResult prints the single stdout line: the Result as JSON.
func writeEnvResult(stdout io.Writer, res environment.Result) int {
	b, err := json.Marshal(res)
	if err != nil {
		return 1
	}
	stdout.Write(append(b, '\n'))
	return 0
}

// applyEnvPrepareHome takes `--home <abs dir>` and `--tmpdir <abs dir>` out
// of args and makes them the tools' HOME and TMPDIR, dropping the XDG
// overrides so their state, data and cache default under the home. The
// worker passes the chat's own home and the unit's scratch: inside the
// sandbox nono replaces both with its launcher's, which are deliberately not
// granted (probe C-H1), so mise, devenv and devbox failed creating ~/.local
// (environments run 48053728958) and devenv failed creating /tmp/devenv-*
// (run 48055274632), both "Permission denied".
func applyEnvPrepareHome(args []string) ([]string, error) {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		var flag, val string
		switch {
		case a == "--home" || a == "--tmpdir":
			if i+1 >= len(args) {
				return nil, fmt.Errorf("flag %s needs a value", a)
			}
			flag, val = a, args[i+1]
			i++
		case strings.HasPrefix(a, "--home="):
			flag, val = "--home", strings.TrimPrefix(a, "--home=")
		case strings.HasPrefix(a, "--tmpdir="):
			flag, val = "--tmpdir", strings.TrimPrefix(a, "--tmpdir=")
		default:
			out = append(out, a)
			continue
		}
		if !filepath.IsAbs(val) || filepath.Clean(val) != val {
			return nil, fmt.Errorf("%s must be an absolute, clean path, got %q", flag, val)
		}
		if flag == "--tmpdir" {
			// devenv ignores TMPDIR by design and puts its runtime dir
			// under $XDG_RUNTIME_DIR or /tmp (devenv-core paths.rs).
			for _, x := range []string{"TMPDIR", "XDG_RUNTIME_DIR"} {
				if err := os.Setenv(x, val); err != nil {
					return nil, err
				}
			}
			continue
		}
		if err := os.Setenv("HOME", val); err != nil {
			return nil, err
		}
		for _, x := range []string{"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
			_ = os.Unsetenv(x)
		}
	}
	return out, nil
}

// scrubbedEnv builds the tool's environment from scratch: the fixed passlist
// (only when set in the process) plus the kind's own settings. Nothing else
// from os.Environ() reaches the tool — no tokens, no COMMUNICATION_* values.
func scrubbedEnv(kind environment.Kind, repo string) []string {
	env := make([]string, 0, 8)
	for _, name := range envPreparePassThrough {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	switch kind {
	case environment.KindMise, environment.KindToolVersions:
		env = append(env,
			"MISE_SAFE=1",
			"MISE_PARANOID=1",
			"MISE_YES=1",
			"MISE_TRUSTED_CONFIG_PATHS="+repo,
		)
		for _, name := range []string{"MISE_DATA_DIR", "MISE_CACHE_DIR"} {
			if v, ok := os.LookupEnv(name); ok {
				env = append(env, name+"="+v)
			}
		}
	case environment.KindFlake:
		if v, ok := os.LookupEnv("NIX_CONFIG"); ok {
			env = append(env, "NIX_CONFIG="+v)
		}
	case environment.KindDevenv:
		// devenv's embedded Nix opens "/" as a directory, which the
		// preparation's Landlock sandbox denies; the image's shim retries it
		// as O_PATH (worker/nixroot/nix-root-opath.c). Only when installed.
		if _, err := os.Stat(devenvRootShim); err == nil {
			env = append(env, "LD_PRELOAD="+devenvRootShim)
		}
	}
	return env
}

// devenvRootShim is where the worker image installs nix-root-opath.so; a var
// so a test can point it elsewhere.
var devenvRootShim = "/usr/local/lib/communication/nix-root-opath.so"

// prepareKind runs the tool for the detected kind under the scrubbed
// environment and assembles the normalized Result. The tool's stderr lines are
// forwarded to stderr (prefixed) as they arrive, so the worker can show the
// install's progress; past envLineStreamCap the rest is kept as a capped tail
// and flushed before returning, success or failure.
func prepareKind(ctx context.Context, repo string, det environment.Detection, timeout time.Duration, gcRoot string, start time.Time, stderr io.Writer) (environment.Result, error) {
	env := scrubbedEnv(det.Kind, repo)
	log := &envLineLog{out: stderr}
	defer log.flush(stderr)

	var (
		pathEntries []string
		envVars     map[string]string
		versions    = map[string]string{}
		egress      []string
		err         error
	)
	basePath := os.Getenv("PATH")

	switch det.Kind {
	case environment.KindMise, environment.KindToolVersions:
		if _, err = runEnvStep(ctx, "mise", []string{"install"}, repo, env, timeout, log); err != nil {
			return environment.Result{}, err
		}
		var out []byte
		if out, err = runEnvStep(ctx, "mise", []string{"env", "--json"}, repo, env, timeout, log); err != nil {
			return environment.Result{}, err
		}
		if pathEntries, envVars, err = environment.ParseMiseEnvJSON(out, basePath); err != nil {
			return environment.Result{}, err
		}
		// Versions are best effort: a failed or unparseable `mise ls`
		// leaves the map empty, it is never a preparation failure.
		if ls, lerr := runEnvStep(ctx, "mise", []string{"ls", "--current", "--json"}, repo, env, timeout, log); lerr == nil {
			versions = miseVersions(ls)
		}
		egress = miseEgressHosts
	case environment.KindFlake:
		args := []string{
			"print-dev-env", "--json", "--no-write-lock-file", "--option", "accept-flake-config", "false",
		}
		// ADR-0093 §5: with a GC root, the dev shell's path becomes a profile
		// symlink that is itself a GC root when it lives under
		// /nix/var/nix/gcroots — so the node's collector keeps it until the
		// marker (written by the worker's EnvPreparer) goes stale. Other kinds
		// keep their own roots inside the repository and never see gcRoot.
		if gcRoot != "" {
			if err := os.MkdirAll(filepath.Dir(gcRoot), 0o755); err != nil {
				return environment.Result{}, err
			}
			args = append(args, "--profile", gcRoot)
		}
		out, err := runEnvStep(ctx, "nix", args, repo, env, timeout, log)
		if err != nil {
			return environment.Result{}, err
		}
		if pathEntries, envVars, err = environment.ParseNixDevEnvJSON(out, basePath); err != nil {
			return environment.Result{}, err
		}
		versions = nixStoreVersions(pathEntries)
		egress = nixEgressHosts
	case environment.KindDevbox:
		if _, err = runEnvStep(ctx, "devbox", []string{"install"}, repo, env, timeout, log); err != nil {
			return environment.Result{}, err
		}
		var out []byte
		if out, err = runEnvStep(ctx, "devbox", []string{"shellenv"}, repo, env, timeout, log); err != nil {
			return environment.Result{}, err
		}
		if pathEntries, envVars, err = environment.ParseDevboxShellenv(out, basePath); err != nil {
			return environment.Result{}, err
		}
		versions = nixStoreVersions(pathEntries)
		egress = nixEgressHosts
	case environment.KindDevenv:
		out, err := runEnvStep(ctx, "devenv", []string{"shell", "--", "env", "-0"}, repo, env, timeout, log)
		if err != nil {
			return environment.Result{}, err
		}
		if pathEntries, envVars, err = environment.ParseEnvNUL(out, basePath); err != nil {
			return environment.Result{}, err
		}
		versions = nixStoreVersions(pathEntries)
		egress = nixEgressHosts
	default:
		return environment.Result{}, fmt.Errorf("unsupported kind %q", det.Kind)
	}

	if pathEntries == nil {
		pathEntries = []string{}
	}
	if envVars == nil {
		envVars = map[string]string{}
	}

	roots := []string{"/toolchains"}
	writable := []string{}
	if d := os.Getenv("MISE_DATA_DIR"); d != "" {
		roots = append(roots, d)
		for _, name := range []string{"MISE_DATA_DIR", "MISE_CACHE_DIR"} {
			if v, ok := os.LookupEnv(name); ok && v != "" {
				writable = append(writable, v)
			}
		}
	}
	if v, ok := os.LookupEnv("XDG_CACHE_HOME"); ok && v != "" {
		writable = append(writable, v)
	}

	return environment.Result{
		Kind:           det.Kind,
		File:           det.File,
		Versions:       versions,
		PathEntries:    pathEntries,
		Env:            envVars,
		ReadOnlyDirs:   environment.ToolchainDirs(pathEntries, roots...),
		WritableCaches: writable,
		EgressHosts:    egress,
		DurationMS:     time.Since(start).Milliseconds(),
		Cached:         false,
	}, nil
}

// runEnvStep runs one tool invocation with cwd = repo and the scrubbed
// environment. A tool missing from PATH is reported as such; --timeout kills
// the tool's whole process group. The tool's stdout is returned for parsing;
// its stderr goes to the line log, never to the caller's stderr directly.
func runEnvStep(ctx context.Context, name string, args []string, repo string, env []string, timeout time.Duration, log *envLineLog) ([]byte, error) {
	if _, err := exec.LookPath(name); err != nil {
		return nil, fmt.Errorf("%s is not installed in this image", name)
	}
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(stepCtx, name, args...)
	cmd.Dir = repo
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Kill the tool's process group, not just the tool: mise and nix fork
	// helpers that would otherwise outlive the timeout.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = log
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// envLineLog forwards a tool's stderr to the subcommand's stderr one complete
// line at a time, prefixed "env: ", as it arrives: the worker samples that
// stream for the "Preparing environment" card's live tail. After
// envLineStreamCap lines it stops forwarding and keeps only the last
// envLineLogCap, flushed at the end, so a chatty install cannot flood the
// worker.
type envLineLog struct {
	out      io.Writer
	buf      []byte
	lines    []string
	streamed int
	elided   int
}

const (
	envLineLogCap    = 200
	envLineStreamCap = 2000
)

func (l *envLineLog) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			break
		}
		l.push(string(l.buf[:i]))
		l.buf = l.buf[i+1:]
	}
	return len(p), nil
}

func (l *envLineLog) push(line string) {
	if l.out != nil && l.streamed < envLineStreamCap {
		fmt.Fprintf(l.out, "env: %s\n", line)
		l.streamed++
		return
	}
	l.lines = append(l.lines, line)
	if len(l.lines) > envLineLogCap {
		l.elided += len(l.lines) - envLineLogCap
		l.lines = l.lines[len(l.lines)-envLineLogCap:]
	}
}

// flush writes what was not forwarded yet: the kept tail (after a note of how
// many lines were dropped) and a final unterminated line.
func (l *envLineLog) flush(stderr io.Writer) {
	if len(l.buf) > 0 {
		line := string(l.buf)
		l.buf = nil
		l.push(line)
	}
	if l.elided > 0 {
		fmt.Fprintf(stderr, "env: … %d lines not shown\n", l.elided)
	}
	for _, line := range l.lines {
		fmt.Fprintf(stderr, "env: %s\n", line)
	}
	l.lines = nil
	l.elided = 0
}

// miseVersions parses `mise ls --current --json`: an array of objects with
// tool_version and version, or an object keyed by tool name. First version
// per tool wins; unparseable output yields an empty map (best effort).
func miseVersions(b []byte) map[string]string {
	versions := map[string]string{}
	var arr []struct {
		ToolVersion string `json:"tool_version"`
		Version     string `json:"version"`
	}
	if err := json.Unmarshal(b, &arr); err == nil {
		for _, e := range arr {
			if e.ToolVersion == "" || e.Version == "" {
				continue
			}
			if _, ok := versions[e.ToolVersion]; !ok {
				versions[e.ToolVersion] = e.Version
			}
		}
		return versions
	}
	var obj map[string][]struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(b, &obj); err == nil {
		for tool, list := range obj {
			if len(list) > 0 && list[0].Version != "" {
				versions[tool] = list[0].Version
			}
		}
	}
	return versions
}

// nixStoreVersions extracts tool versions from PATH entries of the form
// /nix/store/<hash>-<name>-<version>/bin: the store directory name is split
// on the LAST "-" followed by a digit. Best effort: entries that do not fit
// are skipped, never an error.
func nixStoreVersions(pathEntries []string) map[string]string {
	versions := map[string]string{}
	for _, e := range pathEntries {
		e = filepath.Clean(e)
		if !strings.HasSuffix(e, "/bin") {
			continue
		}
		dir := filepath.Dir(e)
		if !strings.HasPrefix(dir, "/nix/store/") {
			// A profile's bin (devbox's .devbox/nix/profile/default/bin) is
			// a directory of symlinks into the packages' store paths
			// (environments run 48055274632 reported only the stdenv).
			for _, sp := range profileStorePaths(e) {
				addStoreVersion(versions, sp)
			}
			continue
		}
		addStoreVersion(versions, filepath.Base(dir))
	}
	return versions
}

func addStoreVersion(versions map[string]string, storeName string) {
	name, version, ok := splitStoreName(storeName)
	if !ok {
		return
	}
	if _, exists := versions[name]; !exists {
		versions[name] = version
	}
}

// nixStoreDir is where profile links must land; a var so a test can point it
// at a temporary store.
var nixStoreDir = "/nix/store"

// maxProfileEntries bounds how many entries of one profile bin are resolved.
const maxProfileEntries = 2000

// profileStorePaths resolves each entry of a bin directory outside the store
// and returns the store directory names ("<hash>-<name>-<version>") they
// land in, in directory order, without duplicates. Best effort: unreadable
// directories and dangling links are skipped.
func profileStorePaths(binDir string) []string {
	ents, err := os.ReadDir(binDir)
	if err != nil {
		return nil
	}
	if len(ents) > maxProfileEntries {
		ents = ents[:maxProfileEntries]
	}
	seen := map[string]bool{}
	var out []string
	for _, ent := range ents {
		target, err := filepath.EvalSymlinks(filepath.Join(binDir, ent.Name()))
		if err != nil {
			continue
		}
		rest, ok := strings.CutPrefix(target, nixStoreDir+"/")
		if !ok {
			continue
		}
		storeName, _, _ := strings.Cut(rest, "/")
		if storeName == "" || seen[storeName] {
			continue
		}
		seen[storeName] = true
		out = append(out, storeName)
	}
	return out
}

// splitStoreName splits a store directory name "<hash>-<name>-<version>"
// the way Nix's parseDrvName does: the name ends at the first "-" followed by
// a non-letter. A trailing output suffix ("-bin", "-corepack", "-dev") is
// dropped from the version: devbox's node links land in
// nodejs-slim-24.22.3-corepack (environments run 48056864493).
func splitStoreName(base string) (name, version string, ok bool) {
	j := strings.IndexByte(base, '-')
	if j < 0 || j+1 >= len(base) {
		return "", "", false
	}
	rest := base[j+1:]
	cut := -1
	for i := 0; i+1 < len(rest); i++ {
		if rest[i] == '-' && !isASCIILetter(rest[i+1]) {
			cut = i
			break
		}
	}
	if cut <= 0 {
		return "", "", false
	}
	name, version = rest[:cut], rest[cut+1:]
	for {
		k := strings.LastIndexByte(version, '-')
		if k <= 0 || k+1 >= len(version) || !isASCIILetter(version[k+1]) {
			break
		}
		version = version[:k]
	}
	return name, version, version != ""
}

func isASCIILetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
