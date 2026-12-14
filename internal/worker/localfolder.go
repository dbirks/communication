package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/dbirks/communication/internal/events"

	"github.com/dbirks/communication/internal/agent/acp"
	wsgit "github.com/dbirks/communication/internal/workspace/git"
)

// A chat bound to a `local_folder` repository runs where the folder already is
// (ADR-0096 § 3). Everything here exists to keep that sentence small.
//
// The rule in the ADR's own words: the folder IS the workspace; the product does not
// own it; nothing is derived from it. So there is no mirror, no clone, no worktree, no
// branch, no checkpoint, no capture, no release and no removal. What the product still
// owes the user is an honest record of what the turn found and left behind, and that is
// RecordLocalFolderState: the branch, the commit HEAD resolves to, and the paths that
// were dirty — read with git's own read-only switches, never written with any other.
//
// The failure modes this file is written against are ADR-0096 § 3.5's four: cloning or
// copying the bound folder; running a write subcommand against it; a checkpoint, branch
// or commit that exists only in the product's imagination; and deriving a worktree
// inside the user's own `.git`. Each has a line of defence below and a test that names
// it.
//
// A turn killed partway through is the case with no defence here, and none needed,
// because it is the same one every conversation turn already has and an in-place folder
// makes it strictly cheaper: the worker is killed, its lease expires, the reconciler
// marks the turn `interrupted` and never a success
// (internal/store/postgres/reconciler.go, proved by TestReconcilerInterruptsExpiredLease
// and TestReconcilerNeverInventsASuccessfulTurn), and the claim statement hands out
// `queued` turns only (trnClaimSQL in internal/store/postgres/turns.go), so a turn that
// was `leased` when the process died is not claimable by the restarted worker at all —
// no tool call is run twice because no tool call is run again. What survives the kill is
// the user's own files in whatever state the agent left them, which is the mode's
// promise rather than a violation of it: the folder was never the product's to restore,
// and the journal for that turn says `interrupted` instead of pretending otherwise. The
// end-of-turn record this file writes is fenced on the turn's lease triple (it goes
// through the store's WorkspaceEvent, which is trnWithFenceTripleTx), so a dead worker
// cannot journal over a turn a live one now owns.

// LocalFolderMaxDirtyPaths caps how many dirty paths one record names. The cap is not
// about memory: ADR-0096 § 3.4 requires the folder line to be bounded and to state its
// own incompleteness, and an uncapped status on a directory with a build tree in it
// produces a note nobody reads — or a payload the event store refuses. A cut list is
// honest only when it says it was cut, which is what Truncated is for.
const LocalFolderMaxDirtyPaths = 200

// ErrLocalFolderUnusable refuses a folder turn whose directory is not the directory the
// repository row named. Every arm of it refuses rather than repairs: the row is the
// operator's declaration of which directory they meant, and a worker that quietly ran
// somewhere else would be running somewhere nobody declared.
var ErrLocalFolderUnusable = errors.New("worker: bound local folder unusable")

// ErrNoLocalWorkerForFolder refuses an in-place folder turn on a worker that cannot run
// one — no operator home armed, no workspaces root to hold a scratch tree. The missing
// thing is the worker's own arm, so that is what the message names, rather than the
// "no such folder" that would blame the user's disk for the worker's configuration.
var ErrNoLocalWorkerForFolder = errors.New("worker: this worker cannot run an in-place folder turn")

// LocalFolderState is the read-only record of one bound folder at one moment
// (ADR-0096 § 3.4). The zero value means "nothing was read", which is why the recorder
// returns it alongside an error instead of half-filled.
type LocalFolderState struct {
	// Path is the directory the record was taken in — the real path after
	// re-resolution, never the row's string.
	Path string
	// Repo says the directory is inside a git work tree. It is git's answer to
	// `rev-parse --is-inside-work-tree`, not a reading of the row's `local_vcs`: the
	// row says what the operator believes, the directory says what is.
	Repo bool
	// Head is the commit HEAD resolves to, the literal "unborn" inside a repository
	// whose HEAD names a branch with no commit yet (a fresh `git init`, which a turn
	// must still be able to start from), or "unknown" when the directory is a
	// repository whose state could not be read.
	Head string
	// Branch is the checked-out branch, empty when HEAD is detached or there is none.
	Branch string
	// Dirty holds the paths `git status --porcelain=v1 -z` reported, in git's own
	// order, capped at LocalFolderMaxDirtyPaths.
	Dirty []string
	// Truncated says Dirty carries only the first LocalFolderMaxDirtyPaths entries.
	Truncated bool
	// Hidden counts the dirty paths the reading saw beyond the cap — the number the
	// line owes its reader because ADR-0096 § 3.4's bound list has to state its own
	// incompleteness. Zero with Truncated set is a git that volunteered no further
	// entry; the two fields together are what the note may claim.
	Hidden int
	// WorkTree is the root of the repository the directory sits in, when the reading
	// got it and it is NOT the bound directory itself. A folder bound at
	// `/home/dev/app/web` inside the repository at `/home/dev/app` is a real thing a
	// person binds, and `git status` answers for the WHOLE work tree, not the
	// subdirectory; the note says so rather than letting a reader count paths they
	// will not find under the folder.
	WorkTree string
	// Unreadable names why the state could not be read, when it could not be. It is
	// carried rather than returned because a turn that cannot read its folder's state
	// still runs, and the journal has to say which of the two it is describing.
	Unreadable string
}

// Note renders the record as the one-line conversation notice the transcript carries.
// The sentence is ADR-0096 § 3.4's contract: name the directory, name the
// version-control fact, and say plainly that there is no checkpoint and no rollback —
// so the UI's folder line is derived from these words rather than guessed at.
func (s LocalFolderState) Note() string {
	switch {
	case s.Unreadable != "":
		return fmt.Sprintf("local folder %s: state could not be read (%s); the agent runs there anyway, "+
			"with no checkpoint and no rollback", s.Path, s.Unreadable)
	case !s.Repo:
		return fmt.Sprintf("local folder %s: not a git repository, so nothing here is tracked: "+
			"no checkpoint, no rollback", s.Path)
	case s.Head == "unborn":
		return fmt.Sprintf("local folder %s: git repository on %s with no commit yet; %s%s "+
			"(no checkpoint, no rollback)", s.Path, branchPhrase(s.Branch), dirtyPhrase(s.Dirty, s.Truncated, s.Hidden),
			s.subRepositoryPhrase())
	default:
		return fmt.Sprintf("local folder %s: git repository on %s at %s; %s%s "+
			"(no checkpoint, no rollback)", s.Path, branchPhrase(s.Branch), short(s.Head),
			dirtyPhrase(s.Dirty, s.Truncated, s.Hidden), s.subRepositoryPhrase())
	}
}

// subRepositoryPhrase is ADR-0096 § 3.4's honesty clause for the folder that is a
// subdirectory of a larger repository: the line names the work tree the reading
// actually covers, because the paths it lists may live outside the bound folder and a
// reader who assumed otherwise would look for changes that are not there.
func (s LocalFolderState) subRepositoryPhrase() string {
	if s.WorkTree == "" || s.WorkTree == s.Path {
		return ""
	}
	return fmt.Sprintf(" (a subdirectory of the work tree at %s, which is what this record covers)", s.WorkTree)
}

