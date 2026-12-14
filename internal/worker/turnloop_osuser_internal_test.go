package worker

// ADR-0096 § 2.4 (L-D2), the execution half, on the CONVERSATION path: what an
// `os_user` unit really is. The claim guard (internal/store/postgres/turns.go)
// decides WHO may lease the turn and the turn loop decides WHETHER to run it; this
// file is about the launch itself — the plan's label, the HOME it names, the
// environment it carries, the writes into the user's dotfiles it must not make, and
// the secret it must not deliver.
//
// The fixture is real where the claim matters: a real workspace manager over a real
// bare repository (the unit's tree is a genuine worktree, so "cleanup only ever
// touches the unit's own directories" is a checked statement and not a hope), and a
// FAKE operator home, which stands in for the user's account directory because the
// assertions below are exactly about what does and does not get written there.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/dbirks/communication/internal/events"
	wsgit "github.com/dbirks/communication/internal/workspace/git"
)

// osUserSecretsStub is the SecretMaterializer seam: it reports one delivered env
// entry and counts the requests, so "the os_user arm never asked" is a number and
// not an inference from a nil field.
type osUserSecretsStub struct {
	mu       sync.Mutex
	env      []string
	requests int
}

func (s *osUserSecretsStub) Materialize(_ context.Context, _ MaterializeRequest) (Materialized, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	return Materialized{Env: append([]string(nil), s.env...), Files: []string{}}, nil
}

func (s *osUserSecretsStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// lastCtx is the context of the most recent NewSession call: the carrier the worker
// uses to hand a launch plan to the factory (acp.WithLaunchPlan), and therefore the
// only place an internal test can read what the child was really exec'd with.
func (f *spawnStub) lastCtx() context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.ctxs) == 0 {
		return context.Background()
	}
	return f.ctxs[len(f.ctxs)-1]
}

// asked reports how many launches the sandbox backend was told to verify.
func (s *visRecorderSandbox) asked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.specs)
}

// osUserFixture is a unit service that behaves like the local worker's: the
// `permissive-dev` axis ADR-0096 § 2.4 records beside `os_user`, and an operator
// HOME it was explicitly told about.
type osUserFixture struct {
	svc     *UnitService
	topo    *osUserTopoStore
	sandbox *visRecorderSandbox
	root    string
	home    string // the fake operator HOME
	conv    string
	turn    string
	repo    string // the seed repository's clone URL
}

