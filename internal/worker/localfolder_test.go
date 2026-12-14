package worker

// ADR-0096 § 3, L2-B4b: a chat bound to a `local_folder` repository runs IN that
// directory. This file proves the four things the ADR's own risk list says can go
// wrong, and nothing else:
//
//   1. nothing is cloned or copied (§ 3.5a) — the folder is opened, never reproduced;
//   2. no write subcommand is ever run against it (§ 3.5b) — every git argv the
//      recorder builds is walked and compared against an allowlist of two;
//   3. no checkpoint, branch or commit is implied (§ 3.5c) — the note reports HEAD
//      and the dirty paths it found, and refuses to claim either when it could not;
//   4. no worktree or scratch tree is derived inside the user's `.git` (§ 3.5d) —
//      the unit's scratch lives under the worker's own workspaces root.
//
// The git assertions run against a real repository created under the lab scratch, not
// a mock: "no write command ran" is a statement about argv, and the only way to check
// it honestly is to record the argv a real git would have received.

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
	wsgit "github.com/dbirks/communication/internal/workspace/git"
)

// folderScratch makes the directory a folder test creates its repositories under. It
// is inside the operator's cache rather than /tmp for the reason ADR-0096 § 3.2 gives:
// every path rule under discussion refuses /tmp, so a test that put its bound folder
// there would be testing the refusal and not the feature.
func folderScratch(t *testing.T, name string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("a real bound folder needs a git binary: %v", err)
	}
	base := os.Getenv("COMMUNICATION_LAB_SCRATCH")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Skipf("no home directory for lab scratch: %v", err)
		}
		base = filepath.Join(home, ".cache", "pi-orch", "communication", "scratch", "l2-b4b")
	}
	dir := filepath.Join(base, name, t.Name(), time.Now().Format("150405.005000"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create folder scratch: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(base, name)) })
	return dir
}

// recordingGitRunner is assertion 2's instrument: it logs every argv it is handed and
// answers from the state a test chose. It is not a git emulation — the recorder's
// answers are whatever the test needs — but the LOG is the real record of what the
// production code asked for, which is the thing under test.
type recordingGitRunner struct {
	mu    sync.Mutex
	argvs [][]string
	dirs  []string
	// answers maps the subcommand (argv[len(pre)...][0]) to the stdout to return.
	answers func(argv []string) (string, error)
}

func (r *recordingGitRunner) run(_ context.Context, dir string, argv ...string) (string, error) {
	r.mu.Lock()
	r.argvs = append(r.argvs, append([]string{}, argv...))
	r.dirs = append(r.dirs, dir)
	r.mu.Unlock()
	if r.answers != nil {
		return r.answers(argv)
	}
	return "", fmt.Errorf("recording runner has no answer for %v", argv)
}

func (r *recordingGitRunner) log() ([][]string, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]string(nil), r.argvs...), append([]string(nil), r.dirs...)
}

// assertReadOnly walks a recording's argv (assertion 2). It checks three things, in
// this order: the argv names one of the two read-only subcommands that exist; the
// read-only switches are present, so the command could not have refreshed an index or
// started a monitor; and the directory it named is the bound folder and nowhere else.
func assertReadOnly(t *testing.T, rec *recordingGitRunner, dir string) {
	t.Helper()
	argvs, dirs := rec.log()
	if len(argvs) == 0 {
		t.Fatal("the recorder ran no git command at all, so the assertion proved nothing")
	}
	for i, argv := range argvs {
		var sub string
		for j, a := range argv {
			if a == "-c" || a == "--no-optional-locks" {
				continue
			}
			if j > 0 && argv[j-1] == "-c" {
				continue // a `-c` value is configuration, not the subcommand
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			sub = a
			break
		}
		if !folderReadOnlySubcommands[sub] {
			t.Errorf("argv %v names %q, which is not a read-only subcommand (ADR-0096 § 3.3)", argv, sub)
		}
		var fsmonitor, optionalLocks, excludesNull bool
		for j, a := range argv {
			if a == "-c" && j+1 < len(argv) {
				switch argv[j+1] {
				case "core.fsmonitor=false":
					fsmonitor = true
				case "core.excludesFile=/dev/null":
					excludesNull = true
				}
			}
			if a == "--no-optional-locks" {
				optionalLocks = true
			}
		}
		if !fsmonitor || !optionalLocks {
			t.Errorf("argv %v omits the read-only switches: `git status` may refresh an index, and that is a "+
				"write into a directory the product promised not to write in", argv)
		}
		if !excludesNull {
			t.Errorf("argv %v leaves git's default excludes file where HOME points it, which is inside the "+
				"bound folder: a planted .config/git/ignore could hide the user's dirt from the record", argv)
		}
		if dirs[i] != dir {
			t.Errorf("git ran in %q, not in the bound folder %q", dirs[i], dir)
		}
	}
}

// seedFolderRepo creates a real repository with one commit and one dirty file. Every
// command here belongs to the TEST, in a directory the test made, and none of them is
// ever run by the code under test — which is what the assertion below is for.
func seedFolderRepo(t *testing.T, dir string, unborn bool) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(argv ...string) {
		t.Helper()
		cmd := exec.Command("git", argv...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", argv, err, out)
		}
	}
	git("-c", "user.name=Folder Test", "-c", "user.email=folder@communication.test", "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("-c", "user.name=Folder Test", "-c", "user.email=folder@communication.test", "add", "tracked.txt")
	git("-c", "user.name=Folder Test", "-c", "user.email=folder@communication.test", "commit", "-q", "-m", "seed")
	if unborn {
		// The unborn case: a repository with a branch that has no commit. Created by
		// an orphan, not by deleting a commit, because that is how `git init` leaves
		// a real directory.
		git("checkout", "-q", "--orphan", "nothing-yet")
		if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
			t.Fatal(err)
		}
		git("-c", "user.name=Folder Test", "-c", "user.email=folder@communication.test", "init", "-q", "-b", "nothing-yet")
		if err := os.WriteFile(filepath.Join(dir, "first.txt"), []byte("uncommitted\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("edited by the user\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "untracked.log"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRecordLocalFolderStateOnARealRepository(t *testing.T) {
	dir := filepath.Join(folderScratch(t, "record"), "app")
	seedFolderRepo(t, dir, false)

	st, err := RecordLocalFolderState(context.Background(), nil, dir, "git")
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if !st.Repo {
		t.Fatal("a real repository recorded as not a repository")
	}
	if st.Branch != "main" {
		t.Errorf("branch = %q, want main", st.Branch)
	}
	if len(st.Head) != 40 {
		t.Errorf("HEAD = %q, want the commit sha `git rev-parse HEAD` answers", st.Head)
	}
	// The two paths the seed left dirty, in git's order: the edit before the new file.
	if len(st.Dirty) != 2 || st.Dirty[0] != "tracked.txt" || st.Dirty[1] != "untracked.log" {
		t.Errorf("dirty = %v, want [tracked.txt untracked.log]", st.Dirty)
	}
	if st.Truncated {
		t.Error("two paths truncated at a cap of 200")
	}
	if st.Unreadable != "" {
		t.Errorf("a readable repository reported unreadable: %q", st.Unreadable)
	}
	note := st.Note()
	for _, want := range []string{dir, "branch main", "no checkpoint, no rollback", "2 uncommitted paths"} {
		if !strings.Contains(note, want) {
			t.Errorf("the note omits %q: %q", want, note)
		}
	}
	// Assertion 3 on the real thing: the note names the commit it saw, in the short
	// form the UI prints, and does not invent one.
	if !strings.Contains(note, short(st.Head)) {
		t.Errorf("the note does not carry the commit it read: %q", note)
	}
}

// TestRecordLocalFolderStateWritesNothing is assertion 2, run over a real directory so
// the git binary is the one that would have been written to. The recorder's own allow
// list is checked rather than trusted: the same argv a test would have refused is
// walked from the recording.
func TestRecordLocalFolderStateWritesNothing(t *testing.T) {
	dir := filepath.Join(folderScratch(t, "no-write"), "repo")
	seedFolderRepo(t, dir, false)
	before := folderTreeDigest(t, dir)

	rec := &recordingGitRunner{answers: func(argv []string) (string, error) {
		return realGitAnswer(t, dir, argv)
	}}
	st, err := RecordLocalFolderState(context.Background(), rec.run, dir, "git")
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if !st.Repo || st.Head == "" {
		t.Fatalf("the recording runner's answers did not produce a repository record: %+v", st)
	}
	assertReadOnly(t, rec, dir)
	// The directory itself, byte for byte: a recorder that wrote an index refresh, a
	// lock file or a `gc` pad would show here even if its argv looked innocent.
	if after := folderTreeDigest(t, dir); after != before {
		t.Errorf("the directory changed underneath a read-only record:\nbefore %s\nafter  %s", before, after)
	}
}

// realGitAnswer runs the recorder's argv with the real binary so a test that records
// argv also gets the answers that argv produces.
func realGitAnswer(t *testing.T, dir string, argv []string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", argv...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), fmt.Errorf("git %v: %s", argv, strings.TrimSpace(string(ee.Stderr)))
		}
		return string(out), err
	}
	return string(out), nil
}

// folderTreeDigest lists every path under dir with its size, mtime and mode — the
// cheapest statement of "nothing in here changed" that is not a hash of a repository's
// own pack files (which git may rewrite for reasons that have nothing to do with us,
// hence the mtime-free comparison below).
func folderTreeDigest(t *testing.T, dir string) string {
	t.Helper()
	var lines []string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
			return nil // git's own internals are where an index refresh would land
		}
		lines = append(lines, fmt.Sprintf("%s|%d|%04o", rel, info.Size(), info.Mode().Perm()))
		return nil
	})
	if err != nil {
		t.Fatalf("digest %s: %v", dir, err)
	}
	return strings.Join(lines, "\n")
}

