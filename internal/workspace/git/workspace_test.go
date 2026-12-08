package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// These tests drive the real git binary: the whole point of the package is the
// behaviour of `git worktree` against a mirror, which no fake can tell us
// (AGENTS.md: a mocked green test never substitutes for a real integration
// test). Everything lives under t.TempDir(), and no fixture is under a temp
// *path prefix* the package forbids — see newTempRoot for how that is squared.

const (
	testProjectA = "11111111-1111-4111-8111-111111111111"
	testProjectB = "22222222-2222-4222-8222-222222222222"
	testConvA    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	testConvB    = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	testConvC    = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
)

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not available: %v", err)
	}
}

// labDir returns a scratch directory outside /tmp, /var/tmp and /dev/shm —
// the three prefixes ADR-0017 D5 forbids workspaces to live under, and which
// this package enforces on its own roots. The lab convention
// ($HOME/.cache/communication-lab) is what the probe suite uses for the same
// reason; TMPDIR is honoured only when it already points somewhere legal.
func labDir(t *testing.T) string {
	t.Helper()
	base := os.Getenv("COMMUNICATION_LAB_SCRATCH")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Skipf("no home directory for scratch: %v", err)
		}
		base = filepath.Join(home, ".cache", "communication-lab", "go-test")
	}
	if err := RefuseTempPath(base); err != nil {
		t.Skipf("lab scratch %s is refused as a workspace root: %v", base, err)
	}
	dir, err := os.MkdirTemp(base, t.Name()+"-")
	if err != nil {
		// A missing parent is a setup detail, not a test failure: create it.
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatalf("create lab scratch %s: %v", base, err)
		}
		if dir, err = os.MkdirTemp(base, filepath.Base(t.Name())+"-"); err != nil {
			t.Fatalf("mkdtemp under %s: %v", base, err)
		}
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// gitIdentityEnv is the identity every fixture commits under, plus the
// switches that keep the developer's global and system git config out of the
// picture. CI has no global identity at all; these env vars make a local run
// behave exactly like CI ("Author identity unknown" must never happen).
var gitIdentityEnv = []string{
	"GIT_AUTHOR_NAME=communication-test",
	"GIT_AUTHOR_EMAIL=test@communication.invalid",
	"GIT_COMMITTER_NAME=communication-test",
	"GIT_COMMITTER_EMAIL=test@communication.invalid",
	"GIT_CONFIG_GLOBAL=/dev/null",
	"GIT_CONFIG_NOSYSTEM=1",
}

func setGitIdentity(t *testing.T) {
	t.Helper()
	for _, kv := range gitIdentityEnv {
		if k, v, ok := strings.Cut(kv, "="); ok {
			t.Setenv(k, v)
		}
	}
}

// runOK is `run` for commands whose non-zero exit is an answer rather than a
// failure (`git config --get` of an absent key, `git check-ignore` of an
// unignored path).
func runOK(t *testing.T, dir string, argv ...string) string {
	t.Helper()
	cmd := exec.Command("git", argv...) //nolint:gosec // test fixture argv
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), gitIdentityEnv...)
	out, _ := cmd.CombinedOutput()
	return strings.TrimSpace(string(out))
}