func newOsUserFixture(t *testing.T, launcherID string) *osUserFixture {
	t.Helper()
	root := visLabScratch(t, "os-user")
	home := filepath.Join(root, "operator-home")
	for _, d := range []string{"workspaces", "repos", "launcher-home", "policy", "creds"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	mgr, err := wsgit.NewManager(filepath.Join(root, "workspaces"), filepath.Join(root, "repos"),
		&wsgit.Runner{NeutralDir: root})
	if err != nil {
		t.Fatalf("workspace manager: %v", err)
	}
	fx := &osUserFixture{
		topo: &osUserTopoStore{}, sandbox: &visRecorderSandbox{}, root: root, home: home,
		conv: osUserUUID("conv"), turn: osUserUUID("turn"), repo: visSeedBareRepo(t, root),
	}
	fx.svc = &UnitService{
		Store:           fx.topo,
		Workspaces:      mgr,
		Sandbox:         fx.sandbox,
		Profiles:        visAxesSource{ProfileAxes{AgentProfileID: visTestProf, LauncherID: launcherID, WorkspaceMode: "worktree"}},
		LauncherHome:    filepath.Join(root, "launcher-home"),
		PolicyDir:       filepath.Join(root, "policy"),
		GitIdentity:     acp.GitIdentityEnv{Name: "Communication Test", Email: "test@communication.test"},
		Enforcement:     domain.EnforcePermissiveDev,
		SandboxPath:     filepath.Join(root, "nono-not-installed"),
		LocalOsUserHome: home,
		LauncherAuth:    osUserCredentialDirs(root),
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return fx
}

// osUserUUID is the external fixture's `uuidFor`, restated (with its hash) because
// those helpers live in the external test package and the workspace layout refuses a
// non-uuid conversation id.
func osUserUUID(label string) string {
	sum := sha256.Sum256([]byte("communication-lab-" + label))
	id := hex.EncodeToString(sum[:])
	return id[0:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:32]
}

// osUserCredentialDirs mirrors cmd/communication/worker.go's launcher-auth wiring: a
// launcher's declared credential DIRECTORIES, created so the unit's existence check
// passes. A launcher whose only auth var is a VALUE (pi's OPENAI_API_KEY) resolves to
// none — the honest shape, and the key then rides ADR-0040's file channel rather than
// the plan's argv-bound env. Nothing here calls t.Setenv: this callback runs from
// wherever the unit service happens to call it, and the vars a test needs are set by
// the test itself, on its own goroutine.
func osUserCredentialDirs(root string) func(string) ([]string, error) {
	return func(launcherID string) ([]string, error) {
		l, ok := acp.LookupLauncher(launcherID)
		if !ok {
			return nil, nil
		}
		var out []string
		for _, name := range l.AuthEnvVars {
			if name == l.ApiKeyEnv || name == l.OAuthTokenEnv {
				continue // a value, not a directory: ADR-0040/ADR-0059's rule
			}
			dir := filepath.Join(root, "creds", name)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, err
			}
			out = append(out, dir)
		}
		return out, nil
	}
}

// credEnvVars points each launcher's declared credential variables at a directory
// under the fixture root, the way the worker's own env would, and registers the
// cleanup. Returns the NAME=value pairs the launch environment must then carry.
func credEnvVars(t *testing.T, fx *osUserFixture, launcherID string) []string {
	t.Helper()
	l, ok := acp.LookupLauncher(launcherID)
	if !ok {
		t.Fatalf("no launcher %q", launcherID)
	}
	var want []string
	for _, name := range l.AuthEnvVars {
		dir := filepath.Join(fx.root, "creds", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, dir)
		want = append(want, name+"="+dir)
	}
	return want
}

func (fx *osUserFixture) claim(launcherID string) Claim {
	return Claim{
		TurnID: fx.turn, ConversationID: fx.conv, ProjectID: visTestProj,
		OrganizationID: visTestOrg, WorkerID: visTestWorker, FencingToken: 7,
		LauncherID: launcherID, PermissionMode: "os_user", WorkerLocal: true,
		AgentProfileID: visTestProf, OwnerID: visTestUser,
	}
}

func (fx *osUserFixture) request(launcherID string, osUser bool) UnitRequest {
	return UnitRequest{
		OrganizationID: visTestOrg, ProjectID: visTestProj,
		ConversationID: fx.conv, TurnID: fx.turn, WorkerID: visTestWorker,
		Axes:       ProfileAxes{AgentProfileID: visTestProf, LauncherID: launcherID, WorkspaceMode: "worktree"},
		LauncherID: launcherID, FencingToken: 7, OsUser: osUser,
		Repos: []ProjectRepo{{ID: visTestRepo, Name: "seed", GitURL: fx.repo, DefaultBranch: "main"}},
	}
}

// osWorkerEnvNames is every environment variable name the worker process can be
// started with, gathered from cmd/communication (worker.go's option table, local.go's
// env map) and the packages it wires (internal/secrets, internal/artifacts,
// internal/api/auth). It is a package-level list because two tests read it: this file
// poisons the process with it, and the ADR-0019 D1 sibling in the acp package asserts
// the same absence from the launcher's own entry point.
var osWorkerEnvNames = []string{
	"COMMUNICATION_DATABASE_URL", "COMMUNICATION_TEST_DATABASE_URL",
	"COMMUNICATION_SECRET_KEYRING", "COMMUNICATION_PREVIEW_TOKEN_SECRET",
	"COMMUNICATION_ARTIFACT_ROOT", "COMMUNICATION_WORKSPACE_ROOT",
	"COMMUNICATION_REPOS_ROOT", "COMMUNICATION_ASSISTANT_API_KEY_FILE",
	"COMMUNICATION_SPEECH_API_KEY_FILE", "COMMUNICATION_MODEL_CHAT_API_KEY",
	"COMMUNICATION_OIDC_CLIENT_SECRET", "COMMUNICATION_BOOTSTRAP_ADMIN_SUBJECTS",
	"COMMUNICATION_NIX_BIN", "COMMUNICATION_APM_BINARY",
}

// envValue picks one entry out of a launch environment.
func envValue(env []string, name string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			return v
		}
	}
	return ""
}