func branchPhrase(branch string) string {
	if branch == "" {
		return "a detached HEAD"
	}
	return "branch " + branch
}

// dirtyPhrase names the dirty paths, not merely how many of them there are. ADR-0096
// § 3.4 requires the record to say "what the directory looked like when the turn
// started", and a count is not what a directory looked like: a person who reads `4
// uncommitted paths` cannot tell whether the agent touched their Makefile, and the
// transcript's whole purpose in journalling the start record is that a later reader can.
// The list is the cap's subject, not the note's: at most LocalFolderMaxDirtyPaths
// entries are carried at all (LocalFolderState.Dirty), and a note that cannot fit the
// rest inside its own budget says how many it left out rather than going quiet —
// ADR-0096 § 3.4's line is bounded AND states its own incompleteness.
func dirtyPhrase(dirty []string, truncated bool, hidden int) string {
	switch len(dirty) {
	case 0:
		return "clean"
	}
	shown, omitted := dirtyFits(dirty)
	left := omitted + hidden
	if truncated && left == 0 {
		// The cap cut the list and git volunteered nothing further to count, which
		// leaves the honest sentence at "at least this many".
		left = 1
	}
	verb, list := "uncommitted paths", strings.Join(shown, ", ")
	if len(dirty) == 1 && left == 0 {
		return fmt.Sprintf("1 uncommitted path (%s)", dirty[0])
	}
	if len(shown) == 1 {
		verb = "uncommitted path"
	}
	if left > 0 {
		return fmt.Sprintf("%d %s shown (%s) \u2026 and %d more not listed", len(shown), verb, list, left)
	}
	return fmt.Sprintf("%d %s (%s)", len(dirty), verb, list)
}

// LocalFolderNotePathBudget caps how many dirty paths one rendered line prints. It is
// separate from LocalFolderMaxDirtyPaths because the two bound different things: the
// state carries the cap ADR-0096 names, and the note stays inside a workspace notice a
// browser will render. The sink clips any line over its chunk ceiling with a truncated
// marker; clipping here instead keeps the sentence's own arithmetic true.
const LocalFolderNotePathBudget = 40

// dirtyFits splits the carried paths into the ones this line prints and the count it
// does not, so the sentence can do its sum out loud.
func dirtyFits(dirty []string) (shown []string, omitted int) {
	if len(dirty) <= LocalFolderNotePathBudget {
		return dirty, 0
	}
	return dirty[:LocalFolderNotePathBudget], len(dirty) - LocalFolderNotePathBudget
}

func short(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

// GitRunner is the seam the folder recorder uses: run this argv in this directory, give
// me stdout. It is deliberately narrower than wsgit.Runner, which also fetches, commits
// and removes: the recorder's whole claim is that it does three read-only things, and a
// seam that could do more is a seam a later edit will do more with. Tests substitute a
// recorder that logs argv and fails on any subcommand outside folderReadOnlySubcommands.
type GitRunner func(ctx context.Context, dir string, argv ...string) (string, error)

// folderReadOnlySubcommands is the audit set — the git subcommands this file may run.
// It is a map rather than a comment so a test can walk the recorded argv against it.
var folderReadOnlySubcommands = map[string]bool{"rev-parse": true, "status": true}

// The three argv the recorder builds, named once so the test can quote them.
// `-c core.fsmonitor=false` and `--no-optional-locks` are not decoration: a bare
// `git status` may refresh the index and may start a filesystem monitor, and either is
// a write into a directory the product promised not to write in. With both, the three
// commands open the repository for reading and nothing else.
//
// `-c core.excludesFile=/dev/null` closes the other direction of the same promise.
// The recorder runs with HOME set to the directory under it and the global config
// redirected to /dev/null, and `core.excludesFile` defaults to $XDG_CONFIG_HOME/git/ignore
// — which, with HOME pointing at the bound folder, is a file INSIDE that folder. A
// planted `<folder>/.config/git/ignore` would therefore have been read as git's global
// excludes file and would have hidden the user's real dirt from the record, which is
// the one thing the start-of-turn line exists for. Naming /dev/null makes the answer
// independent of anything the directory, or the operator's account, happens to hold.
var folderGitNoWrite = []string{"-c", "core.fsmonitor=false", "-c", "core.excludesFile=/dev/null"}

// folderArgv builds one recorder argv: the two no-write configuration overrides, then
// git's own read-only lock flag, then the subcommand. Named once so every command the
// recorder runs carries the same guardrail, and so the test can walk the recorded argv
// against folderReadOnlySubcommands without re-typing the preamble.
func folderArgv(sub ...string) []string {
	return append(append(append([]string{}, folderGitNoWrite...), "--no-optional-locks"), sub...)
}

var (
	// folderArgvInside asks git the two questions the record needs before it can say
	// anything at all, in one read-only call: is this a work tree, and which one.
	folderArgvInside = folderArgv("rev-parse", "--is-inside-work-tree", "--show-toplevel")
	folderArgvStatus = folderArgv("status", "--porcelain=v1", "-z", "--branch")
	folderArgvCommit = folderArgv("rev-parse", "HEAD")
)

// folderGitRunner is the production GitRunner for a caller holding no scratch tree: the
// same runner newFolderGitRunner builds for an empty scratch.
var folderGitRunner = newFolderGitRunner("")

// newFolderGitRunner builds the recorder's runner around the worker-owned tree its
// configuration may point at. `scratch` is the in-place turn's scratch directory, or ""
// when the caller has none.
//
// The runner is the git binary, a caller-chosen directory, and an environment built from
// nothing. Building it from nothing is the point — the worker's process carries
// COMMUNICATION_DATABASE_URL and the launch secret, and ADR-0019 D1's rule that no agent
// child sees them holds here exactly as it holds under a sandbox.
func newFolderGitRunner(scratch string) GitRunner {
	return func(ctx context.Context, dir string, argv ...string) (string, error) {
		path, err := exec.LookPath("git")
		if err != nil {
			return "", fmt.Errorf("local folder: no git executable to read the folder with: %w", err)
		}
		cmd := exec.CommandContext(ctx, path, argv...)
		cmd.Dir = dir
		// HOME names the directory rather than the operator's account so git looks for a
		// repository instead of a global config; GIT_CONFIG_GLOBAL/System=/dev/null say
		// the same thing in git's own language, and are what makes "we did not read your
		// dotfiles to answer this" true rather than intended.
		//
		// XDG_CONFIG_HOME is said rather than left to default, because HOME=<dir> makes
		// the bound folder the whole of this one process's user configuration, and git
		// derives its default excludes file from that location: a planted
		// `<folder>/.config/git/ignore` would otherwise have been read as the global
		// ignore file and could have hidden the user's real dirt from the one record
		// whose job is to state it. Pointing XDG at the worker's scratch tree takes the
		// question away from the user's directory, and `-c core.excludesFile=/dev/null`
		// on the argv is the load-bearing half; together they are what make the
		// recorder's answers independent of anything the folder's owner (or an agent
		// writing into it) plants there.
		cmd.Env = []string{
			"HOME=" + dir,
			"PATH=" + os.Getenv("PATH"),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_SYSTEM=/dev/null",
			"XDG_CONFIG_HOME=" + scratchConfigHome(scratch),
			"GIT_TERMINAL_PROMPT=0",
			"LC_ALL=C",
			"GIT_OPTIONAL_LOCKS=0",
		}
		out, err := cmd.Output()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return string(out), fmt.Errorf("git %s: %s", strings.Join(argv, " "),
					strings.TrimSpace(string(ee.Stderr)))
			}
			return string(out), fmt.Errorf("git %s: %w", strings.Join(argv, " "), err)
		}
		return string(out), nil
	}
}