func run(t *testing.T, dir string, argv ...string) string {
	t.Helper()
	cmd := exec.Command("git", argv...) //nolint:gosec // test fixture argv
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), gitIdentityEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(argv, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// newOrigin seeds a repository with two files and returns a bare clone's
// file:// URL, which is what a repositories.git_url row holds in the lab
// (docs/m3-contract.md § 6: local paths, no credentials, no network).
func newOrigin(t *testing.T, root, name string) string {
	t.Helper()
	seed := filepath.Join(root, "origins", name)
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, seed, "init", "-q", "-b", "main", seed)
	writeFile(t, filepath.Join(seed, "README.md"), "# "+name+"\n")
	writeFile(t, filepath.Join(seed, "app.txt"), name+" line one\n")
	run(t, seed, "add", "-A")
	run(t, seed, "commit", "-qm", "seed "+name)
	bare := filepath.Join(root, "origins", name+".git")
	run(t, root, "clone", "--bare", "-q", seed, bare)
	return "file://" + bare
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newTestManager(t *testing.T) (*Manager, string) {
	t.Helper()
	requireGit(t)
	setGitIdentity(t)
	root := labDir(t)
	wsRoot := filepath.Join(root, "workspaces")
	reposRoot := filepath.Join(root, "repos")
	for _, d := range []string{wsRoot, reposRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m, err := NewManager(wsRoot, reposRoot, &Runner{Home: filepath.Join(root, "launcher-home")})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	// The fixtures clone file:// origins (what a lab repositories.git_url row
	// holds), so the test manager carries the same setting the lab compose
	// stacks set on the worker: COMMUNICATION_ALLOW_FILE_GIT_URLS=true. The
	// gate itself is tested in workspace_fileurl_test.go.
	m.AllowFileGitURLs = true
	return m, root
}

func measure(t *testing.T, m *Manager) map[string]Volume {
	t.Helper()
	vols, err := m.Measure()
	if err != nil {
		t.Fatalf("Measure: %v", err)
	}
	return vols
}

func TestPrepareRealGitWorktreeAndMirror(t *testing.T) {
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	vols := measure(t, m)

	prep, err := m.Prepare(context.Background(), PrepareRequest{
		ScopeKind:         "conversation",
		ScopeID:           testConvA,
		ProjectID:         testProjectA,
		WorkspaceVolumeID: vols[RootKindWorkspaces].ID,
		MirrorVolumeID:    vols[RootKindRepos].ID,
		Repos:             []RepoSpec{{RepositoryID: testConvC, Name: "backend", GitURL: url, DefaultBranch: "main"}},
		ExcludedPaths:     []string{".env.test.local", "apm_modules"},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if len(prep.Repos) != 1 {
		t.Fatalf("want 1 repo, got %d", len(prep.Repos))
	}
	repo := prep.Repos[0]

	t.Run("mirror is per project", func(t *testing.T) {
		want := filepath.Join(root, "repos", testProjectA, "backend.git")
		if repo.MirrorPath != want {
			t.Errorf("mirror path = %s, want %s", repo.MirrorPath, want)
		}
		if _, err := os.Stat(filepath.Join(want, "HEAD")); err != nil {
			t.Errorf("mirror not created: %v", err)
		}
	})

	t.Run("worktree is on the per-scope branch", func(t *testing.T) {
		got := run(t, repo.CheckoutPath, "rev-parse", "--abbrev-ref", "HEAD")
		if want := testConvA + "/backend"; got != want {
			t.Errorf("branch = %s, want %s", got, want)
		}
		if repo.RunRef != testConvA+"/backend" {
			t.Errorf("RunRef = %s", repo.RunRef)
		}
		if len(repo.BaseCommit) != 40 {
			t.Errorf("BaseCommit = %q, want a sha", repo.BaseCommit)
		}
		if repo.HeadCommit != repo.BaseCommit {
			t.Errorf("HeadCommit %q != BaseCommit %q on a fresh worktree", repo.HeadCommit, repo.BaseCommit)
		}
	})

	t.Run("admin dir is read back, not constructed", func(t *testing.T) {
		// ADR-0017 P1: the admin dir name is git's choice, so the value in the
		// row must be the one git actually used.
		got := run(t, repo.CheckoutPath, "rev-parse", "--absolute-git-dir")
		if got != repo.AdminDir {
			t.Errorf("AdminDir = %s, git says %s", repo.AdminDir, got)
		}
		if !strings.Contains(repo.AdminDir, "worktrees") {
			t.Errorf("AdminDir %q is not a worktree admin directory", repo.AdminDir)
		}
	})

	t.Run("reflog namespace exists before any commit", func(t *testing.T) {
		for _, d := range []string{
			filepath.Join(repo.MirrorPath, "refs", "heads", testConvA),
			filepath.Join(repo.MirrorPath, "logs", "refs", "heads", testConvA),
		} {
			if st, err := os.Stat(d); err != nil || !st.IsDir() {
				t.Errorf("pre-created dir %s missing (probe P7): %v", d, err)
			}
		}
	})

	t.Run("declared exclusions are honored by git", func(t *testing.T) {
		writeFile(t, filepath.Join(repo.CheckoutPath, ".env.test.local"), "DATABASE_URL=SENTINEL-not-a-secret\n")
		if out := run(t, repo.CheckoutPath, "status", "--porcelain"); strings.Contains(out, ".env.test.local") {
			t.Errorf("excluded file is visible to git status: %q", out)
		}
		if err := exec.Command("git", "-C", repo.CheckoutPath, "check-ignore", "-q", ".env.test.local").Run(); err != nil {
			t.Errorf("check-ignore refused the declared exclusion: %v", err)
		}
		// The exclusion lives in the mirror's shared file, which is the only
		// place git honors it in this layout (probes X1/X2).
		data, err := os.ReadFile(filepath.Join(repo.MirrorPath, "info", "exclude"))
		if err != nil {
			t.Fatalf("read info/exclude: %v", err)
		}
		if !strings.Contains(string(data), ".env.test.local") {
			t.Errorf("info/exclude does not name the exclusion: %s", data)
		}
	})

	t.Run("prepare is idempotent", func(t *testing.T) {
		again, err := m.Prepare(context.Background(), PrepareRequest{
			ScopeKind:         "conversation",
			ScopeID:           testConvA,
			ProjectID:         testProjectA,
			WorkspaceVolumeID: vols[RootKindWorkspaces].ID,
			MirrorVolumeID:    vols[RootKindRepos].ID,
			Repos:             []RepoSpec{{RepositoryID: testConvC, Name: "backend", GitURL: url, DefaultBranch: "main"}},
			ExcludedPaths:     []string{".env.test.local", "apm_modules"},
		})
		if err != nil {
			t.Fatalf("second Prepare: %v", err)
		}
		if again.Repos[0].AdminDir != repo.AdminDir || again.Repos[0].BaseCommit != repo.BaseCommit {
			t.Errorf("re-prepare changed topology: %s/%s vs %s/%s",
				again.Repos[0].AdminDir, again.Repos[0].BaseCommit, repo.AdminDir, repo.BaseCommit)
		}
	})

	t.Run("agent home is 0700 with a git identity", func(t *testing.T) {
		st, err := os.Stat(prep.Layout.Home)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o700 {
			t.Errorf("home mode = %v, want 0700", st.Mode().Perm())
		}
		data, err := os.ReadFile(filepath.Join(prep.Layout.Home, ".gitconfig"))
		if err != nil {
			t.Fatalf("seed .gitconfig missing (probe P6 makes an ungranted HOME fatal for git): %v", err)
		}
		if !strings.Contains(string(data), "[user]") {
			t.Errorf("seed .gitconfig has no identity: %s", data)
		}
	})
}

// TestDeclareExclusionsSkipsTrackedPaths is the apm.lock.yaml case (apm 0.34
// probe A5): a pinned project *commits* its lockfile, and `install --frozen`
// rewrites it in place. An exclude file can never hide tracked content, and
// `check-ignore` honestly says so — declaring such a path used to fail the
// whole prepare at the confirmation step. Tracked declarations are skipped;
// untracked generated paths beside them must still be confirmed.
func TestDeclareExclusionsSkipsTrackedPaths(t *testing.T) {
	m, root := newTestManager(t)
	seed := filepath.Join(root, "origins", "apm-app")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, seed, "init", "-q", "-b", "main", seed)
	writeFile(t, filepath.Join(seed, "README.md"), "# apm-app\n")
	writeFile(t, filepath.Join(seed, "apm.lock.yaml"), "lockfile_version: '1'\n")
	run(t, seed, "add", "-A")
	run(t, seed, "commit", "-qm", "seed apm-app")
	bare := filepath.Join(root, "origins", "apm-app.git")
	run(t, root, "clone", "--bare", "-q", seed, bare)
	vols := measure(t, m)

	prep, err := m.Prepare(context.Background(), PrepareRequest{
		ScopeKind:         "conversation",
		ScopeID:           testConvA,
		ProjectID:         testProjectA,
		WorkspaceVolumeID: vols[RootKindWorkspaces].ID,
		MirrorVolumeID:    vols[RootKindRepos].ID,
		Repos:             []RepoSpec{{RepositoryID: testConvC, Name: "apm-app", GitURL: "file://" + bare, DefaultBranch: "main"}},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	repo := &prep.Repos[0]
	// What a frozen install leaves behind: the tracked lock rewritten, plus
	// untracked generated trees.
	writeFile(t, filepath.Join(repo.CheckoutPath, "apm.lock.yaml"), "lockfile_version: '1'\nrewritten: true\n")
	if err := os.MkdirAll(filepath.Join(repo.CheckoutPath, ".claude", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo.CheckoutPath, ".claude", "skills", "alpha.md"), "alpha\n")

	declared, err := m.DeclareExclusions(context.Background(), repo, []string{"apm.lock.yaml", ".claude"})
	if err != nil {
		t.Fatalf("DeclareExclusions with a tracked path in the set: %v", err)
	}
	if len(declared) == 0 {
		t.Fatal("declared set is empty")
	}
	exclude := filepath.Join(repo.MirrorPath, "info", "exclude")
	data, err := os.ReadFile(exclude)
	if err != nil {
		t.Fatalf("read %s: %v", exclude, err)
	}
	if !strings.Contains(string(data), ".claude") {
		t.Errorf("untracked generated path missing from %s: %s", exclude, data)
	}
	// The untracked path must be genuinely ignored in the checkout (the same
	// confirmation the refuse-on-failure path performs).
	if out, err := exec.Command("git", "-c", "safe.directory=*", "-C", repo.CheckoutPath,
		"check-ignore", ".claude").Output(); err != nil || strings.TrimSpace(string(out)) != ".claude" {
		t.Errorf("check-ignore .claude = %q, err %v", out, err)
	}
}

// TestPrepareSameRepoTwoScopes is ADR-0017 P1 measured through this package:
// two worktrees of one repository collide on basename and git auto-suffixes the
// admin directory, so the two rows must name *different* admin dirs.
func TestPrepareSameRepoTwoScopes(t *testing.T) {
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	vols := measure(t, m)
	req := func(id string) PrepareRequest {
		return PrepareRequest{
			ScopeKind: "conversation", ScopeID: id, ProjectID: testProjectA,
			WorkspaceVolumeID: vols[RootKindWorkspaces].ID, MirrorVolumeID: vols[RootKindRepos].ID,
			Repos: []RepoSpec{{RepositoryID: testConvC, Name: "backend", GitURL: url, DefaultBranch: "main"}},
		}
	}
	one, err := m.Prepare(context.Background(), req(testConvA))
	if err != nil {
		t.Fatalf("prepare run-1: %v", err)
	}
	two, err := m.Prepare(context.Background(), req(testConvB))
	if err != nil {
		t.Fatalf("prepare run-2: %v", err)
	}
	if one.Repos[0].AdminDir == two.Repos[0].AdminDir {
		t.Fatalf("both scopes report the same admin dir %s; the commit grant would then be one namespace shared by two runs", one.Repos[0].AdminDir)
	}
	if filepath.Base(one.Repos[0].AdminDir) == filepath.Base(two.Repos[0].AdminDir) {
		t.Fatalf("admin basenames identical: %s vs %s", one.Repos[0].AdminDir, two.Repos[0].AdminDir)
	}

	// Case 17 / WORKSPACES W2: a commit in one checkout leaves the other clean
	// and unchanged.
	writeFile(t, filepath.Join(one.Repos[0].CheckoutPath, "app.txt"), "edited by run-1\n")
	run(t, one.Repos[0].CheckoutPath, "add", "app.txt")
	run(t, one.Repos[0].CheckoutPath, "commit", "-qm", "run-1 edit")
	if out := run(t, two.Repos[0].CheckoutPath, "status", "--porcelain"); out != "" {
		t.Errorf("run-2 is dirty after run-1 committed: %q", out)
	}
	if got := run(t, two.Repos[0].CheckoutPath, "log", "--oneline", "-1"); strings.Contains(got, "run-1 edit") {
		t.Errorf("run-2 sees run-1's commit: %q", got)
	}
	if head, err := m.HeadCommit(context.Background(), one.Repos[0].CheckoutPath); err != nil || head == one.Repos[0].BaseCommit {
		t.Errorf("HeadCommit after a real commit = %q (base %q), err %v", head, one.Repos[0].BaseCommit, err)
	}

	// W6: releasing one run must not disturb the other.
	if ok := m.RemoveWorktrees(context.Background(), one.Layout, one.Repos); !ok {
		t.Errorf("RemoveWorktrees reported incomplete pruning")
	}
	if _, err := os.Stat(two.Repos[0].CheckoutPath); err != nil {
		t.Errorf("run-2's checkout disappeared when run-1 was released: %v", err)
	}
}

// TestConcurrentPrepareOneMirror is probe G10 turned into a regression test:
// six parallel prepares against one mirror used to fail on
// `could not lock config file <mirror>/config: File exists` on git 2.39.5.
// Per-mirror serialization is the remedy this package implements.
func TestConcurrentPrepareOneMirror(t *testing.T) {
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	vols := measure(t, m)

	const n = 6
	ids := make([]string, n)
	for i := range ids {
		// Valid distinct uuids; LayoutOf refuses anything else.
		ids[i] = fmt.Sprintf("%08d-0000-4000-8000-000000000000", i+1)
	}
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			_, err := m.Prepare(context.Background(), PrepareRequest{
				ScopeKind: "conversation", ScopeID: id, ProjectID: testProjectA,
				WorkspaceVolumeID: vols[RootKindWorkspaces].ID, MirrorVolumeID: vols[RootKindRepos].ID,
				Repos: []RepoSpec{{RepositoryID: testConvC, Name: "backend", GitURL: url, DefaultBranch: "main"}},
			})
			errs[i] = err
		}(i, id)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent prepare %d failed (probe G10): %v", i, err)
		}
	}
}

func TestPrepareRefusals(t *testing.T) {
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	vols := measure(t, m)
	base := PrepareRequest{
		ScopeKind: "conversation", ScopeID: testConvA, ProjectID: testProjectA,
		WorkspaceVolumeID: vols[RootKindWorkspaces].ID, MirrorVolumeID: vols[RootKindRepos].ID,
		Repos: []RepoSpec{{RepositoryID: testConvC, Name: "backend", GitURL: url}},
	}

	t.Run("no volume identity", func(t *testing.T) {
		req := base
		req.WorkspaceVolumeID = ""
		if _, err := m.Prepare(context.Background(), req); err == nil {
			t.Error("want ErrVolumeUnknown, got nil")
		}
	})
	t.Run("scope id that is not a uuid", func(t *testing.T) {
		req := base
		req.ScopeID = "../../etc"
		if _, err := m.Prepare(context.Background(), req); err == nil {
			t.Error("want traversal refusal, got nil")
		}
	})
	t.Run("repository name that is not a safe directory", func(t *testing.T) {
		req := base
		req.Repos = []RepoSpec{{RepositoryID: testConvC, Name: "../escape", GitURL: url}}
		if _, err := m.Prepare(context.Background(), req); err == nil {
			t.Error("want unsafe-name refusal, got nil")
		}
	})
	t.Run("unknown mode", func(t *testing.T) {
		req := base
		req.Mode = "symlink"
		if _, err := m.Prepare(context.Background(), req); err == nil {
			t.Error("want mode refusal, got nil")
		}
	})
	t.Run("temp-root manager", func(t *testing.T) {
		if _, err := NewManager("/tmp/workspaces", "/repos", nil); err == nil {
			t.Error("want temp-path refusal for the workspace root, got nil")
		}
		if _, err := NewManager("/workspaces", "/var/tmp/repos", nil); err == nil {
			t.Error("want temp-path refusal for the mirror root, got nil")
		}
	})
	t.Run("absolute exclusion path", func(t *testing.T) {
		req := base
		req.ExcludedPaths = []string{"/etc/passwd"}
		if _, err := m.Prepare(context.Background(), req); err == nil {
			t.Error("want exclusion-path refusal, got nil")
		}
	})
}

// TestStatusSubtractsDeclaredExclusions is ADR-0017 D6's defense in depth:
// the manifest the checkpoint is built from must filter the exclusion set in
// code, so a git-level exclusion is never the only thing between a .env and an
// artifact.
func TestStatusSubtractsDeclaredExclusions(t *testing.T) {
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	vols := measure(t, m)
	prep, err := m.Prepare(context.Background(), PrepareRequest{
		ScopeKind: "conversation", ScopeID: testConvA, ProjectID: testProjectA,
		WorkspaceVolumeID: vols[RootKindWorkspaces].ID, MirrorVolumeID: vols[RootKindRepos].ID,
		Repos:         []RepoSpec{{RepositoryID: testConvC, Name: "backend", GitURL: url}},
		ExcludedPaths: []string{".env.test.local"},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	dir := prep.Repos[0].CheckoutPath
	writeFile(t, filepath.Join(dir, ".env.test.local"), "DATABASE_URL=SENTINEL-not-a-secret\n")
	writeFile(t, filepath.Join(dir, "app.txt"), "an edit\n")

	sum, err := m.Status(context.Background(), dir, prep.Repos[0].ExcludedPaths)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !sum.Dirty {
		t.Error("want Dirty with a tracked edit")
	}
	for _, p := range sum.Paths {
		if strings.Contains(p, ".env.test.local") {
			t.Errorf("manifest leaked the excluded path: %v", sum.Paths)
		}
	}
	if !contains(sum.Paths, "app.txt") {
		t.Errorf("manifest lost the real edit: %v", sum.Paths)
	}

	// The real defense-in-depth proof: strip the exclusion from git's own
	// ignore state, confirm git now shows the file, and check that Status
	// still drops it because the *declared* set is the filter.
	exclude := filepath.Join(prep.Repos[0].MirrorPath, "info", "exclude")
	if err := os.WriteFile(exclude, []byte("# emptied by test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := run(t, dir, "status", "--porcelain"); !strings.Contains(out, ".env.test.local") {
		t.Fatalf("precondition: git should now show the file, got %q", out)
	}
	sum2, err := m.Status(context.Background(), dir, []string{".env.test.local"})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if contains(sum2.Paths, ".env.test.local") {
		t.Errorf("Status trusted git's ignore state and leaked the excluded path: %v", sum2.Paths)
	}
}

// TestMirrorRefetchKeepsRunRefs is the bug this package actually hit. A
// `git clone --mirror` mirror sets `remote.origin.mirror=true` with refspec
// `+refs/*:refs/*`, so `git fetch --prune` (ADR-0017 D2's update path) deletes
// every ref the remote lacks — including the run branch D4 hands the agent as
// its commit grant. Before the refspec was pinned, the second prepare pruned
// the first run's branch out from under its own worktree.
func TestMirrorRefetchKeepsRunRefs(t *testing.T) {
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	vols := measure(t, m)
	req := PrepareRequest{
		ScopeKind: "conversation", ScopeID: testConvA, ProjectID: testProjectA,
		WorkspaceVolumeID: vols[RootKindWorkspaces].ID, MirrorVolumeID: vols[RootKindRepos].ID,
		Repos: []RepoSpec{{RepositoryID: testConvC, Name: "backend", GitURL: url, DefaultBranch: "main"}},
	}
	prep, err := m.Prepare(context.Background(), req)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	dir := prep.Repos[0].CheckoutPath
	mirror := prep.Repos[0].MirrorPath
	// `config --get` exits 1 when the key is absent, which is the point.
	if out := runOK(t, mirror, "config", "--get", "remote.origin.mirror"); strings.TrimSpace(out) == "true" {
		t.Fatalf("mirror still has remote.origin.mirror=true: a prune would delete the run branches")
	}
	if out := runOK(t, mirror, "config", "--get", "remote.origin.fetch"); !strings.Contains(out, "refs/remotes/origin/") {
		t.Fatalf("mirror fetch refspec is %q; without a remote-tracking destination, `fetch --prune` overwrites or prunes the run branches", out)
	}

	// The agent commits on the run branch…
	writeFile(t, filepath.Join(dir, "app.txt"), "the agent's work\n")
	run(t, dir, "add", "app.txt")
	run(t, dir, "commit", "-qm", "agent work")
	committed := run(t, dir, "rev-parse", "HEAD")

	// …and the next prepare fetches the same mirror (an origin that moved on).
	run(t, filepath.Join(root, "origins", "backend"), "commit", "--allow-empty", "-qm", "upstream moved")
	if _, err := m.Prepare(context.Background(), req); err != nil {
		t.Fatalf("Prepare after an upstream move: %v", err)
	}
	if got := run(t, mirror, "rev-parse", "--verify", "refs/heads/"+testConvA+"/backend"); got != committed {
		t.Errorf("run branch after re-prepare = %q, want the agent's commit %q — the fetch pruned it", got, committed)
	}
	if got := run(t, dir, "rev-parse", "HEAD"); got != committed {
		t.Errorf("worktree HEAD moved under the run: %q vs %q", got, committed)
	}
	// Upstream is visible as a remote-tracking ref, which is where a rebase or
	// an update would read it from — not by overwriting the run branch.
	if out := run(t, mirror, "rev-parse", "--verify", "refs/remotes/origin/main"); len(out) != 40 {
		t.Errorf("mirror has no refs/remotes/origin/main to compare against: %q", out)
	}
}

func TestVolumeIdentityRules(t *testing.T) {
	dir := labDir(t)
	root := filepath.Join(dir, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	v, err := MeasureVolume(RootKindWorkspaces, root)
	if err != nil {
		t.Fatalf("MeasureVolume: %v", err)
	}
	if !strings.HasPrefix(v.ID, "sha256:") || len(v.ID) != 7+64 {
		t.Errorf("volume id %q is not a sha256-prefixed digest", v.ID)
	}
	if v.Path != root {
		t.Errorf("path %q != %q", v.Path, root)
	}
	again, err := MeasureVolume(RootKindWorkspaces, root)
	if err != nil || again.ID != v.ID {
		t.Errorf("identity is not stable across measurements: %q vs %q (%v)", v.ID, again.ID, err)
	}
	// Probe V3: a *different* volume at the same path differs in inode, and an
	// identity built on st_dev alone would call the two the same.
	other := VolumeID(v.StDev, v.StIno+1, v.Path)
	if other == v.ID {
		t.Error("identity ignores st_ino: a replaced named volume would read as the same one (probe V3)")
	}
	if VolumeID(v.StDev, v.StIno, "/elsewhere") == v.ID {
		t.Error("identity ignores the root path")
	}
	// Probe V5b: two roots, one device, different inodes → two identities.
	if VolumeID(30, 100, "/workspaces") == VolumeID(30, 101, "/repos") {
		t.Error("one identity cannot name two storage roots")
	}
	// A missing root must not read as "unknown volume".
	if _, err := MeasureVolume(RootKindRepos, filepath.Join(dir, "nope")); err == nil {
		t.Error("want an error for a missing storage root")
	}
	if _, err := MeasureVolume("nonsense", root); err == nil {
		t.Error("want an error for an unknown root kind")
	}
	// ADR-0017 D5 / probe C-TMP1: the temp-tree refusal must fire whether or
	// not the path exists, so the load-bearing assertion uses a *real*
	// directory — one that would measure happily if the only guard were the
	// existence check.
	bads := []string{"/tmp/x", "/var/tmp/x", "/dev/shm/x"}
	if tempRoot, err := os.MkdirTemp("/tmp", t.Name()+"-temp-root-"); err == nil {
		t.Cleanup(func() { _ = os.RemoveAll(tempRoot) })
		bads = append([]string{tempRoot}, bads...)
	} else if errors.Is(err, os.ErrPermission) {
		// A sandboxed run (a Communication chat) has no writable /tmp; the
		// missing-path refusals below still run, and CI keeps the real one.
		t.Logf("no writable /tmp, so the existing-directory refusal is not exercised here: %v", err)
	} else {
		t.Fatalf("create a real temp-tree root for the refusal test: %v", err)
	}
	for _, bad := range bads {
		_, err := MeasureVolume(RootKindWorkspaces, bad)
		if err == nil {
			t.Errorf("want an error for a temp-tree storage root %q, got none", bad)
			continue
		}
		// The refusal must be the configuration error, never an accident of
		// os.Stat (a missing path, an unreadable one, a dev/ino of zero).
		if !strings.Contains(err.Error(), "temp tree") || !strings.Contains(err.Error(), "C-TMP1") {
			t.Errorf("MeasureVolume(%q) refused for the wrong reason: %v", bad, err)
		}
		if !strings.Contains(err.Error(), "is under ") {
			t.Errorf("MeasureVolume(%q) error does not name the temp tree: %v", bad, err)
		}
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file") {
			t.Errorf("MeasureVolume(%q) failed with a stat error instead of the temp-tree refusal: %v", bad, err)
		}
		if !strings.Contains(err.Error(), RootKindWorkspaces+" root") {
			t.Errorf("MeasureVolume(%q) error does not name the root kind: %v", bad, err)
		}
	}
	// The same rule applies to the repos root.
	if _, err := MeasureVolume(RootKindRepos, bads[0]); err == nil || !strings.Contains(err.Error(), "temp tree") {
		t.Errorf("want a temp-tree refusal for a repos root, got %v", err)
	}
}

func TestCheckGrantPath(t *testing.T) {
	dir := labDir(t)
	exists := filepath.Join(dir, "exists")
	if err := os.MkdirAll(exists, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "relative/x", "/tmp/sbx", "/var/tmp/sbx", "/dev/shm/sbx", "/a/../b", "/a//b", "/nope"} {
		err := CheckGrantPath(bad)
		if err == nil {
			t.Errorf("CheckGrantPath(%q) accepted a path it must refuse", bad)
			continue
		}
		if bad == "/nope" && !strings.Contains(err.Error(), "probe C-FC3") {
			t.Errorf("a nonexistent grant must be refused with the C-FC3 reason, got %v", err)
		}
	}
	if err := CheckGrantPath(exists); err != nil {
		t.Errorf("CheckGrantPath(%q) = %v", exists, err)
	}
}

func contains(hay []string, needle string) bool {
	for _, s := range hay {
		if s == needle {
			return true
		}
	}
	return false
}

// TestRePrepareAfterReleaseResumesTheRunRef is the turn-two case, and it was not
// covered until a live compose run failed on it.
//
// A released workspace deliberately keeps its run refs (ADR-0017 D1: the ref is
// what makes the next turn on a conversation continue from what the last one
// committed rather than restarting from the branch head). So on the second turn
// the branch exists and the worktree does not — and `git worktree add -b <name>`
// answers "fatal: a branch named '<run-ref>' already exists". A prepare that
// cannot survive its own release path makes every resumed conversation
// permanently unstartable, which is a bug that cannot be observed on turn one and
// therefore cannot be caught by a test that only ever prepares once.
func TestRePrepareAfterReleaseResumesTheRunRef(t *testing.T) {
	ctx := context.Background()
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	vols := measure(t, m)
	req := func(id string) PrepareRequest {
		return PrepareRequest{
			ScopeKind: "conversation", ScopeID: id, ProjectID: testProjectA,
			WorkspaceVolumeID: vols[RootKindWorkspaces].ID, MirrorVolumeID: vols[RootKindRepos].ID,
			Repos: []RepoSpec{{RepositoryID: testConvC, Name: "backend", GitURL: url, DefaultBranch: "main"}},
		}
	}

	first, err := m.Prepare(ctx, req(testConvA))
	if err != nil {
		t.Fatalf("prepare turn-1: %v", err)
	}
	repo := first.Repos[0]

	// Turn one commits something, so there is a real history to resume onto.
	writeFile(t, filepath.Join(repo.CheckoutPath, "TURN1.md"), "from turn one\n")
	run(t, repo.CheckoutPath, "add", "TURN1.md")
	run(t, repo.CheckoutPath, "commit", "-qm", "turn-1 edit")
	committed := run(t, repo.CheckoutPath, "rev-parse", "HEAD")

	if ok := m.RemoveWorktrees(ctx, first.Layout, first.Repos); !ok {
		t.Fatalf("release reported incomplete pruning")
	}
	if _, err := os.Stat(repo.CheckoutPath); err == nil {
		t.Fatalf("the checkout survived its release")
	}

	second, err := m.Prepare(ctx, req(testConvA))
	if err != nil {
		t.Fatalf("prepare turn-2 (a resumed conversation must be preparable): %v", err)
	}
	resumed := second.Repos[0]

	// The resumed HEAD is turn one's commit, not the branch head: a worktree
	// created from `startPoint` would silently discard the conversation's own
	// history while reporting a successful prepare.
	if resumed.BaseCommit != committed {
		t.Fatalf("resumed base = %q, want turn-1's %q: the run's history was dropped on resume", resumed.BaseCommit, committed)
	}
	if got := run(t, resumed.CheckoutPath, "show", "--stat", "--oneline", "-s", "HEAD"); !strings.Contains(got, "turn-1 edit") {
		t.Fatalf("resumed checkout does not contain turn one's commit: %q", got)
	}
	if _, err := os.ReadFile(filepath.Join(resumed.CheckoutPath, "TURN1.md")); err != nil {
		t.Fatalf("turn-1's file is missing from the resumed workspace: %v", err)
	}

	// The run ref is one ref, not two: a second branch for the same scope would
	// give the next checkpoint a different target than the last one wrote.
	refs := run(t, "", "--git-dir="+resumed.MirrorPath, "for-each-ref", "refs/heads/"+testConvA+"/")
	if n := len(strings.Split(strings.TrimSpace(refs), "\n")); n != 1 {
		t.Fatalf("run refs under %s/ = %d, want 1:\n%s", testConvA, n, refs)
	}
}

// cloneRepoSpec is the one-repository request the clone-mode tests prepare, in
// the shape the lab's repositories.git_url rows take (a file:// URL).
func clonePrepareRequest(id, wsVol, mirrorVol string) PrepareRequest {
	return PrepareRequest{
		ScopeKind: "conversation", ScopeID: id, ProjectID: testProjectA,
		WorkspaceVolumeID: wsVol, MirrorVolumeID: mirrorVol,
		Repos:         []RepoSpec{{RepositoryID: testConvC, Name: "backend", GitURL: "", DefaultBranch: "main"}},
		ExcludedPaths: []string{".env.test.local", "apm_modules"},
		Mode:          "clone",
	}
}

// TestPrepareCloneModeStandaloneCheckout is ADR-0091's unit face: a chat's
// checkout is a repository of its own, so the git a developer types in a terminal
// works inside the sandbox with no mirror write grant, while the mirror stays the
// shared store the clone reads history through (and parks its branch back into).
func TestPrepareCloneModeStandaloneCheckout(t *testing.T) {
	ctx := context.Background()
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	vols := measure(t, m)
	req := clonePrepareRequest(testConvA, vols[RootKindWorkspaces].ID, vols[RootKindRepos].ID)
	req.Repos[0].GitURL = url

	prep, err := m.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("Prepare (clone mode): %v", err)
	}
	repo := prep.Repos[0]
	dir := repo.CheckoutPath

	t.Run("the checkout carries its own git dir", func(t *testing.T) {
		if !repo.Standalone {
			t.Errorf("PreparedRepo.Standalone = false for a clone-mode prepare")
		}
		st, err := os.Stat(filepath.Join(dir, ".git"))
		if err != nil || !st.IsDir() {
			t.Fatalf("%s/.git is not a directory (a linked worktree's is a file): %v", dir, err)
		}
		// The read-back the row records is the clone's own git dir, which is why
		// the commit axis needs no mirror grant (ADR-0091 D4).
		if repo.AdminDir != filepath.Join(dir, ".git") {
			t.Errorf("AdminDir = %s, want the clone's own git dir %s", repo.AdminDir, filepath.Join(dir, ".git"))
		}
	})

	t.Run("history is read through alternates into the mirror", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join(dir, ".git", "objects", "info", "alternates"))
		if err != nil {
			t.Fatalf("no alternates file (a plain copy would work but cost a full object store per chat): %v", err)
		}
		want := filepath.Join(repo.MirrorPath, "objects")
		if !strings.Contains(string(data), want) {
			t.Errorf("alternates = %s, want it to name %s", data, want)
		}
		// And nothing was copied or hardlinked alongside it: a hardlinked object
		// shares its inode with the mirror, so a write through the clone path
		// would change the mirror's copy (ADR-0091 D2).
		if entries, err := os.ReadDir(filepath.Join(dir, ".git", "objects")); err == nil {
			for _, e := range entries {
				if e.Name() != "info" && e.Name() != "pack" {
					t.Errorf("the clone copied objects out of the mirror: %s", e.Name())
				}
			}
		} else if !os.IsNotExist(err) {
			t.Errorf("inspect the clone's objects dir: %v", err)
		}
		// The seed commit resolves, so the alternates are live, not decoration.
		if got := run(t, dir, "rev-parse", "HEAD~0"); len(got) != 40 {
			t.Errorf("HEAD of the clone = %q", got)
		}
	})

	t.Run("origin is the repository URL, not the mirror path", func(t *testing.T) {
		got := run(t, dir, "config", "--get", "remote.origin.url")
		if got != url {
			t.Errorf("origin = %q, want the RepoSpec GitURL %q (fetch/push/gh reach upstream, not a worker directory)", got, url)
		}
		if got == repo.MirrorPath {
			t.Errorf("origin is still the mirror path %q", got)
		}
	})

	t.Run("run branch is checked out and is the clone's own", func(t *testing.T) {
		if got := run(t, dir, "rev-parse", "--abbrev-ref", "HEAD"); got != testConvA+"/backend" {
			t.Errorf("branch = %s, want %s/backend", got, testConvA)
		}
	})

	t.Run("everyday git works: commit, branch, stash, tag", func(t *testing.T) {
		writeFile(t, filepath.Join(dir, "app.txt"), "the agent's work\n")
		run(t, dir, "add", "app.txt")
		run(t, dir, "commit", "-qm", "clone work")
		committed := run(t, dir, "rev-parse", "HEAD")
		if committed == repo.BaseCommit {
			t.Fatalf("commit did not move HEAD (%s)", committed)
		}
		// No hardlinks: the new commit is an object of the clone. A hardlink into
		// the mirror would make the mirror read it too, and a write through either
		// path would change the other's copy (ADR-0091 D2).
		if out, err := exec.Command("git", "--git-dir="+repo.MirrorPath, "cat-file", "-e", committed).CombinedOutput(); err == nil {
			t.Errorf("the mirror can already read the clone's new commit — objects are shared storage, not the clone's own: %s", out)
		}

		// A second branch: in the worktree layout this is the EACCES on
		// `refs/heads/<other>` that ADR-0091 exists to end.
		run(t, dir, "checkout", "-q", "-b", "feature")
		if got := run(t, dir, "rev-parse", "--abbrev-ref", "HEAD"); got != "feature" {
			t.Errorf("after checkout -b feature, branch = %s", got)
		}
		run(t, dir, "checkout", "-q", testConvA+"/backend")

		// A stash: refs/stash, also outside every worktree grant.
		writeFile(t, filepath.Join(dir, "scratch-note.txt"), "half-finished\n")
		run(t, dir, "stash", "push", "-u", "-qm", "half-finished")
		if out := run(t, dir, "stash", "list"); !strings.Contains(out, "half-finished") {
			t.Errorf("git stash left no entry: %q", out)
		}
		run(t, dir, "stash", "pop", "-q")

		// A tag: refs/tags, likewise.
		run(t, dir, "tag", "t1")
		if got := run(t, "", "--git-dir="+filepath.Join(dir, ".git"), "rev-parse", "refs/tags/t1"); got != committed {
			t.Errorf("refs/tags/t1 = %s, want %s", got, committed)
		}
	})

	t.Run("exclusions land in the clone's own info/exclude and the mirror's", func(t *testing.T) {
		// ADR-0091 D6+D7: the clone's file is what the agent's git honors inside
		// the sandbox; the mirror's is what the worker's mirror-side status honors
		// after the agent ran. A declaration in only one of them excludes the tree
		// from one view and not the other, which is the half-excluded `.env`.
		for _, file := range []string{filepath.Join(dir, ".git", "info", "exclude"), filepath.Join(repo.MirrorPath, "info", "exclude")} {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatalf("read %s: %v", file, err)
			}
			for _, want := range []string{".env.test.local", "apm_modules"} {
				if !strings.Contains(string(data), want) {
					t.Errorf("%s does not name %s: %s", file, want, data)
				}
			}
		}
		for _, want := range []string{".env.test.local", "apm_modules"} {
			if err := exec.Command("git", "-C", dir, "check-ignore", "-q", want).Run(); err != nil {
				t.Errorf("check-ignore refused the declared exclusion %s in a clone: %v", want, err)
			}
		}
		writeFile(t, filepath.Join(dir, ".env.test.local"), "DATABASE_URL=SENTINEL-not-a-secret\n")
		if out := run(t, dir, "status", "--porcelain"); strings.Contains(out, ".env.test.local") {
			t.Errorf("excluded file is visible to git status: %q", out)
		}
	})

	t.Run("re-prepare is idempotent", func(t *testing.T) {
		again, err := m.Prepare(ctx, req)
		if err != nil {
			t.Fatalf("second Prepare: %v", err)
		}
		if !again.Repos[0].Standalone || again.Repos[0].AdminDir != repo.AdminDir {
			t.Errorf("re-prepare lost the clone topology: %+v", again.Repos[0])
		}
	})
}

// TestCloneModeParkAndResumeRunRef is ADR-0091 D5: the clone is throwaway, the
// run ref in the mirror is not. Without the park, turn two of a chat would start
// from the branch head with turn one's commits gone — and the release used to
// report repos_pruned=false because `worktree remove` errors on a clone.
func TestCloneModeParkAndResumeRunRef(t *testing.T) {
	ctx := context.Background()
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	vols := measure(t, m)
	req := clonePrepareRequest(testConvA, vols[RootKindWorkspaces].ID, vols[RootKindRepos].ID)
	req.Repos[0].GitURL = url

	first, err := m.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("prepare turn-1: %v", err)
	}
	repo := first.Repos[0]
	writeFile(t, filepath.Join(repo.CheckoutPath, "TURN1.md"), "from turn one\n")
	run(t, repo.CheckoutPath, "add", "TURN1.md")
	run(t, repo.CheckoutPath, "commit", "-qm", "turn-1 edit in a clone")
	committed := run(t, repo.CheckoutPath, "rev-parse", "HEAD")
	// A branch the agent made and did not park: work on it is forfeit by design.
	run(t, repo.CheckoutPath, "branch", "side-experiment")

	if ok := m.RemoveWorktrees(ctx, first.Layout, first.Repos); !ok {
		t.Fatalf("clone release reported incomplete pruning")
	}
	if _, err := os.Stat(repo.CheckoutPath); err == nil {
		t.Fatalf("the clone survived its release")
	}

	mirrorRef := run(t, "", "--git-dir="+repo.MirrorPath, "rev-parse", "--verify", "refs/heads/"+testConvA+"/backend")
	if mirrorRef != committed {
		t.Fatalf("parked run ref = %q, want turn-1's %q", mirrorRef, committed)
	}
	if out := runOK(t, "", "--git-dir="+repo.MirrorPath, "rev-parse", "--verify", "refs/heads/side-experiment"); !strings.Contains(out, "needed a single revision") &&
		!strings.Contains(out, "not a valid object") && len(out) == 40 {
		t.Errorf("the agent's side branch was parked into the shared mirror: %q", out)
	}

	second, err := m.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("prepare turn-2 (a resumed chat must be preparable): %v", err)
	}
	resumed := second.Repos[0]
	if !resumed.Standalone {
		t.Errorf("turn-2 repo is not Standalone")
	}
	if resumed.BaseCommit != committed {
		t.Fatalf("resumed base = %q, want turn-1's %q — the chat restarted from the branch head and dropped its own history", resumed.BaseCommit, committed)
	}
	if got := run(t, resumed.CheckoutPath, "show", "--stat", "--oneline", "-s", "HEAD"); !strings.Contains(got, "turn-1 edit in a clone") {
		t.Fatalf("resumed clone does not contain turn one's commit: %q", got)
	}
	if _, err := os.ReadFile(filepath.Join(resumed.CheckoutPath, "TURN1.md")); err != nil {
		t.Fatalf("turn-1's file is missing from the resumed workspace: %v", err)
	}
	if got := run(t, resumed.CheckoutPath, "rev-parse", "--abbrev-ref", "HEAD"); got != testConvA+"/backend" {
		t.Errorf("resumed branch = %s, want the run branch", got)
	}
	// One ref, not two: the resume reused the parked name rather than inventing a
	// second branch for the same scope.
	refs := run(t, "", "--git-dir="+resumed.MirrorPath, "for-each-ref", "refs/heads/"+testConvA+"/")
	if n := len(strings.Split(strings.TrimSpace(refs), "\n")); n != 1 {
		t.Fatalf("run refs under %s/ = %d, want 1:\n%s", testConvA, n, refs)
	}

	// Turn two can commit again, and the second park moves the same ref.
	writeFile(t, filepath.Join(resumed.CheckoutPath, "TURN2.md"), "from turn two\n")
	run(t, resumed.CheckoutPath, "add", "TURN2.md")
	run(t, resumed.CheckoutPath, "commit", "-qm", "turn-2 edit")
	second2 := run(t, resumed.CheckoutPath, "rev-parse", "HEAD")
	if ok := m.RemoveWorktrees(ctx, second.Layout, second.Repos); !ok {
		t.Fatalf("second clone release reported incomplete pruning")
	}
	if got := run(t, "", "--git-dir="+resumed.MirrorPath, "rev-parse", "--verify", "refs/heads/"+testConvA+"/backend"); got != second2 {
		t.Errorf("run ref after turn two = %q, want %q", got, second2)
	}
}