// TestOsUserUnitRefusedWithoutALocalHome: a unit service that was never told where
// the operator's HOME is refuses the request before touching the store. The
// alternative is a guessed environment, and a guessed environment for an
// unsandboxed agent is the failure ADR-0019 D1 names.
func TestOsUserUnitRefusedWithoutALocalHome(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	fx.svc.LocalOsUserHome = ""
	before := len(fx.topo.volumes)
	unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err == nil {
		t.Fatalf("prepare accepted an os_user request with no configured home: unit %+v", unit)
	}
	if !strings.Contains(err.Error(), "os_user") || !strings.Contains(err.Error(), "HOME") {
		t.Errorf("refusal does not name the missing home: %v", err)
	}
	if len(fx.topo.volumes) != before {
		t.Errorf("the refusal happened after the store was written (volumes: %d), want a refusal before the first claim", len(fx.topo.volumes))
	}
}

// TestOsUserPlanIsLabelledAndCarriesTheRealHome is ADR-0096 § 2.4's launch, read from
// the object the runtime execs: the plan says `os_user` (never a borrowed
// enforcement word, and never a verified chain), HOME is the operator's own
// directory, TMPDIR is NOT the user's home, and Communication's own operational
// secrets are absent by construction — the environment is built from scratch, so no
// name the worker knows about reaches the child.
func TestOsUserPlanIsLabelledAndCarriesTheRealHome(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	// The names Communication keeps for itself, and the leak ADR-0019 D1 names: the
	// pre-M3 runtime fell back to `os.Environ()` and handed an agent the worker's
	// whole environment — which under this policy is worse than usual, because the
	// child also owns the account those names belong to. Asserting "the name is
	// absent" in a process that never carried it would prove nothing, so every name
	// below is poisoned IN THIS PROCESS, before the environment is built: an
	// accidental `append(os.Environ(), …)` anywhere in the launch path now fails
	// this test rather than passing it.
	//
	// The names are what `communication worker` and `communication local` really read
	// (cmd/communication/worker.go's option table, local.go's env map,
	// internal/secrets, internal/artifacts) — not a guess at what a worker might
	// carry. Two names an earlier draft of this test checked,
	// `COMMUNICATION_LAUNCH_SECRET` and `COMMUNICATION_SESSION_KEYS`, exist nowhere
	// in the tree: the local launch secret rides a 0400 file precisely so it never
	// enters an environment (ADR-0096 § 4.1, worker.go's writeLocalSecret), and a
	// guard against a name nothing can set is a comment with a `for` loop around it.
	//
	// Two more real names are deliberately NOT poisoned, and the reason is that they
	// are supposed to be read here: `COMMUNICATION_CLAUDE_OAUTH_TOKEN_FILE` and
	// `COMMUNICATION_PI_API_KEY_FILE` are the ADR-0040/ADR-0059 credential FILES, which
	// the launcher layer opens at launch (poisoning one makes this very `Verify` fail
	// closed — checked, and the right behaviour, pinned by acp's claude_oauth_test.go).
	// Their contents then ride the child's environment by design. What is asserted
	// below is the operational half: the names that identify this installation's
	// database, keyring, roots and binaries. No agent needs them, and under this
	// policy they belong to the same account the agent runs as.
	for _, forbidden := range osWorkerEnvNames {
		t.Setenv(forbidden, "CANARY-MUST-NOT-REACH-AN-AGENT")
	}
	unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !unit.OsUser() {
		t.Fatal("the prepared unit does not record its os_user policy: every later arm would read a stale fact")
	}
	// The launcher's declared credential LOCATION rides the launch env (ADR-0019
	// D4): the local arm keeps the from-scratch env rule, so a login directory is
	// passed BY NAME from the registry, never by inheriting the worker's process
	// environment — and a launcher that cannot find one fails the env build, which
	// `plainPlan` would swallow into a minimal environment and a WARN. Configuring
	// it BEFORE Verify is what makes the assertions below about a real launch.
	wantAuth := credEnvVars(t, fx, "claude")
	if len(wantAuth) == 0 {
		t.Fatal("the fixture resolved no credential directories: the auth-channel assertion would be vacuous")
	}
	if unit.AgentHome() != fx.home {
		t.Errorf("AgentHome = %q, want the operator home %q", unit.AgentHome(), fx.home)
	}
	if unit.Layout.Home == fx.home {
		t.Fatal("the unit's layout home IS the operator's home: Cleanup would delete a person's account directory")
	}
	launcher, ok := acp.LookupLauncher("claude")
	if !ok {
		t.Fatal("no claude launcher in the registry")
	}
	plan, err := unit.Verify(context.Background(), launcher)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if plan.Unsandboxed != acp.UnsandboxedOsUser {
		t.Errorf("plan unsandboxed label = %q, want %q", plan.Unsandboxed, acp.UnsandboxedOsUser)
	}
	if plan.Verified != nil {
		t.Error("an os_user launch reported a verified sandbox: the mode claims no boundary (ADR-0096 § 2.5)")
	}
	for _, kv := range wantAuth {
		name := kv[:strings.Index(kv, "=")]
		if envValue(plan.Env, name) == "" {
			t.Errorf("the launcher's declared credential location %s is missing from the launch env", name)
		}
	}
	if fx.sandbox.asked() != 0 {
		t.Errorf("the sandbox backend was asked to verify %d os_user launches; there is no policy to verify", fx.sandbox.asked())
	}
	if plan.Path != launcher.Executable {
		t.Errorf("plan path = %q, want the adapter itself (%q) with no sandbox wrapper", plan.Path, launcher.Executable)
	}
	if envValue(plan.Env, "HOME") != fx.home {
		t.Errorf("HOME = %q, want the operator's own %q", envValue(plan.Env, "HOME"), fx.home)
	}
	if tmp := envValue(plan.Env, "TMPDIR"); tmp == "" || strings.HasPrefix(tmp, fx.home) {
		t.Errorf("TMPDIR = %q: a per-turn temp file must live in the unit's disposable scratch, not in the user's home tree", tmp)
	}
	if xdg := envValue(plan.Env, "XDG_CONFIG_HOME"); xdg != filepath.Join(fx.home, ".config") {
		t.Errorf("XDG_CONFIG_HOME = %q, want it under the operator home", xdg)
	}
	for _, forbidden := range osWorkerEnvNames {
		if v := envValue(plan.Env, forbidden); v != "" {
			t.Errorf("launch env carries %s=%q", forbidden, v)
		}
	}
	if strings.Contains(strings.Join(plan.Env, "\n"), "CANARY-MUST-NOT-REACH-AN-AGENT") {
		t.Error("the launch environment carries this process's environment: ADR-0019 D1's leak, in the one mode where the child owns the account the names belong to")
	}
	for _, want := range []string{"PATH", "TERM", "GIT_TERMINAL_PROMPT", "GIT_CONFIG_NOSYSTEM"} {
		if envValue(plan.Env, want) == "" {
			t.Errorf("launch env is missing %s: the agent needs the same from-scratch base every other launch gets", want)
		}
	}
}

