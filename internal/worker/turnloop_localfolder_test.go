package worker_test

// ADR-0096 § 3 (L2-B4b) on the CHAT path: a conversation bound to a `local_folder`
// repository runs where the folder is. The two files this behaviour is split across are
// `localfolder_test.go` (the recorder, the guard and the plan, package-internally) and
// this one, which asks the question the internals cannot: what does a turn of the real
// conversation loop do when the claim names a directory?
//
// The assertions are the ADR's risk list, read off the objects rather than off a
// comment. The launch plan must name the folder as its directory and carry the mode's
// own label; the transcript must say once per turn, including on a reused session, where
// the edits land; the topology store must record no workspace for a turn that built
// none; no capture may run, because there is no tree the product owns; and the operator's
// directory must come out of the turn exactly as it went in — which is measured here by
// the git state the recorder itself reads, so the assertion and the feature share no
// code that could be wrong in the same way.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/agent/acp"
	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/events"
	"github.com/dbirks/communication/internal/worker"
	wsgit "github.com/dbirks/communication/internal/workspace/git"
)

// folderReposStore counts the reads a folder turn must not perform. ProjectRepos is the
// git workspace's repository list; a folder turn that consulted it would be preparing a
// workspace, and the count is how this file knows it did not.
type folderReposStore struct {
	*fakeStore
	mu       sync.Mutex
	reposRun int
}

func (s *folderReposStore) ProjectRepos(ctx context.Context, projectID string) ([]worker.Repo, error) {
	s.mu.Lock()
	s.reposRun++
	s.mu.Unlock()
	return s.fakeStore.ProjectRepos(ctx, projectID)
}

func (s *folderReposStore) reposRead() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reposRun
}

// folderUnitService builds the local worker an in-place turn needs, without the shared
// unit fixture: that fixture requires a nono binary, and an in-place folder turn is the
// one arm of the conversation path that never touches the sandbox. Everything the arm
// reads is here and nothing else — a real workspace manager over real scratch, the
// operator's home, permissive-dev (never `required`: ADR-0096 § 1.10 forbids that
// combination locally), and the recorder's seam armed so the argv a user's directory
// received is a fact the test holds rather than a claim.
type folderFixture struct {
	svc          *worker.UnitService
	topo         *folderTopoStore
	home         string
	workspaces   string
	conv, turnID string
}

// folderTopoStore is the assertion "this turn built no workspace" made executable: it
// counts the calls a unit would make and refuses the one that matters.
type folderTopoStore struct {
	worker.WorkspaceStore
	mu            sync.Mutex
	claims        int
	reposRecorded int
}

func (s *folderTopoStore) ClaimWorkspace(context.Context, worker.WorkspaceClaim) (worker.WorkspaceDecision, error) {
	s.mu.Lock()
	s.claims++
	s.mu.Unlock()
	return worker.WorkspaceDecision{}, errors.New("test: an in-place folder turn claimed a workspace row")
}

func (s *folderTopoStore) RecordRepos(_ context.Context, _ string, rows []worker.WorkspaceRepo, _ bool) error {
	s.mu.Lock()
	s.reposRecorded += len(rows)
	s.mu.Unlock()
	return nil
}

func (s *folderTopoStore) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claims, s.reposRecorded
}

// folderAxes is the profile the folder turn runs under: pi, whose never-asks default is
// what `os_user` says it runs (ADR-0069's wording for the same fact).
type folderAxes struct{ axes worker.ProfileAxes }

func (f folderAxes) ProfileFor(context.Context, string) (worker.ProfileAxes, error) {
	return f.axes, nil
}

func newFolderFixture(t *testing.T, rec *folderGitRecorder) *folderFixture {
	t.Helper()
	root := labScratch(t, "local-folder")
	home := filepath.Join(root, "operator-home")
	workspaces := filepath.Join(root, "workspaces")
	for _, d := range []string{home, workspaces, filepath.Join(root, "repos")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mgr, err := wsgit.NewManager(workspaces, filepath.Join(root, "repos"), &wsgit.Runner{NeutralDir: root})
	if err != nil {
		t.Fatalf("workspace manager: %v", err)
	}
	topo := &folderTopoStore{}
	return &folderFixture{
		home: home, workspaces: workspaces, topo: topo,
		conv: uuidFor("conv"), turnID: uuidFor("turn"),
		svc: &worker.UnitService{
			Store: topo, Workspaces: mgr,
			Profiles:        folderAxes{worker.ProfileAxes{AgentProfileID: "prof", LauncherID: "pi", WorkspaceMode: "clone"}},
			Enforcement:     domain.EnforcePermissiveDev,
			LocalOsUserHome: home,
			FolderGit:       rec.run,
			Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
	}
}

// folderGitRecorder is the external seam on the recorder: an exported field
// (UnitService.FolderGit) taking an exported func (worker.GitRunner), armed here so the
// argv a user's directory received is a fact the test holds rather than a claim.
type folderGitRecorder struct {
	mu   sync.Mutex
	argv [][]string
	dir  string
}

func (r *folderGitRecorder) run(_ context.Context, dir string, argv ...string) (string, error) {
	r.mu.Lock()
	r.argv = append(r.argv, append([]string{}, argv...))
	r.dir = dir
	r.mu.Unlock()
	// Answer like git at the real directory, by running the real git. The recorder's
	// own parser then reads real porcelain output rather than a fixture's, so a parse
	// bug cannot hide behind a fake that agrees with it.
	cmd := exec.Command("git", argv...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), errors.New(strings.TrimSpace(string(ee.Stderr)))
		}
		return string(out), err
	}
	return string(out), nil
}