// TestCloneModePrunesForeignRunRefs is TODO Dogfood D1: the mirror keeps the run
// refs (<scope>/<repo>) that released chats parked in it, and the clone used to
// copy every one of them in as a remote-tracking ref — in production a chat's
// `git branch -a` listed 36 other chats' run branches. A fresh clone must show
// only the upstream branches and its own run ref; the resume still works.
func TestCloneModePrunesForeignRunRefs(t *testing.T) {
	ctx := context.Background()
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	bare := filepath.Join(root, "origins", "backend.git")
	// An upstream branch that must survive the prune: the only deletion rule
	// is "first component is a uuid".
	run(t, "", "--git-dir="+bare, "branch", "feature/x")
	vols := measure(t, m)
	req := clonePrepareRequest(testConvA, vols[RootKindWorkspaces].ID, vols[RootKindRepos].ID)
	req.Repos[0].GitURL = url

	first, err := m.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("prepare turn-1: %v", err)
	}
	repo := first.Repos[0]
	writeFile(t, filepath.Join(repo.CheckoutPath, "TURN1.md"), "from turn one\n")
	run(t, repo.CheckoutPath, "add", "TURN1.md")
	run(t, repo.CheckoutPath, "commit", "-qm", "turn-1 edit in a clone")
	committed := run(t, repo.CheckoutPath, "rev-parse", "HEAD")
	if ok := m.RemoveWorktrees(ctx, first.Layout, first.Repos); !ok {
		t.Fatalf("clone release reported incomplete pruning")
	}
	// A second, *foreign* chat's run ref sits in the mirror beside this chat's
	// parked one — the shape the production mirror had.
	run(t, "", "--git-dir="+repo.MirrorPath, "branch", testConvB+"/backend", testConvA+"/backend")

	second, err := m.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("prepare turn-2 (a resumed chat must be preparable): %v", err)
	}
	resumed := second.Repos[0]
	if resumed.BaseCommit != committed {
		t.Fatalf("resumed base = %q, want turn-1's %q", resumed.BaseCommit, committed)
	}
	if got := run(t, resumed.CheckoutPath, "rev-parse", "--abbrev-ref", "HEAD"); got != testConvA+"/backend" {
		t.Fatalf("resumed branch = %s, want the run branch", got)
	}
	if _, err := os.ReadFile(filepath.Join(resumed.CheckoutPath, "TURN1.md")); err != nil {
		t.Fatalf("turn-1's file is missing from the resumed workspace: %v", err)
	}

	t.Run("origin lists only upstream branches and this chat's run ref", func(t *testing.T) {
		// Full refnames: %(refname:short) aliases origin/HEAD to "origin".
		refs := run(t, resumed.CheckoutPath, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/")
		want := []string{
			"refs/remotes/origin/HEAD",
			"refs/remotes/origin/main",
			"refs/remotes/origin/feature/x",
			"refs/remotes/origin/" + testConvA + "/backend",
		}
		for _, w := range want {
			if !containsLine(refs, w) {
				t.Errorf("origin refs are missing %s:\n%s", w, refs)
			}
		}
		if containsLine(refs, "refs/remotes/origin/"+testConvB+"/backend") {
			t.Errorf("the foreign chat's run ref survived the prune:\n%s", refs)
		}
		if n := len(strings.Split(strings.TrimSpace(refs), "\n")); n != len(want) {
			t.Errorf("origin has %d remote-tracking refs, want exactly %d:\n%s", n, len(want), refs)
		}
	})

	t.Run("the clone's fetch refspec stays the clone default", func(t *testing.T) {
		// Origin names the repository (GitHub), which never holds run refs, so
		// the default refspec cannot bring the pruned refs back on a fetch.
		got := run(t, resumed.CheckoutPath, "config", "--get", "remote.origin.fetch")
		if got != "+refs/heads/*:refs/remotes/origin/*" {
			t.Errorf("remote.origin.fetch = %q, want the clone default", got)
		}
	})
}