// TestOsUserLaunchNeverWritesTheOperatorsDotfiles is the ADR-0096 § 2.4 / r-l2 § 4
// rule in both directions: the seeded `.gitconfig` and the launcher's provider
// `models.json` — the two writes an ordinary unit makes into its agent HOME — must
// not happen under `os_user`, because that HOME is a person's account directory and
// its login state is theirs. The unit's OWN home gets neither either (it holds the
// temp root), so the check is a real absence and not a moved write.
func TestOsUserLaunchNeverWritesTheOperatorsDotfiles(t *testing.T) {
	t.Setenv("COMMUNICATION_PI_BASE_URL", "https://gateway.internal/v1")
	t.Setenv("COMMUNICATION_PI_MODEL", "pi-test-model")
	fx := newOsUserFixture(t, "pi")
	unit, err := fx.svc.Prepare(context.Background(), fx.request("pi", true))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fx.home, ".pi", "agent", "models.json")); err == nil {
		t.Error("the launcher's provider config was written into the operator's HOME: that file is the user's own login/provider state")
	}
	if _, err := os.Stat(filepath.Join(fx.home, ".gitconfig")); err == nil {
		t.Error("a .gitconfig was seeded into the operator's HOME: Communication would be the author of a change to the user's dotfiles")
	}
	// The unit's OWN home still gets the layout's own git config (wsgit.Layout.Ensure:
	// the unit tree must never be half-created) — the point is only that the write
	// landed in the worker's directory and not in the person's.
	if _, err := os.Stat(filepath.Join(unit.Layout.Home, ".gitconfig")); err != nil {
		t.Errorf("the unit's own home lost the layout's git config: %v", err)
	}
	if samePath(unit.Layout.Home, fx.home) {
		t.Fatal("the unit home IS the operator home: the seeding above would have been a dotfile edit")
	}
	// The same request WITHOUT the local policy keeps both writes: the skip is the
	// os_user arm's, not a general relaxation of the sandboxed path.
	ordinary, err := fx.svc.Prepare(context.Background(), fx.request("pi", false))
	if err != nil {
		t.Fatalf("prepare (ordinary request): %v", err)
	}
	if _, err := os.Stat(filepath.Join(ordinary.Layout.Home, ".gitconfig")); err != nil {
		t.Errorf("the ordinary unit no longer seeds its agent home: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ordinary.Layout.Home, ".pi", "agent", "models.json")); err != nil {
		t.Errorf("the ordinary unit no longer writes the provider config: %v", err)
	}
	if ordinary.AgentHome() != ordinary.Layout.Home {
		t.Errorf("an ordinary unit's AgentHome = %q, want its layout home %q", ordinary.AgentHome(), ordinary.Layout.Home)
	}
}