func (r *folderGitRecorder) log() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]string(nil), r.argv...)
}

// folderBoundClaim is an `os_user` chat turn whose claim carries a bound folder: the
// pair ADR-0096 § 3 admits, on launcher pi (whose never-asks default is what the mode
// says it runs).
func folderBoundClaim(t *testing.T, dir string, fx *folderFixture) worker.Claim {
	t.Helper()
	c := osUserClaim(t, true)
	c.ConversationID = fx.conv
	c.ProjectID = uuidFor("project")
	c.OrganizationID = uuidFor("org")
	c.AgentProfileID = "prof"
	c.LocalFolderPath = dir
	c.LocalVCS = "git"
	c.ProjectFolderCount = 1
	c.RepositoryID = uuidFor("folder-repo")
	return c
}

// seedGitFolder makes the directory a turn is bound to: a real repository, one commit,
// and one dirty file the operator left there before the turn began. Everything about the
// assertion below depends on this being a real git directory and not a description of
// one.
func seedGitFolder(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("a bound folder needs a git binary: %v", err)
	}
	// The bound folder lives in the lab scratch for the same reason the worker's own
	// trees do: the contract refuses /tmp, and a test that bound a folder under /tmp
	// would be testing the refusal rather than the feature.
	dir := filepath.Join(labScratch(t, "local-folder-bound"), "app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(argv ...string) {
		t.Helper()
		cmd := exec.Command("git", argv...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", argv, err, out)
		}
	}
	id := []string{"-c", "user.name=Folder Test", "-c", "user.email=folder@communication.test"}
	run(append(id, "init", "-q", "-b", "main")...)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(append(id, "add", "main.go")...)
	run(append(id, "commit", "-q", "-m", "seed")...)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // edited by the user\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func gitState(t *testing.T, dir string) string {
	t.Helper()
	head := gitOut(t, dir, "rev-parse", "HEAD")
	status := gitOut(t, dir, "status", "--porcelain=v1", "-z", "--branch")
	return head + "\x00" + status
}

func gitOut(t *testing.T, dir string, argv ...string) string {
	t.Helper()
	cmd := exec.Command("git", argv...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", argv, err)
	}
	return string(out)
}

