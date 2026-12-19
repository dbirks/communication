package worker

// ADR-0096 § 2.3 and § 2.4, the four arms the review found unguarded. Everything
// here is the same fixture as turnloop_osuser_internal_test.go — a real workspace
// manager over a real bare repository, the package's existing recorded sandbox fake
// (`visRecorderSandbox`, which answers N-a…N-d with a real VerificationResult and
// execs nothing) — because each of these findings is about which ARM a launch takes,
// and an arm can only be observed by launching something.
//
//  1. The unsandboxed `os_user` arm is STRICT. `plainPlan` answers a broken
//     credential configuration by launching with a two-entry environment and a WARN,
//     which is what `permissive-dev` is for; reaching it from `os_user` would name
//     the unit's throwaway home in a plan labelled "runs as your OS user". The
//     refusal is tested with the real failure (`credentialEnv` cannot resolve the
//     launcher's declared directory) rather than with a stub that cannot fail.
//  2. A HOME that is not absolute-and-clean refuses, and refuses at `Verify` — the
//     prepare already happened, the workspace exists, and the turn fails rather than
//     launching into a relative account directory.
//  3. § 2.3's fork: a worker that VERIFIED its sandbox runs an `os_user` turn INSIDE
//     it, records the real enforcement, and journals no policy line; a worker that
//     did not is the unsandboxed arm with the policy line. Both branches are on the
//     same fake, differing in one field.
//  4. The commit-attribution pair is not exported under the unsandboxed arm: env
//     beats every git config file, so exporting the worker's fallback identity would
//     author the user's history as Communication.

import (
	"context"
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
	"github.com/dbirks/communication/internal/events"
)

// osUserLauncher answers claude with the registry's launcher, the one the fixture's
// credential wiring is built around.
func osUserLauncher(t *testing.T) acp.Launcher {
	t.Helper()
	launcher, ok := acp.LookupLauncher("claude")
	if !ok {
		t.Fatal("no claude launcher in the registry")
	}
	return launcher
}

// TestOsUserArmRefusesABrokenEnvironmentInsteadOfDegradedLaunch is finding 1 with the
// fallback's own trigger pulled: the launcher declares a credential directory, the
// worker's environment does not name it, and `adapterEnv` fails. For a
// `permissive-dev` launch that is the mode working as designed — the control case
// below takes the degraded launch and says so in the label. For `os_user` it is a
// refusal, because the fallback environment names the UNIT's home while the plan
// would still read "runs as your OS user" (ADR-0096 § 2.5's forbidden direction).
func TestOsUserArmRefusesABrokenEnvironmentInsteadOfDegradedLaunch(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	// The failure, created by omission: osUserCredentialDirs makes the directories,
	// and no `t.Setenv` names them, so credentialEnv reports the miss.
	unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	plan, err := unit.Verify(context.Background(), osUserLauncher(t))
	if err == nil {
		t.Fatalf("an os_user launch degraded to a fallback environment: plan %+v", plan)
	}
	if !strings.Contains(err.Error(), "os_user") || !strings.Contains(err.Error(), "ADR-0096") {
		t.Errorf("the refusal does not say what it refused: %v", err)
	}
	if plan.Unsandboxed != "" {
		t.Errorf("a refused launch still carries the label %q", plan.Unsandboxed)
	}
	if got := envValue(plan.Env, "HOME"); got != "" && got != fx.home {
		t.Errorf("the refused plan names HOME=%q: no environment may reach a caller on this path", got)
	}

	// The control, on the same service: an ordinary `permissive-dev` launch takes
	// the fallback, labels itself honestly, and the WARN is the mode's own.
	ordinary, err := fx.svc.Prepare(context.Background(), fx.request("claude", false))
	if err != nil {
		t.Fatalf("prepare (ordinary): %v", err)
	}
	oplan, err := ordinary.Verify(context.Background(), osUserLauncher(t))
	if err != nil {
		t.Fatalf("the plain permissive-dev arm stopped degrading: %v", err)
	}
	if oplan.Unsandboxed != string(domain.EnforcePermissiveDev) {
		t.Errorf("the fallback plan labelled itself %q, want permissive-dev", oplan.Unsandboxed)
	}
	if got := envValue(oplan.Env, "HOME"); got != ordinary.Layout.Home {
		t.Errorf("the fallback HOME = %q, want the unit's own layout home %q", got, ordinary.Layout.Home)
	}
}

