package git

// ADR-0091 D7's second half. The first half (workspace.go's HeadCommitVia /
// StatusVia / ParkRunRef) stopped the worker from running `rev-parse` and
// `status` with a chat's clone as its repository. The two reads here are the
// other places the worker says `git -C <checkout>` after the agent has run:
// diff.go's patch capture and restore.go's reset to a checkpoint boundary.
//
// `<checkout>/.git/config` is the agent's file. `core.fsmonitor = <cmd>` runs
// <cmd> when git refreshes an index; `filter.evil.clean` with a one-line
// `.gitattributes` runs it when git reads a file's content — which `git diff`
// does even under `--no-ext-diff --no-textconv`, because those flags bound the
// diff *driver* and not the filter machinery. The plant is evilClone's, the
// proof is the marker file, and the marker not appearing is the whole test.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCloneModePatchNeverRunsTheAgentConfig is ADR-0091 D7 for the patch half of
// a capture: PatchVia answers the same question Patch does — the unified diff of
// the tree against a base, committed, staged and unstaged alike, plus a new-file
// section for each untracked path — and the plant stays a plant.
func TestCloneModePatchNeverRunsTheAgentConfig(t *testing.T) {
	ctx := context.Background()
	m, root := newTestManager(t)
	url := newOrigin(t, root, "backend")
	repo, _, marker, _ := hostileClone(t, m, url)

	t.Run("the plant is live: the unhardened read runs it", func(t *testing.T) {
		if _, err := m.Patch(ctx, repo.CheckoutPath, repo.BaseCommit, nil); err != nil {
			t.Fatalf("Patch of the hostile clone: %v", err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Skipf("this git ran no clone-side config on a plain diff; PatchVia below is still the contract: %v", err)
		}
		_ = os.Remove(marker)
	})

	t.Run("PatchVia renders the same patch through the mirror", func(t *testing.T) {
		text, err := m.PatchVia(ctx, repo.MirrorPath, repo.CheckoutPath, repo.RunRef, repo.BaseCommit, nil)
		if err != nil {
			t.Fatalf("PatchVia: %v", err)
		}
		// work.txt is COMMITTED on the run branch and app.txt is an uncommitted
		// edit: `git diff <base>` covers both, which is what makes the base — not
		// HEAD — the right answer for "what this turn changed".
		for _, want := range []string{
			"diff --git a/work.txt b/work.txt",
			"+the agent's own commit",
			"diff --git a/app.txt b/app.txt",
			"+the seed line, edited by the agent",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("the mirror-side patch lacks %q:\n%s", want, text)
			}
		}
		// scratch.txt is untracked, so it is in the new-file half, quoted from the
		// tree rather than from the index (diff.go's rule, kept by the Via form).
		if !strings.Contains(text, "+++ b/scratch.txt") || !strings.Contains(text, "+uncommitted") {
			t.Errorf("the mirror-side patch lost the untracked file's section:\n%s", text)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("PatchVia ran the clone's core.fsmonitor / filter.evil.clean (ADR-0091 D7)")
		}
	})

	t.Run("the declared exclusion is out of the patch too", func(t *testing.T) {
		// The whole point of declaring the exclusion in BOTH info/exclude files
		// (D6): the worker's own read now runs with the mirror as its git dir, so
		// the clone's file is not what governs it.
		writeFile(t, filepath.Join(repo.CheckoutPath, ".env.test.local"), "DATABASE_URL=SENTINEL-not-a-secret\n")
		text, err := m.PatchVia(ctx, repo.MirrorPath, repo.CheckoutPath, repo.RunRef, repo.BaseCommit,
			[]string{".env.test.local", "apm_modules"})
		if err != nil {
			t.Fatalf("PatchVia with exclusions: %v", err)
		}
		if strings.Contains(text, "SENTINEL-not-a-secret") || strings.Contains(text, ".env.test.local") {
			t.Errorf("the excluded path reached the patch artifact:\n%s", text)
		}
		if !strings.Contains(text, "app.txt") {
			t.Errorf("the exclusion took the rest of the patch with it:\n%s", text)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("PatchVia ran the clone's config (ADR-0091 D7)")
		}
	})

	t.Run("a standalone clone with no mirror on its row is refused, not read", func(t *testing.T) {
		// Falling back to `git -C <checkout>` here is the execution this file
		// exists to prevent, so a capture row that lost its mirror says so.
		if _, err := m.PatchVia(ctx, "", repo.CheckoutPath, repo.RunRef, repo.BaseCommit, nil); err == nil {
			t.Errorf("PatchVia with no mirror reported success")
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("the refused read still ran the clone's config")
		}
	})

	t.Run("an empty base means the run head, not the mirror's HEAD", func(t *testing.T) {
		// Through the mirror, HEAD is the project's DEFAULT branch: diffing against
		// it would answer "what differs from main" with the confidence of "what
		// this turn changed", which is a different question with a confident
		// answer. The parked run head is the honest reading of the plain form's
		// HEAD fallback: the agent's own commit is then already the baseline, so
		// its content leaves the diff, and only the uncommitted edit stays.
		text, err := m.PatchVia(ctx, repo.MirrorPath, repo.CheckoutPath, repo.RunRef, "", nil)
		if err != nil {
			t.Fatalf("PatchVia with no base: %v", err)
		}
		if strings.Contains(text, "the agent's own commit") {
			t.Errorf("the no-base read reported the run head's own content as a change:\n%s", text)
		}
		if !strings.Contains(text, "+the seed line, edited by the agent") {
			t.Errorf("the no-base read lost the uncommitted edit:\n%s", text)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("PatchVia ran the clone's config (ADR-0091 D7)")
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
		writeFile(t, filepath.Join(wt.CheckoutPath, "new.txt"), "a worktree edit\n")
		via, err := m.PatchVia(ctx, wt.MirrorPath, wt.CheckoutPath, wt.RunRef, wt.BaseCommit, nil)
		if err != nil {
			t.Fatalf("PatchVia of a linked worktree: %v", err)
		}
		plain, err := m.Patch(ctx, wt.CheckoutPath, wt.BaseCommit, nil)
		if err != nil {
			t.Fatalf("Patch of a linked worktree: %v", err)
		}
		if via != plain {
			t.Errorf("PatchVia of a worktree is not Patch:\nvia:\n%s\nplain:\n%s", via, plain)
		}
	})
}

// restoreCloneFixture is a chat's clone at a checkpoint boundary with the work of
// a dead attempt on top of it: a committed change, an uncommitted edit, an
// untracked file, a declared exclusion that must survive, and the agent's plant.
// It returns the clone's row, the boundary commit, the interrupted attempt's
// commit and the marker the plant would leave.
func restoreCloneFixture(t *testing.T, marker string) (*Manager, PreparedRepo, string, string) {
	t.Helper()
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
	boundary := repo.HeadCommit
	// The first attempt: one commit the boundary is entitled to keep.
	writeFile(t, filepath.Join(repo.CheckoutPath, "first.txt"), "kept work\n")
	run(t, repo.CheckoutPath, "add", "first.txt")
	run(t, repo.CheckoutPath, "commit", "-qm", "the boundary's own commit")
	if err := m.ParkRunRef(ctx, repo); err != nil {
		t.Fatalf("park the boundary: %v", err)
	}
	boundary = run(t, "", "--git-dir="+repo.MirrorPath, "rev-parse", "refs/heads/"+repo.RunRef+"^{commit}")

	// The interrupted attempt: a commit the retry must not inherit, an edit, a
	// new untracked file, and a materialized secret on the declared exclusion list.
	writeFile(t, filepath.Join(repo.CheckoutPath, "app.txt"), "edited by the dead attempt\n")
	writeFile(t, filepath.Join(repo.CheckoutPath, "scratch.txt"), "junk from the dead attempt\n")
	writeFile(t, filepath.Join(repo.CheckoutPath, ".env.test.local"), "DATABASE_URL=SENTINEL-not-a-secret\n")
	run(t, repo.CheckoutPath, "add", "app.txt", "first.txt")
	run(t, repo.CheckoutPath, "commit", "-qm", "work the retry must not inherit")
	tip := run(t, repo.CheckoutPath, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(repo.CheckoutPath, "first.txt"), "uncommitted edit on top\n")
	evilClone(t, repo.CheckoutPath, marker)
	return m, repo, boundary, tip
}

// TestCloneModeRestoreNeverRunsTheAgentConfig is ADR-0091 D7's destructive face,
// which is the one that matters: restore_checkpoint runs BEFORE the agent is
// launched, unsandboxed, and `reset --hard` applies filters. The clone's config
// plants a command; the restore must neither run it nor claim a tree it did not
// reset.
func TestCloneModeRestoreNeverRunsTheAgentConfig(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "AGENT-RAN-THE-CONFIG")
	m, repo, boundary, tip := restoreCloneFixture(t, marker)
	ctx := context.Background()

	rep, err := m.RestoreToBoundary(ctx, RestoreRequest{
		Checkout:   repo.CheckoutPath,
		HeadCommit: boundary,
		Excluded:   []string{".env.test.local", "apm_modules"},
		MirrorPath: repo.MirrorPath,
		RunRef:     repo.RunRef,
	})
	if err != nil {
		t.Fatalf("RestoreToBoundary of a standalone clone: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("the restore ran the clone's core.fsmonitor / filter.evil.clean (ADR-0091 D7)")
	}

	t.Run("the branch lands on the boundary", func(t *testing.T) {
		if rep.HeadBefore != tip {
			t.Errorf("HeadBefore = %s, want the interrupted attempt's %s", rep.HeadBefore, tip)
		}
		if rep.HeadAfter != boundary {
			t.Errorf("HeadAfter = %s, want the boundary %s", rep.HeadAfter, boundary)
		}
		if got := run(t, "", "--git-dir="+repo.MirrorPath, "rev-parse", "refs/heads/"+repo.RunRef+"^{commit}"); got != boundary {
			t.Errorf("the mirror's run ref is at %s after the restore, want %s", got, boundary)
		}
	})

	t.Run("the tree says the boundary and reports what it cost", func(t *testing.T) {
		if got := mustRead(t, filepath.Join(repo.CheckoutPath, "app.txt")); got != "backend line one\n" {
			t.Errorf("app.txt after restore = %q, want the boundary's bytes", got)
		}
		if got := mustRead(t, filepath.Join(repo.CheckoutPath, "first.txt")); got != "kept work\n" {
			t.Errorf("first.txt after restore = %q, want the boundary's bytes", got)
		}
		for _, gone := range []string{"scratch.txt", ".gitattributes"} {
			if _, err := os.Stat(filepath.Join(repo.CheckoutPath, gone)); !os.IsNotExist(err) {
				t.Errorf("%s survived the restore (stat err %v), want it discarded", gone, err)
			}
		}
		for _, want := range []string{"app.txt", "first.txt", "scratch.txt"} {
			if !hasPath(rep.DiscardedPaths, want) {
				t.Errorf("DiscardedPaths = %v, want %s named", rep.DiscardedPaths, want)
			}
		}
		for _, not := range []string{".env.test.local", ".git/HEAD"} {
			if hasPath(rep.DiscardedPaths, not) {
				t.Errorf("DiscardedPaths = %v names %s, which a restore neither takes nor reports", rep.DiscardedPaths, not)
			}
		}
	})

	t.Run("the declared exclusion and the agent's repository survive", func(t *testing.T) {
		got := mustRead(t, filepath.Join(repo.CheckoutPath, ".env.test.local"))
		if !strings.Contains(got, "SENTINEL-not-a-secret") {
			t.Errorf("the materialized exclusion changed under the restore: %q", got)
		}
		// The clone is still a repository the agent can use: D7 hardens the
		// worker's read of it, it does not confiscate it.
		if st, err := os.Stat(filepath.Join(repo.CheckoutPath, ".git", "HEAD")); err != nil || !st.Mode().IsRegular() {
			t.Errorf("the clone's .git/HEAD is gone after the restore (err %v)", err)
		}
		if got := runOK(t, repo.CheckoutPath, "rev-parse", "--abbrev-ref", "HEAD"); got != repo.RunRef {
			t.Errorf("the clone is on branch %q after the restore, want its run branch %q", got, repo.RunRef)
		}
	})

	t.Run("the agent's own git agrees", func(t *testing.T) {
		// The release-time park is a FORCED fetch of this branch out of this clone,
		// so a clone still naming the discarded tip would undo the restore on the next
		// turn. And a clone whose index still held the dead attempt's staged entries
		// would show the agent phantom rows and invite it to "fix" them back.
		//
		// This is the AGENT's git over its own repository, not the worker's read, so the
		// plant is still in its config: the fsmonitor setting is overridden here, and the
		// marker is cleared on both sides of the call because what is under contract is
		// that the WORKER ran nothing — which every arm above checks.
		_ = os.Remove(marker)
		if got := run(t, repo.CheckoutPath, "for-each-ref", "--format=%(objectname)", "refs/heads/"+repo.RunRef); got != boundary {
			t.Errorf("the clone's run branch is at %q after the restore, want the boundary %s", got, boundary)
		}
		if got := runOK(t, repo.CheckoutPath, "-c", "core.fsmonitor=false", "status", "--porcelain", "--untracked-files=all"); got != "" {
			t.Errorf("the agent's own git says the restored tree is dirty:\n%s", got)
		}
		// The index the agent reads is the boundary's too, so its own `git diff HEAD`
		// agrees with the worker's mirror read.
		if got := runOK(t, repo.CheckoutPath, "-c", "core.fsmonitor=false", "diff", "--name-only", "HEAD"); got != "" {
			t.Errorf("the restored tree differs from its own HEAD: %q", got)
		}
		_ = os.Remove(marker)
	})

	t.Run("a second restore costs nothing", func(t *testing.T) {
		again, err := m.RestoreToBoundary(ctx, RestoreRequest{
			Checkout: repo.CheckoutPath, HeadCommit: boundary,
			Excluded:   []string{".env.test.local", "apm_modules"},
			MirrorPath: repo.MirrorPath, RunRef: repo.RunRef,
		})
		if err != nil {
			t.Fatalf("second RestoreToBoundary: %v", err)
		}
		if len(again.DiscardedPaths) != 0 {
			t.Errorf("second DiscardedPaths = %v, want none", again.DiscardedPaths)
		}
		if again.HeadBefore != boundary {
			t.Errorf("second HeadBefore = %s, want the boundary %s the first restore left", again.HeadBefore, boundary)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("the second restore ran the clone's config")
		}
	})
}

// TestCloneModeRestoreRefusesWithoutTouching is the refusal-first rule under the
// hardening: a clone whose row lost its mirror, and a clone whose alternates name
// somebody else's store, both leave the tree exactly as they were.
func TestCloneModeRestoreRefusesWithoutTouching(t *testing.T) {
	ctx := context.Background()
	marker := filepath.Join(t.TempDir(), "AGENT-RAN-THE-CONFIG")
	m, repo, boundary, _ := restoreCloneFixture(t, marker)
	headBefore := runOK(t, repo.CheckoutPath, "rev-parse", "HEAD")

	arms := []struct {
		name    string
		mirror  string
		runRef  string
		alter   bool
		details string
	}{
		{name: "no mirror on the row", mirror: "", runRef: repo.RunRef, details: "nothing was reset"},
		{name: "no run ref on the row", mirror: repo.MirrorPath, runRef: "", details: "nothing was reset"},
		{name: "a foreign alternates", mirror: repo.MirrorPath, runRef: repo.RunRef, alter: true,
			details: "refusing to fetch"},
	}
	for _, arm := range arms {
		alter := filepath.Join(repo.CheckoutPath, ".git", "objects", "info", "alternates")
		if arm.alter {
			writeFile(t, alter, filepath.Join(t.TempDir(), "not-my-mirror", "objects")+"\n")
		}
		_, err := m.RestoreToBoundary(ctx, RestoreRequest{
			Checkout: repo.CheckoutPath, HeadCommit: boundary,
			Excluded:   []string{".env.test.local", "apm_modules"},
			MirrorPath: arm.mirror, RunRef: arm.runRef,
		})
		if !errors.Is(err, ErrRestoreRefused) {
			t.Errorf("restore with %s = %v, want ErrRestoreRefused", arm.name, err)
		}
		if !strings.Contains(err.Error(), arm.details) {
			t.Errorf("refusal with %s = %q, want it to say %q", arm.name, err.Error(), arm.details)
		}
		if arm.alter {
			// Repair the plant before measuring: git refuses to resolve anything in a
			// repository whose alternates name a store that does not exist, and the
			// claim here is about the restore, not about the fixture.
			writeFile(t, alter, filepath.Join(repo.MirrorPath, "objects")+"\n")
		}
		if got := runOK(t, repo.CheckoutPath, "rev-parse", "HEAD"); got != headBefore {
			t.Errorf("the refusal with %s moved the clone's HEAD to %s, want %s", arm.name, got, headBefore)
		}
		// The mirror's run ref is where the fixture parked it: a refusal neither
		// parks the dead attempt's commit nor moves the branch back.
		if got := run(t, "", "--git-dir="+repo.MirrorPath, "rev-parse", "refs/heads/"+repo.RunRef+"^{commit}"); got != boundary {
			t.Errorf("the refusal with %s moved the mirror's run ref to %s, want the parked boundary %s", arm.name, got, boundary)
		}
		if _, err := os.Stat(filepath.Join(repo.CheckoutPath, "scratch.txt")); err != nil {
			t.Errorf("the refusal with %s destroyed an untracked file: %v", arm.name, err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("the refusal with %s ran the clone's config", arm.name)
		}
	}
}

func hasPath(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}
