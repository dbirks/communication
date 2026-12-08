package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// commitObjectID is the only shape a restore target may have. The value comes
// from a run_checkpoints.repo_states row (a `rev-parse` read, ADR-0017 D8), so
// anything else — a ref name, a flag, an empty string — is a corrupted or
// invented boundary, and argv safety is not a reason to hand git a word it
// could interpret.
var commitObjectID = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// RestoreRequest names one checkout, the commit its branch must return to, and
// the declared exclusions that the reset must neither destroy nor report
// (ADR-0023 § 6's restore_checkpoint arm over ADR-0017 D6's exclusion set).
type RestoreRequest struct {
	// Checkout is the worktree's absolute path.
	Checkout string
	// HeadCommit is checkpoint.head_commit for this repository: the last
	// completed boundary's commit identity.
	HeadCommit string
	// Excluded is the workspace's declared exclusion set. An excluded path is
	// invisible to `git status` and survives `git clean -fd` (no -x), so it is
	// never a discarded path.
	Excluded []string
	// MirrorPath and RunRef (ADR-0091 D7) name the shared mirror a *standalone
	// clone* reads its history through and the run branch that is its durable
	// axis. They are required for a clone-mode checkout and unused by a linked
	// worktree, whose refs live in the mirror already: a worktree's `.git` is a
	// pointer FILE, so `standaloneCheckout` says no and the reset runs against
	// that worktree's admin directory exactly as it always did. A run's
	// workspace_repos row does not select the mirror today (see
	// worker.RestoreBoundary.Mirrors), so a clone-mode run is refused by name
	// rather than restored through the clone's own git dir.
	MirrorPath string
	RunRef     string
}

// RestoreReport is what one unsandboxed reset changed, measured rather than
// claimed: DiscardedPaths is the disclosure the run.checkpoint_restored event
// carries, and HeadBefore/HeadAfter are two ref reads around the reset.
type RestoreReport struct {
	HeadBefore     string
	HeadAfter      string
	DiscardedPaths []string
}

// ErrRestoreRefused reports a restore that stopped BEFORE touching the tree.
// Every refusal in this file is of that kind: a reset whose boundary it cannot
// verify, or whose tree it cannot prove clean afterwards, destroys work the ADR
// does not license it to destroy (C6d: a destructive default would be a data-loss
// bug wearing a feature badge).
var ErrRestoreRefused = errors.New("workspace: checkpoint restore refused")