// TestOsUserArmRefusesAHomeItCannotName is finding 1's other half and finding 12's
// consequence: `os.UserHomeDir()` answers `$HOME` verbatim, so a worker started with
// a relative or unclean HOME would hand an unsandboxed agent a directory that means
// something else depending on where the process was started. The unit service takes
// the value as given (it is the operator's directory or nothing); `Verify` is where
// it becomes a refusal, because that is the last point before a child exists.
func TestOsUserArmRefusesAHomeItCannotName(t *testing.T) {
	for _, tc := range []struct{ name, home string }{
		{"relative", "operator-home"},
		{"dot-relative", "./operator-home"},
		{"unclean", "/home/ada/."},
		{"traversal", "/home/ada/../ada"},
	} {
		fx := newOsUserFixture(t, "claude")
		fx.svc.LocalOsUserHome = tc.home
		credEnvVars(t, fx, "claude")
		unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
		if err != nil {
			t.Fatalf("%s: prepare: %v", tc.name, err)
		}
		plan, err := unit.Verify(context.Background(), osUserLauncher(t))
		if err == nil {
			t.Errorf("%s: Verify launched with the unusable home %q: HOME=%q", tc.name, tc.home, envValue(plan.Env, "HOME"))
			continue
		}
		if !strings.Contains(err.Error(), tc.home) {
			t.Errorf("%s: refusal does not name the home it refused (%q): %v", tc.name, tc.home, err)
		}
		if fx.sandbox.asked() != 0 {
			t.Errorf("%s: the sandbox was asked to verify %d launches on a refused turn", tc.name, fx.sandbox.asked())
		}
		// The unit's own tree is still disposable; only the HOME was refused.
		if _, err := unit.Cleanup(context.Background()); err != nil {
			t.Errorf("%s: cleanup of the unit's own trees: %v", tc.name, err)
		}
	}
}

// TestOsUserTurnRunsWithinAVerifiedSandboxIsNotLabelledAndMaterializes is ADR-0096
// § 2.3's first branch, and the branch the implementation skipped the first time:
// "nono is used when present and verified", so a worker that verified it does NOT
// run the operator's turn unsandboxed. The turn becomes an ordinary unit in every
// respect — the sandbox chain ran, the plan carries the observed verification, the
// unit's own home is the agent's, project secrets materialize as the profile asked —
// and the only thing the policy changes is that it is not the unsandboxed arm.
func TestOsUserTurnRunsWithinAVerifiedSandboxIsNotLabelledAndMaterializes(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	credEnvVars(t, fx, "claude")
	secrets := &osUserSecretsStub{env: []string{"DATABASE_URL=postgres://topsecret@db/internal"}}
	fx.svc.Secrets = secrets
	fx.svc.SandboxVerified = true // the startup gate observed this backend enforcing

	unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !unit.OsUser() {
		t.Error("the unit forgot its policy: the transcript and the panel read it from here")
	}
	if unit.OsUserUnsandoxed() {
		t.Error("the unit claims it ran with no sandbox on a worker whose sandbox verified: § 2.3's fork is the other arm")
	}
	if got := unit.AgentHome(); got != unit.Layout.Home {
		t.Errorf("AgentHome = %q, want the unit's own tree %q: the sandbox grants name the unit, and a HOME the grants do not cover is a directory the agent cannot write", got, unit.Layout.Home)
	}
	if spec, err := unit.LaunchSpecFor(osUserLauncher(t)); err != nil {
		t.Errorf("the sandboxed arm built no launch spec: %v", err)
	} else if got := envValue(spec.AdapterEnv, "HOME"); got != "" && got != unit.Layout.Home {
		t.Errorf("the adapter environment names HOME=%q, want the unit's tree or nothing at all (the launcher's hop owns it)", got)
	}
	if unit.Materialized == nil {
		t.Error("a sandboxed os_user unit delivered no secrets: the profile named a mount and the turn ran inside the boundary the mount assumes")
	}
	if secrets.count() != 1 {
		t.Errorf("the materializer was asked %d times, want this unit's once", secrets.count())
	}
	plan, err := unit.Verify(context.Background(), osUserLauncher(t))
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if fx.sandbox.asked() != 1 {
		t.Errorf("the sandbox was asked to verify %d launches, want 1", fx.sandbox.asked())
	}
	if plan.Unsandboxed != "" {
		t.Errorf("a sandboxed launch carries the unsandboxed label %q", plan.Unsandboxed)
	}
	if plan.Verified == nil {
		t.Fatal("a launch the sandbox chain ran reported no verification: there is no `sandbox.verified` row to journal, so § 2.3's 'the real enforcement is recorded' is unenforceable")
	}
	if plan.Path == osUserLauncher(t).Executable {
		t.Error("the plan execs the adapter directly: the verified chain runs the sandbox binary")
	}
	if got := envValue(plan.Env, "HOME"); strings.HasPrefix(got, fx.home) {
		t.Errorf("the sandboxed launch's environment names the operator's HOME %q", got)
	}
	// The axes the turn records are the worker's own, unchanged: migration 00044's
	// pair CHECK forbids the `os_user`+`required` row, and the honest axis for a
	// chain launch is the `sandbox.verified` row the plan now carries, not a
	// re-labelled mode (ADR-0096 § 2.5).
	if unit.Enforcement != domain.EnforcePermissiveDev {
		t.Errorf("unit enforcement axis = %q, want the worker's permissive-dev registration", unit.Enforcement)
	}
}

