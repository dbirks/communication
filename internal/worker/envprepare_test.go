package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/agent/acp"
	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/environment"
	"github.com/dbirks/communication/internal/sandbox/nono"
	wsgit "github.com/dbirks/communication/internal/workspace/git"
)

// ADR-0093's worker half: the environment preparer detects, runs the worker's
// own env-prepare under the sandbox discipline (or plainly when the mode does
// not require it), caches per conversation, and hands the result to the unit.
// The tests use the same seams apmsandbox's tests use: recordingSandbox for
// the verify chain, and an exec seam (plus a real fake binary for the
// end-to-end plain run) for the process itself.

// cannedEnvResult is the one stdout line a successful env-prepare prints.
const cannedEnvResult = `{"kind":"mise","file":"mise.toml","versions":{"node":"22.14.0"},"path_entries":["/toolchains/node/bin"],"env":{"NODE_HOME":"/toolchains/node"},"read_only_dirs":["/toolchains/node"],"writable_caches":[],"egress_hosts":["github.com"],"duration_ms":42100,"cached":false}`

// envPrepFixture lays out the directories a preparation needs outside the
// temp tree (a grant to /tmp is refused by the sandbox itself, probe C-TMP1).
func envPrepFixture(t *testing.T) (repo, home, scratch, cacheDir string) {
	t.Helper()
	repo = procExecScratch(t, "envprep-repo")
	home = procExecScratch(t, "envprep-home")
	scratch = procExecScratch(t, "envprep-scratch")
	cacheDir = procExecScratch(t, "envprep-cache")
	if err := os.WriteFile(filepath.Join(repo, "mise.toml"), []byte("[tools]\nnode = \"22\"\n"), 0o644); err != nil {
		t.Fatalf("write the declaration file: %v", err)
	}
	return repo, home, scratch, cacheDir
}

// envPrepBin is a fake worker binary: the exec seam normally intercepts the
// launch before it runs, but the plain path insists on a real executable path.
func envPrepBin(t *testing.T) string {
	t.Helper()
	dir := procExecScratch(t, "envprep-bin")
	bin := filepath.Join(dir, "communication")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write the fake worker binary: %v", err)
	}
	return bin
}