// scratchConfigHome is where the recorder tells git its user configuration lives: a
// tree under the worker's scratch when the caller has one, and a path under /dev/null
// when it has none — a location that cannot be a directory, so git reads no
// configuration rather than reading somebody's.
func scratchConfigHome(scratch string) string {
	if scratch == "" {
		return "/dev/null/communication-worker-none"
	}
	return filepath.Join(scratch, "git-config")
}

// RecordLocalFolderState reads the bound folder's state without writing to it.
//
// Three subcommands and no others, four argv: `rev-parse --is-inside-work-tree` (is this
// a repository at all — the row's `local_vcs` is the operator's belief and the directory
// gets the vote), `rev-parse --is-inside-work-tree --show-toplevel` (which work tree the
// answers below describe, because a folder bound at `app/web` inside the repository at
// `app` is a thing people bind and `status` answers for the whole tree),
// `status --porcelain=v1 -z --branch` (the branch and the dirty paths in one read:
// porcelain's first record is the branch line, which is the only way to learn an unborn
// branch's name without a second command that would fail on it, and `-z` because a path
// may contain a space, a quote or a newline that porcelain without it escapes into
// something else), and `rev-parse HEAD` (the commit, on a branch that has one).
//
// Never run, by anything in this file: commit, push, stash, reset, clean, checkout,
// switch, restore, gc, fetch, pull, worktree, maintenance, rebase, merge, am, apply,
// init, clone, add, rm, mv. That list is ADR-0096 § 3.3, and it is enforced
// structurally — this recorder builds the four argv above itself and no caller can hand
// it a fifth.
func RecordLocalFolderState(ctx context.Context, run GitRunner, path, vcs string) (LocalFolderState, error) {
	if run == nil {
		run = folderGitRunner
	}
	st := LocalFolderState{Path: path}
	if vcs == "none" {
		// The row says no version control, so no git command runs in the directory at
		// all — not even a read-only one. The record says "not a repository" on the
		// operator's word, which is what the column is for, and the recorder does not
		// look: a row that says `none` is not a hypothesis to test but a fact the
		// operator stated, and probing it would run a git command in a directory whose
		// owner said there was nothing to ask.
		return st, nil
	}
	inside, err := run(ctx, path, folderArgvInside...)
	if err != nil {
		if isNotARepository(err) {
			return st, nil // a plain directory: an ordinary, describable state
		}
		st.Unreadable = err.Error()
		return st, fmt.Errorf("local folder %s: %w", path, err)
	}
	lines := porcelainBranchLines(inside)
	st.Repo = firstLine(inside) == "true"
	if !st.Repo {
		return st, nil
	}
	if len(lines) > 1 && lines[1] != path {
		st.WorkTree = lines[1]
	}
	if out, err := run(ctx, path, folderArgvCommit...); err == nil {
		if sha := strings.TrimSpace(out); len(sha) >= 7 {
			st.Head = sha
		}
	} else {
		// `rev-parse HEAD` fails on a branch with no commit, which is a state a turn
		// can legitimately start from and is recorded as the word `unborn` rather
		// than as a sha this repository does not have.
		st.Head = "unborn"
	}
	// A bound folder that is a SUBdirectory of a repository is ADR-0096 § 3.2's
	// "any directory, including the repository's own working tree" read literally, and
	// git's answer to a status question asked there is the WHOLE work tree's: paths
	// outside the folder, in the folder's parent. The recorder asks which tree it just
	// described so the note can say so, rather than journalling a directory line about
	// a reading that is not only the directory's. An answer this reading cannot get
	// changes nothing else: the record reports the state it did read.
	statusOut, err := run(ctx, path, folderArgvStatus...)
	if err != nil {
		// A repository whose status cannot be read is still a repository, and a HEAD
		// this recorder did read is a fact the record keeps: overwriting a sha with
		// `unknown` because a LATER command failed would trade one truth for a vaguer
		// one. `unknown` is what the state says when the recorder read nothing.
		if st.Head == "" || st.Head == "unborn" {
			st.Head = "unknown"
		}
		st.Unreadable = err.Error()
		return st, nil
	}
	st.Branch, st.Dirty, st.Truncated, st.Hidden = parsePorcelainZBranch(statusOut, LocalFolderMaxDirtyPaths)
	if st.Branch == "" && st.Head != "unborn" {
		// No branch line and a readable commit: HEAD is detached at a commit. The
		// note says so in git's own words rather than showing a blank where a branch
		// name would be.
		st.Head = "detached at " + short(st.Head)
	}
	return st, nil
}

// firstLine and porcelainBranchLines read a multi-flag `rev-parse` answer, which prints
// one line per requested option in the order asked.
func firstLine(out string) string {
	lines := porcelainBranchLines(out)
	if len(lines) == 0 {
		return ""
	}
	return lines[0]
}

func porcelainBranchLines(out string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// isNotARepository recognises git's own words for "this directory is not a repository",
// which `rev-parse --is-inside-work-tree` reports by exiting non-zero rather than by
// printing false.
func isNotARepository(err error) bool {
	msg := err.Error()
	for _, phrase := range []string{"not a git repository", "outside working tree", "not a valid repository"} {
		if strings.Contains(msg, phrase) {
			return true
		}
	}
	return false
}

// parsePorcelainZBranch reads `git status --porcelain=v1 -z --branch`: the first record
// is the branch line and the rest are the entries, NUL-separated. It returns the branch
// (empty when HEAD is detached), the entries, and whether the cap cut the list.
//
// The branch line's three shapes are the whole vocabulary git uses for it
// (git-status-format): `## main`, `## main...origin/main`, and — the two that a
// recorder must not read as a branch name — `## No commits yet on main` and
// `## HEAD (no branch)`. An unborn branch keeps its name, because that is the name the
// user gave the branch they have not committed to; a detached HEAD has none.
//
// Rename and copy entries are TWO records (`XY new\0old`) and the old path is not a
// second dirty path, so it is consumed with its entry — a recorder that counted it would
// report the agent touching two files where it moved one. `!!` entries are ignored paths
// git volunteered, which are not the user's changes either.
//
// The cap stops what is CARRIED, not what is COUNTED: entries past `max` are still
// tallied, because ADR-0096 § 3.4's bound list has to state its own incompleteness and
// "shown, more not listed" is only honest when the line can say how many more.
func parsePorcelainZBranch(out string, max int) (branch string, paths []string, truncated bool, hidden int) {
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	skipNext := false
	seenBranch := false
	for _, f := range fields {
		if f == "" {
			continue
		}
		if skipNext {
			skipNext = false
			continue
		}
		if !seenBranch {
			seenBranch = true
			branch = parsePorcelainBranchLine(f)
			continue
		}
		if len(f) < 4 {
			continue
		}
		xy, path := f[:2], f[3:]
		if strings.ContainsRune(xy, 'R') || strings.ContainsRune(xy, 'C') {
			skipNext = true
		}
		if xy == "!!" {
			continue
		}
		if len(paths) >= max {
			truncated = true
			hidden++
			continue
		}
		paths = append(paths, path)
	}
	return branch, paths, truncated, hidden
}

// parsePorcelainBranchLine reads porcelain's `## ` line. Anything that does not start
// with it means git did not print a branch line at all, which answers "" (detached or an
// older git) rather than guessing from the first path.
func parsePorcelainBranchLine(line string) string {
	spec, ok := strings.CutPrefix(line, "## ")
	if !ok {
		return ""
	}
	if rest, ok := strings.CutPrefix(spec, "No commits yet on "); ok {
		return firstWord(rest)
	}
	if strings.HasPrefix(spec, "HEAD") { // `## HEAD (no branch)` and its rebase variants
		return ""
	}
	spec, _, _ = strings.Cut(spec, "...") // `main...origin/main`: the upstream is not the name
	return firstWord(strings.TrimSuffix(spec, " [gone]"))
}

func firstWord(s string) string {
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s
	}
	return s[:i]
}