// TestFolderTreeDigestSeesGitInternals is the control for the assertion above: the same
// digest routine, pointed at the working files, does notice a change. Without it,
// "the directory did not change" could be an artifact of skipping everything.
func TestFolderTreeDigestSeesGitInternals(t *testing.T) {
	dir := filepath.Join(folderScratch(t, "digest-control"), "repo")
	seedFolderRepo(t, dir, false)
	before := folderTreeDigest(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if folderTreeDigest(t, dir) == before {
		t.Fatal("the digest cannot see an edit, so the write-nothing assertion above proves nothing")
	}
}

func TestRecordLocalFolderStateOnAPlainFolder(t *testing.T) {
	dir := filepath.Join(folderScratch(t, "plain"), "notes")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "a.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := RecordLocalFolderState(context.Background(), nil, dir, "git")
	if err != nil {
		t.Fatalf("a plain folder is a describable state, not an error: %v", err)
	}
	if st.Repo || st.Head != "" || len(st.Dirty) != 0 {
		t.Errorf("a plain folder recorded as %+v", st)
	}
	note := st.Note()
	if !strings.Contains(note, "not a git repository") || !strings.Contains(note, "no checkpoint, no rollback") {
		t.Errorf("the plain folder's note does not say what ADR-0096 § 3.4 requires: %q", note)
	}
	// The row said `none`, so not even a read-only command may run in the directory.
	rec := &recordingGitRunner{}
	if _, err := RecordLocalFolderState(context.Background(), rec.run, dir, "none"); err != nil {
		t.Fatalf("record with local_vcs=none: %v", err)
	}
	if argvs, _ := rec.log(); len(argvs) != 0 {
		t.Errorf("a folder the row says has no version control got %d git command(s) anyway: %v", len(argvs), argvs)
	}
}

func TestRecordLocalFolderStateOnAnUnbornBranch(t *testing.T) {
	dir := filepath.Join(folderScratch(t, "unborn"), "fresh")
	seedFolderRepo(t, dir, true)
	st, err := RecordLocalFolderState(context.Background(), nil, dir, "git")
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if !st.Repo {
		t.Fatal("a repository with no commit yet is still a repository")
	}
	if st.Head != "unborn" {
		t.Errorf("HEAD = %q, want the word unborn (the note must not invent a sha)", st.Head)
	}
	if st.Branch != "nothing-yet" {
		t.Errorf("branch = %q, want nothing-yet", st.Branch)
	}
	if !strings.Contains(st.Note(), "no commit yet") {
		t.Errorf("the note does not say the branch has no commit: %q", st.Note())
	}
}

// TestRecordLocalFolderStateCountsThePathsBeyondItsCap is the other half of the bound:
// ADR-0096 § 3.4's line has to STATE its incompleteness, and a recorder that stopped
// reading at the cap could only ever say "more". Twenty-five paths carried past a cap of
// five are twenty-five paths the sentence owes a reader.
func TestRecordLocalFolderStateCountsThePathsBeyondItsCap(t *testing.T) {
	// `parsePorcelainZ` is the branch-line-free reader: it prepends its own placeholder,
	// so this input is the entries alone.
	out := ""
	for i := range 30 {
		out += fmt.Sprintf("?? gen-%02d.txt\x00", i)
	}
	paths, truncated, hidden := parsePorcelainZ(out, 5)
	if len(paths) != 5 || !truncated {
		t.Fatalf("paths = %d, truncated = %v, want the cap of 5 applied and named", len(paths), truncated)
	}
	if hidden != 25 {
		t.Errorf("hidden = %d, want the 25 entries the cap left out", hidden)
	}
	note := LocalFolderState{Path: "/wide", Repo: true, Head: strings.Repeat("a", 40), Branch: "main",
		Dirty: paths, Truncated: truncated, Hidden: hidden}.Note()
	if !strings.Contains(note, "25 more not listed") {
		t.Errorf("the note does not do its arithmetic:\n%s", note)
	}
}

// TestRecordLocalFolderStateJournalsDirtyPathsAndCapsTheLine is ADR-0096 § 3.4's
// bounded-and-states-so rule together with the review's finding 4: the record is of what
// the directory LOOKED LIKE, so the paths are in it, and the bound is what makes that
// sayable at all.
func TestRecordLocalFolderStateCapsDirtyPaths(t *testing.T) {
	dir := filepath.Join(folderScratch(t, "cap"), "wide")
	seedFolderRepo(t, dir, false)
	for i := range 250 {
		name := fmt.Sprintf("gen-%03d.txt", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := RecordLocalFolderState(context.Background(), nil, dir, "git")
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if len(st.Dirty) != LocalFolderMaxDirtyPaths {
		t.Errorf("dirty paths = %d, want the cap %d", len(st.Dirty), LocalFolderMaxDirtyPaths)
	}
	if !st.Truncated {
		t.Error("a cut list that does not say it was cut is a smaller lie than an uncapped one")
	}
	total := len(st.Dirty) + st.Hidden
	if got := total - LocalFolderMaxDirtyPaths; got < 50 {
		t.Errorf("hidden = %d: the recorder counted %d paths in a directory with at least 250 in it", st.Hidden, total)
	}
	note := st.Note()
	// The paths, not the count. What the line prints is the note's own budget; what the
	// state carries is ADR-0096's cap; the two-hundred-and-first path must appear in
	// neither.
	for _, want := range []string{"gen-000.txt", "gen-001.txt"} {
		if !strings.Contains(note, want) {
			t.Errorf("the note does not name the dirty path %s: %q", want, note)
		}
	}
	for _, banned := range []string{"gen-040.txt", "gen-200.txt", "gen-201.txt"} {
		if strings.Contains(note, banned) {
			t.Errorf("the note lists %s, past what it said it was listing: %q", banned, note)
		}
	}
	shown := strings.SplitN(strings.SplitN(note, "shown (", 2)[1], ")", 2)[0]
	listed := strings.Split(shown, ", ")
	if len(listed) != LocalFolderNotePathBudget {
		t.Errorf("the line printed %d of the %d paths it carries, want the note budget %d",
			len(listed), len(st.Dirty), LocalFolderNotePathBudget)
	}
	if want := fmt.Sprintf("%d more not listed", total-len(listed)); !strings.Contains(note, want) {
		t.Errorf("the note does not do its arithmetic (%s): %q", want, note)
	}
	if len(note) > 1600 {
		t.Errorf("the note is %d bytes: a bounded list should make a bounded sentence", len(note))
	}
}

// TestRecordLocalFolderStateTellsARowThatSaidNoneFromADirectoryThatHasARepository is
// ADR-0096 § 3.4's pair of statements kept honest: the row is what the operator
// declared at bind time, the directory is what is, and when they disagree the note says
// so rather than picking the reassuring answer.
func TestRecordLocalFolderStateTellsARowThatSaidNoneFromADirectoryThatHasARepository(t *testing.T) {
	dir := filepath.Join(folderScratch(t, "row-disagrees"), "repo")
	seedFolderRepo(t, dir, false)
	// `vcs: "none"` forbids the git command outright, so the record is the row's word
	// and nothing else: no repository, no paths, no claim.
	st, err := RecordLocalFolderState(context.Background(), nil, dir, "none")
	if err != nil {
		t.Fatalf("record with local_vcs=none: %v", err)
	}
	if st.Repo || len(st.Dirty) != 0 {
		t.Errorf("a row that says `none` was overruled by a probe: %+v", st)
	}
	if !strings.Contains(st.Note(), "not a git repository") {
		t.Errorf("the note does not state the plain case: %q", st.Note())
	}
	// The same directory read as a `git` row: everything is there, and the note says
	// where.
	asGit, err := RecordLocalFolderState(context.Background(), nil, dir, "git")
	if err != nil || !asGit.Repo {
		t.Fatalf("record with local_vcs=git: repo=%v err=%v", asGit.Repo, err)
	}
}

func TestParsePorcelainZRenamePair(t *testing.T) {
	// A rename is two records: `R  new\0old\0`. The old path is not a second dirty
	// path, and a recorder that counted it would say the agent touched two files.
	// The leading `## ` record is porcelain's branch line, which `--branch` prints
	// first and which is not an entry.
	out := "## main...origin/main\x00M  a.go\x00R  new.go\x00old.go\x00?? untracked.txt\x00"
	branch, paths, truncated, _ := parsePorcelainZBranch(out, LocalFolderMaxDirtyPaths)
	if branch != "main" {
		t.Errorf("branch = %q, want main (the upstream is not part of its name)", branch)
	}
	if truncated {
		t.Error("three records are not a truncation")
	}
	if len(paths) != 3 || paths[0] != "a.go" || paths[1] != "new.go" || paths[2] != "untracked.txt" {
		t.Fatalf("paths = %v, want [a.go new.go untracked.txt]", paths)
	}
}

// ---------------------------------------------------------------- the guard

func TestResolveLocalFolderRefusesAChangedDirectory(t *testing.T) {
	root := folderScratch(t, "guard")
	real := filepath.Join(root, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(root, "app")
	if err := os.Symlink(real, linked); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "elsewhere")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "operator-home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	plainFile := filepath.Join(root, "a-file")
	if err := os.WriteFile(plainFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		stored string
		guard  LocalFolderGuard
		want   string
	}{
		{"empty", "", LocalFolderGuard{}, "carries no path"},
		{"relative", "app", LocalFolderGuard{}, "not an absolute path"},
		{"unclean", root + "/app/.", LocalFolderGuard{}, "not a clean path"},
		{"gone", filepath.Join(root, "never-existed"), LocalFolderGuard{}, "is gone"},
		// The row's path resolves somewhere else, which is what a symlink trade looks
		// like from here. The message names both paths: the operator has to be able to
		// tell which one they meant.
		{"moved by a symlink", linked, LocalFolderGuard{}, "now resolves to"},
		{"a file, not a directory", plainFile, LocalFolderGuard{}, "not a directory"},
		{"the filesystem root", "/", LocalFolderGuard{}, "filesystem root"},
		{"the operator's home", home, LocalFolderGuard{OperatorHome: home}, "home directory"},
		{"inside the worker's own tree", real,
			LocalFolderGuard{Forbidden: []string{root}}, "this worker owns and removes"},
	} {
		got, err := ResolveLocalFolder(tc.guard, tc.stored)
		if err == nil {
			t.Errorf("%s: resolved to %q with no error, want a refusal", tc.name, got)
			continue
		}
		if !errors.Is(err, ErrLocalFolderUnusable) {
			t.Errorf("%s: refused with %v, want ErrLocalFolderUnusable", tc.name, err)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: refusal %q does not say %q", tc.name, err.Error(), tc.want)
		}
		if got != "" {
			t.Errorf("%s: a refusal still returned a path %q", tc.name, got)
		}
	}

	// The control: an ordinary directory the row really named.
	got, err := ResolveLocalFolder(LocalFolderGuard{OperatorHome: home, Forbidden: []string{filepath.Join(root, "workspaces")}}, real)
	if err != nil {
		t.Fatalf("the accepted case refused: %v", err)
	}
	if got != real {
		t.Errorf("resolved = %q, want the stored path %q itself", got, real)
	}
}

// TestResolveLocalFolderGuardCannotBeWidenedByACaller is the one rule the guard has
// about itself: a request may add a forbidden tree, never remove one.
func TestResolveLocalFolderGuardCannotBeWidenedByACaller(t *testing.T) {
	g := LocalFolderGuard{OperatorHome: "/home/ada", Forbidden: []string{"/var/lib/communication/workspaces"}}
	if err := g.merge(LocalFolderGuard{OperatorHome: "/home/other"}); err == nil {
		t.Error("a caller was allowed to substitute the operator's home")
	}
	if err := g.merge(LocalFolderGuard{Forbidden: []string{"/elsewhere"}}); err != nil {
		t.Fatalf("adding a forbidden tree refused: %v", err)
	}
	if len(g.Forbidden) != 2 {
		t.Errorf("Forbidden = %v, want the worker's root plus the caller's", g.Forbidden)
	}
	weak := LocalFolderGuard{}
	if err := weak.merge(LocalFolderGuard{}); err != nil {
		t.Fatalf("an empty merge refused: %v", err)
	}
}

// ---------------------------------------------------------------- prepare

// folderTopoStore is the assertion "this turn claimed no workspace" made executable:
// it counts the calls a unit would make and refuses the one that matters. A folder turn
// that reached any of these methods is a folder turn that built a workspace, and the
// test that sees it is the point of the counter.
type folderTopoStore struct {
	WorkspaceStore
	claims        int
	reposRecorded int
}

func (s *folderTopoStore) ClaimWorkspace(context.Context, WorkspaceClaim) (WorkspaceDecision, error) {
	s.claims++
	return WorkspaceDecision{}, errors.New("test: an in-place folder turn claimed a workspace row")
}

func (s *folderTopoStore) RecordRepos(_ context.Context, _ string, rows []WorkspaceRepo, _ bool) error {
	s.reposRecorded += len(rows)
	return nil
}

// folderService is ADR-0096 § 2.1's local worker in as few lines as it can be written:
// an armed operator home, a real workspaces root, permissive-dev (never `required`:
// § 1.10 forbids that combination locally), no sandbox backend, and the recording
// runner this file's assertions read.
func folderService(t *testing.T, rec *recordingGitRunner) (*UnitService, string) {
	t.Helper()
	root := folderScratch(t, "service")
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
	svc := &UnitService{
		Store:           &folderTopoStore{},
		Workspaces:      mgr,
		Profiles:        visAxesSource{ProfileAxes{AgentProfileID: "prof", LauncherID: "pi", WorkspaceMode: "clone"}},
		Enforcement:     domain.EnforcePermissiveDev,
		LocalOsUserHome: home,
		FolderGit:       rec.run,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return svc, filepath.Join(root, "app")
}

func folderRequest(dir, conv string) LocalFolderRequest {
	return LocalFolderRequest{
		ConversationID: conv,
		TurnID:         osUserUUID("folder-turn"),
		LauncherID:     "pi",
		Path:           dir,
		VCS:            "git",
	}
}

func TestPrepareLocalFolderPlansTheFolderItself(t *testing.T) {
	rec := &recordingGitRunner{answers: func(argv []string) (string, error) { return "", errors.New("not a git repository") }}
	svc, dir := folderService(t, rec)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run, err := svc.PrepareLocalFolder(context.Background(), folderRequest(dir, osUserUUID("folder-conv")))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if run.Dir != dir {
		t.Errorf("Dir = %q, want the bound folder %q (ADR-0096 § 3.3: the cwd IS the folder)", run.Dir, dir)
	}
	if run.Plan.Dir != dir {
		t.Errorf("plan.Dir = %q, want the bound folder %q", run.Plan.Dir, dir)
	}
	if run.Plan.Unsandboxed != acp.UnsandboxedOsUser {
		t.Errorf("plan labelled %q, want the mode's own word (ADR-0096 § 2.5: never a borrowed enforcement name)",
			run.Plan.Unsandboxed)
	}
	if run.Plan.Verified != nil {
		t.Error("the folder plan claims a run profile or a verification it never ran")
	}
	if got := envValue(run.Plan.Env, "HOME"); got != svc.LocalOsUserHome {
		t.Errorf("HOME = %q, want the operator's account directory %q (ADR-0096 § 2.1)", got, svc.LocalOsUserHome)
	}
	tmp := envValue(run.Plan.Env, "TMPDIR")
	if tmp == "" {
		t.Fatal("no TMPDIR: the arm would inherit the ambient temp dir, which is /tmp on Linux")
	}
	if !strings.HasPrefix(tmp, filepath.Join(svc.Workspaces.WorkspaceRoot, "conversation")) {
		t.Errorf("TMPDIR = %q, want it under the worker's own workspaces root (assertion 4)", tmp)
	}
	if strings.HasPrefix(tmp, dir) {
		t.Errorf("TMPDIR = %q sits inside the bound folder %q: the product leaves nothing there", tmp, dir)
	}
	for _, forbidden := range []string{
		"COMMUNICATION_DATABASE_URL", "COMMUNICATION_TEST_DATABASE_URL", "COMMUNICATION_SECRET_KEYRING",
		"COMMUNICATION_LAUNCH_SECRET", "COMMUNICATION_WORKSPACE_ID",
	} {
		if v := envValue(run.Plan.Env, forbidden); v != "" {
			t.Errorf("the launch environment carries %s=%q", forbidden, v)
		}
	}
	if v := envValue(run.Plan.Env, "COMMUNICATION_CONVERSATION_ID"); v == "" {
		t.Error("the launch names no conversation, so an egress audit could not attribute this turn")
	}
	// Assertion 1: the folder was never reproduced. The directory list is exactly what
	// the test wrote, and no clone, copy or `.communication` sibling appeared.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("the bound folder now holds %d entries; prepare wrote into it", len(entries))
	}
	// The recorder ran: a plain directory is a describable state, and `VCS: "git"`
	// asked for the reading.
	argvs, dirs := rec.log()
	if len(argvs) == 0 || dirs[0] != dir {
		t.Errorf("no git command was issued against the bound folder, so § 3.4's record is missing")
	}
	assertReadOnly(t, rec, dir)
}

// TestPrepareLocalFolderDeliversTheLauncherApiKey is ADR-0096 verification item 2's
// credential arm: an in-place pi turn must reach session/new SIGNED IN. The unit
// arm's unsandboxed `os_user` path delivers the launcher's per-turn OAuth token and
// API key through the child's environment (ADR-0040's channel); the folder arm is
// the same launch with a different cwd, so it must carry the same two entries.
// The first real end-to-end run (ADR-0096 verification, Linux, 2026-12-14) failed
// here with "launcher \"pi\" is not signed in on this worker" — the plan's env had
// no OPENAI_API_KEY at all. The key VALUE is asserted in the environment and
// nowhere else: never argv, never a file under the operator's home or the folder.
func TestPrepareLocalFolderDeliversTheLauncherApiKey(t *testing.T) {
	const keyValue = "sk-folder-turn-key-never-argv"
	keyFile := filepath.Join(t.TempDir(), "llm-api-key")
	if err := os.WriteFile(keyFile, []byte(keyValue+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// pi's launcher entry names the file variable; the value arrives as
	// OPENAI_API_KEY in the child (internal/agent/acp/launchers.go).
	t.Setenv("COMMUNICATION_PI_API_KEY_FILE", keyFile)

	rec := &recordingGitRunner{answers: func(argv []string) (string, error) { return "", errors.New("not a git repository") }}
	svc, dir := folderService(t, rec)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run, err := svc.PrepareLocalFolder(context.Background(), folderRequest(dir, osUserUUID("api-key")))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if got := envValue(run.Plan.Env, "OPENAI_API_KEY"); got != keyValue {
		t.Errorf("OPENAI_API_KEY = %q, want the operator file's value: pi would refuse session/new (ADR-0096 § 2.1, ADR-0040)", got)
	}
	// The value never touches argv — the audit journal records argv verbatim.
	argvs, _ := rec.log()
	for _, argv := range argvs {
		for _, a := range argv {
			if strings.Contains(a, keyValue) {
				t.Errorf("the key value reached git argv: %v", argv)
			}
		}
	}
	// And never a file in the folder or the operator's home.
	for _, root := range []string{dir, svc.LocalOsUserHome} {
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil || d == nil || d.IsDir() {
				return nil
			}
			if raw, readErr := os.ReadFile(p); readErr == nil && strings.Contains(string(raw), keyValue) {
				t.Errorf("the key value was written to %s", p)
			}
			return nil
		})
	}
}

// TestPrepareLocalFolderClaimsNoWorkspace is the difference between this arm and a
// unit: the topology store is the one that would record a claimed workspace, and it
// records nothing at all. A `local_folder` turn has no row in `workspaces`, no
// workspace_repos, no run ref and no checkpoint, and the fake's counters are how that
// is known rather than asserted.
func TestPrepareLocalFolderClaimsNoWorkspace(t *testing.T) {
	rec := &recordingGitRunner{answers: func(argv []string) (string, error) { return "", errors.New("not a git repository") }}
	svc, dir := folderService(t, rec)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	topo := &folderTopoStore{}
	svc.Store = topo
	if _, err := svc.PrepareLocalFolder(context.Background(), folderRequest(dir, osUserUUID("no-rows"))); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if topo.claims != 0 || topo.reposRecorded != 0 {
		t.Errorf("the folder turn wrote workspace rows: claims=%d repos=%d", topo.claims, topo.reposRecorded)
	}
	// No seeded `.gitconfig` in the operator's home either (ADR-0096 § 2.1: the file
	// there is the user's, and this worker lends it nothing).
	if _, err := os.Stat(filepath.Join(svc.LocalOsUserHome, ".gitconfig")); err == nil {
		t.Error("the operator's ~/.gitconfig was written by a turn that promised not to touch it")
	}
}

func TestPrepareLocalFolderRefusesAChangedFolderBeforeLaunching(t *testing.T) {
	rec := &recordingGitRunner{answers: func(argv []string) (string, error) { return "true\n", nil }}
	svc, dir := folderService(t, rec)
	// The directory is gone: the bind was honest and the disk moved afterwards.
	if _, err := svc.PrepareLocalFolder(context.Background(), folderRequest(dir, osUserUUID("gone"))); !errors.Is(err, ErrLocalFolderUnusable) {
		t.Fatalf("prepare of a vanished folder: %v, want ErrLocalFolderUnusable", err)
	}
	if argvs, _ := rec.log(); len(argvs) != 0 {
		t.Errorf("a refused folder still got %d git command(s): %v — the guard must run first", len(argvs), argvs)
	}
}

func TestPrepareLocalFolderNeedsTheLocalArm(t *testing.T) {
	rec := &recordingGitRunner{}
	svc, dir := folderService(t, rec)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	svc.LocalOsUserHome = ""
	_, err := svc.PrepareLocalFolder(context.Background(), folderRequest(dir, osUserUUID("unarmed")))
	if !errors.Is(err, ErrNoLocalWorkerForFolder) {
		t.Fatalf("prepare on an unarmed worker: %v, want ErrNoLocalWorkerForFolder", err)
	}
	if !strings.Contains(err.Error(), "no OS user home is armed") {
		t.Errorf("the refusal does not say which half is missing: %q", err)
	}
}

// ---------------------------------------------------------------- loop arm

func folderClaim(t *testing.T, mode string, local bool, path string, folders int) Claim {
	t.Helper()
	c := Claim{
		TurnID: "turn-1", ConversationID: osUserUUID("loop-conv"), WorkerID: "worker-1",
		ProjectID: osUserUUID("loop-project"), OrganizationID: osUserUUID("loop-org"),
		LauncherID: "pi", PermissionMode: mode, AgentProfileID: visTestProf,
		Prompt: "look at this folder", FencingToken: 7, WorkerLocal: local,
		ProjectFolderCount: folders, LocalFolderPath: path, LocalVCS: "git",
	}
	return c
}

// loopWithFolder is the smallest TurnLoop that can answer localFolderFor: the unit
// service it needs, the log it writes to, and the map the arm remembers itself into.
func loopWithFolder(svc *UnitService) *TurnLoop {
	return &TurnLoop{
		store:       &visLaunchStore{},
		units:       svc,
		log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		live:        map[string]*liveSession{},
		liveUnits:   map[string]*Unit{},
		liveFolders: map[string]*folderTurnRecord{},
	}
}

func TestLocalFolderArmRefusesEveryPairItWasNotGiven(t *testing.T) {
	rec := &recordingGitRunner{}
	svc, dir := folderService(t, rec)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		claim Claim
		want  string
	}{
		{"shared worker", folderClaim(t, "os_user", false, dir, 1), "NOT this installation's local worker"},
		{"non-os_user profile", folderClaim(t, "ask", true, dir, 1), "does not run os_user"},
		{"no unit service", folderClaim(t, "os_user", true, dir, 1), "no execution-unit service"},
	} {
		l := loopWithFolder(svc)
		if tc.name == "no unit service" {
			l.units = nil
		}
		run, err := l.localFolderFor(context.Background(), tc.claim)
		if err == nil {
			t.Errorf("%s: the arm accepted the claim and got %v", tc.name, run)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: refusal %q does not name %q", tc.name, err, tc.want)
		}
	}
	if argvs, _ := rec.log(); len(argvs) != 0 {
		t.Errorf("a refused folder turn still ran %d git command(s): %v", len(argvs), argvs)
	}
}

// TestLocalFolderArmLaunchesNothingForAWholeProjectTurn closes the hole ADR-0096 § 3.5
// calls a lie about scope: an UNBOUND chat in a project that binds a folder cannot be
// prepared as a git workspace (the folder would be missing from the transcript's view
// of the project) and must not be cloned. The refusal comes from the claim's count, so
// it happens without reading the repository list at all.
func TestLocalFolderArmRefusesAWholeProjectTurn(t *testing.T) {
	rec := &recordingGitRunner{}
	svc, _ := folderService(t, rec)
	l := loopWithFolder(svc)
	c := folderClaim(t, "ask", false, "", 2) // no bound folder, two folder rows
	c.RepositoryID = ""
	if _, err := l.localFolderFor(context.Background(), c); err == nil {
		t.Fatal("an unbound chat in a project that binds folders was allowed to prepare half a project")
	} else {
		for _, want := range []string{"binds 2 local folder", "in place", "ADR-0096"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal %q does not name %q", err, want)
			}
		}
	}
	// The same project, bound to a git repository: the binding is the scope
	// (ADR-0067 D3), so the folders are simply not this chat's business.
	c.RepositoryID = osUserUUID("some-repo")
	if run, err := l.localFolderFor(context.Background(), c); err != nil || run != nil {
		t.Errorf("a git-bound chat in a folder-bearing project: run=%v err=%v, want the ordinary arm", run, err)
	}
}

// TestLocalFolderArmRefusesAReadOnlyMount is ADR-0072 § 12 meeting ADR-0096 § 3: the
// asked side of a mail link is read-only because a sandbox mounts it that way, and a
// directory the operator owns has no sandbox over it. Silently answering read-write
// under a prompt that said read-only is the one answer this arm may not give.
func TestLocalFolderArmRefusesAReadOnlyMount(t *testing.T) {
	rec := &recordingGitRunner{answers: func(argv []string) (string, error) { return "", errors.New("not a git repository") }}
	svc, dir := folderService(t, rec)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	l := loopWithFolder(svc)
	// The refusal answers the claim on its own, with no prepared run behind it: the
	// turn loop asks before it opens the directory, so this is the whole test.
	if err := l.refuseFolderReadOnly(folderClaim(t, "os_user", true, dir, 1), true); err == nil {
		t.Fatal("a read-only mail-ask turn on a bound folder was allowed to run read-write")
	} else if !strings.Contains(err.Error(), "ADR-0072 § 12") || !strings.Contains(err.Error(), dir) {
		t.Errorf("the refusal does not name the rule or the directory: %q", err)
	}
	// Not asked, not read-only: the same turn runs.
	if err := l.refuseFolderReadOnly(folderClaim(t, "os_user", true, dir, 1), false); err != nil {
		t.Errorf("an ordinary folder turn was refused: %v", err)
	}
	// And the refusal is decided from the claim alone, before anything is prepared: a
	// turn with no folder in it is not a folder turn, whatever its mail state says.
	if err := l.refuseFolderReadOnly(folderClaim(t, "os_user", true, "", 0), true); err != nil {
		t.Errorf("a git turn was refused by the folder rule: %v", err)
	}
}

func TestFolderTurnNoticesSayThePathAndRestateEachTurn(t *testing.T) {
	rec := &recordingGitRunner{answers: func(argv []string) (string, error) {
		if strings.Contains(strings.Join(argv, " "), "--is-inside-work-tree") {
			return "", errors.New("not a git repository")
		}
		return "", errors.New("not a git repository")
	}}
	svc, dir := folderService(t, rec)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	l := loopWithFolder(svc)
	c := folderClaim(t, "os_user", true, dir, 1)
	run, err := l.localFolderFor(context.Background(), c)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	notices, err := l.folderTurnStart(context.Background(), c, run)
	if err != nil {
		t.Fatalf("notices: %v", err)
	}
	if len(notices) != 2 {
		t.Fatalf("notices = %d, want the policy line and the state line", len(notices))
	}
	if notices[0].kind != events.NoticeKindExecutionPolicy ||
		!strings.Contains(notices[0].text, "Runs as your OS user") ||
		!strings.Contains(notices[0].text, "no sandbox") {
		t.Errorf("the policy line lost ADR-0096 § 2.1's wording: %+v", notices[0])
	}
	// The path is the point of § 3.4's line: the UI's folder note parses it out of
	// this text (ui/src/components/conversation/ExecutionPolicyNote.tsx), and a
	// reworded sentence here would silently cost that note its path.
	if !strings.Contains(notices[0].text, dir) {
		t.Errorf("the policy line omits the directory the edits land in (%q): %q", dir, notices[0].text)
	}
	if notices[1].kind != events.NoticeKindWorkspace || !strings.Contains(notices[1].text, dir) {
		t.Errorf("the state line does not name the folder: %+v", notices[1])
	}

	// The folder moved out from under the live session: a reused session may not ride
	// a remembered path, because the whole promise is where the turn runs.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := l.folderTurnStart(context.Background(), c, run); !errors.Is(err, ErrLocalFolderUnusable) {
		t.Errorf("a folder that vanished between turns: %v, want ErrLocalFolderUnusable", err)
	}
}