// TestOsUserTurnWithoutAVerifiedSandboxIsTheUnsandoxedArmIsTheSameFixtureWithOne
// field back at its zero value, which is the whole of § 2.3's fork: no verification,
// no sandbox, and the label and the policy line that say so.
func TestOsUserTurnWithoutAVerifiedSandboxIsTheUnsandoxedArm(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	credEnvVars(t, fx, "claude")
	if fx.svc.SandboxVerified {
		t.Fatal("the fixture armed the fact this case is about")
	}
	unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !unit.OsUserUnsandoxed() {
		t.Error("an os_user unit on a worker with no verified sandbox does not report itself as the unsandboxed arm")
	}
	plan, err := unit.Verify(context.Background(), osUserLauncher(t))
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if plan.Unsandboxed != acp.UnsandboxedOsUser {
		t.Errorf("plan label = %q, want %q", plan.Unsandboxed, acp.UnsandboxedOsUser)
	}
	if fx.sandbox.asked() != 0 {
		t.Errorf("the sandbox was asked to verify %d launches; nothing enforced this turn", fx.sandbox.asked())
	}
	if envValue(plan.Env, "HOME") != fx.home {
		t.Errorf("HOME = %q, want the operator's own %q", envValue(plan.Env, "HOME"), fx.home)
	}
}

// TestOsUserLaunchCarriesNoCommitAttribution is finding 7: `GIT_AUTHOR_*` and
// `GIT_COMMITTER_*` outrank every git config file git would otherwise read, so
// exporting the worker's identity under the unsandboxed arm would author the
// user's own history as Communication once a turn commits anywhere. The user's
// `~/.gitconfig`, their repo-local config, or nothing at all — that is their call,
// and it is the call the mode's whole framing points at.
func TestOsUserLaunchCarriesNoCommitAttribution(t *testing.T) {
	if fx := newOsUserFixture(t, "claude"); fx.svc.GitIdentity.Name == "" {
		t.Fatal("the fixture carries no identity, so the absence below would prove nothing")
	}
	fx := newOsUserFixture(t, "claude")
	credEnvVars(t, fx, "claude")
	unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	env := firstVerifyEnv(t, unit, "claude")
	for _, name := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		if v := envValue(env, name); v != "" {
			t.Errorf("an unsandboxed os_user launch exports %s=%q: env attribution outranks the operator's own git identity", name, v)
		}
	}
	// The control: an ordinary unit on the SAME service still gets the identity the
	// seeded `.gitconfig` carries, because its HOME is a unit tree with nothing else
	// to read. A leak from the os_user arm into the sandboxed path would fail here.
	ordinary, err := fx.svc.Prepare(context.Background(), fx.request("claude", false))
	if err != nil {
		t.Fatalf("prepare (ordinary): %v", err)
	}
	oenv := firstVerifyEnv(t, ordinary, "claude")
	if envValue(oenv, "GIT_AUTHOR_NAME") == "" {
		t.Error("the ordinary unit lost its commit attribution: the zeroing leaked out of the os_user arm")
	}
	// § 2.3's sandboxed arm is the ordinary path, so it keeps it too — read from the
	// adapter environment, which is where a sandboxed launch's identity lives (the
	// plan's own environment is nono's, and nono does not commit anything).
	fx.svc.SandboxVerified = true
	verifiedUnit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare (sandboxed os_user): %v", err)
	}
	spec, err := verifiedUnit.LaunchSpecFor(osUserLauncher(t))
	if err != nil {
		t.Fatalf("the sandboxed arm built no spec: %v", err)
	}
	if v := envValue(spec.AdapterEnv, "GIT_AUTHOR_NAME"); v == "" {
		t.Error("the sandboxed os_user arm lost its commit attribution: its HOME is a unit tree, and the seeded .gitconfig is its only identity source")
	}
}