// parsePorcelainZ is the same reader without the branch line, for callers (and tests)
// holding plain `status --porcelain=v1 -z` output.
func parsePorcelainZ(out string, max int) (paths []string, truncated bool, hidden int) {
	_, paths, truncated, hidden = parsePorcelainZBranch("## placeholder\x00"+out, max)
	return paths, truncated, hidden
}

// LocalFolderGuard is the re-check a folder turn runs on the path its claim carries, at
// turn start. The row was validated when written (postgres.CheckLocalFolder: absolute,
// clean, not a symlink, a directory, not the root, not the operator's home, not inside
// the data directory, readable). Everything below asks whether that is still true,
// because a claim is a promise about a directory made at bind time and the filesystem
// has had all that while to move.
type LocalFolderGuard struct {
	// OperatorHome is the account directory the turn would run as. Refusing it as a
	// folder refuses the one directory where "edit in place" means "edit my whole
	// life"; the row could not have been written for it, and a symlink trade
	// afterwards is exactly what this field is here to see.
	OperatorHome string
	// Forbidden names directory trees a bound folder may not equal or sit inside — in
	// practice the worker's workspaces root. The reason is not suspicion of the user's
	// files but of ours: workspace release removes the tree the worker built, and a
	// bound folder living inside that tree would be a directory the product deletes
	// while claiming only to clean up after itself.
	Forbidden []string
}

// ResolveLocalFolder re-resolves the stored path and returns the directory to run in.
// Every refusal is ErrLocalFolderUnusable wrapping its reason, so a caller can tell
// "this folder is gone" from "this worker is misconfigured".
func ResolveLocalFolder(guard LocalFolderGuard, stored string) (string, error) {
	refuse := func(format string, args ...any) (string, error) {
		return "", fmt.Errorf("%w: %s", ErrLocalFolderUnusable, fmt.Sprintf(format, args...))
	}
	if stored == "" {
		return refuse("the repository row carries no path")
	}
	if !filepath.IsAbs(stored) {
		return refuse("%s is not an absolute path", stored)
	}
	if filepath.Clean(stored) != stored {
		return refuse("%s is not a clean path (cleaning it gives %s)", stored, filepath.Clean(stored))
	}
	resolved, err := filepath.EvalSymlinks(stored)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return refuse("%s is gone: the directory the chat was bound to no longer exists", stored)
		}
		return refuse("%s could not be resolved: %v", stored, err)
	}
	if resolved != stored {
		return refuse("%s now resolves to %s: the path the chat was bound to is no longer the directory it "+
			"named, so the turn refuses rather than running somewhere nobody declared", stored, resolved)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return refuse("%s could not be read: %v", resolved, err)
	}
	if !info.IsDir() {
		return refuse("%s is not a directory any more", resolved)
	}
	if resolved == string(filepath.Separator) {
		return refuse("the bound folder resolves to the filesystem root")
	}
	if h := filepath.Clean(guard.OperatorHome); h != "" && h != "." && resolved == h {
		return refuse("the bound folder resolves to the operator's home directory, which is not a workspace")
	}
	for _, root := range guard.Forbidden {
		root = filepath.Clean(root)
		if root == "" || root == "." {
			continue
		}
		if resolved == root {
			return refuse("the bound folder is %s, a directory this worker owns and removes", resolved)
		}
		if rel, err := filepath.Rel(root, resolved); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			return refuse("the bound folder %s sits inside %s, a tree this worker owns and removes", resolved, root)
		}
	}
	f, err := os.Open(resolved)
	if err != nil {
		return refuse("%s is not readable: %v", resolved, err)
	}
	_ = f.Close()
	return resolved, nil
}

// LocalFolderRun is one live in-place folder turn: the directory, the scratch tree the
// agent's temp files go in, and the launch plan built without a unit.
//
// It replaces *Unit for folder turns, and the difference is the point. A Unit is a
// workspace the product owns: it claims a row, carries repositories, is captured, is
// released, is removed. A folder turn has none of those, so it cannot be a Unit with an
// empty Repos list — every one of those five steps would then be a no-op pretending to
// have happened, which is the shape ADR-0096 § 3.5 calls a lie about state. The fields
// are the minimum the turn loop's os_user arm needs in order to launch and to journal.
type LocalFolderRun struct {
	// Dir is the re-resolved directory: the turn's cwd and the plan's Dir.
	Dir string
	// Scratch is the agent's TMPDIR, a worker-owned tree under the workspaces root,
	// created 0700. It is not inside the bound folder: a temp file of the product's in
	// a directory the user owns is a file the user has to notice and delete, and
	// ADR-0096 § 3.3's promise is that the product leaves nothing behind there.
	Scratch string
	// Plan is the unsandboxed launch plan: Dir is the folder, Unsandboxed is
	// "os_user", and the environment names the operator's real home.
	Plan acp.LaunchPlan
	// Launcher is the resolved launcher, kept so a reused session can rebuild the plan
	// for its next turn without a second registry lookup.
	Launcher acp.Launcher
	// Start is the state record taken at turn start, kept so the end-of-turn record can
	// be compared against it: only a turn that read both can say "the agent left three
	// paths dirty" instead of the weaker "there are three dirty paths".
	Start LocalFolderState
	// ExecutionPolicyNotice is the sentence the transcript journals once per turn and
	// again on every reuse of the session. For a folder it names the directory rather
	// than the account, because where the edits land is the fact a folder user needs.
	ExecutionPolicyNotice string
	// Model is the profile revision's pinned model, carried the way a unit carries
	// Profile.Model so the session setup offers the same option on a folder turn as
	// on a git one. "" means the profile names none.
	Model string
	// VCS is the row's recorded version control, kept so the end-of-turn record reads
	// the directory the same way the start-of-turn one did: a row that says `none`
	// means no git command runs against the folder in either direction.
	VCS string
	// Home is the directory the launch environment names as HOME — the operator's own
	// account directory, exactly as ADR-0096 § 2.1 says it must be. It is carried here
	// because ADR-0097 § 2 puts a turn's visuals credential under whatever the agent's
	// HOME is, and for this arm that is not a directory the product owns.
	Home string
	// HomeDir is the worker-owned meta home under the conversation's layout — NOT the
	// HOME the launch environment names, which is the operator's own account directory.
	// The two differ for a reason ADR-0096 § 2.1 states and § 2.3 enforces: the child
	// needs its real login directories, so nothing may be seeded into them, and a
	// folder turn therefore has no worker-owned HOME at all. What this field is for is
	// everything the arm owns and nobody else's: the scratch the recorder points its
	// configuration at, the removal the session release performs, and — under ADR-0097
	// § 2's exception for this mode — the credential file a visuals-enabled turn writes.
	HomeDir string
	// Env is the launch environment the plan was built with, kept so a turn that adds
	// an entry after preparation (ADR-0097's visuals env, named at mint time because
	// the mint needs the launch HOME to place the file) can extend the one plan the
	// session will launch with rather than build a second one.
	Env []string
}