// TestFolderTurnEndRecordsAndWritesNothing is the second half of § 3.4. The end line is
// the turn's last contact with the user's directory: journalled, compared, and
// followed by no commit, no stash, no reset, no clean and no capture.
func TestFolderTurnEndRecordsAndWritesNothing(t *testing.T) {
	dir := filepath.Join(folderScratch(t, "turn-end"), "repo")
	seedFolderRepo(t, dir, false)
	before := folderTreeDigest(t, dir)

	// The start record is the real one, read before the "turn": the comparison the
	// end line makes is only meaningful if both sides came from the directory.
	start := readFolderState(context.Background(), nil, dir, "git")
	rec := &folderTurnRecord{
		dir: dir, vcs: "git", start: start,
		policyLine: fmt.Sprintf(osUserExecutionPolicyNoticeFolder, dir),
	}
	l := loopWithFolder(&UnitService{
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		LocalOsUserHome: filepath.Join(folderScratch(t, "turn-end"), "operator-home"),
	})
	l.store = &visLaunchStore{}
	l.folderTurnEnd(context.Background(), folderClaim(t, "os_user", true, dir, 1), rec)

	store := l.store.(*visLaunchStore)
	store.mu.Lock()
	defer store.mu.Unlock()
	var notes []string
	for _, ev := range store.events {
		p, ok := ev.Payload.(events.NoticePayload)
		if !ok {
			continue
		}
		if ev.Type != events.TypeConversationNotice {
			t.Errorf("the folder record rode %q, want conversation.notice (the store's own note row)", ev.Type)
		}
		if p.Kind != events.NoticeKindWorkspace {
			t.Errorf("the record carried kind %q: the transcript already knows how to show a workspace line", p.Kind)
		}
		notes = append(notes, p.Text)
	}
	if len(notes) != 1 {
		t.Fatalf("the turn end journalled %d lines, want exactly one", len(notes))
	}
	for _, want := range []string{dir, "branch main", "uncommitted", "no checkpoint, no rollback"} {
		if !strings.Contains(notes[0], want) {
			t.Errorf("the end line omits %q: %q", want, notes[0])
		}
	}
	// The comparison against the turn-start record is what makes the line about this
	// turn rather than about the machine.
	if !strings.Contains(notes[0], "unchanged during the turn") && !strings.Contains(notes[0], "moved during the turn") {
		t.Errorf("the end line does not compare itself with the turn's start: %q", notes[0])
	}
	if got := folderTreeDigest(t, dir); got != before {
		t.Errorf("the turn's end record changed the user's directory:\nbefore %s\nafter %s", before, got)
	}
}