// TestOsUserTurnEndCapturesNothingAndStillCleansUp pins the clean-tree case on
// the unsandboxed `os_user` unit arm. Capture RUNS there — the unit's tree is a
// derived worktree the product owns, so the old blanket skip was wrong (see
// turnloop_units_osuser_test.go) — but a turn that changed nothing has an empty
// manifest and a HEAD that never moved, so no commit is recorded and nothing is
// journalled as committed (ADR-0096 § 3.3 still forbids the product from
// committing the operator's own working copy, and a folder turn's record is
// folderTurnEnd's, not this code's). The unit's own scratch still goes away.
func TestOsUserTurnEndCapturesNothingAndStillCleansUp(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	credEnvVars(t, fx, "claude")
	spawn := &spawnStub{}
	store := &visLaunchStore{repos: []Repo{{ID: visTestRepo, Name: "seed", GitURL: fx.repo, DefaultBranch: "main"}}}
	l, err := NewTurnLoop(TurnConfig{LeaseTTL: 30 * time.Second, RenewInterval: time.Minute},
		store, spawn, visNoWorkPrep{}, func() string { return visTestWorker }, WithUnits(fx.svc),
		WithTurnLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("new turn loop: %v", err)
	}
	unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	l.rememberUnit(fx.conv, unit)
	keep := filepath.Join(fx.home, "uncommitted-work.diff")
	if err := os.WriteFile(keep, []byte("the user's own file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	c := fx.claim("claude")
	l.captureAndRelease(context.Background(), c)

	if _, err := os.Stat(keep); err != nil {
		t.Errorf("the operator's file did not survive the turn boundary: %v", err)
	}
	if _, err := os.Stat(unit.Layout.Home); err == nil {
		t.Error("the unit's own tree survived: the no-op covers capture, not the worker's disposal of its own state")
	}
	for _, ev := range osUserStoreEventTypes(store) {
		if ev == events.TypeWorkspaceCommitted {
			t.Error("an os_user turn journalled workspace.committed: the product does not commit the operator's work (ADR-0096 § 3.3)")
		}
		if ev == events.TypeSandboxVerified {
			t.Error("an unsandboxed turn journalled sandbox.verified")
		}
	}
	if n := len(fx.topo.released); n != 1 {
		t.Errorf("workspace release = %v, want this unit's tree released once", fx.topo.released)
	}
}

// osUserStoreEventTypes reads the loop store's journalled types, mutex first: the
// loop appends from the turn's goroutine and this test reads from its own.
func osUserStoreEventTypes(s *visLaunchStore) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.events))
	for _, ev := range s.events {
		out = append(out, ev.Type)
	}
	return out
}