// RestoreToBoundary returns one checkout's branch to a recorded boundary,
// unsandboxed, in the worker process (ADR-0023 § 6: the worker performs this
// itself, before launching anything, and no sandbox policy covers it).
//
// The order is refusal-first, destroy-second:
//
//  1. the target must be a hex object id — argv safety is not a reason to hand git
//     a word it could interpret, and an invented boundary is refused whole;
//  2. a checkout holding a nested repository (a submodule, or an untracked dir
//     with its own .git) is refused outright: `git clean` needs `-ff` to remove
//     it and `git reset` does not reach inside it, and ADR-0023 § 6 says nothing
//     about submodules, so this code does not decide the question by deleting
//     somebody's work;
//  3. the target must resolve to a commit this checkout can reach, and the
//     discarded set is measured (status --porcelain + diff --name-only against the
//     boundary) before anything is thrown away;
//  4. `reset --hard` and `clean -fd` run;
//  5. the outcome is proven by reading the ref and the tree again — probe P8's rule
//     that an exit status is not evidence — and a tree that is still dirty is
//     reported as a failure, not as a restore.
//
// Steps 3 and 5 read the checkout and step 4 writes it, every one of them with git
// run AS THE CHECKOUT. For a standalone clone (ADR-0091) all four would parse the
// `.git/config` the agent wrote — `reset --hard` applies clean/smudge filters and
// `clean` consults the fsmonitor setting — so such a request goes to
// restoreStandaloneClone, which answers the same five questions through the mirror;
// a linked worktree, whose config is the mirror's, takes the direct path below
// unchanged.
func (m *Manager) RestoreToBoundary(ctx context.Context, req RestoreRequest) (RestoreReport, error) {
	var rep RestoreReport
	if m == nil || m.Git == nil {
		return rep, fmt.Errorf("%w: no git runner is configured", ErrRestoreRefused)
	}
	if req.Checkout == "" {
		return rep, fmt.Errorf("%w: no checkout directory", ErrRestoreRefused)
	}
	if err := checkAbsoluteNoDotDot(req.Checkout); err != nil {
		return rep, fmt.Errorf("%w: checkout path: %v", ErrRestoreRefused, err)
	}
	if !commitObjectID.MatchString(req.HeadCommit) {
		return rep, fmt.Errorf("%w: boundary %q is not a hex commit identity: nothing was reset",
			ErrRestoreRefused, Redact(req.HeadCommit))
	}
	// A checkout holding a nested repository is refused rather than cleaned:
	// `git clean -fd` skips it (it needs -ff), `git reset --hard` does not reach
	// inside it, and ADR-0023 § 6 says nothing about submodules. That question
	// is not this code's to decide by deletion.
	nested, err := m.nestedRepos(req.Checkout)
	if err != nil {
		return rep, fmt.Errorf("%w: %v", ErrRestoreRefused, err)
	}
	if len(nested) > 0 {
		return rep, fmt.Errorf("%w: %s holds nested repositories (%s); ADR-0023 § 6 does not define restore "+
			"semantics for them, so nothing was reset", ErrRestoreRefused, req.Checkout, strings.Join(nested, ", "))
	}
	if NeedsMirrorRead(req.Checkout, req.MirrorPath) {
		return m.restoreStandaloneClone(ctx, req)
	}
	target, err := m.resolveCommit(ctx, req.Checkout, req.HeadCommit)
	if err != nil {
		return rep, err
	}
	before, err := m.HeadCommit(ctx, req.Checkout)
	if err != nil {
		return rep, fmt.Errorf("%w: %v", ErrRestoreRefused, err)
	}

	discarded, err := m.discardedPaths(ctx, req.Checkout, target, req.Excluded)
	if err != nil {
		return rep, err
	}
	rep.HeadBefore, rep.DiscardedPaths = before, discarded

	if _, err := m.Git.Stdout(ctx, req.Checkout, "reset", "--hard", target); err != nil {
		return rep, fmt.Errorf("workspace: checkpoint reset in %s to %s: %w", req.Checkout, target, err)
	}
	if _, err := m.Git.Stdout(ctx, req.Checkout, "clean", "-fd"); err != nil {
		return rep, fmt.Errorf("workspace: untracked clean in %s after reset: %w", req.Checkout, err)
	}

	after, err := m.HeadCommit(ctx, req.Checkout)
	if err != nil {
		return rep, fmt.Errorf("workspace: head after checkpoint reset in %s: %w", req.Checkout, err)
	}
	rep.HeadAfter = after
	if after != target {
		return rep, fmt.Errorf("workspace: %s is at %s after restore, want %s", req.Checkout, after, target)
	}
	leftover, err := m.discardedPaths(ctx, req.Checkout, target, req.Excluded)
	if err != nil {
		return rep, err
	}
	if len(leftover) > 0 {
		return rep, fmt.Errorf("workspace: %s still differs from boundary %s after restore: %s",
			req.Checkout, target, strings.Join(leftover, ", "))
	}
	return rep, nil
}