// TestOsUserUnitDeliversNoProjectSecrets: ADR-0096 § 2.4's policy is the absence of a
// boundary, so a project secret is never handed to an `os_user` launch — while the
// same service, asked for an ordinary unit, materializes it exactly as before.
func TestOsUserUnitDeliversNoProjectSecrets(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	// The launcher's credential directories are configured BEFORE the prepare, because
	// the os_user arm is strict (ADR-0096 § 2.4, finding 1): an unresolvable
	// credential now fails Verify rather than being swallowed into the fallback
	// environment, and this test's subject is the SECRET, not the credential channel.
	credEnvVars(t, fx, "claude")
	fx.svc.Secrets = &osUserSecretsStub{env: []string{"DATABASE_URL=postgres://topsecret@db/internal"}}
	local, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare (os_user): %v", err)
	}
	if local.Materialized != nil {
		t.Errorf("an os_user unit materialized secrets: %+v", local.Materialized)
	}
	if envValue(firstVerifyEnv(t, local, "claude"), "DATABASE_URL") != "" {
		t.Error("a project secret reached the os_user launch environment")
	}
	ordinary, err := fx.svc.Prepare(context.Background(), fx.request("claude", false))
	if err != nil {
		t.Fatalf("prepare (ordinary): %v", err)
	}
	if ordinary.Materialized == nil {
		t.Fatal("the ordinary unit stopped materializing secrets: the skip leaked out of the os_user arm")
	}
	if n := fx.svc.Secrets.(*osUserSecretsStub).count(); n != 1 {
		t.Errorf("the materializer was asked %d times, want exactly the ordinary unit's once", n)
	}
}

func firstVerifyEnv(t *testing.T, unit *Unit, launcherID string) []string {
	t.Helper()
	launcher, ok := acp.LookupLauncher(launcherID)
	if !ok {
		t.Fatalf("no launcher %q", launcherID)
	}
	plan, err := unit.Verify(context.Background(), launcher)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	return plan.Env
}