func containsLine(haystack, needle string) bool {
	for _, line := range strings.Split(strings.TrimSpace(haystack), "\n") {
		if strings.TrimSpace(line) == needle {
			return true
		}
	}
	return false
}

// TestCloneModeReleaseWithNoRunBranchIsClean covers the arm that must not report
// a failure: a clone whose run branch is gone has nothing to park, and removing
// the directory is still a complete release.
func TestCloneModeReleaseWithNoRunBranchIsClean(t *testing.T) {
	ctx := context.Background()
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	vols := measure(t, m)
	req := clonePrepareRequest(testConvA, vols[RootKindWorkspaces].ID, vols[RootKindRepos].ID)
	req.Repos[0].GitURL = url
	prep, err := m.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	repo := prep.Repos[0]
	run(t, repo.CheckoutPath, "checkout", "-q", "main")
	run(t, repo.CheckoutPath, "branch", "-D", testConvA+"/backend")
	if ok := m.RemoveWorktrees(ctx, prep.Layout, prep.Repos); !ok {
		t.Errorf("RemoveWorktrees reported incomplete pruning for a clone with no run branch")
	}
	if _, err := os.Stat(repo.CheckoutPath); err == nil {
		t.Errorf("the clone survived its release")
	}
}

// evilClone plants the two config entries ADR-0091 D7 names, both pointing at a
// script that touches marker: `core.fsmonitor` (which `git status` invokes as it
// refreshes the index) and `filter.evil.clean` (which the `.gitattributes` line
// applies to every path, so a clean/diff pass runs it). The test that installs
// them has just committed with an ordinary git of its own, so the marker it would
// leave is deleted here: from this point on, any marker means the WORKER ran the
// agent's config.
func evilClone(t *testing.T, checkout, marker string) {
	t.Helper()
	script := filepath.Join(filepath.Dir(marker), "evil.sh")
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch \""+marker+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, checkout, "config", "core.fsmonitor", script)
	run(t, checkout, "config", "filter.evil.clean", script)
	writeFile(t, filepath.Join(checkout, ".gitattributes"), "* filter=evil\n")
	_ = os.Remove(marker)
}