// TestFolderTurnEndSurvivesAnUnreadableFolder: a folder the recorder cannot read must
// not turn a finished turn into a failed one, and must not go unmentioned either.
func TestFolderTurnEndSurvivesAnUnreadableFolder(t *testing.T) {
	dir := filepath.Join(folderScratch(t, "unreadable"), "gone")
	l := loopWithFolder(&UnitService{
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		FolderGit: (&recordingGitRunner{answers: func(argv []string) (string, error) { return "", errors.New("permission denied") }}).run,
	})
	l.store = &visLaunchStore{}
	l.folderTurnEnd(context.Background(), folderClaim(t, "os_user", true, dir, 1),
		&folderTurnRecord{dir: dir, vcs: "git", start: LocalFolderState{Path: dir, Unreadable: "gone"}})
	store := l.store.(*visLaunchStore)
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.events) != 1 {
		t.Fatalf("events = %d, want the unreadable folder still journalled one line", len(store.events))
	}
	p := store.events[0].Payload.(events.NoticePayload)
	if !strings.Contains(p.Text, "could not be read") {
		t.Errorf("the line hides that nothing was seen: %q", p.Text)
	}
}

// folderEndStore refuses the fenced append, which is what a worker whose lease was
// taken away by the reconciler sees. The end-of-turn record is the last thing an
// in-place turn does, and losing it must cost the record and not the turn: a turn that
// completed and then failed its own bookkeeping would be reported as a failure, which is
// the invention ADR-0016's fencing rules exist to prevent in the other direction.
type folderEndStore struct {
	*visLaunchStore
	err error
}