// TestTurnLoopBoundFolderRunsInPlaceIsLabelledAndCapturesNothing is the whole of L2-B4b
// seen from the loop: the turn launches at the folder, says so on the transcript, builds
// no workspace, captures nothing, and leaves the operator's directory in the state they
// left it in.
func TestTurnLoopBoundFolderRunsInPlaceIsLabelledAndCapturesNothing(t *testing.T) {
	dir := seedGitFolder(t)
	before := gitState(t, dir)

	rec := &folderGitRecorder{}
	fx := newFolderFixture(t, rec)

	st := &folderReposStore{fakeStore: newFakeStore()}
	c := folderBoundClaim(t, dir, fx)
	st.claims = []worker.Claim{c}
	// A git repository in the project's list, so a folder turn that consulted the list
	// would show it in the counter rather than only in a comment.
	st.repos = []worker.Repo{{ID: uuidFor("repo"), Name: "backend",
		GitURL: "https://example.invalid/backend.git", DefaultBranch: "main"}}

	sess := newFakeSession(domain.SessionInfo{LauncherID: "pi"})
	sess.promptFn = func(_ context.Context, s *fakeSession) (domain.StopReason, error) {
		s.send(domain.ConversationEvent{Kind: "message_chunk", Text: "edited in place"})
		return domain.StopEndTurn, nil
	}
	ff := &planCapturingFactory{inner: &fakeFactory{sessions: []*fakeSession{sess}}}
	l, err := worker.NewTurnLoop(worker.TurnConfig{
		LeaseTTL:      30 * time.Second,
		RenewInterval: time.Minute,
		AskModeID:     func(string) string { return "" },
	}, st, ff, &fakeWork{dir: t.TempDir()}, func() string { return "worker-1" },
		worker.WithUnits(fx.svc))
	if err != nil {
		t.Fatalf("new turn loop: %v", err)
	}
	startLoop(t, l)
	out := recv(t, st.finishing, "the folder turn's terminal outcome")
	if out.Status != events.TurnStatusCompleted {
		t.Fatalf("outcome = %+v, want completed", out)
	}

	// 1. The launch. The plan on the factory's context IS what would have been exec'd.
	plan := ff.plan(t)
	if plan.Dir != dir {
		t.Errorf("plan.Dir = %q, want the bound folder %q: ADR-0096 § 3.3's cwd IS the folder", plan.Dir, dir)
	}
	if plan.Unsandboxed != acp.UnsandboxedOsUser {
		t.Errorf("plan labelled %q, want %q (ADR-0096 § 2.5: never a borrowed enforcement name)",
			plan.Unsandboxed, acp.UnsandboxedOsUser)
	}
	if plan.Verified != nil {
		t.Error("a folder launch journalled a verification it never ran")
	}
	if home := envName(plan.Env, "HOME"); home != fx.home {
		t.Errorf("HOME = %q, want the operator's account directory %q (§ 2.1)", home, fx.home)
	}
	tmp := envName(plan.Env, "TMPDIR")
	if tmp == "" || strings.HasPrefix(tmp, dir) {
		t.Errorf("TMPDIR = %q: an in-place turn's temp files must not be laid into the folder the user owns", tmp)
	}
	if !strings.HasPrefix(tmp, filepath.Join(fx.workspaces, "conversation")) {
		t.Errorf("TMPDIR = %q, want it under the worker's own workspaces root", tmp)
	}
	for _, forbidden := range []string{
		"COMMUNICATION_DATABASE_URL", "COMMUNICATION_TEST_DATABASE_URL", "COMMUNICATION_SECRET_KEYRING",
		"COMMUNICATION_LAUNCH_SECRET", "COMMUNICATION_WORKSPACE_ID",
	} {
		if v := envName(plan.Env, forbidden); v != "" {
			t.Errorf("the folder launch carries %s: the control plane's own secrets are not the agent's, "+
				"and an in-place turn has no workspace row to name", forbidden)
		}
	}

	// 2. No workspace was built, claimed, captured or released.
	if claims, rows := fx.topo.counts(); claims != 0 || rows != 0 {
		t.Errorf("an in-place folder turn wrote topology rows: claims=%d repos=%d — there is no workspaces "+
			"row for a directory the product does not own", claims, rows)
	}
	if got := st.reposRead(); got != 0 {
		t.Errorf("ProjectRepos ran %d times: a folder turn has no repository list to read", got)
	}
	for _, a := range st.appendsSnapshot() {
		switch a.event.Type {
		case events.TypeWorkspacePrepared, events.TypeWorkspaceCommitted,
			events.TypeWorkspaceReleased, events.TypeWorkspaceQuarantined,
			events.TypeWorkspaceRecoveryLost, events.TypeSandboxVerified:
			t.Errorf("an in-place folder turn journalled %s: there was no workspace, no capture and no "+
				"verification to report", a.event.Type)
		}
	}

	// 3. The transcript says where the edits land, once, and what the folder looked
	//    like — the pair ADR-0096 § 3.4 replaces a checkpoint with.
	policy := folderNotices(st, events.NoticeKindExecutionPolicy)
	state := folderWorkspaceLines(st)
	if len(policy) != 1 {
		t.Fatalf("execution-policy lines = %d, want exactly one per turn: %q", len(policy), policy)
	}
	for _, want := range []string{"Runs as your OS user", "no sandbox", dir} {
		if !strings.Contains(policy[0], want) {
			t.Errorf("the line omits %q: %q", want, policy[0])
		}
	}
	// The end record lands after the terminal write (captureAndRelease is the loop's
	// turn-end hook, which is why a folder turn's last line is written with the fenced
	// append rather than in the turn's own stream), so it is waited for rather than
	// assumed to have arrived with the outcome.
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		state = folderWorkspaceLines(st)
		if len(state) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(state) != 2 {
		// One line at turn start (before the prompt) and one at turn end (after the
		// agent's last write): ADR-0096 § 3.3/§ 3.4 ask for the state the turn started
		// from and the state it left, and either alone would be half the sentence.
		t.Fatalf("workspace lines = %d, want the start record and the end record: %q", len(state), state)
	}
	for _, line := range state {
		if !strings.Contains(line, dir) || !strings.Contains(line, "no checkpoint, no rollback") {
			t.Errorf("a state line does not name the folder or its guarantee: %q", line)
		}
	}
	// The end line is the one that speaks about THIS turn: it compares itself with the
	// start record instead of merely restating the directory's state, which is the
	// difference between a report about the agent's work and a snapshot of the disk.
	if !strings.Contains(state[1], "during the turn") {
		t.Errorf("the end record does not compare itself with the turn's start: %q", state[1])
	}
	if !strings.Contains(state[0], "branch main") || !strings.Contains(state[0], "main.go") {
		t.Errorf("the start record does not describe the repository the turn began in: %q", state[0])
	}

	// 4. Nothing was written to the operator's directory. The state is read by the real
	//    git binary, so this compares the directory against itself rather than against
	//    the recorder's own parsing.
	if after := gitState(t, dir); after != before {
		t.Errorf("the turn changed the bound folder's git state:\nbefore %q\nafter  %q", before, after)
	}
	// And every argv the recorder issued is a read.
	for _, argv := range rec.log() {
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, " rev-parse") || strings.Contains(joined, " status") {
			continue
		}
		t.Errorf("a folder turn ran %v: ADR-0096 § 3.3 permits three read commands and no other", argv)
	}
}

// folderNotices collects the journalled transcript lines of one notice kind, in the
// order they landed.
func folderNotices(st *folderReposStore, kind string) []string {
	var out []string
	for _, a := range st.appendsSnapshot() {
		if p, ok := a.event.Payload.(events.NoticePayload); ok &&
			a.event.Type == events.TypeConversationNotice && p.Kind == kind {
			out = append(out, p.Text)
		}
	}
	return out
}

func folderWorkspaceLines(st *folderReposStore) []string {
	return folderNotices(st, events.NoticeKindWorkspace)
}