// AgentHome is the directory ADR-0097 § 2's credential file belongs under, and it is the
// field's whole reason to exist: ADR-0096 § 2.1 names the meta home rather than the real
// one, because the child's HOME is the operator's own account directory and a file the
// worker writes there is a file in someone's account. The visuals tool's contract is that
// the CLI discovers its token under the HOME the process actually has, so the file goes
// where the env points and the worker removes it again — the one exception § 2.1 allows,
// the same one the sandboxless `os_user` git arm already makes.
func (f *LocalFolderRun) AgentHome() string { return f.Home }

// appendAgentEnv extends the launch environment the way Unit.appendAgentEnv does, and it
// is only sound before the session launches: after session/new the environment is fixed
// for the process's life, which is why the visuals credential is minted at launch and
// rewritten in place on a reused turn rather than added to a running one.
func (f *LocalFolderRun) appendAgentEnv(env []string) {
	f.Env = append(f.Env, env...)
	f.Plan.Env = f.Env
}

// LocalFolderRequest is one in-place folder turn's preparation input. A request rather
// than a positional list because the next arm of this (a folder turn whose profile pins
// a model, or one that takes project secrets) extends the struct instead of rewriting
// the signature.
type LocalFolderRequest struct {
	ConversationID string
	TurnID         string
	LauncherID     string
	// Path is the claim's stored real path, before this call re-resolves it.
	Path string
	// VCS is the row's recorded version control, "git" or "none". It decides whether
	// the recorder may run a git command at all.
	VCS string
	// Model is the pinned model from the profile revision, resolved by the caller
	// (which owns the profile read) and carried onto the launch context.
	Model    string
	Guard    LocalFolderGuard
	ExtraEnv []string
}

// osUserExecutionPolicyNoticeFolder is the sentence an in-place folder turn journals as
// its execution-policy notice. The generic os_user line promises "everything your
// account can"; for a folder chat the sharper truth is where the edits land, and
// ADR-0096 § 3.4 makes the path part of the note rather than a detail the reader
// infers. The UI reads the path back out of this line
// (ui/src/components/conversation/ExecutionPolicyNote.tsx), so the wording is a
// contract between these two files, tested on both sides.
const osUserExecutionPolicyNoticeFolder = "Runs as your OS user — no sandbox. Edits go straight into %s."

// PrepareLocalFolder arms one in-place folder turn. It is a method on UnitService rather
// than a free function because it needs three facts that service already holds and
// nothing more: the operator's home (armed only on the local profile, ADR-0096 § 2.1),
// the workspaces root (which holds the agent's scratch), and the launcher's
// credential-environment rules (so a folder chat reaches the same harness login a git
// chat does, through the same channel).
//
// What it does not do: claim a workspaces row, create a worktree, mirror, clone, copy,
// materialize a secret into the folder, run a write subcommand, or take a checkpoint.
// TestLocalFolderPrepareRunsNoWriteCommand walks the recorder's argv to prove the last
// of those, and TestPrepareLocalFolderClaimsNothing the first.
func (s *UnitService) PrepareLocalFolder(ctx context.Context, req LocalFolderRequest) (*LocalFolderRun, error) {
	if s == nil {
		return nil, fmt.Errorf("worker: an in-place folder turn needs a unit service: %w", ErrNoLocalWorkerForFolder)
	}
	if s.LocalOsUserHome == "" {
		return nil, fmt.Errorf("worker: this turn runs os_user but no OS user home is armed, so there is no "+
			"OS user to run as: %w", ErrNoLocalWorkerForFolder)
	}
	if s.Workspaces == nil || s.Workspaces.WorkspaceRoot == "" {
		return nil, fmt.Errorf("worker: an in-place folder turn needs a workspaces root to hold its scratch tree: %w",
			ErrNoLocalWorkerForFolder)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The guard is built HERE and not handed in, because the two facts it needs —
	// whose home this is, and which tree the worker owns and removes — belong to the
	// service, and a caller that assembled the guard itself could assemble it weakly.
	// What the caller may add (req.Guard.Forbidden) is appended, never substituted.
	guard := LocalFolderGuard{
		OperatorHome: s.LocalOsUserHome,
		Forbidden:    append([]string{s.Workspaces.WorkspaceRoot}, req.Guard.Forbidden...),
	}
	if err := guard.merge(req.Guard); err != nil {
		return nil, err
	}
	dir, err := ResolveLocalFolder(guard, req.Path)
	if err != nil {
		return nil, err
	}
	launcher, ok := acp.LookupLauncher(req.LauncherID)
	if !ok {
		return nil, fmt.Errorf("worker: launcher %q is not in the registry: the folder turn cannot be launched "+
			"with an agent this build does not know", req.LauncherID)
	}
	layout, err := wsgit.LayoutOf(s.Workspaces.WorkspaceRoot, "conversation", req.ConversationID)
	if err != nil {
		return nil, fmt.Errorf("worker: name the in-place turn's scratch tree: %w", err)
	}
	for _, d := range []string{layout.Scratch, layout.Home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("worker: create the in-place turn's %s tree: %w", filepath.Base(d), err)
		}
	}
	env, err := s.folderLaunchEnv(ctx, launcher, req, layout.Scratch, dir)
	if err != nil {
		return nil, err
	}
	run := &LocalFolderRun{
		Dir:                   dir,
		Scratch:               layout.Scratch,
		Home:                  s.LocalOsUserHome,
		HomeDir:               layout.Home,
		Env:                   env,
		Launcher:              launcher,
		Model:                 req.Model,
		VCS:                   req.VCS,
		ExecutionPolicyNotice: fmt.Sprintf(osUserExecutionPolicyNoticeFolder, dir),
		Plan: acp.LaunchPlan{
			Path: launcher.Executable,
			Args: append([]string{}, launcher.Args...),
			Env:  env,
			Dir:  dir,
			// The field that makes the plan honest: this child runs with no
			// boundary. RunProfile stays empty for the same reason unit.go's
			// unsandboxed arm leaves it empty — the registry's
			// `--run-profile agent-turn` never applied, and naming one would
			// assert a guarantee no probe made (ADR-0096 § 2.1).
			Unsandboxed: acp.UnsandboxedOsUser,
		},
	}
	run.Start = readFolderState(ctx, s.folderGitRunner(layout.Scratch), dir, req.VCS)
	return run, nil
}