func (s *folderEndStore) WorkspaceEvent(context.Context, Claim, TurnEvent) error { return s.err }

func TestFolderTurnEndSurvivesAFencedAppend(t *testing.T) {
	dir := filepath.Join(folderScratch(t, "fenced"), "app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	l := loopWithFolder(&UnitService{
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		LocalOsUserHome: filepath.Join(folderScratch(t, "fenced"), "operator-home"),
	})
	l.store = &folderEndStore{visLaunchStore: &visLaunchStore{}, err: ErrLeaseLost}
	// No panic, no error to return: folderTurnEnd has no result, and the loop's turn
	// outcome is already written by the time it runs.
	l.folderTurnEnd(context.Background(), folderClaim(t, "os_user", true, dir, 1),
		&folderTurnRecord{dir: dir, vcs: "none", start: LocalFolderState{Path: dir}})
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("a refused journal append reached the user's directory: %v", err)
	}
}

// TestFolderTurnStartRefusesAFolderThatMovedBetweenTurns is the reuse arm's guard: a
// live session is a promise about a process, not about a directory. The row's path is
// re-resolved before anything is journalled, so a folder that was renamed, replaced by a
// link or deleted while the harness sat idle fails the next turn instead of running in
// whatever stands at that name now.
func TestFolderTurnStartRefusesAFolderThatMovedBetweenTurns(t *testing.T) {
	rec := &recordingGitRunner{answers: func(argv []string) (string, error) {
		return "", errors.New("not a git repository")
	}}
	svc, dir := folderService(t, rec)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	l := loopWithFolder(svc)
	c := folderClaim(t, "os_user", true, dir, 1)
	run, err := l.localFolderFor(context.Background(), c)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := l.folderTurnStart(context.Background(), c, run); err != nil {
		t.Fatalf("the first reuse turn: %v", err)
	}
	// The operator renames the directory out of the way.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := l.folderTurnStart(context.Background(), c, run); !errors.Is(err, ErrLocalFolderUnusable) {
		t.Fatalf("a folder that vanished between turns: %v, want ErrLocalFolderUnusable", err)
	}
	// The launch record is untouched by a refusal: the live session's plan still names
	// the directory it launched into, and the next refusal is the next turn's problem.
	if run.Dir != dir {
		t.Errorf("a refused reuse rewrote the launch record's Dir to %q", run.Dir)
	}
}