// TestOsUserTurnJournalsOneExecutionPolicyNoticeAndLaunchesUnsandboxed is L2-B3's
// behaviour from the loop's side: the notice is the turn's ONE new system line, it is
// appended before the prompt (so it is at the turn's start on the reused-session arm
// too), and the launch that follows carries the labelled plan.
func TestOsUserTurnJournalsOneExecutionPolicyNoticeAndLaunchesUnsandboxed(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	tokens := &visTokens{}
	store := &visLaunchStore{repos: []Repo{{ID: visTestRepo, Name: "seed", GitURL: fx.repo, DefaultBranch: "main"}}}
	spawn := &spawnStub{}
	spawn.queue(newAgentSessionStub(domain.SessionInfo{ACPSessionID: "acp-osuser", LauncherID: "claude", Origin: events.SessionOriginNew}))
	l, err := NewTurnLoop(TurnConfig{
		LeaseTTL: 30 * time.Second, RenewInterval: time.Minute,
		AskModeID: func(string) string { return "default" },
	}, store, spawn, visNoWorkPrep{}, func() string { return visTestWorker },
		WithUnits(fx.svc), WithVisuals(VisualsConfig{URL: "http://serve.internal:8080", Tokens: tokens}),
		WithTurnLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("new turn loop: %v", err)
	}
	// Point the launcher's declared credential variables at their directories
	// BEFORE the loop runs, the way the worker's own environment does: an
	// unresolvable credential makes `adapterEnv` fail, and `plainPlan` swallows that
	// into a two-entry fallback environment with a WARN — which would silently
	// replace the HOME assertion below with the unit's layout home.
	credEnvVars(t, fx, "claude")
	c := fx.claim("claude")
	rt := &runningTurn{loop: l, claim: c, permVoid: make(chan struct{}), voidOnce: sync.Once{}}

	sess, err := l.sessionFor(context.Background(), c, rt)
	if err != nil {
		t.Fatalf("sessionFor: %v", err)
	}
	t.Cleanup(func() { rt.voidPermissions(); _ = sess.handle.Close() })

	want := 0
	for _, n := range rt.notices {
		if n.kind == "execution_policy" {
			want++
			if !strings.Contains(n.text, "Runs as your OS user") || !strings.Contains(n.text, "no sandbox") {
				t.Errorf("notice text states the policy dishonestly: %q", n.text)
			}
		}
	}
	if want != 1 {
		t.Fatalf("execution_policy notices = %d, want exactly one per turn", want)
	}
	plan, ok := acp.LaunchPlanFromContext(spawn.lastCtx())
	if !ok {
		t.Fatal("the launch carried no plan: a session with no plan is a factory refusal under RequirePlan and an unaudited one otherwise")
	}
	if plan.Unsandboxed != acp.UnsandboxedOsUser {
		t.Errorf("launched plan labelled %q, want %q", plan.Unsandboxed, acp.UnsandboxedOsUser)
	}
	if envValue(plan.Env, "HOME") != fx.home {
		t.Errorf("launched HOME = %q, want %q", envValue(plan.Env, "HOME"), fx.home)
	}
	// ADR-0097 § 2 × ADR-0096 § 2.4: the credential's file follows the HOME the
	// launch environment names, so the agent can actually find the tool.
	tokenFile := filepath.Join(fx.home, ".communication", "visuals-token-"+fx.turn)
	if _, err := os.Stat(tokenFile); err != nil {
		t.Errorf("the visuals credential did not land under the operator's HOME: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sess.unit.Layout.Home, ".communication")); err == nil {
		t.Error("a credential was written into the unit's sandboxed home as well: the launch env names one path, and only one path may hold a live token")
	}
}

// TestOsUserSessionReuseStillRefusesOnASharedWorker: the guard runs BEFORE the reuse
// branch, so a shared worker cannot answer an os_user lease by riding a session it
// already had open for the conversation.
func TestOsUserSessionReuseStillRefusesOnASharedWorker(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	store := &visLaunchStore{repos: []Repo{{ID: visTestRepo, Name: "seed", GitURL: fx.repo, DefaultBranch: "main"}}}
	spawn := &spawnStub{}
	l, err := NewTurnLoop(TurnConfig{LeaseTTL: 30 * time.Second, RenewInterval: time.Minute},
		store, spawn, visNoWorkPrep{}, func() string { return visTestWorker }, WithUnits(fx.svc),
		WithTurnLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("new turn loop: %v", err)
	}
	c := fx.claim("claude")
	c.WorkerLocal = false
	rt := &runningTurn{loop: l, claim: c, permVoid: make(chan struct{}), voidOnce: sync.Once{}}
	if _, err := l.sessionFor(context.Background(), c, rt); err == nil {
		t.Fatal("a shared worker ran an os_user turn")
	} else if !strings.Contains(err.Error(), "claim guard") {
		t.Errorf("refusal does not name the claim guard as what failed: %v", err)
	}
	if len(rt.notices) != 0 {
		t.Errorf("a refused turn journalled %d notices: the policy line may only describe a turn that ran", len(rt.notices))
	}
	if len(fx.topo.volumes) != 0 {
		t.Error("the refusal prepared a workspace anyway")
	}
}

// TestOsUserUnitCleanupNeverTouchesTheOperatorHome is the one line that would delete
// a person's work if the local arm ever got it wrong: Cleanup removes the UNIT's home
// (`unit.go:417`'s `RemoveAll(u.Layout.Home)`), and the operator's directory must
// survive it untouched, files included. The unit's own home must NOT survive: the
// local arm redirects HOME, it does not turn the unit's disposal off.
func TestOsUserUnitCleanupNeverTouchesTheOperatorHome(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	keep := filepath.Join(fx.home, "notes.txt")
	if err := os.WriteFile(keep, []byte("mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := unit.Cleanup(context.Background()); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("Cleanup removed the operator's file: %v", err)
	}
	if _, err := os.Stat(fx.home); err != nil {
		t.Errorf("Cleanup removed the operator's HOME: %v", err)
	}
	if _, err := os.Stat(unit.Layout.Home); err == nil {
		t.Error("the unit's own home survived cleanup: an unsandboxed unit still disposes of its own tree")
	}
	if len(fx.topo.released) != 1 || fx.topo.released[0] != unit.WorkspaceID {
		t.Errorf("workspace release = %v, want this unit's %q", fx.topo.released, unit.WorkspaceID)
	}
	// The release is journalled like any other unit's: the local arm changes the
	// agent's HOME, not the workspace bookkeeping.
	if !strings.Contains(strings.Join(fx.topo.events, ","), events.TypeWorkspaceReleased) {
		t.Errorf("cleanup journalled %v, want a workspace.released row", fx.topo.events)
	}
}

// samePath reports whether two paths name the same directory (cleaned, absolute).
func samePath(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b)
}

// osUserTopoStore is the WorkspaceStore the cleanup path needs: the claim/record
// answers the visuals fake already gives, plus the release and quarantine the unit
// boundary makes. The unit service's Store field is the embedded-interface value, so
// this is installed via osUserFixture's own field rather than through visTopoStore.
type osUserTopoStore struct {
	visTopoStore
	released []string
	events   []string
}

func (s *osUserTopoStore) Release(_ context.Context, workspaceID string) error {
	s.released = append(s.released, workspaceID)
	return nil
}

func (s *osUserTopoStore) Quarantine(_ context.Context, _ string, _ string) error { return nil }

func (s *osUserTopoStore) WorkspaceEvent(_ context.Context, _, _, _ string, ev TurnEvent) error {
	s.events = append(s.events, ev.Type)
	return nil
}

// TestOsUserUnitCaptureSeesNoCommits is the pipeline path's sibling fact: the capture
// reads the unit's worktree against the mirror's run ref — the user's own checkout is
// never a capture target, and a clean turn records no commits.
func TestOsUserUnitCaptureSeesNoCommits(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	outcomes, err := unit.Capture(context.Background())
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	for _, o := range outcomes {
		if o.Committed {
			t.Errorf("capture recorded a commit (%+v) on a unit that ran nothing", o)
		}
	}
}