// merge keeps the guard's own floor: whatever a caller adds can only widen the
// refused set, never remove the operator's home or the worker's workspace root from
// it. A method rather than a field-copy so the rule has one place to live.
func (g *LocalFolderGuard) merge(extra LocalFolderGuard) error {
	if extra.OperatorHome != "" && extra.OperatorHome != g.OperatorHome {
		return fmt.Errorf("%w: the caller named operator home %q and the worker names %q: an in-place turn "+
			"runs as one OS user, and which one is not a per-request choice",
			ErrLocalFolderUnusable, extra.OperatorHome, g.OperatorHome)
	}
	if extra.Forbidden != nil {
		g.Forbidden = append(g.Forbidden, extra.Forbidden...)
	}
	return nil
}

// resolveLocalFolderFor re-runs the folder guard for a session that is already live.
// It reads the guard's two facts off the service rather than off the run, for the same
// reason PrepareLocalFolder does: a run that carried its own guard could carry a
// weaker one.
func (s *UnitService) resolveLocalFolderFor(c Claim, stored string) (string, error) {
	guard := LocalFolderGuard{OperatorHome: s.LocalOsUserHome}
	if s.Workspaces != nil {
		guard.Forbidden = []string{s.Workspaces.WorkspaceRoot}
	}
	return ResolveLocalFolder(guard, stored)
}

// folderLaunchEnv builds an in-place turn's launch environment. The shape is unit.go's
// unsandboxed os_user arm reused rather than reimagined: HOME is the operator's own
// directory (the real ~/.claude login ADR-0096 § 2.1 accepts as the price of the mode),
// TMPDIR is the worker's scratch tree and never the folder, the launcher's credential
// variables come from the registry and from nowhere else, and the environment is built
// from zero rather than inherited, so the control plane's own variables stay invisible
// to a child that already has the run.
func (s *UnitService) folderLaunchEnv(ctx context.Context, launcher acp.Launcher, req LocalFolderRequest, scratch, dir string) ([]string, error) {
	auth, err := s.credentialEnv(launcher)
	if err != nil {
		return nil, err
	}
	// ADR-0040/ADR-0059's credential channel, same as unit.go's unsandboxed
	// `os_user` arm (Verify → plainPlanWithEnv): the launcher's per-turn OAuth
	// token and API key are read from the operator's files at launch and joined
	// to the CHILD'S environment after LaunchEnv, never argv, never the
	// agent-home models.json (which references the key by $-interpolation only).
	// Without this the folder arm launches pi with no OPENAI_API_KEY at all and
	// the adapter refuses session/new as "not signed in" — the failure ADR-0096
	// verification item 2 hit on the first real run.
	tokenKV, err := launcher.OAuthTokenKV()
	if err != nil {
		return nil, err
	}
	apiKeyKV, err := launcher.ApiKeyKV()
	if err != nil {
		return nil, err
	}
	extra := append([]string{}, req.ExtraEnv...)
	extra = append(extra, "COMMUNICATION_CONVERSATION_ID="+req.ConversationID)
	if req.TurnID != "" {
		extra = append(extra, egressTurnMarker(req.TurnID))
	}
	// Deliberately no COMMUNICATION_WORKSPACE_ID: an in-place turn has no workspace
	// row, and a variable naming one would identify a record that does not exist.
	env, err := acp.LaunchEnv(acp.EnvRequest{
		Home:    scratch,
		Scratch: scratch,
		// The operator's home, exactly as unit.go's unsandboxed arm passes it: this is
		// the value that makes "runs as your OS user" mean the account's own ~/.claude
		// rather than a seeded imitation of it.
		LocalHome: s.LocalOsUserHome,
		// With no sandbox there is no `env HOME=…` hop to own HOME, so the
		// environment names it (acp.LaunchEnv's rule; C-H1).
		OmitHome:    false,
		GitIdentity: acp.GitIdentityEnv{},
		Auth:        auth,
		Extra:       extra,
	})
	if err != nil {
		return nil, err
	}
	if tokenKV != "" {
		env = append(env, tokenKV)
	}
	if apiKeyKV != "" {
		env = append(env, apiKeyKV)
	}
	return env, nil
}

// readFolderState records a folder and never fails a turn with it. A turn whose state
// cannot be read still runs; what it must not do is journal nothing, because a
// transcript with no workspace line reads as "there was nothing here" rather than as
// "this worker could not look".
func readFolderState(ctx context.Context, run GitRunner, dir, vcs string) LocalFolderState {
	st, err := RecordLocalFolderState(ctx, run, dir, vcs)
	if err != nil {
		if st.Path == "" {
			st.Path = dir
		}
		if st.Unreadable == "" {
			st.Unreadable = err.Error()
		}
	}
	return st
}

// RemoveLocalFolderScratch deletes the scratch tree an in-place turn created. It is the
// only removal a folder turn performs, it is always under the worker's own workspaces
// root, and it is never the bound folder. The release-time RemoveAll that guards a git
// workspace's dirty tree has nothing to guard here, because nothing was built.
func RemoveLocalFolderScratch(workspaceRoot, conversationID string) error {
	layout, err := wsgit.LayoutOf(workspaceRoot, "conversation", conversationID)
	if err != nil {
		return err
	}
	// The two trees this arm created and this arm owns. `work` is named by the UNIT
	// arm's checkout and `meta` by its branch bookkeeping, and the layout is scoped to
	// the conversation rather than to the arm — so removing the root here would delete
	// the checkout of a chat that was a git workspace until the scope move that closed
	// this folder session, uncommitted work included.
	var errs []error
	for _, d := range []string{layout.Scratch, layout.Home} {
		if err := os.RemoveAll(d); err != nil {
			errs = append(errs, fmt.Errorf("release the in-place turn's %s tree: %w", filepath.Base(d), err))
		}
	}
	return errors.Join(errs...)
}

// folderGitRunner returns the seam an in-place turn records its folder with: the
// service's FolderGit when one is armed (a test, or a worker running a git binary that
// is not the ambient one) and the read-only production runner otherwise. A nil field
// means "use the default", never "read nothing".
func (s *UnitService) folderGitRunner(scratch string) GitRunner {
	if s.FolderGit != nil {
		return s.FolderGit
	}
	return newFolderGitRunner(scratch)
}

// ---------------------------------------------------------------- loop arm

// errFolderReadOnly refuses ADR-0072 § 12's read-only mount on a bound folder. The
// mount is a sandbox grant and a bound folder has no sandbox over it, so the promise
// the asking chat was answered with could not be kept; refusing is the only honest
// answer, and it is the same shape as the § 12 refusal for a launcher with no
// prompting mode — the turn fails with a sentence rather than running with a weaker
// guarantee than the one it stated.
type errFolderReadOnly struct {
	conversation string
	folder       string
}

func (e errFolderReadOnly) Error() string {
	return "worker: this chat is answering another chat's mail, and its workspace is a bound local folder (" +
		e.folder + "): the read-only ADR-0072 § 12 promises is a sandbox mount, and ADR-0096 § 3 puts no sandbox " +
		"over a directory the operator owns, so the turn is refused rather than answered read-write; conversation " +
		e.conversation + " runs no turn"
}