// TestTurnLoopBoundFolderRestatesItsLineOnAReusedSession is ADR-0096 § 2.5's rule on the
// arm that has no unit to ask: a session that has been alive since the person switched
// the chat's policy is not that policy, so the label belongs to the turn that rode it. A
// folder turn journals the line per turn, and the state record is read again rather than
// remembered from the launch — the user's directory is theirs to edit while the harness
// sits idle.
func TestTurnLoopBoundFolderRestatesItsLineOnAReusedSession(t *testing.T) {
	dir := seedGitFolder(t)
	rec := &folderGitRecorder{}
	fx := newFolderFixture(t, rec)

	st := &folderReposStore{fakeStore: newFakeStore()}
	c := folderBoundClaim(t, dir, fx)
	st.claims = []worker.Claim{c, c}

	sess := newFakeSession(domain.SessionInfo{LauncherID: "pi"})
	sess.promptFn = func(_ context.Context, s *fakeSession) (domain.StopReason, error) {
		s.send(domain.ConversationEvent{Kind: "message_chunk", Text: "ok"})
		return domain.StopEndTurn, nil
	}
	ff := &planCapturingFactory{inner: &fakeFactory{sessions: []*fakeSession{sess, sess}}}
	l, err := worker.NewTurnLoop(worker.TurnConfig{
		LeaseTTL: 30 * time.Second, RenewInterval: time.Minute,
		AskModeID: func(string) string { return "" },
	}, st, ff, &fakeWork{dir: t.TempDir()}, func() string { return "worker-1" },
		worker.WithUnits(fx.svc))
	if err != nil {
		t.Fatalf("new turn loop: %v", err)
	}
	startLoop(t, l)
	for i := range 2 {
		if out := recv(t, st.finishing, "the folder turn's terminal outcome"); out.Status != events.TurnStatusCompleted {
			t.Fatalf("turn %d: outcome = %+v", i+1, out)
		}
	}
	policy := 0
	for _, a := range st.appendsSnapshot() {
		if p, ok := a.event.Payload.(events.NoticePayload); ok &&
			a.event.Type == events.TypeConversationNotice && p.Kind == events.NoticeKindExecutionPolicy {
			policy++
			if !strings.Contains(p.Text, dir) {
				t.Errorf("a reused turn's line lost the directory: %q", p.Text)
			}
		}
	}
	// The assertion above only means what it claims if the second turn really rode the
	// first turn's process: a second launch would journal its own line from the fresh
	// arm and the test would pass while proving nothing about reuse.
	if ff.count() != 1 {
		t.Errorf("the factory launched %d sessions over two turns, want the second turn to ride the first's "+
			"live process (ADR-0092), so the policy line under test came from the reuse arm", ff.count())
	}
	if policy != 2 {
		t.Errorf("execution-policy lines = %d over two turns, want one per turn (ADR-0096 § 2.1's label "+
			"belongs to the launch a turn rode, so it cannot be remembered from the first one)", policy)
	}
	// The directory moving while a session sits alive is the same code path this turn
	// just exercised — `folderTurnStart` re-resolves before it journals anything — and it
	// is asserted where the fake store cannot race the loop: internal/worker/
	// localfolder_test.go's TestFolderTurnStartRefusesAFolderThatMovedBetweenTurns.
}

// TestTurnLoopFolderTurnOnASharedWorkerRefusesWithoutTouchingTheDirectory is defence in
// depth on the arm itself: a claim that carries a folder path and lost the pair (a
// hand-edited row, a restored database) must not have its directory read, let alone
// written, by a worker that cannot run the mode.
func TestTurnLoopFolderTurnOnASharedWorkerRefusesWithoutTouchingTheDirectory(t *testing.T) {
	dir := seedGitFolder(t)
	before := gitState(t, dir)
	rec := &folderGitRecorder{}
	fx := newFolderFixture(t, rec)

	st := &folderReposStore{fakeStore: newFakeStore()}
	c := folderBoundClaim(t, dir, fx)
	c.WorkerLocal = false // the pair's other half is missing
	st.claims = []worker.Claim{c}
	ff := &planCapturingFactory{inner: &fakeFactory{}}
	l, err := worker.NewTurnLoop(worker.TurnConfig{
		LeaseTTL: 30 * time.Second, RenewInterval: time.Minute,
		AskModeID: func(string) string { return "" },
	}, st, ff, &fakeWork{dir: t.TempDir()}, func() string { return "worker-1" },
		worker.WithUnits(fx.svc))
	if err != nil {
		t.Fatalf("new turn loop: %v", err)
	}
	startLoop(t, l)

	out := recv(t, st.finishing, "a folder turn on a shared worker")
	if out.Status != events.TurnStatusFailed {
		t.Fatalf("outcome = %+v, want a failed turn", out)
	}
	for _, want := range []string{"os_user", "NOT this installation's local worker"} {
		if !strings.Contains(out.Message, want) {
			t.Errorf("the refusal does not name %q: %q", want, out.Message)
		}
	}
	if ff.count() != 0 {
		t.Errorf("a refused folder turn launched %d sessions", ff.count())
	}
	if argv := rec.log(); len(argv) != 0 {
		t.Errorf("the refusal still read the directory %d time(s): the guard runs before the recorder", len(argv))
	}
	if after := gitState(t, dir); after != before {
		t.Errorf("a refused folder turn changed the user's directory")
	}
	for _, a := range st.appendsSnapshot() {
		if p, ok := a.event.Payload.(events.NoticePayload); ok && p.Kind == events.NoticeKindExecutionPolicy {
			t.Error("the policy line journalled on a turn that never launched")
		}
	}
}