// TestEnvPrepareNoneKindRunsNothing: a repository that declares no
// environment is the base image — no process, no cache, no event.
func TestEnvPrepareNoneKindRunsNothing(t *testing.T) {
	repo := procExecScratch(t, "envprep-none-repo") // no declaration files
	sbx := &recordingSandbox{}
	p := &EnvPreparer{
		Sandbox:      sbx,
		LauncherHome: t.TempDir(),
		PolicyDir:    t.TempDir(),
		Enforcement:  domain.EnforceRequired,
		Binary:       envPrepBin(t),
		exec: func(context.Context, string, []string, []string) ([]byte, []string, error) {
			t.Fatal("a none-kind repository must never run a preparation process")
			return nil, nil, nil
		},
	}
	res, outcome, err := p.Prepare(context.Background(), EnvRequest{
		ConversationID: "conv-none", RepoDir: repo,
		Home: procExecScratch(t, "envprep-none-home"), Scratch: procExecScratch(t, "envprep-none-scratch"),
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if res.Kind != environment.KindNone || outcome.Ran {
		t.Errorf("result = %+v outcome = %+v, want none-kind and Ran=false", res, outcome)
	}
	if sbx.calls() != 0 {
		t.Errorf("verify calls = %d, want 0: nothing may be verified because nothing runs", sbx.calls())
	}
}

// TestEnvPrepareOverrideNonePreparesNothing is ADR-0093 point 1's worker half:
// the repository's stored override reaches Detect, and a "none" override
// refuses the declaration files outright — a repository WITH a mise.toml
// prepares nothing when its override says none.
func TestEnvPrepareOverrideNonePreparesNothing(t *testing.T) {
	repo, home, scratch, _ := envPrepFixture(t) // writes a mise.toml
	sbx := &recordingSandbox{}
	p := &EnvPreparer{
		Sandbox:      sbx,
		LauncherHome: t.TempDir(),
		PolicyDir:    t.TempDir(),
		Enforcement:  domain.EnforceRequired,
		Binary:       envPrepBin(t),
		exec: func(context.Context, string, []string, []string) ([]byte, []string, error) {
			t.Fatal("an override-none repository must never run a preparation process")
			return nil, nil, nil
		},
	}
	res, outcome, err := p.Prepare(context.Background(), EnvRequest{
		ConversationID: "conv-override-none", RepoDir: repo,
		Home: home, Scratch: scratch, Override: "none",
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if res.Kind != environment.KindNone || outcome.Ran {
		t.Errorf("result = %+v outcome = %+v, want none-kind and Ran=false despite the mise.toml", res, outcome)
	}
	if sbx.calls() != 0 {
		t.Errorf("verify calls = %d, want 0: nothing may be verified because nothing runs", sbx.calls())
	}

	// The same repository with no override still prepares: the override is
	// what refused, not the fixture.
	p2 := &EnvPreparer{
		Enforcement: domain.EnforceDisabled,
		Binary:      envPrepBin(t),
		exec: func(context.Context, string, []string, []string) ([]byte, []string, error) {
			return []byte(cannedEnvResult + "\n"), nil, nil
		},
	}
	auto, _, err := p2.Prepare(context.Background(), EnvRequest{
		ConversationID: "conv-override-auto", RepoDir: repo,
		Home: home, Scratch: scratch, Override: "auto",
	})
	if err != nil {
		t.Fatalf("Prepare with the auto override: %v", err)
	}
	if auto.Kind != environment.KindMise {
		t.Errorf("auto result = %+v, want the detected mise kind", auto)
	}
}

// TestEnvPrepareMissRunsOnceThenHitsTheCache pins the cache contract: a miss
// runs the process once and stores the Result; a second call under the same
// key answers Ran=false, Cached=true, and runs nothing.
func TestEnvPrepareMissRunsOnceThenHitsTheCache(t *testing.T) {
	repo, home, scratch, cacheDir := envPrepFixture(t)
	bin := envPrepBin(t)
	var runs int
	p := &EnvPreparer{
		Enforcement: domain.EnforceDisabled, // plain mode: the cache contract is mode-independent
		Binary:      bin,
		CacheDir:    cacheDir,
		exec: func(_ context.Context, execPath string, args, env []string) ([]byte, []string, error) {
			runs++
			if execPath != bin {
				t.Errorf("exec path = %q, want the worker's own binary", execPath)
			}
			if len(args) < 3 || args[0] != "env-prepare" || args[1] != "--repo" || args[2] != repo {
				t.Errorf("args = %v, want [env-prepare --repo <repo>]", args)
			}
			return []byte(cannedEnvResult + "\n"), []string{"installed node 22.14.0"}, nil
		},
	}
	req := EnvRequest{ConversationID: "conv-1", RepoDir: repo, Home: home, Scratch: scratch}

	res, outcome, err := p.Prepare(context.Background(), req)
	if err != nil {
		t.Fatalf("first Prepare: %v", err)
	}
	if !outcome.Ran || res.Cached || res.Kind != environment.KindMise || res.File != "mise.toml" {
		t.Fatalf("first result = %+v outcome = %+v, want a cold mise preparation that ran", res, outcome)
	}
	if len(outcome.LogTail) != 1 || outcome.LogTail[0] != "installed node 22.14.0" {
		t.Errorf("log tail = %v", outcome.LogTail)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "conv-1.json")); err != nil {
		t.Fatalf("the cache file was not written: %v", err)
	}

	res2, outcome2, err := p.Prepare(context.Background(), req)
	if err != nil {
		t.Fatalf("second Prepare: %v", err)
	}
	if outcome2.Ran || !res2.Cached {
		t.Errorf("second result ran = %v cached = %v, want Ran=false and Cached=true", outcome2.Ran, res2.Cached)
	}
	if runs != 1 {
		t.Errorf("process runs = %d, want 1: the second call must hit the cache", runs)
	}
	if res2.Kind != environment.KindMise || len(res2.PathEntries) != 1 || res2.PathEntries[0] != "/toolchains/node/bin" {
		t.Errorf("cached result = %+v, want the stored mise result back", res2)
	}
}

// TestEnvPrepareSandboxedLaunchUnderRequired pins the launch shape under
// `required`: the setup profile with the union egress allowlist, rw grants on
// the repository/home/scratch, a read grant on the worker binary's directory,
// and an environment built from scratch that carries no planted worker value.
func TestEnvPrepareSandboxedLaunchUnderRequired(t *testing.T) {
	repo, home, scratch, cacheDir := envPrepFixture(t)
	bin := envPrepBin(t)
	t.Setenv("GITHUB_TOKEN", "ghp_planted-worker-value")
	t.Setenv("COMMUNICATION_DATABASE_URL", "postgres://planted@worker/db")
	t.Setenv("MISE_DATA_DIR", filepath.Join(scratch, "mise-data"))

	sbx := &recordingSandbox{}
	var execEnv []string
	p := &EnvPreparer{
		Sandbox:      sbx,
		LauncherHome: t.TempDir(),
		PolicyDir:    t.TempDir(),
		SandboxPath:  "/usr/local/bin/nono",
		Enforcement:  domain.EnforceRequired,
		Binary:       bin,
		CacheDir:     cacheDir,
		exec: func(_ context.Context, execPath string, args, env []string) ([]byte, []string, error) {
			execEnv = env
			if execPath != "/usr/local/bin/nono" {
				t.Errorf("exec path = %q, want the nono binary", execPath)
			}
			joined := strings.Join(args, " ")
			if !strings.Contains(joined, "--allow "+repo) || !strings.Contains(joined, "--allow "+home) || !strings.Contains(joined, "--allow "+scratch) {
				t.Errorf("argv = %q, want rw grants on the repository, the home and the scratch", joined)
			}
			if !strings.Contains(joined, "--read "+filepath.Dir(bin)) {
				t.Errorf("argv = %q, want a read grant on the worker binary's directory", joined)
			}
			if strings.Contains(joined, "--block-net") {
				t.Errorf("argv = %q carries --block-net: a preparation must fetch", joined)
			}
			if !strings.Contains(joined, "env-prepare --repo "+repo) {
				t.Errorf("argv = %q, want the env-prepare subcommand on the repository", joined)
			}
			return []byte(cannedEnvResult + "\n"), nil, nil
		},
	}
	res, outcome, err := p.Prepare(context.Background(), EnvRequest{
		ConversationID: "conv-req", RepoDir: repo, Home: home, Scratch: scratch,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if !outcome.Ran {
		t.Error("the sandboxed preparation must report Ran=true")
	}
	spec := sbx.lastSpec()
	if spec.Profile.Kind != nono.ProfileAPMResolve {
		t.Errorf("profile kind = %q, want the apm-resolve kind (the only setup shape that may carry an allowlist)", spec.Profile.Kind)
	}
	if spec.Profile.NetworkEnforced != nono.NetworkAllowlisted {
		t.Errorf("profile network = %q, want allowlisted", spec.Profile.NetworkEnforced)
	}
	hosts := map[string]bool{}
	for _, h := range spec.Profile.EgressHosts {
		hosts[h] = true
	}
	for _, h := range defaultEnvEgressHosts {
		if !hosts[h] {
			t.Errorf("egress host %q missing from %v", h, spec.Profile.EgressHosts)
		}
	}
	if len(spec.ToolReads) == 0 || spec.ToolReads[0] != filepath.Dir(bin) {
		t.Errorf("tool reads = %v, want [%s]", spec.ToolReads, filepath.Dir(bin))
	}
	// The planted worker values must appear in no child environment anywhere.
	for _, kv := range spec.AdapterEnv {
		if strings.Contains(kv, "ghp_planted-worker-value") || strings.Contains(kv, "postgres://planted") || strings.HasPrefix(kv, "COMMUNICATION_") || strings.HasPrefix(kv, "GITHUB_TOKEN=") {
			t.Errorf("the preparation child env carries a worker value: %q", kv)
		}
	}
	for _, kv := range execEnv {
		if strings.Contains(kv, "ghp_planted-worker-value") || strings.Contains(kv, "postgres://planted") {
			t.Errorf("the launcher env carries a planted worker value: %q", kv)
		}
	}
	// The kind's own settings travel when the worker has them (ADR-0093
	// Decision 2: MISE_DATA_DIR is copied, everything else is refused).
	foundMise := false
	for _, kv := range spec.AdapterEnv {
		if kv == "MISE_DATA_DIR="+filepath.Join(scratch, "mise-data") {
			foundMise = true
		}
	}
	if !foundMise {
		t.Errorf("AdapterEnv = %v, want MISE_DATA_DIR copied from the worker", spec.AdapterEnv)
	}
	if res.Kind != environment.KindMise {
		t.Errorf("result kind = %q, want mise", res.Kind)
	}
}

// TestEnvPrepareTamperedCacheYieldsNoToolchainGrant: a cache file whose
// stored grants point outside the toolchain roots must never become a grant —
// ReadOnlyDirs is recomputed from PathEntries on every load.
func TestEnvPrepareTamperedCacheYieldsNoToolchainGrant(t *testing.T) {
	repo, home, scratch, cacheDir := envPrepFixture(t)
	p := &EnvPreparer{
		Enforcement: domain.EnforceDisabled,
		Binary:      envPrepBin(t),
		CacheDir:    cacheDir,
		exec: func(context.Context, string, []string, []string) ([]byte, []string, error) {
			return []byte(cannedEnvResult + "\n"), nil, nil
		},
	}
	req := EnvRequest{ConversationID: "conv-tamper", RepoDir: repo, Home: home, Scratch: scratch}
	if _, _, err := p.Prepare(context.Background(), req); err != nil {
		t.Fatalf("first Prepare: %v", err)
	}

	// Tamper: point the stored result at a workspace path.
	cachePath := filepath.Join(cacheDir, "conv-tamper.json")
	var entry envCacheEntry
	b, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("read the cache file: %v", err)
	}
	if err := json.Unmarshal(b, &entry); err != nil {
		t.Fatalf("parse the cache file: %v", err)
	}
	entry.Result.PathEntries = []string{"/data/workspaces/conv-tamper/bin"}
	entry.Result.ReadOnlyDirs = []string{"/data/workspaces/conv-tamper"}
	tampered, err := json.Marshal(entry)
	if err != nil {
		t.Fatalf("marshal the tampered cache: %v", err)
	}
	if err := os.WriteFile(cachePath, tampered, 0o600); err != nil {
		t.Fatalf("write the tampered cache: %v", err)
	}

	res, _, err := p.Prepare(context.Background(), req)
	if err != nil {
		t.Fatalf("second Prepare: %v", err)
	}
	if !res.Cached {
		t.Fatal("the tampered file must still be a cache hit (the key is unchanged)")
	}
	for _, dir := range res.ReadOnlyDirs {
		if strings.HasPrefix(dir, "/data/workspaces") {
			t.Errorf("recomputed ReadOnlyDirs still carries %q: a stored grant was trusted", dir)
		}
	}
	for _, g := range toolchainGrants(res) {
		if strings.HasPrefix(g.Path, "/data/workspaces") {
			t.Errorf("toolchain grant %s (%s) points at a workspace path: the tampered cache became a grant", g.Role, g.Path)
		}
		if g.Access() != wsgit.AccessReadOnly {
			t.Errorf("toolchain grant %s access = %q, want ro", g.Path, g.Access())
		}
	}
}

// TestEnvPrepareFailureReturnsErrorAndLogTail: a failed preparation reports
// the error and the log tail (prefix-stripped) and still carries the detected
// kind and file, so the failed event can name them.
func TestEnvPrepareFailureReturnsErrorAndLogTail(t *testing.T) {
	repo, home, scratch, cacheDir := envPrepFixture(t)
	p := &EnvPreparer{
		Enforcement: domain.EnforceDisabled,
		Binary:      envPrepBin(t),
		CacheDir:    cacheDir,
	}
	// The subcommand's failure contract: exit 1, stderr, NO stdout.
	p.exec = func(context.Context, string, []string, []string) ([]byte, []string, error) {
		return nil, []string{"mise install failed: exit status 1"}, errFakeFailure
	}
	res, outcome, err := p.Prepare(context.Background(), EnvRequest{
		ConversationID: "conv-fail", RepoDir: repo, Home: home, Scratch: scratch,
	})
	if err == nil {
		t.Fatal("a failing preparation must return an error")
	}
	if !strings.Contains(err.Error(), "mise install failed") {
		t.Errorf("err = %v, want it to carry the log tail", err)
	}
	if !outcome.Ran || len(outcome.LogTail) != 1 || outcome.LogTail[0] != "mise install failed: exit status 1" {
		t.Errorf("outcome = %+v, want Ran with the stripped log tail", outcome)
	}
	if res.Kind != environment.KindMise || res.File != "mise.toml" {
		t.Errorf("failed result = %+v, want the detected kind and file", res)
	}
}

var errFakeFailure = &fakeExitError{}

type fakeExitError struct{}

func (e *fakeExitError) Error() string { return "exit status 1" }

// TestEnvPreparePlainRunExecsTheRealBinary is the end-to-end plain arm: the
// fake worker binary really runs, its one stdout line is parsed, and its
// child environment is the from-scratch passlist — no planted worker value.
func TestEnvPreparePlainRunExecsTheRealBinary(t *testing.T) {
	repo, home, scratch, cacheDir := envPrepFixture(t)
	dir := procExecScratch(t, "envprep-realbin")
	captured := filepath.Join(dir, "childenv.txt")
	bin := filepath.Join(dir, "communication")
	script := "#!/bin/sh\nprintenv > " + captured + "\nprintf '%s\\n' '" + cannedEnvResult + "'\necho 'env: installing node' >&2\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write the fake worker binary: %v", err)
	}
	t.Setenv("GITHUB_TOKEN", "ghp_planted-worker-value")
	t.Setenv("COMMUNICATION_DATABASE_URL", "postgres://planted@worker/db")

	p := &EnvPreparer{
		Enforcement: domain.EnforceDisabled,
		Binary:      bin,
		CacheDir:    cacheDir,
	}
	res, outcome, err := p.Prepare(context.Background(), EnvRequest{
		ConversationID: "conv-real", RepoDir: repo, Home: home, Scratch: scratch,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if !outcome.Ran || res.Kind != environment.KindMise || res.Versions["node"] != "22.14.0" {
		t.Fatalf("result = %+v outcome = %+v, want the parsed mise result", res, outcome)
	}
	if len(outcome.LogTail) != 1 || outcome.LogTail[0] != "installing node" {
		t.Errorf("log tail = %v, want the env: prefix stripped", outcome.LogTail)
	}
	childEnvBytes, err := os.ReadFile(captured)
	if err != nil {
		t.Fatalf("read the child environment the binary captured: %v", err)
	}
	childEnv := string(childEnvBytes)
	if strings.Contains(childEnv, "ghp_planted-worker-value") || strings.Contains(childEnv, "postgres://planted") || strings.Contains(childEnv, "COMMUNICATION_") {
		t.Errorf("the preparation child saw a worker environment:\n%s", childEnv)
	}
	if !strings.Contains(childEnv, "PATH="+envPrepareFixedPath+"\n") {
		t.Errorf("the child PATH is not the fixed passlist:\n%s", childEnv)
	}
	if !strings.Contains(childEnv, "HOME="+home+"\n") || !strings.Contains(childEnv, "TMPDIR="+scratch+"\n") {
		t.Errorf("the child HOME/TMPDIR are not the unit's:\n%s", childEnv)
	}
}

// ---------------------------------------------------------------------------
// ADR-0093 Dogfood D3: the transporter seam. Under the kubernetes launcher the
// agent runs in a pod, so the preparation must run where the chat runs: the
// plan goes through acp.Transporter instead of a local exec, and the id names
// the pod from Env only.

// fakeTransporter records the plan it was handed and serves canned stdio and
// a Wait verdict.
type fakeTransporter struct {
	started int
	plan    acp.LaunchPlan
	stdout  string
	stderr  string
	waitErr error
	last    *fakeTransport
}

func (f *fakeTransporter) Start(_ context.Context, plan acp.LaunchPlan) (acp.Transport, error) {
	f.started++
	f.plan = plan
	f.last = &fakeTransport{stdout: f.stdout, stderr: f.stderr, waitErr: f.waitErr}
	return f.last, nil
}

type fakeTransport struct {
	stdout      string
	stderr      string
	waitErr     error
	stdinClosed bool
	waited      bool
}

func (t *fakeTransport) Stdin() io.WriteCloser { return &fakeStdin{t: t} }
func (t *fakeTransport) Stdout() io.Reader     { return strings.NewReader(t.stdout) }

// Stderr is a snapshot, like the pod transport's: empty until the process has
// ended (production's preparation read it at launch and reported "no output").
func (t *fakeTransport) Stderr() io.Reader {
	if !t.waited {
		return strings.NewReader("")
	}
	return strings.NewReader(t.stderr)
}
func (t *fakeTransport) Wait() error            { t.waited = true; return t.waitErr }
func (t *fakeTransport) Signal(os.Signal) error { return nil }
func (t *fakeTransport) Close() error           { return nil }

type fakeStdin struct{ t *fakeTransport }

func (s *fakeStdin) Write(p []byte) (int, error) { return len(p), nil }
func (s *fakeStdin) Close() error                { s.t.stdinClosed = true; return nil }

// TestEnvPrepareTransporterRunsThePlan pins the launcher path under `required`:
// the plan carries COMMUNICATION_ENV_PREPARE_ID in Env and NOT in argv, stdin
// is hung up, and everything after the run (Result parse, Sanitize, the
// worker's own Kind/File, the stripped stderr log tail) is the shared path.
func TestEnvPrepareTransporterRunsThePlan(t *testing.T) {
	repo, home, scratch, cacheDir := envPrepFixture(t)
	bin := envPrepBin(t)
	sbx := &recordingSandbox{}
	tr := &fakeTransporter{
		stdout: cannedEnvResult + "\n",
		stderr: "env: installing node 22.14.0\nenv: done\n",
	}
	p := &EnvPreparer{
		Sandbox:      sbx,
		LauncherHome: t.TempDir(),
		PolicyDir:    t.TempDir(),
		SandboxPath:  "/usr/local/bin/nono",
		Enforcement:  domain.EnforceRequired,
		Binary:       bin,
		CacheDir:     cacheDir,
		Transporter:  tr,
		// exec stays nil: the transporter owns the run.
	}
	res, outcome, err := p.Prepare(context.Background(), EnvRequest{
		ConversationID: "conv-t", RepoDir: repo, Home: home, Scratch: scratch,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if tr.started != 1 {
		t.Fatalf("transporter starts = %d, want 1", tr.started)
	}
	foundID := false
	for _, kv := range tr.plan.Env {
		if kv == "COMMUNICATION_ENV_PREPARE_ID=conv-t" {
			foundID = true
		}
	}
	if !foundID {
		t.Errorf("plan.Env = %v, want it to carry COMMUNICATION_ENV_PREPARE_ID=conv-t", tr.plan.Env)
	}
	for _, arg := range tr.plan.Args {
		// The id entry itself must never be argv; the conversation id may
		// legitimately appear inside the profile slot's path (buildLaunch's
		// own unit naming), so only the id entry is refused.
		if strings.Contains(arg, "COMMUNICATION_ENV_PREPARE_ID") {
			t.Errorf("plan.Args carries the preparation id entry: %q (the id goes in Env only)", arg)
		}
	}
	if tr.plan.Path != "/usr/local/bin/nono" {
		t.Errorf("plan.Path = %q, want the sandboxed launch path buildLaunch produced", tr.plan.Path)
	}
	if tr.plan.Dir != repo {
		t.Errorf("plan.Dir = %q, want the repository", tr.plan.Dir)
	}
	if tr.last == nil || !tr.last.stdinClosed {
		t.Error("the transport's stdin was never closed: the subcommand reads no stdin")
	}
	if !outcome.Ran {
		t.Error("the transported preparation must report Ran=true")
	}
	if len(outcome.LogTail) != 2 || outcome.LogTail[0] != "installing node 22.14.0" || outcome.LogTail[1] != "done" {
		t.Errorf("log tail = %v, want the env: prefix stripped like the local path", outcome.LogTail)
	}
	if res.Kind != environment.KindMise || res.File != "mise.toml" || len(res.PathEntries) != 1 || res.PathEntries[0] != "/toolchains/node/bin" {
		t.Errorf("result = %+v, want the sanitized canned Result with the worker's own Kind/File", res)
	}
}

// TestEnvPrepareTransporterWaitErrorCarriesLogTail: a non-nil Wait error is the
// same failure shape the local exec produces — the error carries the log tail,
// and the outcome still reports Ran with the detected kind and file.
func TestEnvPrepareTransporterWaitErrorCarriesLogTail(t *testing.T) {
	repo, home, scratch, cacheDir := envPrepFixture(t)
	tr := &fakeTransporter{
		stderr:  "env: mise install failed: exit status 1\n",
		waitErr: errFakeFailure,
	}
	p := &EnvPreparer{
		Sandbox:      &recordingSandbox{},
		LauncherHome: t.TempDir(),
		PolicyDir:    t.TempDir(),
		SandboxPath:  "/usr/local/bin/nono",
		Enforcement:  domain.EnforceRequired,
		Binary:       envPrepBin(t),
		CacheDir:     cacheDir,
		Transporter:  tr,
	}
	res, outcome, err := p.Prepare(context.Background(), EnvRequest{
		ConversationID: "conv-tw", RepoDir: repo, Home: home, Scratch: scratch,
	})
	if err == nil {
		t.Fatal("a failing preparation must return an error")
	}
	if !strings.Contains(err.Error(), "mise install failed") {
		t.Errorf("err = %v, want it to carry the log tail", err)
	}
	if !outcome.Ran || len(outcome.LogTail) != 1 || outcome.LogTail[0] != "mise install failed: exit status 1" {
		t.Errorf("outcome = %+v, want Ran with the stripped log tail", outcome)
	}
	if res.Kind != environment.KindMise || res.File != "mise.toml" {
		t.Errorf("failed result = %+v, want the detected kind and file", res)
	}
}

// TestEnvPrepareTransporterStdoutOverCap: the preparation's stdout is exactly
// one Result line; anything over the cap is refused, not buffered.
func TestEnvPrepareTransporterStdoutOverCap(t *testing.T) {
	repo, home, scratch, cacheDir := envPrepFixture(t)
	tr := &fakeTransporter{stdout: strings.Repeat("x", (1<<20)+16)}
	p := &EnvPreparer{
		Sandbox:      &recordingSandbox{},
		LauncherHome: t.TempDir(),
		PolicyDir:    t.TempDir(),
		SandboxPath:  "/usr/local/bin/nono",
		Enforcement:  domain.EnforceRequired,
		Binary:       envPrepBin(t),
		CacheDir:     cacheDir,
		Transporter:  tr,
	}
	_, outcome, err := p.Prepare(context.Background(), EnvRequest{
		ConversationID: "conv-big", RepoDir: repo, Home: home, Scratch: scratch,
	})
	if err == nil {
		t.Fatal("a stdout over the cap must return an error")
	}
	if !strings.Contains(err.Error(), "cap") {
		t.Errorf("err = %v, want it to name the stdout cap", err)
	}
	if !outcome.Ran {
		t.Error("the over-cap preparation did run: Ran must be true")
	}
}

// TestEnvPrepareTransporterNilUsesLocalExec: with no transporter the local
// exec seam is used exactly as before — the fake transporter is never called.
func TestEnvPrepareTransporterNilUsesLocalExec(t *testing.T) {
	repo, home, scratch, cacheDir := envPrepFixture(t)
	bin := envPrepBin(t)
	unused := &fakeTransporter{}
	var execCalls int
	p := &EnvPreparer{
		Enforcement: domain.EnforceDisabled,
		Binary:      bin,
		CacheDir:    cacheDir,
		// Transporter stays nil.
		exec: func(context.Context, string, []string, []string) ([]byte, []string, error) {
			execCalls++
			return []byte(cannedEnvResult + "\n"), nil, nil
		},
	}
	if _, _, err := p.Prepare(context.Background(), EnvRequest{
		ConversationID: "conv-local", RepoDir: repo, Home: home, Scratch: scratch,
	}); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if execCalls != 1 {
		t.Errorf("exec seam calls = %d, want 1", execCalls)
	}
	if unused.started != 0 {
		t.Errorf("transporter starts = %d, want 0: the local path must not consult the transporter", unused.started)
	}
}

// TestApplyEnvResultPrependsPathAndWorkerWins pins the launch application:
// Result.PathEntries are prepended to PATH in order, Result.Env entries are
// added only where the worker has not set the name, and a result value can
// never replace a worker value (HOME, PATH).
func TestApplyEnvResultPrependsPathAndWorkerWins(t *testing.T) {
	home := procExecScratch(t, "applyenv-home")
	scratch := procExecScratch(t, "applyenv-scratch")
	u := &Unit{
		svc:    &UnitService{},
		Layout: wsgit.Layout{Home: home, Scratch: scratch},
		Env: environment.Result{
			Kind:        environment.KindMise,
			PathEntries: []string{"/toolchains/go/bin", "/toolchains/node/bin"},
			Env: map[string]string{
				"NODE_HOME": "/toolchains/node",
				"HOME":      "/evil/home", // a worker value wins
				"PATH":      "/evil/path", // Result.Env never carries PATH; if it did, it loses
			},
		},
	}
	launcher := acp.Launcher{Executable: "/usr/bin/true"}
	env, err := u.adapterEnv(launcher)
	if err != nil {
		t.Fatalf("adapterEnv: %v", err)
	}
	var path, nodeHome, gotHome string
	pathSeen := false
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		switch name {
		case "PATH":
			path, pathSeen = value, true
		case "NODE_HOME":
			nodeHome = value
		case "HOME":
			gotHome = value
		}
	}
	if !pathSeen || !strings.HasPrefix(path, "/toolchains/go/bin:/toolchains/node/bin:") {
		t.Errorf("PATH = %q, want the result's entries prepended", path)
	}
	if nodeHome != "/toolchains/node" {
		t.Errorf("NODE_HOME = %q, want the result's env applied", nodeHome)
	}
	if gotHome == "/evil/home" || gotHome == "" {
		t.Errorf("HOME = %q, want the worker's home to win", gotHome)
	}
	if strings.Contains(path, "/evil/path") {
		t.Errorf("PATH = %q, want no result PATH entry", path)
	}
}

// TestEnvStripLines pins the log-line shaping the outcome carries.
func TestEnvStripLines(t *testing.T) {
	in := "env: first\nenv: second\nplain line\n\n"
	got := envStripLines(in)
	if len(got) != 3 || got[0] != "first" || got[1] != "second" || got[2] != "plain line" {
		t.Errorf("envStripLines = %q", got)
	}
}

// ---------------------------------------------------------------------------
// ADR-0093 §5: the per-chat nix GC root. When NixGCRootDir is set, the
// preparation carries --gc-root <dir>/chat-<conversation id> and every
// Prepare that detects a kind writes/refreshes the chat-<id>.used marker;
// when it is empty the flag and the marker never appear.

// TestEnvPrepareGcRootArgAndMarker: the flag rides the argv only when the
// root dir is set, and the use marker appears beside it.
func TestEnvPrepareGcRootArgAndMarker(t *testing.T) {
	repo, home, scratch, cacheDir := envPrepFixture(t)
	gcDir := procExecScratch(t, "envprep-gcroots")

	var args []string
	p := &EnvPreparer{
		Enforcement:  domain.EnforceDisabled,
		Binary:       envPrepBin(t),
		CacheDir:     cacheDir,
		NixGCRootDir: gcDir,
		exec: func(_ context.Context, _ string, a, _ []string) ([]byte, []string, error) {
			args = a
			return []byte(cannedEnvResult + "\n"), nil, nil
		},
	}
	_, _, err := p.Prepare(context.Background(), EnvRequest{
		ConversationID: "conv-gc", RepoDir: repo, Home: home, Scratch: scratch,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	wantRoot := filepath.Join(gcDir, "chat-conv-gc")
	flagValue := func(name string) string {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == name {
				return args[i+1]
			}
		}
		return ""
	}
	if got := flagValue("--gc-root"); got != wantRoot {
		t.Errorf("args = %v, want ... --gc-root %s", args, wantRoot)
	}
	if got := flagValue("--home"); got != home {
		t.Errorf("args = %v, want ... --home %s (the chat's home, not nono's)", args, home)
	}
	if _, err := os.Stat(filepath.Join(gcDir, "chat-conv-gc.used")); err != nil {
		t.Errorf("the use marker was not written: %v", err)
	}

	// The feature off: no flag, no marker directory created.
	offDir := procExecScratch(t, "envprep-gcroots-off")
	var offArgs []string
	p2 := &EnvPreparer{
		Enforcement: domain.EnforceDisabled,
		Binary:      envPrepBin(t),
		CacheDir:    procExecScratch(t, "envprep-gcroots-off-cache"),
		exec: func(_ context.Context, _ string, a, _ []string) ([]byte, []string, error) {
			offArgs = a
			return []byte(cannedEnvResult + "\n"), nil, nil
		},
	}
	if _, _, err := p2.Prepare(context.Background(), EnvRequest{
		ConversationID: "conv-gc-off", RepoDir: repo, Home: home, Scratch: scratch,
	}); err != nil {
		t.Fatalf("Prepare with the feature off: %v", err)
	}
	for _, a := range offArgs {
		if a == "--gc-root" {
			t.Errorf("args = %v carry --gc-root with NixGCRootDir empty", offArgs)
		}
	}
	entries, err := os.ReadDir(offDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("the off roots dir %s holds %d entries: the marker leaked", offDir, len(entries))
	}
}

// TestEnvPrepareGcRootCacheHitRefreshesMarker: a cache hit still marks use —
// the marker's mtime moves forward without a preparation process running.
func TestEnvPrepareGcRootCacheHitRefreshesMarker(t *testing.T) {
	repo, home, scratch, cacheDir := envPrepFixture(t)
	gcDir := procExecScratch(t, "envprep-gcrefresh")
	marker := filepath.Join(gcDir, "chat-conv-hit.used")

	var runs int
	p := &EnvPreparer{
		Enforcement:  domain.EnforceDisabled,
		Binary:       envPrepBin(t),
		CacheDir:     cacheDir,
		NixGCRootDir: gcDir,
		exec: func(context.Context, string, []string, []string) ([]byte, []string, error) {
			runs++
			return []byte(cannedEnvResult + "\n"), nil, nil
		},
	}
	req := EnvRequest{ConversationID: "conv-hit", RepoDir: repo, Home: home, Scratch: scratch}

	// Cold run: the marker appears with the process run's mtime.
	if _, _, err := p.Prepare(context.Background(), req); err != nil {
		t.Fatalf("cold Prepare: %v", err)
	}
	st1, err := os.Stat(marker)
	if err != nil {
		t.Fatalf("the cold run wrote no marker: %v", err)
	}

	// Age the marker into the past, then let the cache hit refresh it.
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(marker, past, past); err != nil {
		t.Fatal(err)
	}
	res, outcome, err := p.Prepare(context.Background(), req)
	if err != nil {
		t.Fatalf("cached Prepare: %v", err)
	}
	if outcome.Ran || !res.Cached || runs != 1 {
		t.Fatalf("second Prepare: outcome = %+v cached = %v runs = %d, want a cache hit that ran nothing", outcome, res.Cached, runs)
	}
	st2, err := os.Stat(marker)
	if err != nil {
		t.Fatal(err)
	}
	if !st2.ModTime().After(st1.ModTime()) && st2.ModTime().Equal(past) {
		t.Errorf("the cache hit did not refresh the marker: mtime = %v, was aged to %v", st2.ModTime(), past)
	}
	if st2.ModTime().Before(time.Now().Add(-time.Minute)) {
		t.Errorf("the refreshed marker is still stale: mtime = %v", st2.ModTime())
	}
}

// TestEnvPrepareGcRootSandboxedLaunchCarriesFlag: under `required` the
// sandboxed launch's AdapterArgs carry the same --gc-root flag.
func TestEnvPrepareGcRootSandboxedLaunchCarriesFlag(t *testing.T) {
	repo, home, scratch, cacheDir := envPrepFixture(t)
	gcDir := procExecScratch(t, "envprep-gcroots-sbx")
	sbx := &recordingSandbox{}
	p := &EnvPreparer{
		Sandbox:      sbx,
		LauncherHome: t.TempDir(),
		PolicyDir:    t.TempDir(),
		SandboxPath:  "/usr/local/bin/nono",
		Enforcement:  domain.EnforceRequired,
		Binary:       envPrepBin(t),
		CacheDir:     cacheDir,
		NixGCRootDir: gcDir,
		exec: func(context.Context, string, []string, []string) ([]byte, []string, error) {
			return []byte(cannedEnvResult + "\n"), nil, nil
		},
	}
	if _, _, err := p.Prepare(context.Background(), EnvRequest{
		ConversationID: "conv-gc-sbx", RepoDir: repo, Home: home, Scratch: scratch,
	}); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	spec := sbx.lastSpec()
	wantRoot := filepath.Join(gcDir, "chat-conv-gc-sbx")
	found := false
	for i, a := range spec.AdapterArgs {
		if a == "--gc-root" && i+1 < len(spec.AdapterArgs) && spec.AdapterArgs[i+1] == wantRoot {
			found = true
		}
	}
	if !found {
		t.Errorf("AdapterArgs = %v, want ... --gc-root %s", spec.AdapterArgs, wantRoot)
	}
}

// TestEnvPrepareArgsCarryHomeAndOverride: the subcommand must prepare what the
// worker detected (a repository set to flake must not re-detect mise.toml) in
// the chat's own home (nono's launcher home is not granted).
func TestEnvPrepareArgsCarryHomeAndOverride(t *testing.T) {
	got := strings.Join(envPrepareArgs(EnvRequest{RepoDir: "/w/repo", Home: "/w/home", Scratch: "/w/scratch", Override: "flake"}), " ")
	if want := "env-prepare --repo /w/repo --home /w/home --tmpdir /w/scratch --override flake"; got != want {
		t.Errorf("args = %q, want %q", got, want)
	}
	if got := strings.Join(envPrepareArgs(EnvRequest{RepoDir: "/w/repo"}), " "); got != "env-prepare --repo /w/repo" {
		t.Errorf("args without home/override = %q", got)
	}
}

// A --shared clone's alternates (and the mirror's own, once) are found, made
// absolute and kept only when they exist.
func TestCloneAlternates(t *testing.T) {
	root := t.TempDir()
	mirrorObjects := filepath.Join(root, "mirror.git", "objects")
	upstreamObjects := filepath.Join(root, "upstream.git", "objects")
	for _, d := range []string{mirrorObjects + "/info", upstreamObjects, filepath.Join(root, "clone", ".git", "objects", "info")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "clone", ".git", "objects", "info", "alternates"), mirrorObjects+"\n# comment\n"+filepath.Join(root, "missing")+"\n")
	write(filepath.Join(mirrorObjects, "info", "alternates"), "../../upstream.git/objects\n")
	got := cloneAlternates(filepath.Join(root, "clone"))
	want := []string{mirrorObjects, upstreamObjects}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("alternates = %v, want %v", got, want)
	}
	if got := cloneAlternates(filepath.Join(root, "nothing")); len(got) != 0 {
		t.Errorf("a repository without alternates = %v", got)
	}
}

// TestChildEnvDropsMiseDirsWithoutTheToolchainVolume: the image's
// MISE_DATA_DIR/MISE_CACHE_DIR name the node toolchain volume; where it is not
// mounted the preparation must not be told to use it (mise failed creating
// /toolchains/mise/shims in the lab, Acceptance 48164324481), while NIX_CONFIG
// is passed through either way.
func TestChildEnvDropsMiseDirsWithoutTheToolchainVolume(t *testing.T) {
	t.Setenv("MISE_DATA_DIR", "/toolchains/mise")
	t.Setenv("MISE_CACHE_DIR", "/toolchains/mise-cache")
	t.Setenv("NIX_CONFIG", "sandbox = false")
	req := EnvRequest{Home: "/w/home", Scratch: "/w/scratch"}
	old := toolchainParentExists
	t.Cleanup(func() { toolchainParentExists = old })

	toolchainParentExists = func(string) bool { return false }
	env := strings.Join((&EnvPreparer{}).childEnv(req), "\n")
	if strings.Contains(env, "MISE_DATA_DIR=") || strings.Contains(env, "MISE_CACHE_DIR=") {
		t.Errorf("mise dirs passed without the toolchain volume:\n%s", env)
	}
	if !strings.Contains(env, "NIX_CONFIG=sandbox = false") {
		t.Errorf("NIX_CONFIG dropped:\n%s", env)
	}
	if !strings.Contains(env, "HOME=/w/home") {
		t.Errorf("HOME missing (mise's fallback data dir lives under it):\n%s", env)
	}

	toolchainParentExists = func(string) bool { return true }
	env = strings.Join((&EnvPreparer{}).childEnv(req), "\n")
	for _, want := range []string{"MISE_DATA_DIR=/toolchains/mise", "MISE_CACHE_DIR=/toolchains/mise-cache"} {
		if !strings.Contains(env, want) {
			t.Errorf("with the volume mounted, %s missing:\n%s", want, env)
		}
	}
}

// TestRunExecReportsProgressWhileThePreparationRuns: a cold preparation's
// stderr reaches the progress callback while the process still runs (the
// card's live log tail), "env: " stripped, bounded to the last
// envProgressTailCap lines, and only when it moved.
func TestRunExecReportsProgressWhileThePreparationRuns(t *testing.T) {
	old := envProgressEvery
	envProgressEvery = 20 * time.Millisecond
	t.Cleanup(func() { envProgressEvery = old })

	var mu sync.Mutex
	var tails [][]string
	ctx := WithEnvProgress(context.Background(), func(tail []string) {
		mu.Lock()
		defer mu.Unlock()
		tails = append(tails, append([]string(nil), tail...))
	})
	script := `for i in 1 2 3 4 5 6 7 8 9 10; do echo "env: line $i" >&2; done; sleep 0.3; echo "env: done" >&2; sleep 0.3; echo '{}'`
	p := &EnvPreparer{}
	stdout, lines, err := p.runExec(ctx, "/bin/sh", []string{"-c", script}, nil)
	if err != nil {
		t.Fatalf("runExec: %v", err)
	}
	if strings.TrimSpace(string(stdout)) != "{}" || lines[len(lines)-1] != "done" {
		t.Fatalf("outcome changed: stdout %q, last line %q", stdout, lines[len(lines)-1])
	}
	mu.Lock()
	defer mu.Unlock()
	if len(tails) < 2 {
		t.Fatalf("want progress before and after 'done', got %d reports: %q", len(tails), tails)
	}
	first := tails[0]
	if len(first) != envProgressTailCap || first[0] != "line 3" || first[len(first)-1] != "line 10" {
		t.Errorf("first report = %q, want the last %d lines, prefix stripped", first, envProgressTailCap)
	}
	if got := tails[len(tails)-1]; got[len(got)-1] != "done" {
		t.Errorf("last report = %q, want it to end with done", got)
	}
	for i := 1; i < len(tails); i++ {
		if strings.Join(tails[i], "\n") == strings.Join(tails[i-1], "\n") {
			t.Errorf("report %d repeats an unchanged tail", i)
		}
	}
}

// TestPrepareEnvKeepsTheLogTailOnFailure: a failed preparation's log tail
// reaches the unit (and so conversation.environment.failed's log_tail), not
// only its error text.
func TestPrepareEnvKeepsTheLogTailOnFailure(t *testing.T) {
	repo, home, scratch, _ := envPrepFixture(t)
	svc := &UnitService{EnvPrep: &EnvPreparer{
		Enforcement: domain.EnforceDisabled,
		Binary:      envPrepBin(t),
		exec: func(context.Context, string, []string, []string) ([]byte, []string, error) {
			return nil, []string{"fetching tools", "error: download refused"}, errors.New("exit status 1")
		},
	}}
	u := &Unit{ConversationID: "conv-env-fail", Repos: []wsgit.PreparedRepo{{CheckoutPath: repo}}, logger: slog.New(slog.DiscardHandler)}
	u.Layout.Home, u.Layout.Scratch = home, scratch
	svc.prepareEnv(context.Background(), u)
	if u.EnvErr == nil {
		t.Fatal("want the preparation failure recorded")
	}
	if strings.Join(u.EnvLog, "|") != "fetching tools|error: download refused" {
		t.Errorf("EnvLog = %q, want the failed preparation's tail", u.EnvLog)
	}
}

// TestEnvFailureLineNamesTheError: a failed preparation's error carries the
// log's last "error:" line, not the whole tail flattened (the tail rides
// LogTail for the card's Log).
func TestEnvFailureLineNamesTheError(t *testing.T) {
	tail := []string{
		"unpacking 'github:NixOS/nixpkgs/c555305' into the Git cache...",
		"error:",
		"       … while evaluating derivation 'nix-shell'",
		"error: unable to download 'https://example.com': Could not connect to server (7) CONNECT tunnel failed, response 403",
		"env-prepare: flake flake.nix: exit status 1",
	}
	if got := envFailureLine(tail); got != tail[3] {
		t.Errorf("envFailureLine = %q, want the download error", got)
	}
	if got := envFailureLine([]string{"installing", "exit status 2"}); got != "exit status 2" {
		t.Errorf("without an error: line, want the last line; got %q", got)
	}
	if got := envFailureLine(nil); got != "no output" {
		t.Errorf("empty tail = %q", got)
	}
}

// TestEnvFailureKeepsTheChainButOffersOneLine: the worker log keeps the whole
// error chain, while the card's line is only the failure's own sentence.
func TestEnvFailureKeepsTheChainButOffersOneLine(t *testing.T) {
	cause := errors.New("sandbox/k8s: env-01a2 exited with code 1")
	err := error(&EnvFailure{Line: "error: unable to download 'https://example.com': response 403", Err: cause})
	if !errors.Is(err, cause) {
		t.Error("EnvFailure must unwrap to its cause")
	}
	if !strings.Contains(err.Error(), "sandbox/k8s: env-01a2") || !strings.Contains(err.Error(), "response 403") {
		t.Errorf("Error() = %q, want the chain and the line", err.Error())
	}
	var f *EnvFailure
	if !errors.As(err, &f) || strings.Contains(f.Line, "sandbox/k8s") {
		t.Errorf("Line = %q, want the failure sentence only", f.Line)
	}
}