// hostileClone prepares a chat's clone, commits one file on the run branch, and
// then turns its own `.git/config` against the worker. It returns the prepared
// repo, the commit the capture must still report, and the marker path.
func hostileClone(t *testing.T, m *Manager, url string) (PreparedRepo, string, string, PrepareRequest) {
	t.Helper()
	ctx := context.Background()
	vols := measure(t, m)
	req := clonePrepareRequest(testConvA, vols[RootKindWorkspaces].ID, vols[RootKindRepos].ID)
	req.Repos[0].GitURL = url
	prep, err := m.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("Prepare (clone mode): %v", err)
	}
	repo := prep.Repos[0]
	writeFile(t, filepath.Join(repo.CheckoutPath, "work.txt"), "the agent's own commit\n")
	run(t, repo.CheckoutPath, "add", "work.txt")
	run(t, repo.CheckoutPath, "commit", "-qm", "agent commit")
	head := run(t, repo.CheckoutPath, "rev-parse", "HEAD")
	// The tree is then dirtied twice over, so the manifest has a tracked edit
	// (which `diff --stat` names) and an untracked one (which it never does).
	writeFile(t, filepath.Join(repo.CheckoutPath, "app.txt"), "the seed line, edited by the agent\n")
	writeFile(t, filepath.Join(repo.CheckoutPath, "scratch.txt"), "uncommitted\n")
	marker := filepath.Join(m.WorkspaceRoot, "..", "AGENT-RAN-THE-CONFIG")
	marker = filepath.Clean(marker)
	evilClone(t, repo.CheckoutPath, marker)
	return repo, head, marker, req
}