// seedAnotherFolder is the second directory a conversation can be moved to: the same
// shape as seedGitFolder, a name of its own, and content the first folder does not have,
// so two launches can be told apart by their directory alone.
func seedAnotherFolder(t *testing.T, name string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("a bound folder needs a git binary: %v", err)
	}
	dir := filepath.Join(labScratch(t, "local-folder-bound"), name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(argv ...string) {
		t.Helper()
		cmd := exec.Command("git", argv...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", argv, err, out)
		}
	}
	id := []string{"-c", "user.name=Folder Test", "-c", "user.email=folder@communication.test"}
	run(append(id, "init", "-q", "-b", "trunk")...)
	if err := os.WriteFile(filepath.Join(dir, "second.txt"), []byte("the other folder\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(append(id, "add", "second.txt")...)
	run(append(id, "commit", "-q", "-m", "seed")...)
	return dir
}

// folderTurnLoop is the conversation loop over a folder fixture: a local worker (whose
// id is the claim's local fact), the unit service that arm needs, and the scripted
// factory whose recorded launch plans are what the assertions below read.
func folderTurnLoop(t *testing.T, fx *folderFixture, st *folderReposStore, ff *planCapturingFactory, opts ...worker.TurnOption) *worker.TurnLoop {
	t.Helper()
	opts = append([]worker.TurnOption{worker.WithUnits(fx.svc)}, opts...)
	l, err := worker.NewTurnLoop(worker.TurnConfig{
		LeaseTTL:      30 * time.Second,
		RenewInterval: time.Minute,
		AskModeID:     func(string) string { return "" },
	}, st, ff, &fakeWork{dir: t.TempDir()}, func() string { return "worker-1" }, opts...)
	if err != nil {
		t.Fatalf("new turn loop: %v", err)
	}
	return l
}

// folderDisconnectReasons collects the reason of every session binding the loop closed,
// in the order it closed them. A closed binding with no reason on it is a closed binding
// whose reader cannot tell "the person moved the chat" from "the harness exited".
func folderDisconnectReasons(st *fakeStore) []string {
	var out []string
	for {
		select {
		case c := <-st.closedBinds:
			out = append(out, c.reason)
		default:
			return out
		}
	}
}

// folderPromptTexts is every prompt the loop put on the wire, in order (the recorder
// lives in turns_test.go, where ADR-0072 put it for the same reason: the preamble and
// the brief ride the wire and never the journal).
func folderPromptTexts() []string {
	fakeSessionPromptMu.Lock()
	defer fakeSessionPromptMu.Unlock()
	return append([]string(nil), fakeSessionPromptTexts...)
}

// TestTurnLoopFolderScopeMoveRelaunchesInTheFolderTheChatNamesNow is finding 1.
// ADR-0068's continue_live rule is a SAME-PROFILE rule, and a profile says who the agent
// is, not where it writes. The person who moved this chat to a second folder made a scope
// decision, which is the same kind of decision a profile switch is — and a switch is
// precisely what the block above the reuse arms retires a process for. Riding would
// answer the move by running the turn in the directory the chat had just left, while the
// conversation's row, the execution panel and this turn's own folder record all named the
// new one.
func TestTurnLoopFolderScopeMoveRelaunchesInTheFolderTheChatNamesNow(t *testing.T) {
	dirA := seedGitFolder(t)
	dirB := seedAnotherFolder(t, "web")
	rec := &folderGitRecorder{}
	fx := newFolderFixture(t, rec)

	st := &folderReposStore{fakeStore: newFakeStore()}
	// The co-resident unit's trees are seeded FIRST: the scope move below is what releases
	// the folder session, and a release that reached past the arm's own subtrees would
	// take them with it.
	layoutRoot := filepath.Join(fx.workspaces, "conversation", fx.conv)
	coResident := map[string]string{
		filepath.Join(layoutRoot, "work", "repos", "app", "uncommitted.txt"): "the work itself\n",
		filepath.Join(layoutRoot, "meta", "branch"):                          "main\n",
		filepath.Join(layoutRoot, "meta", "owner"):                           "worker-1\n",
	}
	for path, body := range coResident {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Two turns: same profile, same worker, same conversation. Only the folder moved.
	st.claims = []worker.Claim{folderBoundClaim(t, dirA, fx), folderBoundClaim(t, dirB, fx)}

	sess := newFakeSession(domain.SessionInfo{LauncherID: "pi"})
	sess.promptFn = func(_ context.Context, s *fakeSession) (domain.StopReason, error) {
		s.send(domain.ConversationEvent{Kind: "message_chunk", Text: "ok"})
		return domain.StopEndTurn, nil
	}
	ff := &planCapturingFactory{inner: &fakeFactory{sessions: []*fakeSession{sess, sess}}}
	l := folderTurnLoop(t, fx, st, ff)
	startLoop(t, l)
	for i := range 2 {
		if out := recv(t, st.finishing, "the folder turn's terminal outcome"); out.Status != events.TurnStatusCompleted {
			t.Fatalf("turn %d: outcome = %+v", i+1, out)
		}
	}

	// A reuse is a same-PROCESS promise, so the only proof that this turn ran where the
	// chat now says it runs is that a second process started at all.
	if ff.count() != 2 {
		t.Fatalf("the factory launched %d sessions over two turns: the second rode a session holding %q, and a "+
			"folder session is a promise about a DIRECTORY (ADR-0096 § 3)", ff.count(), dirA)
	}
	if got := ff.planDirs(t); len(got) != 2 || got[0] != dirA || got[1] != dirB {
		t.Errorf("launch directories = %v, want one turn per bound folder, in order", got)
	}
	// The retired session says why it was retired, so the transcript can tell "the
	// person moved the chat" apart from "the harness exited".
	if got := folderDisconnectReasons(st.fakeStore); len(got) != 1 || got[0] != "scope_changed" {
		t.Errorf("disconnect reasons = %v, want the moved-from session retired once as scope_changed", got)
	}
	// And the label belongs to the directory the turn actually ran in (§ 2.5), which is
	// only a meaningful assertion because the second turn did not ride.
	policy := folderNotices(st, events.NoticeKindExecutionPolicy)
	if len(policy) != 2 {
		t.Fatalf("execution-policy lines = %d, want one per turn: %q", len(policy), policy)
	}
	if !strings.Contains(policy[0], dirA) || !strings.Contains(policy[1], dirB) {
		t.Errorf("the two turns' policy lines do not name their own directories:\n%q\n%q", policy[0], policy[1])
	}
	if strings.Contains(policy[1], dirA) {
		t.Errorf("the turn after the move still speaks of the folder the chat left: %q", policy[1])
	}
	// Release-and-relaunch leaves exactly one scratch tree standing under the layout, and
	// everything ELSE under that root standing untouched. That second half is why the
	// trees above are seeded before the move instead of argued about in a comment: the
	// layout is scoped to the conversation rather than to the arm, so a chat that is a
	// folder today and was a repository an hour ago has the other arm's checkout, branch
	// bookkeeping and claim row sitting in the same directory the folder session's
	// release is about to delete.
	if _, err := os.Stat(filepath.Join(layoutRoot, "work", "scratch")); err != nil {
		t.Errorf("the relaunched turn has no scratch tree of its own: %v", err)
	}
	for path := range coResident {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("the folder session's release removed the co-resident unit's %s: %v — ADR-0096 § 3.4 "+
				"promises the product has no power over the user's work, and this is the product's own root",
				strings.TrimPrefix(path, layoutRoot+string(filepath.Separator)), err)
		}
	}
}

// TestTurnLoopFolderScopeMoveBackToAGitRepositoryClosesTheFolderSession is the same
// agreement from the other side of the pair: the chat moved from a directory to a
// repository, so no folder session can carry it, and the turn that moved it is answered
// by the FRESH path's guards — which is the point, because the reuse arm has no guards of
// its own to run.
func TestTurnLoopFolderScopeMoveBackToAGitRepositoryClosesTheFolderSession(t *testing.T) {
	dir := seedGitFolder(t)
	rec := &folderGitRecorder{}
	fx := newFolderFixture(t, rec)

	st := &folderReposStore{fakeStore: newFakeStore()}
	// Unbound: the chat is back to the whole project, on a profile that is not os_user.
	// The fixture's topology store refuses any workspace a folder turn claims, so the
	// moved turn has to be answered by the fresh path's guard rather than by a unit
	// prepare this fixture cannot serve — which is the assertion two blocks below.
	moved := folderBoundClaim(t, dir, fx)
	moved.LocalFolderPath = ""
	moved.LocalVCS = ""
	moved.PermissionMode = "ask"
	moved.RepositoryID = ""
	st.claims = []worker.Claim{folderBoundClaim(t, dir, fx), moved}

	sess := newFakeSession(domain.SessionInfo{LauncherID: "pi"})
	sess.promptFn = func(_ context.Context, s *fakeSession) (domain.StopReason, error) {
		s.send(domain.ConversationEvent{Kind: "message_chunk", Text: "ok"})
		return domain.StopEndTurn, nil
	}
	ff := &planCapturingFactory{inner: &fakeFactory{sessions: []*fakeSession{sess, sess}}}
	l := folderTurnLoop(t, fx, st, ff)
	startLoop(t, l)
	if out := recv(t, st.finishing, "the folder turn"); out.Status != events.TurnStatusCompleted {
		t.Fatalf("turn 1 = %+v", out)
	}
	second := recv(t, st.finishing, "the turn that moved the chat")

	if got := folderDisconnectReasons(st.fakeStore); len(got) != 1 || got[0] != "scope_changed" {
		t.Errorf("disconnect reasons = %v, want the folder session retired once as scope_changed", got)
	}
	if second.Status != events.TurnStatusFailed {
		t.Fatalf("the moved turn = %+v, want the fresh path's own guard to answer it", second)
	}
	// ADR-0096 § 3's whole-project refusal, which is the folder arm speaking: the claim
	// reached it only because the reuse arm let go of the session first.
	if !strings.Contains(second.Message, "binds 1 local folder") {
		t.Errorf("the turn died somewhere other than the fresh path's folder arm: %q", second.Message)
	}
	if ff.count() != 1 {
		t.Errorf("the refused turn launched %d sessions, want the one already standing closed rather than joined",
			ff.count())
	}
}

// TestTurnLoopFolderSessionDoesNotRideATurnThatArrivedReadOnly is ADR-0072 § 12 meeting
// the reuse arm, which is where the pair actually lives: a live folder session is a
// read-write directory, and the one turn that arrived promising not to write is the turn
// that must not be handed it. Refusing costs a launch; the other answer costs an agent
// writing into someone's directory while the transcript said it could not.
func TestTurnLoopFolderSessionDoesNotRideATurnThatArrivedReadOnly(t *testing.T) {
	dir := seedGitFolder(t)
	rec := &folderGitRecorder{}
	fx := newFolderFixture(t, rec)
	mail := &fakeMailSource{}

	st := &folderReposStore{fakeStore: newFakeStore()}
	asked := folderBoundClaim(t, dir, fx)
	// The store resolved the turn's mail override onto the claim (turns.go reads
	// COALESCE(t.permission_override, ap.permission_mode)), which is what an asked
	// answer turn looks like by the time a worker holds it.
	asked.PermissionMode = "ask"
	st.claims = []worker.Claim{folderBoundClaim(t, dir, fx), asked}

	sess := newFakeSession(domain.SessionInfo{LauncherID: "pi"})
	sess.promptFn = func(_ context.Context, s *fakeSession) (domain.StopReason, error) {
		s.send(domain.ConversationEvent{Kind: "message_chunk", Text: "ok"})
		return domain.StopEndTurn, nil
	}
	ff := &planCapturingFactory{inner: &fakeFactory{sessions: []*fakeSession{sess, sess}}}
	l := folderTurnLoop(t, fx, st, ff, worker.WithMailSandbox(mail))
	startLoop(t, l)
	if out := recv(t, st.finishing, "the folder turn"); out.Status != events.TurnStatusCompleted {
		t.Fatalf("turn 1 = %+v", out)
	}
	// The second turn arrived through agent mail: the same chat, the same folder, and the
	// read-only answer the asking chat was promised.
	mail.set(worker.MailRepoAccess{Asked: true})
	second := recv(t, st.finishing, "an asked turn on a folder chat with a live session")

	if second.Status != events.TurnStatusFailed {
		t.Fatalf("the asked turn was allowed to run read-write: %+v", second)
	}
	if !strings.Contains(second.Message, "ADR-0072 § 12") {
		t.Errorf("the refusal is not § 12's sentence, which is the one the person reading the mail thread needs: %q",
			second.Message)
	}
	if got := folderDisconnectReasons(st.fakeStore); len(got) != 1 || got[0] != "scope_changed" {
		t.Errorf("disconnect reasons = %v, want the read-write session closed rather than ridden", got)
	}
	if ff.count() != 1 {
		t.Errorf("the refused turn launched %d sessions, want none", ff.count())
	}
}

// TestTurnLoopFolderTurnReapsItsScratchWhenTheAgentWillNotStart is finding 14: the arm's
// own cleanup promise, held on the path nothing else releases. A folder session removes
// its scratch when it closes, and a turn that never produced a session closes nothing — so
// the tree the worker made for it would sit in the workspaces root for the life of the
// installation, which is the "the product leaves nothing behind" sentence turned into a
// lie about the product's own directory.
func TestTurnLoopFolderTurnReapsItsScratchWhenTheAgentWillNotStart(t *testing.T) {
	dir := seedGitFolder(t)
	rec := &folderGitRecorder{}
	fx := newFolderFixture(t, rec)
	scratch := filepath.Join(fx.workspaces, "conversation", fx.conv, "work", "scratch")
	metaHome := filepath.Join(fx.workspaces, "conversation", fx.conv, "work", "home")

	st := &folderReposStore{fakeStore: newFakeStore()}
	st.claims = []worker.Claim{folderBoundClaim(t, dir, fx)}
	ff := &planCapturingFactory{inner: &fakeFactory{err: errors.New("test: the harness would not exec")}}
	l := folderTurnLoop(t, fx, st, ff)
	startLoop(t, l)
	if out := recv(t, st.finishing, "a folder turn whose spawn failed"); out.Status != events.TurnStatusFailed {
		t.Fatalf("a failing spawn reported %+v", out)
	}
	for _, tree := range []string{scratch, metaHome} {
		if _, err := os.Stat(tree); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the failed turn left %s behind in the worker's own root (stat: %v)", filepath.Base(tree), err)
		}
	}
	// The conversation's layout root stays: it belongs to the conversation, and a turn
	// that failed is not a reason to destroy what another arm may be holding in it.
	if _, err := os.Stat(filepath.Join(fx.workspaces, "conversation", fx.conv)); err != nil {
		t.Errorf("the failed turn took the conversation's layout root with it: %v", err)
	}
}

// TestTurnLoopFolderTurnCarriesTheVisualsCredential is finding 5. ADR-0096 § 3 refuses a
// tool that needs a narrower grant than the unit's, which is a reason to refuse a
// sandboxed write mount — and was read as a reason to make a folder chat the one chat in
// the product that cannot open a draft. The credential is the cheap half of the tool:
// mint it, write it where the launch environment points, revoke it with the turn.
func TestTurnLoopFolderTurnCarriesTheVisualsCredential(t *testing.T) {
	dir := seedGitFolder(t)
	rec := &folderGitRecorder{}
	fx := newFolderFixture(t, rec)
	// Whether the tool is on is the stamped profile revision's answer, and the mint is
	// the only read of it (ADR-0097 § 2): this fake says yes to every mint, which is the
	// store's way of saying the profile asked for the tool.
	tokens := &folderVisTokens{}

	st := &folderReposStore{fakeStore: newFakeStore()}
	c := folderBoundClaim(t, dir, fx)
	// ADR-0097 § 2 names the credential file after the turn, and the writer refuses an
	// id that is not shaped like one: this fixture's claim carries a label where a real
	// claim carries a uuid.
	c.TurnID = uuidFor("visuals-folder-turn")
	st.claims = []worker.Claim{c}
	promptsBefore := len(folderPromptTexts())
	sess := newFakeSession(domain.SessionInfo{LauncherID: "pi"})
	sess.promptFn = func(_ context.Context, s *fakeSession) (domain.StopReason, error) {
		s.send(domain.ConversationEvent{Kind: "message_chunk", Text: "a draft"})
		return domain.StopEndTurn, nil
	}
	ff := &planCapturingFactory{inner: &fakeFactory{sessions: []*fakeSession{sess}}}
	l := folderTurnLoop(t, fx, st, ff,
		worker.WithVisuals(worker.VisualsConfig{
			URL: "http://serve.invalid:8080", Tokens: tokens, TokenTTL: time.Hour}))
	startLoop(t, l)
	if out := recv(t, st.finishing, "a folder turn with visuals on"); out.Status != events.TurnStatusCompleted {
		t.Fatalf("outcome = %+v", out)
	}

	if tokens.nMint() != 1 {
		t.Fatalf("visuals mints = %d, want the folder turn to have minted one", tokens.nMint())
	}
	plan := ff.plan(t)
	tokenFile := envName(plan.Env, "COMMUNICATION_VISUALS_TOKEN_FILE")
	if tokenFile == "" {
		t.Fatal("the folder launch environment names no token file: the agent has the tool with no way to find it")
	}
	if home := envName(plan.Env, "HOME"); !strings.HasPrefix(tokenFile, home+string(filepath.Separator)+".communication"+string(filepath.Separator)) {
		t.Errorf("the credential is at %q, want it under the HOME this launch names (%q): ADR-0097 § 2 puts the "+
			"file where the agent's own environment points, and ADR-0096 § 2.1 says that home is the operator's",
			tokenFile, home)
	}
	// The credential ends on the turn's own every-exit-path signal, watched by a
	// goroutine (ADR-0097 § 2), so the teardown is waited for rather than assumed to
	// have happened by the time the outcome lands — and the assertion is that BOTH
	// halves of it happened: the row revoked and the file in someone's home gone.
	var revoked []string
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if revoked = tokens.revoked(); len(revoked) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(revoked) != 1 || revoked[0] != c.TurnID {
		t.Errorf("visuals revokes = %v, want the one turn this claim carried (%s)", revoked, c.TurnID)
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if _, err := os.Stat(tokenFile); errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(tokenFile); err == nil {
		t.Error("the turn ended and its credential file is still standing in the operator's home")
	}
	// The agent-brief paragraph rides with the credential and only with it: a prompt
	// that named a tool this turn was not given is the lie the opt-in rule exists to
	// prevent, and a prompt that does not name one it was given is a tool nobody finds.
	sent := folderPromptTexts()[promptsBefore:]
	if len(sent) != 1 {
		t.Fatalf("this turn sent %d prompts, want one: %q", len(sent), sent)
	}
	if !strings.Contains(sent[0], "communication visuals publish") {
		t.Errorf("the prompt says nothing about the tool the turn carries: %q", sent[0])
	}
}

// fakeMailSource is ADR-0072 § 12's state port with a switch on it, so one test can put
// the read-only answer on the second turn rather than building a second fixture.
type fakeMailSource struct {
	mu     sync.Mutex
	access worker.MailRepoAccess
}

func (f *fakeMailSource) set(a worker.MailRepoAccess) {
	f.mu.Lock()
	f.access = a
	f.mu.Unlock()
}

func (f *fakeMailSource) MailRepoAccess(context.Context, worker.Claim) (worker.MailRepoAccess, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.access, nil
}

// folderVisTokens is ADR-0097 § 2's mint port, counted. No secret is printed by this
// file: what it asserts is how many were minted, how many were revoked, and where the
// file stood.
type folderVisTokens struct {
	mu      sync.Mutex
	mints   int
	revokes []string
}

func (f *folderVisTokens) MintVisualsToken(_ context.Context, _, _, _, _, _ string, ttl time.Duration) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mints++
	if ttl <= 0 {
		return "", "", errors.New("test: a mint was asked for with no ttl")
	}
	// vis_ + 43 characters, the CLI's own shape rule.
	return "vis_" + fmt.Sprintf("%043d", f.mints*7), fmt.Sprintf("vtok-%d", f.mints), nil
}

func (f *folderVisTokens) ExtendVisualsToken(context.Context, string) (bool, error) {
	return true, nil
}

func (f *folderVisTokens) RevokeVisualsToken(_ context.Context, turnID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revokes = append(f.revokes, turnID)
	return nil
}

func (f *folderVisTokens) nMint() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mints
}

func (f *folderVisTokens) revoked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.revokes...)
}

// planDirs reads the working directory of every launch the factory saw, in order. A
// folder turn's whole promise is that this list matches the chat's binding, turn for
// turn, so the assertion needs all of them rather than the first.
func (f *planCapturingFactory) planDirs(t *testing.T) []string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, ctx := range f.ctxs {
		plan, ok := acp.LaunchPlanFromContext(ctx)
		if !ok {
			t.Fatal("a launch carried no plan in its context: the worker would have exec'd bare argv")
		}
		out = append(out, plan.Dir)
	}
	return out
}