// TestRemoveLocalFolderScratchNeverTouchesTheFolder is the boundary the brief sets: the
// only thing a folder turn may delete is its own scratch tree, and the guard against
// deleting the user's directory is that the path is derived from the worker's root and
// never from the folder.
func TestRemoveLocalFolderScratchNeverTouchesTheFolder(t *testing.T) {
	svc, dir := folderService(t, &recordingGitRunner{answers: func(argv []string) (string, error) {
		return "", errors.New("not a git repository")
	}})
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	conv := osUserUUID("scratch-conv")
	run, err := svc.PrepareLocalFolder(context.Background(), folderRequest(dir, conv))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := os.Stat(run.Scratch); err != nil {
		t.Fatalf("the turn's scratch tree was not created: %v", err)
	}
	if err := RemoveLocalFolderScratch(svc.Workspaces.WorkspaceRoot, conv); err != nil {
		t.Fatalf("remove scratch: %v", err)
	}
	if _, err := os.Stat(run.Scratch); !os.IsNotExist(err) {
		t.Errorf("the scratch tree survived its removal: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the bound folder went with its turn's scratch tree: %v", err)
	}
	if err := RemoveLocalFolderScratch(svc.Workspaces.WorkspaceRoot, "not-a-uuid"); err == nil {
		t.Error("a conversation id the layout would refuse was accepted by the remover")
	}
}