// errFolderNeedsOsUser refuses a folder turn whose claim is not the pair the bind
// required. Reaching it means a row written by hand, a restored database, or a guard
// that stopped being true after the bind; the turn loop is the last place that can say
// so before a directory is opened.
type errFolderNeedsOsUser struct {
	conversation string
	worker       string
	mode         string
}

func (e errFolderNeedsOsUser) Error() string {
	return "worker: this claim binds a local folder and does not run os_user on this installation's local worker " +
		"(mode " + e.mode + ", worker local " + fmt.Sprintf("%t", e.worker != "") + "): ADR-0096 § 3 admits a folder " +
		"turn only as the pair, so the directory is not opened; conversation " + e.conversation + " runs no turn"
}

// localFolderFor is the turn loop's reading of ADR-0096 § 3: the claim's folder facts
// decide the workspace arm, and every refusal happens before a path is resolved, a
// directory is opened or a launcher is looked up. It returns nil for a turn with no
// bound folder, which is every turn that existed before ADR-0096 and every turn on a
// team deployment.
//
// The order is deliberate. The mode check comes first because a folder turn that is not
// an os_user one is a broken pair and there is nothing to learn from the directory; the
// read-only check is the caller's (it needs the mail link's answer, which this method
// must not read a second time); the resolution comes last because it is the first
// operation with a side effect — it opens the directory to prove it is readable.
func (l *TurnLoop) localFolderFor(ctx context.Context, c Claim) (*LocalFolderRun, error) {
	if c.LocalFolderPath == "" {
		// A project that binds folders may not be chatted whole-project: an
		// in-place directory cannot be one workspace among several, and a
		// preparation that silently left it out would be a transcript running
		// against part of the project while the chat can see all of it
		// (ADR-0067's subject). A chat bound to one repository is a different
		// sentence — the binding is the scope — so the refusal is only for the
		// unbound whole-project read.
		if c.ProjectFolderCount > 0 && c.RepositoryID == "" {
			return nil, fmt.Errorf(
				"worker: project %q binds %d local folder(s) and this turn is bound to none of them: a folder is "+
					"chatted by binding the chat to it, in place (ADR-0096 § 3), and a whole-project workspace "+
					"cannot hold one", c.ProjectID, c.ProjectFolderCount)
		}
		return nil, nil
	}
	// Two refusals with two different reasons, because the transcript has to say which
	// half of the pair the claim lost: a folder turn on a shared worker is the claim
	// guard having failed (ADR-0096 § 2.4), and a folder turn on a profile that is not
	// os_user is a bind that should never have been written (§ 3).
	if c.PermissionMode != "os_user" {
		return nil, errFolderNeedsOsUser{conversation: c.ConversationID, worker: c.WorkerID, mode: c.PermissionMode}
	}
	if !c.WorkerLocal {
		return nil, errOsUserOffLocalWorker{launcher: c.LauncherID}
	}
	if l.units == nil {
		// The same refusal the ordinary os_user arm gives further down, reached here
		// because the folder arm never gets that far: no unit service means no
		// operator home and no scratch root, which are the two facts a folder launch
		// cannot be built without.
		return nil, errOsUserWithoutLocalWorker{launcher: c.LauncherID}
	}
	axes, err := l.units.profileName(ctx, c)
	if err != nil {
		return nil, err
	}
	// The orchestrator's extras only; a folder turn is never an orchestrator turn
	// (refuseOsUserAsOrchestrator refuses that pair one block earlier), so this is
	// empty here today and stays the one call that would add it if it ever were.
	// The orchestrator's extras only; a folder turn is never an orchestrator turn
	// (refuseOsUserAsOrchestrator refuses that pair one block earlier), so this is
	// empty here today and stays the one call that would add it if it ever were.
	extra, _, err := l.orchestratorUnitExtras(c)
	if err != nil {
		return nil, err
	}
	run, err := l.units.PrepareLocalFolder(ctx, LocalFolderRequest{
		ConversationID: c.ConversationID,
		TurnID:         c.TurnID,
		LauncherID:     c.LauncherID,
		Path:           c.LocalFolderPath,
		VCS:            c.LocalVCS,
		Model:          axes.Model,
		ExtraEnv:       extra,
	})
	if err != nil {
		return nil, err
	}
	// Remembered at once, so a turn that fails after this point still gets its
	// end-of-turn record: the forget hook is what captureAndRelease reads, and a
	// run that was never remembered would leave the turn silent about the directory
	// it was refused in.
	l.rememberFolder(c.ConversationID, folderRecordFromRun(run))
	return run, nil
}

// refuseFolderReadOnly is ADR-0072 § 12 meeting ADR-0096 § 3: the read-only answer to a
// mail ask is a sandbox mount, and a bound folder has no sandbox over it. The method is
// on the loop rather than inline in the arm so the rule has one name, one test, and one
// place where a future change could get it wrong — and it reads the CLAIM rather than a
// prepared run, because the refusal has to arrive before the directory is opened: a turn
// that prepared a scratch tree on its way to being refused has done work the answer did
// not need, and a claim that broke § 3's pair as well would have been told about the
// broken pair rather than about the read-only mount it also cannot honour.
func (l *TurnLoop) refuseFolderReadOnly(c Claim, readOnly bool) error {
	if !readOnly || c.LocalFolderPath == "" {
		return nil
	}
	return errFolderReadOnly{conversation: c.ConversationID, folder: c.LocalFolderPath}
}

// folderTurnStart is what a REUSED folder session does at the top of its next turn: it
// re-reads the directory and returns the two lines this turn journals, plus the record
// its own end line will be compared against.
//
// The reading is taken again rather than remembered because a folder session lives
// across turns and the user's directory is theirs to change while nobody is looking; and
// the path is re-resolved rather than trusted because the directory was proved to exist
// when this session launched, which may have been an hour and one `rm -rf` ago. A folder
// that moved or vanished between turns fails the new turn here, before a prompt reaches a
// harness that would answer about a directory that is not there.
//
// Nothing on `f` is written: the launch record is shared with the live session, and the
// previous turn's end hook may still be reading it.
func (l *TurnLoop) folderTurnStart(ctx context.Context, c Claim, f *LocalFolderRun) ([]turnNotice, error) {
	if f == nil {
		return nil, nil
	}
	dir, err := l.units.resolveLocalFolderFor(c, f.Dir)
	if err != nil {
		return nil, err
	}
	rec := &folderTurnRecord{
		dir:        dir,
		vcs:        f.VCS,
		policyLine: fmt.Sprintf(osUserExecutionPolicyNoticeFolder, dir),
		scratch:    f.Scratch,
	}
	rec.start = readFolderState(ctx, l.units.folderGitRunner(f.Scratch), dir, f.VCS)
	l.rememberFolder(c.ConversationID, rec)
	return []turnNotice{
		{kind: events.NoticeKindExecutionPolicy, text: rec.policyLine},
		{kind: events.NoticeKindWorkspace, text: rec.start.Note()},
	}, nil
}