// TestOsUserOrchestratorTurnIsRefused is finding 2: the mode is a person's decision
// about their own machine, and an orchestrator turn (ADR-0095) acts for the whole
// project — it reads other chats, posts agent mail, and answers other agents'
// prompts. Those two facts must never share a process. The refusal is before the
// reuse branch, before the workspace prepare, and before any spawn, so the assertions
// are about what did NOT happen.
func TestOsUserOrchestratorTurnIsRefused(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	credEnvVars(t, fx, "claude")
	spawn := &spawnStub{}
	spawn.queue(newAgentSessionStub(domain.SessionInfo{ACPSessionID: "acp-osuser-arms", LauncherID: "claude", Origin: events.SessionOriginNew}))
	store := &visLaunchStore{repos: []Repo{{ID: visTestRepo, Name: "seed", GitURL: fx.repo, DefaultBranch: "main"}}}
	l, err := NewTurnLoop(TurnConfig{LeaseTTL: 30 * time.Second, RenewInterval: time.Minute},
		store, spawn, visNoWorkPrep{}, func() string { return visTestWorker }, WithUnits(fx.svc),
		WithTurnLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("new turn loop: %v", err)
	}
	c := fx.claim("claude")
	c.Kind = "orchestrator"
	c.WorkerLocal = true // the guard being tested is not the one for shared workers
	rt := &runningTurn{loop: l, claim: c, permVoid: make(chan struct{}), voidOnce: sync.Once{}}
	_, err = l.sessionFor(context.Background(), c, rt)
	if err == nil {
		t.Fatal("an orchestrator turn ran under the os_user policy")
	}
	var refused errOsUserAsOrchestrator
	if !errors.As(err, &refused) {
		t.Errorf("the refusal is the wrong type (%T): %v", err, err)
	}
	if !strings.Contains(err.Error(), "orchestrator") || !strings.Contains(err.Error(), "os_user") {
		t.Errorf("the refusal does not name the pairing it refused: %v", err)
	}
	if len(rt.notices) != 0 {
		t.Errorf("a refused turn journalled %d notices", len(rt.notices))
	}
	if len(fx.topo.volumes) != 0 {
		t.Error("the refusal prepared a workspace anyway")
	}
	if spawn.calls() != 0 {
		t.Errorf("the refusal spawned %d sessions anyway", spawn.calls())
	} // The same conversation, one field apart, is an ordinary chat turn: the refusal
	// is the orchestrator's kind and nothing else about the mode.
	c.Kind = "chat"
	sess, err := l.sessionFor(context.Background(), c, rt)
	if err != nil {
		t.Fatalf("the ordinary chat turn was refused too (the guard overreaches): %v", err)
	}
	t.Cleanup(func() { rt.voidPermissions(); _ = sess.handle.Close() })
}

// TestClaimRunsOsUserIsTheLocalFactAlone keeps the loop's one reading of the policy
// honest in both directions: a shared worker reporting the mode is the claim guard
// failing, and a local worker reporting some other mode is not this policy.
func TestClaimRunsOsUserIsTheLocalFactAlone(t *testing.T) {
	local := Claim{PermissionMode: "os_user", WorkerLocal: true}
	if !claimRunsOsUser(local) {
		t.Error("a local worker's os_user claim is not recognised: every arm would take the ordinary path")
	}
	for _, c := range []Claim{
		{PermissionMode: "os_user"},
		{PermissionMode: "ask", WorkerLocal: true},
		{PermissionMode: "OS_USER", WorkerLocal: true},
		{PermissionMode: "", WorkerLocal: true},
	} {
		if claimRunsOsUser(c) {
			t.Errorf("claimRunsOsUser accepted %+v", c)
		}
	}
	for _, tc := range []struct {
		name  string
		claim Claim
	}{
		{"local orchestrator", Claim{PermissionMode: "os_user", WorkerLocal: true, Kind: "orchestrator"}},
		{"shared orchestrator", Claim{PermissionMode: "os_user", Kind: "orchestrator"}},
		{"local chat", Claim{PermissionMode: "os_user", WorkerLocal: true, Kind: "chat"}},
		{"local ask orchestrator", Claim{PermissionMode: "ask", WorkerLocal: true, Kind: "orchestrator"}},
	} {
		err := refuseOsUserAsOrchestrator(tc.claim)
		want := strings.Contains(tc.name, "orchestrator") && tc.claim.PermissionMode == "os_user"
		if want != (err != nil) {
			t.Errorf("%s: refuseOsUserAsOrchestrator = %v, want a refusal: %v", tc.name, err != nil, want)
		}
	}
}