// restoreStandaloneClone is RestoreToBoundary for a standalone clone, and it is
// the reason ADR-0091 D7 exists: every git command below would otherwise parse
// `<checkout>/.git/config`, which the agent wrote. `reset --hard` applies
// clean/smudge filters and `clean` consults the fsmonitor setting, so the
// interrupted attempt's own repository is not a tool this code may pick up —
// `filter.evil.clean = <cmd>` in that config turns a retry's reset into
// arbitrary code execution as the worker, outside the sandbox.
//
// Chosen behaviour: run the needed commands THROUGH THE MIRROR rather than
// re-clone. The order is:
//
//  1. refuse-first: the row must name a mirror and a run ref, the mirror must be
//     a repository, and the clone's objects/info/alternates must name that mirror
//     and nothing else (checkCloneAlternates, read in Go). A foreign alternates
//     line is the clone's history coming from a store this worker has not vetted,
//     and nothing is reset then;
//  2. PARK the run ref under the mirror lock (ADR-0091 D5's fetch, the one
//     command git documents as safe against an untrusted repository), so the
//     interrupted attempt's commits reach the mirror before they are discarded —
//     this is the clone's twin of `reset --hard`'s reflog entry;
//  3. resolve the boundary IN THE MIRROR and measure what the reset will take,
//     both with a worker-owned temp index seeded from the boundary;
//  4. return the branch by moving the MIRROR's run ref back to the boundary and
//     writing the clone's own loose ref with the same answer (a file write, not a
//     git command: see writeLooseRef);
//  5. reset the tree: `read-tree <boundary>` into the CLONE's own index file (so
//     the agent's next `git commit` cannot resurrect the discarded attempt), then
//     `checkout-index -a -f` (write the boundary's blobs and modes for every path
//     it holds, clobbering edits and restoring deletions) and `clean -fd` (remove
//     the untracked paths the discard list named, which leaves an ignored path
//     alone exactly as the worktree form's clean does). Every one of them with the
//     MIRROR as the git dir, so no filter, hook or fsmonitor setting from the
//     clone's config is read;
//  6. prove it with two more mirror reads, because an exit status is not evidence
//     (probe P8): the parked ref is the boundary and nothing differs from it.
//
// Why not "park, remove the clone, re-clone at the boundary" — prepare's own
// answer to a foreign clone (D7)? Because a re-clone needs the repository's clone
// URL and the restore's caller does not have one: RestoreBoundary is resolved from
// run_checkpoints and workspace_repos rows, which carry a checkout path and a
// commit, and `internal/store/postgres` is outside this file's brief. A
// `git clone --shared <mirror>` would also reset `origin` to the worker-local
// mirror path, breaking the agent's push for the rest of the attempt (D3).
//
// The clone's own `.git` is rewritten only as far as the restore reaches: its
// config, its hooks and the branches the agent made beside the run ref are its own,
// and a clone whose HEAD sits on one of those is left on it — ADR-0091 D5 licenses
// only the run ref to survive a turn, and the tree this function leaves says the
// boundary whatever HEAD names.
func (m *Manager) restoreStandaloneClone(ctx context.Context, req RestoreRequest) (RestoreReport, error) {
	var rep RestoreReport
	if req.MirrorPath == "" || req.RunRef == "" {
		return rep, fmt.Errorf("%w: %s is a standalone clone, so its branch lives in its mirror and the reset "+
			"must not run git with the clone's config (ADR-0091 D7): the row names mirror %q and run ref %q, so "+
			"nothing was reset", ErrRestoreRefused, req.Checkout, Redact(req.MirrorPath), Redact(req.RunRef))
	}
	if _, err := os.Stat(filepath.Join(req.MirrorPath, "HEAD")); err != nil {
		return rep, fmt.Errorf("%w: mirror %s of standalone clone %s is not a repository: nothing was reset",
			ErrRestoreRefused, req.MirrorPath, req.Checkout)
	}
	if err := checkCloneAlternates(req.MirrorPath, req.Checkout); err != nil {
		return rep, fmt.Errorf("%w: %v: nothing was reset", ErrRestoreRefused, err)
	}
	repo := PreparedRepo{CheckoutPath: req.Checkout, MirrorPath: req.MirrorPath, RunRef: req.RunRef}
	if err := m.withMirrorLock(req.MirrorPath, func() error { return m.parkRunRef(ctx, repo, req.RunRef) }); err != nil {
		return rep, err
	}
	target, err := m.resolveCommitViaMirror(ctx, req.MirrorPath, req.Checkout, req.HeadCommit)
	if err != nil {
		return rep, err
	}
	before, err := m.parkedRef(ctx, req.MirrorPath, req.RunRef, req.Checkout)
	if err != nil {
		return rep, err
	}

	// The temp index is seeded from the BOUNDARY, not from the parked head: every
	// measurement and every write below is "make the tree say the boundary", so
	// that commit is the baseline, and a status read against it is the same set
	// step 5 will discard.
	view, err := m.openMirrorView(ctx, req.MirrorPath, req.Checkout, target)
	if err != nil {
		return rep, err
	}
	defer view.Close()

	discarded, err := m.discardedViaMirror(ctx, view, target, req.Excluded)
	if err != nil {
		return rep, err
	}
	rep.HeadBefore, rep.DiscardedPaths = before, discarded

	if _, err := m.Git.Run(ctx, "", "--git-dir="+req.MirrorPath, "update-ref",
		"refs/heads/"+req.RunRef, target, before); err != nil {
		// The old value is named, so a ref that moved since the park refuses the update
		// instead of swallowing another worker's commit — and an empty `before` is git's
		// own "create it only if it is absent", the answer for a clone whose agent
		// deleted its run branch.
		return rep, fmt.Errorf("workspace: return run ref %s of mirror %s to boundary %s: %w",
			req.RunRef, req.MirrorPath, shortSHA(target), err)
	}
	// And the clone's own copy of the branch — as a file, not as a git command.
	// `update-ref` in the clone would parse its config, and a branch that still
	// names the discarded tip is not a cosmetic detail: the agent's `git status`
	// would report the boundary's files as phantom deletions for it to "fix", and
	// the release-time park — a FORCED fetch of this clone's run branch — would pull
	// the dead attempt's commit straight back over the mirror ref the line above
	// just moved. A loose ref is a text file where git expects a text file, and the
	// clone reads it in preference to its packed-refs; writing it runs nothing.
	if err := writeLooseRef(filepath.Join(req.Checkout, ".git"), req.RunRef, target); err != nil {
		return rep, fmt.Errorf("workspace: return the run branch of %s to boundary %s: %w",
			req.Checkout, shortSHA(target), err)
	}
	// And the clone's own index and working tree, in that order. The index first,
	// because it is the file that decides what the agent's next `git status` means:
	// left holding the dead attempt's tree, an index is a pile of phantom `AD` rows,
	// and the agent's next plain `git commit` — which commits the INDEX — would
	// resurrect exactly the work § 6 discarded, straight back through the park. The
	// path below names the clone's index file while the git dir stays the mirror's,
	// so git writes the file without parsing anything the agent wrote; with the
	// mirror's `core.splitIndex` unset the result is a plain index, which is what the
	// clone reads whatever its own config says.
	cloneIndex := filepath.Join(req.Checkout, ".git", "index")
	env := []string{"GIT_INDEX_FILE=" + cloneIndex}
	if _, err := m.Git.ExecEnv(ctx, "", env, view.argv("read-tree", target)...); err != nil {
		return rep, fmt.Errorf("workspace: reset the index of %s to boundary %s through mirror %s: %w",
			req.Checkout, shortSHA(target), req.MirrorPath, err)
	}
	if _, err := m.Git.ExecEnv(ctx, "", env, view.argv("checkout-index", "-a", "-f")...); err != nil {
		return rep, fmt.Errorf("workspace: restore the tracked tree of %s to boundary %s through mirror %s: %w",
			req.Checkout, shortSHA(target), req.MirrorPath, err)
	}
	if res, err := m.Git.ExecEnv(ctx, "", env, view.argv("clean", "-fd")...); err != nil {
		return rep, fmt.Errorf("workspace: discard the untracked paths of %s after the boundary restore: %w (%s)",
			req.Checkout, err, Redact(res.Output()+err.Error()))
	}

	after, err := m.parkedRef(ctx, req.MirrorPath, req.RunRef, req.Checkout)
	if err != nil {
		return rep, err
	}
	rep.HeadAfter = after
	if after != target {
		return rep, fmt.Errorf("workspace: %s is at %s after restore, want %s", req.Checkout, after, target)
	}
	leftover, err := m.discardedViaMirror(ctx, view, target, req.Excluded)
	if err != nil {
		return rep, err
	}
	if len(leftover) > 0 {
		return rep, fmt.Errorf("workspace: %s still differs from boundary %s after restore: %s",
			req.Checkout, shortSHA(target), strings.Join(leftover, ", "))
	}
	return rep, nil
}