// folderTurnRecord is the state an in-place turn's END record is judged against. It is
// created fresh for every turn and never mutated after it is remembered, which is what
// keeps the loop race-free: the previous turn's end hook runs after the terminal write,
// possibly while the next turn is already being prepared, and a shared mutable run would
// have that hook compare the directory against a reading the new turn overwrote. The
// immutable *LocalFolderRun is the launch; this is the turn.
type folderTurnRecord struct {
	dir        string
	vcs        string
	policyLine string
	// scratch is the worker-owned tree this turn's recorder points git's configuration
	// at. It is carried per turn record rather than read off the live session because
	// the record outlives nothing: it is the pair of readings one turn took, and the
	// session it belongs to may already have been released while this turn's end hook
	// is still running.
	scratch string
	start   LocalFolderState
}

// folderRecordFromRun opens the first turn of a fresh folder session with the reading the
// launch itself took, so a turn that never reused anything is not re-probed for a state
// that is microseconds old.
func folderRecordFromRun(f *LocalFolderRun) *folderTurnRecord {
	return &folderTurnRecord{
		dir: f.Dir, vcs: f.VCS, policyLine: f.ExecutionPolicyNotice,
		scratch: f.Scratch, start: f.Start,
	}
}

// rememberFolder and forgetFolder mirror the unit hooks: the live map holds the turn's
// record so the turn-end hook can say what the directory looks like after the agent's
// last write, compared against what this same turn found when it started.
func (l *TurnLoop) rememberFolder(conversationID string, rec *folderTurnRecord) {
	if rec == nil {
		return
	}
	l.mu.Lock()
	if l.liveFolders == nil {
		l.liveFolders = map[string]*folderTurnRecord{}
	}
	l.liveFolders[conversationID] = rec
	l.mu.Unlock()
}

func (l *TurnLoop) forgetFolder(conversationID string) *folderTurnRecord {
	l.mu.Lock()
	rec := l.liveFolders[conversationID]
	if rec != nil {
		delete(l.liveFolders, conversationID)
	}
	l.mu.Unlock()
	return rec
}

// folderTurnEnd journals what the bound directory looks like after the turn and leaves
// it exactly there. This is the second half of ADR-0096 § 3.4's record and the last
// thing a folder turn does to the user's files: no commit, no stash, no reset, no
// clean, no capture and no removal. The comparison against the turn-start record is
// what makes the line about the turn rather than about the machine, and it is computed
// from the two records only — the product never writes either of them into the
// directory.
//
// It returns the turn's changed paths — the dirty-state delta the two records show
// (folderDirtyDelta) — so the caller can feed ADR-0097 § 4's staleness flip from the
// reading this function already took, and nothing re-opens the directory for a second
// opinion.
func (l *TurnLoop) folderTurnEnd(ctx context.Context, c Claim, rec *folderTurnRecord) []string {
	if rec == nil {
		return nil
	}
	end := readFolderState(ctx, l.units.folderGitRunner(rec.scratch), rec.dir, rec.vcs)
	text := end.Note()
	if changed := folderStateDelta(rec.start, end); changed != "" {
		text = text + "; " + changed
	}
	if err := l.store.WorkspaceEvent(ctx, c, TurnEvent{
		Type:      events.TypeConversationNotice,
		ActorKind: events.ActorKindWorker,
		ActorID:   c.WorkerID,
		Payload:   events.NoticePayload{Kind: events.NoticeKindWorkspace, Text: text},
	}); err != nil {
		l.log.Warn("the in-place folder's end-of-turn record could not be journalled",
			slog.String("turn_id", c.TurnID), slog.String("error", err.Error()))
	}
	changed := folderDirtyDelta(rec.start, end)
	l.markTurnStale(ctx, c, changed)
	return changed
}

// folderDirtyDelta names the paths whose dirty state moved between the turn's two
// readings: newly dirty (the agent created, edited or deleted them — a deleted tracked
// file is dirty with status D) and no-longer-dirty (the turn committed, reverted or
// removed what the operator had left). It is the honest changed set for ADR-0097 § 4
// from two status readings, and its limits are stated rather than hidden: a path that
// was dirty at both readings may have been edited again and is invisible to a delta
// of names, a rename reaches the record as its new path alone (the recorder consumes
// the old side exactly as ADR-0096 § 3.4 requires), and both readings carry at most
// LocalFolderMaxDirtyPaths names, so a directory dirtier than the cap flips less than
// it moved. Every one of those costs a stale mark, never a false one — the flag is
// advisory and under-claiming is its safe direction (an unreadable reading returns
// nothing at all).
func folderDirtyDelta(start, end LocalFolderState) []string {
	if start.Unreadable != "" || end.Unreadable != "" {
		return nil
	}
	wasDirty := make(map[string]bool, len(start.Dirty))
	for _, p := range start.Dirty {
		wasDirty[p] = true
	}
	isDirty := make(map[string]bool, len(end.Dirty))
	for _, p := range end.Dirty {
		isDirty[p] = true
	}
	var out []string
	for _, p := range end.Dirty {
		if !wasDirty[p] {
			out = append(out, p)
		}
	}
	for _, p := range start.Dirty {
		if !isDirty[p] {
			out = append(out, p)
		}
	}
	return out
}

// folderStateDelta says, in as few words as the truth allows, what differs between the
// two records this turn took. An empty answer means the directory holds the state it
// held when the turn started, which is worth saying too: "the agent changed nothing
// visible here" is a fact a reader would otherwise have to infer from silence.
func folderStateDelta(start, end LocalFolderState) string {
	if start.Unreadable != "" || end.Unreadable != "" {
		return "" // one side is unknown; a comparison would be an invention
	}
	if start.Repo != end.Repo {
		return "the directory's version-control state changed underneath the turn"
	}
	if start.Head != end.Head {
		return fmt.Sprintf("HEAD moved during the turn (%s → %s)", short(start.Head), short(end.Head))
	}
	if len(start.Dirty) == len(end.Dirty) && samePaths(start.Dirty, end.Dirty) {
		return "unchanged during the turn"
	}
	// The sentence is about the TURN, so it goes in both directions: a person who ran
	// `rm -rf target` at the start of a build turn and reads "0 path(s) dirty now that
	// were not at turn start" is told nothing about what their directory lost, and the
	// whole point of comparing the two records is that this line describes what the
	// agent did rather than what the machine happens to hold.
	added, removed := addedPaths(start.Dirty, end.Dirty), addedPaths(end.Dirty, start.Dirty)
	switch {
	case removed == 0:
		return fmt.Sprintf("%d path(s) dirty now that were not at turn start", added)
	case added == 0:
		return fmt.Sprintf("%d path(s) that were dirty at turn start are not dirty now", removed)
	default:
		return fmt.Sprintf("%d path(s) dirty now that were not at turn start, %d that were dirty at start are not now",
			added, removed)
	}
}

func samePaths(a, b []string) bool {
	for i := range a {
		if i >= len(b) || a[i] != b[i] {
			return false
		}
	}
	return true
}

func addedPaths(before, after []string) int {
	seen := make(map[string]bool, len(before))
	for _, p := range before {
		seen[p] = true
	}
	n := 0
	for _, p := range after {
		if !seen[p] {
			n++
		}
	}
	return n
}