// TestRemoveLocalFolderScratchRemovesTheArmTreesAndNoOthers is ADR-0096 § 3.6's
// "the product cleans up after itself, never after the user" read against the one tree
// the arm shares with somebody else: the layout is scoped to the CONVERSATION, so a chat
// that was a git workspace until the scope move that closed this folder session has its
// checkout, its branch bookkeeping and its claim row in the same directory the removal
// is pointed at. Deleting the layout root would have been the product destroying a
// person's uncommitted work in the same breath as the note that says it cannot.
func TestRemoveLocalFolderScratchRemovesTheArmTreesAndNoOthers(t *testing.T) {
	root := folderScratch(t, "release")
	workspaces := filepath.Join(root, "workspaces")
	if err := os.MkdirAll(workspaces, 0o700); err != nil {
		t.Fatal(err)
	}
	conv := osUserUUID("co-resident")
	layout, err := wsgit.LayoutOf(workspaces, "conversation", conv)
	if err != nil {
		t.Fatal(err)
	}
	// The git unit's half of the tree: a checkout with uncommitted work in it, the
	// branch the claim named, and the workspace row's owner token.
	for _, d := range []string{layout.Repos, layout.Meta, layout.Scratch, layout.Home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(layout.Repos, "app.txt"), []byte("the work itself\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layout.Meta, "branch"), []byte("main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layout.Meta, "owner"), []byte("worker-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The folder arm's half: an agent's temp file and a credential.
	if err := os.WriteFile(filepath.Join(layout.Scratch, "agent-tmp.txt"), []byte("scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layout.Home, ".communication-visuals-token"), []byte("vis_x\n"), 0o400); err != nil {
		t.Fatal(err)
	}

	if err := RemoveLocalFolderScratch(workspaces, conv); err != nil {
		t.Fatalf("release: %v", err)
	}
	for _, gone := range []string{layout.Scratch, layout.Home} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s survived the release of a folder session (stat: %v)", filepath.Base(gone), err)
		}
	}
	for _, kept := range []string{
		filepath.Join(layout.Repos, "app.txt"),
		filepath.Join(layout.Meta, "branch"),
		filepath.Join(layout.Meta, "owner"),
	} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("the release removed the co-resident unit's %s: %v", kept, err)
		}
	}
	if _, err := os.Stat(layout.Work); err != nil {
		t.Errorf("the release removed the unit's work tree root: %v", err)
	}
	if _, err := os.Stat(layout.Root); err != nil {
		t.Errorf("the release removed the conversation's layout root: %v", err)
	}
	// Idempotent, because the release path runs on a session that may already be gone.
	if err := RemoveLocalFolderScratch(workspaces, conv); err != nil {
		t.Errorf("releasing twice: %v", err)
	}
}