// writeLooseRef puts one commit identity into `<gitDir>/refs/heads/<ref>` and
// reads the file back: probe P8's rule, that the write is what was measured and not
// what the command claimed. The ref name is the run branch, `<scope-id>/<repo>`, so
// its parent directories are created first.
func writeLooseRef(gitDir, ref, commit string) error {
	file := filepath.Join(gitDir, "refs", "heads", filepath.FromSlash(ref))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return fmt.Errorf("create the ref directory: %w", err)
	}
	if err := os.WriteFile(file, []byte(commit+"\n"), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", file, err)
	}
	got, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("read %s back: %w", file, err)
	}
	if strings.TrimSpace(string(got)) != commit {
		return fmt.Errorf("%s holds %q after the write, want %s", file, strings.TrimSpace(string(got)), commit)
	}
	return nil
}

// parkedRef reads one mirror's run ref. A ref that is absent is the honest "this
// clone has no run branch to return" — an agent that deleted it, or a prepare that
// died before the checkout — reported as the empty string, which update-ref takes
// as "create it". A read that FAILED is not an absence, so it travels as an error.
func (m *Manager) parkedRef(ctx context.Context, mirror, runRef, checkout string) (string, error) {
	out, err := m.Git.Stdout(ctx, "", "--git-dir="+mirror, "rev-parse", "--verify", "--quiet",
		"refs/heads/"+runRef+"^{commit}")
	if err == nil {
		id := strings.TrimSpace(firstLine(out))
		if id == "" {
			return "", fmt.Errorf("workspace: run ref %s of mirror %s read back empty (checkout %s)", runRef, mirror, checkout)
		}
		return id, nil
	}
	if _, probeErr := m.Git.Run(ctx, "", "--git-dir="+mirror, "show-ref", "--verify", "refs/heads/"+runRef); probeErr != nil {
		return "", nil // the ref does not exist at all
	}
	return "", fmt.Errorf("workspace: read run ref %s of mirror %s (checkout %s): %w", runRef, mirror, checkout, err)
}