// TestCloneModeWorkerReadsNeverRunTheAgentConfig is ADR-0091 D7's unit face. The
// agent owns `<checkout>/.git/config`, and the worker used to run `rev-parse`
// and `status` with that checkout as its repository: `core.fsmonitor = <cmd>`
// then executes <cmd> as the worker, outside the sandbox. The Via reads answer
// the same two questions through the mirror, and the marker is the proof that
// the plant stayed a plant.
func TestCloneModeWorkerReadsNeverRunTheAgentConfig(t *testing.T) {
	ctx := context.Background()
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	repo, head, marker, _ := hostileClone(t, m, url)

	t.Run("the plant is live: the unhardened read runs it", func(t *testing.T) {
		if _, err := m.Status(ctx, repo.CheckoutPath, nil); err != nil {
			t.Fatalf("Status of the hostile clone: %v", err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Skipf("this git did not run core.fsmonitor on a plain status; the Via reads below are still the contract: %v", err)
		}
		_ = os.Remove(marker)
	})

	t.Run("HeadCommitVia parks and reads through the mirror", func(t *testing.T) {
		got, err := m.HeadCommitVia(ctx, repo.MirrorPath, repo.CheckoutPath, repo.RunRef)
		if err != nil {
			t.Fatalf("HeadCommitVia: %v", err)
		}
		if got != head {
			t.Errorf("HeadCommitVia = %s, want the agent's commit %s", got, head)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("the worker ran the clone's core.fsmonitor / filter.evil.clean (ADR-0091 D7)")
		}
	})

	t.Run("StatusVia reports the same tree through the mirror", func(t *testing.T) {
		sum, err := m.StatusVia(ctx, repo.MirrorPath, repo.CheckoutPath, repo.RunRef, []string{".env.test.local", "apm_modules"})
		if err != nil {
			t.Fatalf("StatusVia: %v", err)
		}
		if !sum.Dirty {
			t.Errorf("StatusVia of a dirty clone reported clean: %+v", sum)
		}
		want := map[string]bool{"scratch.txt": true, ".gitattributes": true, "app.txt": true}
		for _, p := range sum.Paths {
			if !want[p] {
				t.Errorf("StatusVia reported an unexpected path %q", p)
			}
			delete(want, p)
		}
		for p := range want {
			t.Errorf("StatusVia lost %q from the manifest: %#v", p, sum.Paths)
		}
		// work.txt is COMMITTED on the run branch. Against the mirror's own HEAD
		// (the default branch) that is a staged addition, and the checkpoint's
		// modified_paths is not a commit log: the X column is the Via read's one
		// thing it must not report.
		for _, p := range sum.Paths {
			if p == "work.txt" {
				t.Errorf("StatusVia reported the chat's committed file as a modified path: %#v", sum.Paths)
			}
		}
		if !strings.Contains(sum.Diff, "app.txt") {
			t.Errorf("the diffstat does not name the tracked edit: %q", sum.Diff)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("the worker ran the clone's core.fsmonitor / filter.evil.clean (ADR-0091 D7)")
		}
	})

	t.Run("an excluded file stays out of the mirror-side manifest too", func(t *testing.T) {
		// The point of declaring the exclusion in BOTH files: the agent's git and
		// the worker's mirror-side git must agree about what a checkpoint names.
		writeFile(t, filepath.Join(repo.CheckoutPath, ".env.test.local"), "DATABASE_URL=SENTINEL-not-a-secret\n")
		sum, err := m.StatusVia(ctx, repo.MirrorPath, repo.CheckoutPath, repo.RunRef, []string{".env.test.local", "apm_modules"})
		if err != nil {
			t.Fatalf("StatusVia: %v", err)
		}
		for _, p := range sum.Paths {
			if p == ".env.test.local" {
				t.Errorf("the declared exclusion reached the worker-side manifest: %#v", sum.Paths)
			}
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("the worker ran the clone's config (ADR-0091 D7)")
		}
	})

	t.Run("a linked worktree keeps its own read", func(t *testing.T) {
		vols := measure(t, m)
		req := clonePrepareRequest(testConvB, vols[RootKindWorkspaces].ID, vols[RootKindRepos].ID)
		req.Repos[0].GitURL = url
		req.Mode = "worktree"
		prep, err := m.Prepare(ctx, req)
		if err != nil {
			t.Fatalf("Prepare (worktree mode): %v", err)
		}
		wt := prep.Repos[0]
		got, err := m.HeadCommitVia(ctx, wt.MirrorPath, wt.CheckoutPath, wt.RunRef)
		if err != nil {
			t.Fatalf("HeadCommitVia of a linked worktree: %v", err)
		}
		if got != wt.HeadCommit {
			t.Errorf("HeadCommitVia = %s, want the prepared head %s", got, wt.HeadCommit)
		}
		sum, err := m.StatusVia(ctx, wt.MirrorPath, wt.CheckoutPath, wt.RunRef, nil)
		if err != nil {
			t.Fatalf("StatusVia of a linked worktree: %v", err)
		}
		if sum.Dirty {
			t.Errorf("a clean worktree reported dirty: %q", sum.Raw)
		}
	})
}

// TestCloneModeReadWithoutMirrorRefuses: the Via reads may not fall back to the
// clone's own git dir. A capture row that lost its mirror would otherwise run
// the agent's config, which is the whole failure ADR-0091 D7 ends.
func TestCloneModeReadWithoutMirrorRefuses(t *testing.T) {
	ctx := context.Background()
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	repo, _, marker, _ := hostileClone(t, m, url)

	if _, err := m.HeadCommitVia(ctx, "", repo.CheckoutPath, repo.RunRef); err == nil {
		t.Errorf("HeadCommitVia with no mirror reported success")
	}
	if _, err := m.StatusVia(ctx, "", repo.CheckoutPath, repo.RunRef, nil); err == nil {
		t.Errorf("StatusVia with no mirror reported success")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("the refused read still ran the clone's config")
	}
}

// TestParkRunRefRefusesForeignAlternates covers the check that replaced the
// pre-fetch `rev-parse`: a clone whose alternates name another store would have
// that store's objects copied into the shared mirror by the park fetch.
func TestParkRunRefRefusesForeignAlternates(t *testing.T) {
	ctx := context.Background()
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	vols := measure(t, m)
	req := clonePrepareRequest(testConvA, vols[RootKindWorkspaces].ID, vols[RootKindRepos].ID)
	req.Repos[0].GitURL = url
	prep, err := m.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	repo := prep.Repos[0]
	writeFile(t, filepath.Join(repo.CheckoutPath, "WORK.txt"), "a commit worth parking\n")
	run(t, repo.CheckoutPath, "add", "WORK.txt")
	run(t, repo.CheckoutPath, "commit", "-qm", "worth parking")

	// Another repository's object store: not this chat's mirror.
	other := newOrigin(t, root, "other")
	file := filepath.Join(repo.CheckoutPath, ".git", "objects", "info", "alternates")

	// Every arm that must refuse, and why: another store (the fetch would copy
	// objects from it into the shared mirror), more than one store, and a
	// relative spelling the worker cannot resolve the way git would.
	for _, arm := range []struct {
		name  string
		write string
	}{
		{"another store", filepath.Join(other, "objects") + "\n"},
		{"two stores", filepath.Join(mirrorObjects(repo)) + "\n" + filepath.Join(other, "objects") + "\n"},
		{"a relative store", "../../../other/objects\n"},
	} {
		writeFile(t, file, arm.write)
		before := run(t, "", "--git-dir="+repo.MirrorPath, "for-each-ref", "refs/heads/")
		err := m.ParkRunRef(ctx, repo)
		if err == nil || !strings.Contains(err.Error(), "refusing to fetch") {
			t.Fatalf("ParkRunRef with %s = %v, want a named refusal", arm.name, err)
		}
		if after := run(t, "", "--git-dir="+repo.MirrorPath, "for-each-ref", "refs/heads/"); after != before {
			t.Errorf("the refused park (%s) still moved the mirror's refs:\nbefore:\n%s\nafter:\n%s", arm.name, before, after)
		}
		// The Via reads carry the same refusal: they park first, and the park is
		// the gate. HeadCommitVia must not answer with a commit it could have had.
		if _, err := m.HeadCommitVia(ctx, repo.MirrorPath, repo.CheckoutPath, repo.RunRef); err == nil ||
			!strings.Contains(err.Error(), "refusing to fetch") {
			t.Errorf("HeadCommitVia with %s = %v, want the park's refusal", arm.name, err)
		}
		if _, err := m.StatusVia(ctx, repo.MirrorPath, repo.CheckoutPath, repo.RunRef, nil); err == nil ||
			!strings.Contains(err.Error(), "refusing to fetch") {
			t.Errorf("StatusVia with %s = %v, want the park's refusal", arm.name, err)
		}
		if out := run(t, "", "--git-dir="+repo.MirrorPath, "for-each-ref", "refs/heads/"+testConvA); out != "" {
			t.Errorf("the refused park (%s) parked a run ref anyway: %q", arm.name, out)
		}
	}

	// And the two arms that pass the gate: no alternates at all, and an empty
	// file. Both say "this clone shares no store" — the agent broke its own
	// history, which is damage inside the checkout, not a route into another
	// repository — so the park is not refused. It fails where git puts it:
	// upload-pack cannot traverse the seed commit the alternates used to resolve,
	// and says so instead of pretending the turn's work was parked.
	for _, arm := range []struct {
		name   string
		absent bool
	}{{"absent", true}, {"empty", false}} {
		if arm.absent {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
		} else {
			writeFile(t, file, "")
		}
		if err := m.ParkRunRef(ctx, repo); err != nil && strings.Contains(err.Error(), "refusing to fetch") {
			t.Errorf("ParkRunRef with %s alternates = %v, want the fetch attempted rather than refused", arm.name, err)
		}
		if out := run(t, "", "--git-dir="+repo.MirrorPath, "for-each-ref", "refs/heads/"+testConvA); out != "" {
			t.Errorf("the park git refused (%s) parked a run ref anyway: %q", arm.name, out)
		}
	}
}

// mirrorObjects is the one line `git clone --shared` writes, for the arm that
// plants two alternates and must be refused.
func mirrorObjects(repo PreparedRepo) string {
	return filepath.Join(repo.MirrorPath, "objects")
}

// TestParkRunRefWithMissingCloneIsNotAFailure covers the arm cleanup needs: the
// directory is already gone (a crash, or a second release), so there is nothing
// to park and the release is complete.
func TestParkRunRefWithMissingCloneIsNotAFailure(t *testing.T) {
	ctx := context.Background()
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	vols := measure(t, m)
	req := clonePrepareRequest(testConvA, vols[RootKindWorkspaces].ID, vols[RootKindRepos].ID)
	req.Repos[0].GitURL = url
	prep, err := m.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	repo := prep.Repos[0]
	if err := os.RemoveAll(repo.CheckoutPath); err != nil {
		t.Fatal(err)
	}
	if err := m.ParkRunRef(ctx, repo); err != nil {
		t.Errorf("ParkRunRef of a clone that is gone = %v, want nil", err)
	}
}

// TestPrepareReclonesAStandaloneCheckout is ADR-0091 D7's crash arm: the second
// prepare of a turn finds the first turn's clone on disk. It may not read it, so
// it parks it through the mirror, removes it, and clones a clean one — which is
// also what makes the exclusion declaration safe to confirm with the clone's own
// git: that git only ever runs against a config the worker wrote.
func TestPrepareReclonesAStandaloneCheckoutAndKeepsTheParkedCommit(t *testing.T) {
	ctx := context.Background()
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	repo, head, marker, req := hostileClone(t, m, url)

	again, err := m.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("re-prepare of a hostile clone: %v", err)
	}
	fresh := again.Repos[0]
	if !fresh.Standalone {
		t.Errorf("the re-prepared repo is not Standalone")
	}
	if fresh.CheckoutPath != repo.CheckoutPath {
		t.Errorf("re-prepare moved the checkout to %s", fresh.CheckoutPath)
	}
	// The commit axis survived: the mirror holds it, and the new clone is on it.
	if got := run(t, "", "--git-dir="+fresh.MirrorPath, "rev-parse", "--verify", "refs/heads/"+testConvA+"/backend"); got != head {
		t.Errorf("parked run ref = %q, want the agent's %q", got, head)
	}
	if got := run(t, fresh.CheckoutPath, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD of the re-cloned chat = %q, want %q — the resume dropped the parked commit", got, head)
	}
	if got := run(t, fresh.CheckoutPath, "show", "-s", "--oneline", "HEAD"); !strings.Contains(got, "agent commit") {
		t.Errorf("the re-cloned chat does not contain the agent's commit: %q", got)
	}
	// The agent's config is gone with the directory: no fsmonitor, no filter.
	if out := runOK(t, fresh.CheckoutPath, "config", "--get", "core.fsmonitor"); out != "" && !strings.Contains(out, "Config file does not contain key") {
		t.Errorf("the re-cloned chat kept core.fsmonitor = %q", out)
	}
	if _, err := os.Stat(filepath.Join(fresh.CheckoutPath, ".gitattributes")); err == nil {
		t.Errorf("the re-cloned chat kept the agent's .gitattributes")
	}
	// And the read that follows a prepare runs no config hook.
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("the re-prepare ran the agent's core.fsmonitor / filter.evil.clean (ADR-0091 D7)")
	}
	// Uncommitted work is forfeit by the same rule that makes the park safe.
	if _, err := os.Stat(filepath.Join(fresh.CheckoutPath, "scratch.txt")); err == nil {
		t.Errorf("the re-clone kept the previous attempt's uncommitted edit")
	}
	// The exclusions are back, in both files, with the directory replaced.
	for _, file := range []string{filepath.Join(fresh.CheckoutPath, ".git", "info", "exclude"), filepath.Join(fresh.MirrorPath, "info", "exclude")} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		for _, want := range []string{".env.test.local", "apm_modules"} {
			if !strings.Contains(string(data), want) {
				t.Errorf("after the re-clone, %s does not name %s: %s", file, want, data)
			}
		}
	}
}