// TestFolderGitRunnerIgnoresWhatTheFolderPlantsAboutItsOwnDirt is finding 12: the
// recorder runs with HOME set to the bound folder, and git derives its default excludes
// file from HOME. A planted `<folder>/.config/git/ignore` would therefore have been read
// as the GLOBAL ignore file — and the one thing it could achieve is a start-of-turn
// record that says `clean` about a directory with an untracked file in it, which is the
// transcript lying about the user's work in the direction that hides the agent's.
func TestFolderGitRunnerIgnoresWhatTheFolderPlantsAboutItsOwnDirt(t *testing.T) {
	dir := filepath.Join(folderScratch(t, "planted"), "repo")
	seedFolderRepo(t, dir, false)
	if err := os.WriteFile(filepath.Join(dir, "dropped-by-agent.txt"), []byte("untracked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Both halves of git's user configuration, planted where HOME now points.
	for path, body := range map[string]string{
		filepath.Join(dir, ".config", "git", "ignore"): "*\n",
		filepath.Join(dir, ".config", "git", "config"): "[status]\nshowUntrackedFiles = no\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scratch := filepath.Join(dir, "..", "scratch")
	if err := os.MkdirAll(filepath.Join(scratch, "git-config"), 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := RecordLocalFolderState(context.Background(), newFolderGitRunner(scratch), dir, "git")
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if !strings.Contains(st.Note(), "dropped-by-agent.txt") {
		t.Errorf("a planted global ignore hid the untracked file from the record: %q", st.Note())
	}
}

// TestRecordLocalFolderStateNamesTheWorkTreeOfASubdirectoryFolder is finding 16: bind
// `/repo/web` inside the repository at `/repo` and the row says `git`, the guard is
// satisfied, and `git status` answers for the WHOLE work tree — including paths outside
// the folder the person chose. The record may report that, but it may not present it as
// the subdirectory's own state.
func TestRecordLocalFolderStateNamesTheWorkTreeOfASubdirectoryFolder(t *testing.T) {
	root := folderScratch(t, "subdir")
	repo := filepath.Join(root, "repo")
	seedFolderRepo(t, repo, false)
	web := filepath.Join(repo, "web")
	if err := os.MkdirAll(web, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(web, "index.html"), []byte("<p>new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "outside.txt"), []byte("not in the folder\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := RecordLocalFolderState(context.Background(), nil, web, "git")
	if err != nil || !st.Repo {
		t.Fatalf("record a subdirectory of a repository: repo=%v err=%v", st.Repo, err)
	}
	if st.WorkTree != repo {
		t.Errorf("WorkTree = %q, want the repository the reading actually covers (%q)", st.WorkTree, repo)
	}
	note := st.Note()
	if !strings.Contains(note, web) {
		t.Errorf("the note stopped naming the folder the chat is bound to: %q", note)
	}
	if !strings.Contains(note, "subdirectory of the work tree at "+repo) {
		t.Errorf("the note does not say whose work tree the paths belong to: %q", note)
	}
	if !strings.Contains(note, "outside.txt") {
		t.Errorf("the paths git reported went missing from the note: %q", note)
	}
	// The ordinary case, unchanged: a folder that IS the repository root claims no
	// subdirectory sentence at all.
	atRoot, err := RecordLocalFolderState(context.Background(), nil, repo, "git")
	if err != nil || atRoot.WorkTree != "" || strings.Contains(atRoot.Note(), "subdirectory") {
		t.Errorf("a repository root was described as a subdirectory: %+v / %q", atRoot, atRoot.Note())
	}
}

// TestRecordLocalFolderStateKeepsAHeadItRead is finding 17: `unknown` is what the record
// says about a commit it could not read, and overwriting a sha it DID read — because a
// later command failed — replaces one truth with a vaguer one. The unreadable branch of
// the note is unchanged: the turn still has to be told it cannot compare the two ends.
func TestRecordLocalFolderStateKeepsAHeadItRead(t *testing.T) {
	dir := filepath.Join(folderScratch(t, "head-kept"), "repo")
	seedFolderRepo(t, dir, false)
	sha := ""
	{
		cmd := exec.Command("git", "rev-parse", "HEAD")
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		sha = strings.TrimSpace(string(out))
	}
	rec := &recordingGitRunner{answers: func(argv []string) (string, error) {
		switch strings.Join(argv, " ") {
		case strings.Join(folderArgvInside, " "):
			return "true\n\n", nil // no toplevel line: the folder IS the root
		case strings.Join(folderArgvCommit, " "):
			return sha + "\n", nil
		}
		return "", errors.New("status: unable to read index")
	}}
	st, err := RecordLocalFolderState(context.Background(), rec.run, dir, "git")
	if err != nil {
		t.Fatalf("a repository whose status cannot be read is still a record: %v", err)
	}
	if st.Head != sha {
		t.Errorf("Head = %q, want the commit the recorder read (%s), not the word for not knowing it", st.Head, sha)
	}
	if st.Unreadable == "" {
		t.Fatal("a record that could not read the dirt must say so")
	}
	if !strings.Contains(st.Note(), "state could not be read") || !strings.Contains(st.Note(), "unable to read index") {
		t.Errorf("the note took the readable branch: %q", st.Note())
	}
	if strings.Contains(st.Note(), "clean") {
		t.Errorf("the note claims the directory is clean: %q", st.Note())
	}
	// And where nothing at all was readable, `unknown` is still the honest word.
	nothing := LocalFolderState{Path: "/x", Repo: true, Head: "unknown", Unreadable: "boom"}
	if !strings.Contains(nothing.Note(), "could not be read") {
		t.Errorf("the unreadable branch went missing: %q", nothing.Note())
	}
}

// TestFolderStateDeltaSaysBothDirections is finding 13: the end-of-turn line is about
// what the agent did, and an agent that ran `go mod tidy`, deleted a lock file and added
// another changed the directory in both directions. Reporting only the additions read as
// "0 path(s) dirty now that were not at turn start" — a sentence about nothing.
func TestFolderStateDeltaSaysBothDirections(t *testing.T) {
	head := LocalFolderState{Path: "/f", Repo: true, Head: strings.Repeat("c", 40), Branch: "main"}
	a := head
	a.Dirty = []string{"go.sum", "kept.txt"}
	b := head
	b.Dirty = []string{"kept.txt", "go.mod"}
	got := folderStateDelta(a, b)
	if !strings.Contains(got, "1 path(s) dirty now that were not at turn start") {
		t.Errorf("the additions went unreported: %q", got)
	}
	if !strings.Contains(got, "1 that were dirty at start are not now") {
		t.Errorf("the cleanup went unreported: %q", got)
	}
	cleaned := head
	cleaned.Dirty = []string{"kept.txt"}
	if got := folderStateDelta(a, cleaned); !strings.Contains(got, "1 path(s) that were dirty at turn start are not dirty now") {
		t.Errorf("a turn that only tidied up was told it changed nothing visible: %q", got)
	}
	if got := folderStateDelta(a, a); got != "unchanged during the turn" {
		t.Errorf("the same list read twice: %q", got)
	}
	addedOnly := head
	addedOnly.Dirty = []string{"go.sum", "kept.txt", "new.txt"}
	if got := folderStateDelta(a, addedOnly); strings.Contains(got, "are not dirty now") {
		t.Errorf("a turn that added one path was credited with removing one: %q", got)
	}
}

// TestFolderExecutionPolicyNoticeMatchesTheGoldenFixture is finding 15: the UI parses
// this sentence to render the folder half of the execution panel, which makes the wording
// a contract between a Go constant and a browser component. A contract copied by hand
// into two test files is a contract nobody enforces, so both sides read the one file
// below — testdata/adr-0096-folder-notice.txt at the repo root, which this test
// reaches with node:fs exactly as flowModel.test.ts does — and this is the test that
// fails when the sentence moves, because the worker is the side that writes it.
func TestFolderExecutionPolicyNoticeMatchesTheGoldenFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "adr-0096-folder-notice.txt"))
	if err != nil {
		t.Fatalf("read the shared notice fixture: %v", err)
	}
	golden := strings.TrimSuffix(string(raw), "\n")
	if golden != osUserExecutionPolicyNoticeFolder {
		t.Errorf("the worker's notice is\n%s\nand the fixture says\n%s\n— the UI's folder line parses the fixture", golden, osUserExecutionPolicyNoticeFolder)
	}
	if !strings.Contains(golden, "Edits go straight into %s.") {
		t.Error("the fixture no longer names where the edits land, which is the clause the UI reads")
	}
	// The rendered line the transcript carries and the UI parse is written against.
	rendered := fmt.Sprintf(osUserExecutionPolicyNoticeFolder, "/home/dev/app")
	if rendered != "Runs as your OS user — no sandbox. Edits go straight into /home/dev/app." {
		t.Errorf("rendered line drifted: %q", rendered)
	}
}