// resolveCommitViaMirror is resolveCommit with the MIRROR as the repository: the
// store a standalone clone's boundary must be in, because it is the store this
// restore reads and moves.
func (m *Manager) resolveCommitViaMirror(ctx context.Context, mirror, checkout, rev string) (string, error) {
	out, err := m.Git.Stdout(ctx, "", "--git-dir="+mirror, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("%w: boundary %s does not resolve to a commit in the mirror %s of %s: nothing was reset",
			ErrRestoreRefused, Redact(rev), mirror, checkout)
	}
	id := strings.TrimSpace(firstLine(out))
	if id == "" {
		return "", fmt.Errorf("%w: boundary %s resolved to nothing in the mirror %s of %s: nothing was reset",
			ErrRestoreRefused, Redact(rev), mirror, checkout)
	}
	return id, nil
}

// discardedViaMirror measures what a boundary restore of a standalone clone takes:
// the worktree-versus-boundary paths, the index-versus-boundary paths, the
// untracked paths and the paths that differ from the boundary commit itself, with
// the declared exclusions subtracted twice over (git's own ignore state and this
// code's filter — ADR-0017 D6).
//
// It cannot reuse discardedPaths, let alone Status: both run git with the checkout
// as the repository, which is the execution this function exists to avoid.
func (m *Manager) discardedViaMirror(ctx context.Context, view *mirrorView, target string, excluded []string) ([]string, error) {
	status, err := view.stdout(ctx, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return nil, err
	}
	fresh, err := view.stdout(ctx, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	diff, err := view.stdout(ctx, "diff", "--name-only", target)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	// The summary's parser is the one the two Status forms already share, in its
	// worktree-only mode: with the mirror as the git dir, HEAD is the project's
	// DEFAULT branch, so a staged/index column would report every path the run
	// branch ever added as a discard (StatusVia's docblock states the same rule
	// for the manifest). The boundary-relative half of the question is answered
	// exactly by the `diff --name-only <boundary>` read below, so the Y column plus
	// the untracked list plus that diff is the whole of what this reset takes.
	for _, p := range summarize(status, excluded, "", nil, true).Paths {
		if p != "" {
			set[p] = true
		}
	}
	for _, line := range strings.Split(fresh, "\n") {
		if p := cleanCheckoutPath(line); p != "" && !dropPath(p, excluded) {
			set[p] = true
		}
	}
	for _, line := range strings.Split(diff, "\n") {
		if p := cleanCheckoutPath(line); p != "" && !dropPath(p, excluded) {
			set[p] = true
		}
	}
	paths := make([]string, 0, len(set))
	for p := range set {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, nil
}

// NeedsMirrorRead answers which worker-side read of a checkout is safe: the one
// through its mirror, or the plain one with the checkout as the repository. It is
// the same question for a status read (workspace.go's StatusVia), a patch read
// (diff.go's PatchVia) and the destructive one below — ADR-0091 D7 states it once,
// and one predicate keeps the three answers from drifting.
//
// Two facts route a checkout through the mirror. The row naming a mirror is the
// caller's own assertion about the workspace it prepared. The other is read from
// the tree in Go: an `objects/info/alternates` file with a line in it. That file is
// not decoration — `git clone --shared`, the one command that produces a clone-mode
// checkout (ADR-0091 D2), always writes it — so a checkout carrying a `.git`
// DIRECTORY that names an alternate store is a standalone clone whatever its row
// forgot, and the agent controls that directory's config. A `.git` directory with
// no alternates and no mirror on the row is not a workspace this package prepared
// (a linked worktree's `.git` is a pointer FILE, and the mirror inside a project's
// repos root is named by its row), so it keeps the direct reset rather than a
// refusal it has no business receiving.
func NeedsMirrorRead(checkout, mirror string) bool {
	if !standaloneCheckout(checkout) {
		return false
	}
	if mirror != "" {
		return true
	}
	data, err := os.ReadFile(filepath.Join(checkout, ".git", "objects", "info", "alternates"))
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(data)) != ""
}

// resolveCommit verifies the boundary names a commit THIS checkout can reach and
// returns the resolved object id, so the reset and the post-check compare the
// exact string git uses.
func (m *Manager) resolveCommit(ctx context.Context, checkout, rev string) (string, error) {
	out, err := m.Git.Stdout(ctx, checkout, "rev-parse", "--verify", rev+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("%w: boundary %s does not resolve to a commit in %s: nothing was reset",
			ErrRestoreRefused, Redact(rev), checkout)
	}
	return strings.TrimSpace(firstLine(out)), nil
}

// discardedPaths measures what a reset to target would destroy: the worktree's
// status (tracked edits, staged entries and untracked files) unioned with every
// path that differs from the boundary itself. Declared exclusions are subtracted
// — Status already filters them twice per ADR-0017 D6 and `clean -fd` without -x
// leaves them, so they are neither destroyed nor reported.
func (m *Manager) discardedPaths(ctx context.Context, checkout, target string, excluded []string) ([]string, error) {
	drop := map[string]bool{}
	for _, e := range excluded {
		drop[strings.TrimSuffix(filepath.ToSlash(filepath.Clean(e)), "/")] = true
	}
	status, err := m.Status(ctx, checkout, excluded)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, p := range status.Paths {
		set[p] = true
	}
	out, err := m.Git.Stdout(ctx, checkout, "diff", "--name-only", target)
	if err != nil {
		return nil, fmt.Errorf("workspace: diff of %s against boundary %s: %w", checkout, target, err)
	}
	for _, line := range strings.Split(out, "\n") {
		p := filepath.ToSlash(strings.TrimSpace(line))
		if p == "" || drop[p] {
			continue
		}
		set[p] = true
	}
	var paths []string
	for p := range set {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, nil
}

// nestedRepos reports directories inside the checkout that carry their own .git
// (a submodule, or an untracked clone), excluding the checkout's own gitdir.
func (m *Manager) nestedRepos(checkout string) ([]string, error) {
	var found []string
	if _, err := os.Stat(filepath.Join(checkout, ".gitmodules")); err == nil {
		found = append(found, ".gitmodules")
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("workspace: reading %s: %w", checkout, err)
	}
	err := filepath.WalkDir(checkout, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			// An unreadable subtree is not a licence to destroy it.
			return err
		}
		rel, rerr := filepath.Rel(checkout, p)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			return nil // the checkout directory itself
		}
		if rel == ".git" {
			// Its own gitdir (a directory) or its worktree pointer file — in
			// the first case, do not walk inside it.
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			found = append(found, filepath.ToSlash(filepath.Dir(rel)))
			return fs.SkipDir
		}
		if !d.IsDir() && d.Name() == ".git" {
			found = append(found, filepath.ToSlash(filepath.Dir(rel)))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("workspace: scanning %s for nested repositories: %w", checkout, err)
	}
	sort.Strings(found)
	return found, nil
}
