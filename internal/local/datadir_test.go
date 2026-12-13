package local

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// --- DefaultRoot ----------------------------------------------------------

func TestDefaultRootHonoursXDGDataHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "xdg-data"))

	got, err := DefaultRoot()
	if err != nil {
		t.Fatalf("DefaultRoot: %v", err)
	}
	if runtime.GOOS == "darwin" {
		want := filepath.Join(home, "Library", "Application Support", "Communication")
		if got != want {
			t.Fatalf("darwin DefaultRoot = %q, want %q", got, want)
		}
		return
	}
	want := filepath.Join(home, "xdg-data", "communication")
	if got != want {
		t.Fatalf("DefaultRoot = %q, want %q", got, want)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("DefaultRoot must be absolute, got %q", got)
	}
}

func TestDefaultRootFallsBackToHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	for _, bad := range []string{"", "relative/data", "."} {
		t.Setenv("XDG_DATA_HOME", bad)
		got, err := DefaultRoot()
		if err != nil {
			t.Fatalf("DefaultRoot with XDG_DATA_HOME=%q: %v", bad, err)
		}
		if runtime.GOOS == "darwin" {
			want := filepath.Join(home, "Library", "Application Support", "Communication")
			if got != want {
				t.Fatalf("DefaultRoot = %q, want %q", got, want)
			}
			continue
		}
		want := filepath.Join(home, ".local", "share", "communication")
		if got != want {
			t.Fatalf("DefaultRoot with XDG_DATA_HOME=%q = %q, want %q", bad, got, want)
		}
	}
}

func TestDefaultRootWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	if _, err := DefaultRoot(); err == nil {
		t.Fatal("DefaultRoot without HOME must error")
	}
}

// --- Resolve --------------------------------------------------------------

func TestResolvePaths(t *testing.T) {
	root := filepath.Join(t.TempDir(), "comm-data")
	l, err := Resolve(root)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	want := map[string]string{
		"Root":       root,
		"PGData":     filepath.Join(root, "pg", "data"),
		"PGRuntime":  filepath.Join(root, "pg", "run"),
		"Secrets":    filepath.Join(root, "secrets"),
		"Workspaces": filepath.Join(root, "workspaces"),
		"Logs":       filepath.Join(root, "logs"),
		"LockFile":   filepath.Join(root, "communication.lock"),

		"Artifacts":     filepath.Join(root, "artifacts"),
		"Keyring":       filepath.Join(root, "secrets", "keyring"),
		"Repos":         filepath.Join(root, "repos"),
		"SandboxHome":   filepath.Join(root, "sandbox-home"),
		"SandboxPolicy": filepath.Join(root, "sandbox-policy"),
	}
	for name, got := range map[string]string{
		"Root": l.Root, "PGData": l.PGData, "PGRuntime": l.PGRuntime,
		"Secrets": l.Secrets, "Workspaces": l.Workspaces, "Logs": l.Logs, "LockFile": l.LockFile,

		"Artifacts": l.Artifacts, "Keyring": l.Keyring, "Repos": l.Repos,
		"SandboxHome": l.SandboxHome, "SandboxPolicy": l.SandboxPolicy,
	} {
		if got != want[name] {
			t.Errorf("Layout.%s = %q, want %q", name, got, want[name])
		}
	}

	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("UserCacheDir: %v", err)
	}
	if want := filepath.Join(cache, "communication", "pg"); l.PGCache != want {
		t.Errorf("Layout.PGCache = %q, want %q", l.PGCache, want)
	}
	if strings.HasPrefix(l.PGCache, root+string(filepath.Separator)) {
		t.Errorf("PGCache %q must live outside the data root %q", l.PGCache, root)
	}
}

func TestResolveEmptyRootUsesDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "xdg-data"))

	l, err := Resolve("")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if want, _ := DefaultRoot(); l.Root != want {
		t.Fatalf("Resolve(\"\").Root = %q, want %q", l.Root, want)
	}
}

func TestResolveMakesRootAbsolute(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	l, err := Resolve("relative/data")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !filepath.IsAbs(l.Root) {
		t.Fatalf("Root = %q, want absolute", l.Root)
	}
	if want := filepath.Join(dir, "relative", "data"); l.Root != want {
		t.Fatalf("Root = %q, want %q", l.Root, want)
	}
}

// --- Prepare --------------------------------------------------------------

func TestPrepareCreatesEverythingAt0700(t *testing.T) {
	l := mustResolve(t, filepath.Join(t.TempDir(), "data"))
	if err := l.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	for _, dir := range []string{l.Root, l.PGData, l.PGRuntime, l.PGCache, l.Secrets, l.Workspaces, l.Logs,
		l.Artifacts, l.Keyring, l.Repos, l.SandboxHome, l.SandboxPolicy} {
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if !fi.IsDir() {
			t.Fatalf("%s is not a directory", dir)
		}
		if perm := fi.Mode().Perm(); perm != 0o700 {
			t.Errorf("%s mode = %o, want 700", dir, perm)
		}
	}
	// Idempotent.
	if err := l.Prepare(); err != nil {
		t.Fatalf("second Prepare: %v", err)
	}
}

// TestPrepareLaysOutServeWorkerDirs is the contract `communication local` reads:
// the directories the in-process serve/worker stack is pointed at exist at 0700,
// they are siblings under Root rather than nested in one another (the worker
// refuses foreign entries inside a storage root, ADR-0017 D4's AssertNothingBut),
// and the keyring lives under the 0700 secrets tree because it holds the master
// key for every stored credential.
func TestPrepareLaysOutServeWorkerDirs(t *testing.T) {
	l := mustResolve(t, filepath.Join(t.TempDir(), "data"))
	if err := l.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if want := filepath.Join(l.Root, "artifacts"); l.Artifacts != want {
		t.Errorf("Artifacts = %q, want %q", l.Artifacts, want)
	}
	if want := filepath.Join(l.Secrets, "keyring"); l.Keyring != want {
		t.Errorf("Keyring = %q, want it under Secrets at %q", l.Keyring, want)
	}
	for _, dir := range []string{l.Artifacts, l.Keyring, l.Repos, l.SandboxHome, l.SandboxPolicy} {
		if perm := modeOf(t, dir); perm != 0o700 {
			t.Errorf("%s mode = %o, want 700", dir, perm)
		}
	}
	// No storage root lives inside another one.
	roots := []string{l.Workspaces, l.Repos, l.Artifacts, l.SandboxHome, l.SandboxPolicy}
	for _, a := range roots {
		for _, b := range roots {
			if a == b {
				continue
			}
			if rel, err := filepath.Rel(a, b); err == nil && rel != ".." && !strings.HasPrefix(rel, "..") {
				t.Errorf("%s is nested inside %s", b, a)
			}
		}
	}
	// Keyring tightening is not optional: LoadKeyring refuses a keyring directory
	// that group or other can reach.
	if err := os.Chmod(l.Keyring, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := l.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if perm := modeOf(t, l.Keyring); perm != 0o700 {
		t.Errorf("Keyring mode = %o after Prepare, want 700", perm)
	}
}

func TestPrepareTightensGroupWorldAccessibleDirs(t *testing.T) {
	l := mustResolve(t, filepath.Join(t.TempDir(), "data"))
	if err := l.Prepare(); err != nil {
		t.Fatalf("first Prepare: %v", err)
	}
	// Something loosened them again: an admin, a backup restore, an older build.
	if err := os.Chmod(l.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(l.Secrets, 0o750); err != nil {
		t.Fatal(err)
	}

	if err := l.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	for _, dir := range []string{l.Root, l.Secrets} {
		if perm := modeOf(t, dir); perm != 0o700 {
			t.Errorf("%s mode = %o after Prepare, want 700", dir, perm)
		}
	}
	// A root that is already tighter than 0700 is not loosened.
	if err := os.Chmod(l.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := l.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if perm := modeOf(t, l.Root); perm != 0o700 {
		t.Errorf("%s mode = %o, want 700", l.Root, perm)
	}
}

func TestPrepareAllowsOwnRoot(t *testing.T) {
	// The ownership refusal itself needs a directory owned by a different uid,
	// which a non-root test cannot fabricate; what is observable here is the
	// positive half — our own root (and an absent one) pass the check.
	l := mustResolve(t, filepath.Join(t.TempDir(), "data"))
	if err := l.Prepare(); err != nil {
		t.Fatalf("Prepare on own dir: %v", err)
	}
	if err := assertOwnedByUs(filepath.Join(l.Root, "missing")); err != nil {
		t.Fatalf("assertOwnedByUs(missing) = %v, want nil", err)
	}
}

// withFakeOwnershipError replaces the uid check for one test and restores it.
func withFakeOwnershipError(t *testing.T, err error) {
	saved := assertOwnedByUs
	assertOwnedByUs = func(string) error { return err }
	t.Cleanup(func() { assertOwnedByUs = saved })
}

func TestPrepareAndLockPropagateOwnershipError(t *testing.T) {
	// Deleting the assertOwnedByUs calls from Prepare/Lock must fail something:
	// a real foreign-uid directory cannot be fabricated without root, so drive
	// the refusal through the seam.
	want := errors.New("local: data dir /foreign is owned by uid 4242, this process is uid 1000")
	withFakeOwnershipError(t, want)

	l := mustResolve(t, filepath.Join(t.TempDir(), "data"))
	if err := l.Prepare(); !errors.Is(err, want) {
		t.Fatalf("Prepare error = %v, want %v", err, want)
	}
	if _, err := l.Lock(); !errors.Is(err, want) {
		t.Fatalf("Lock error = %v, want %v", err, want)
	}
	if _, err := os.Stat(l.LockFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a foreign-owned root must not receive a lock file, stat = %v", err)
	}
	if l.hasMarker() {
		t.Error("a foreign-owned root must not be claimed with a marker")
	}
}

// --- root guard: / , home, foreign contents --------------------------------

func TestResolveRefusesImportantRoots(t *testing.T) {
	fakeHome := t.TempDir()
	if err := os.Chmod(fakeHome, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)
	before := modeOf(t, fakeHome)

	symlinked := filepath.Join(t.TempDir(), "myhome")
	if err := os.Symlink(fakeHome, symlinked); err != nil {
		t.Fatal(err)
	}

	for _, root := range []string{"/", fakeHome, symlinked} {
		if _, err := Resolve(root); err == nil {
			t.Errorf("Resolve(%q) succeeded, want refusal", root)
		} else if !strings.Contains(err.Error(), "refusing") {
			t.Errorf("Resolve(%q) error = %v, want a clear refusal", root, err)
		}
	}
	// And the guard is not just a Resolve-time promise: Prepare on the home
	// directory must refuse too, so the chmod never happens.
	if err := (Layout{Root: fakeHome}).Prepare(); err == nil {
		t.Error("Prepare on the home dir succeeded")
	}
	if after := modeOf(t, fakeHome); after != before {
		t.Errorf("home dir mode changed %o -> %o", before, after)
	}
	for _, junk := range []string{"pg", "secrets", "workspaces", "logs"} {
		if _, err := os.Stat(filepath.Join(fakeHome, junk)); err == nil {
			t.Errorf("Prepare left %s in the home directory", junk)
		}
	}
}

func TestPrepareRefusesUnmarkedNonEmptyRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(filepath.Join(root, "someone-elses-project", "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes.md"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	l := mustResolve(t, root)
	if err := l.Prepare(); err == nil {
		t.Fatal("Prepare adopted a non-empty directory that is not ours")
	}
	if _, err := os.Stat(filepath.Join(root, "notes.md")); err != nil {
		t.Fatalf("refused Prepare must not touch the existing file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "secrets")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("refused Prepare must not create secrets/, stat = %v", err)
	}
	if _, err := l.Lock(); err == nil {
		t.Error("Lock adopted a non-empty directory that is not ours")
	}

	// An empty (or absent) root is fine: it is the normal first run.
	if err := mustResolve(t, filepath.Join(t.TempDir(), "empty")).Prepare(); err != nil {
		t.Fatalf("Prepare on empty root: %v", err)
	}
}

func TestPrepareWritesMarkerAndForceAdopts(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "keep.txt"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	l := mustResolve(t, root)
	l.Force = true
	if err := l.Prepare(); err != nil {
		t.Fatalf("Prepare with Force: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "keep.txt")); err != nil {
		t.Fatalf("Force must not remove existing files: %v", err)
	}

	marker := l.markerPath()
	fi, err := os.Stat(marker)
	if err != nil {
		t.Fatalf("stat marker: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("marker mode = %o, want 600", perm)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != markerText+"\n" {
		t.Errorf("marker = %q, err %v, want %q", got, err, markerText+"\n")
	}

	// With the marker present the directory is ours: no Force needed, and the
	// lock file we added counts as our own content, not as a foreign tenant.
	if !l.hasMarker() {
		t.Fatal("hasMarker false after Prepare")
	}
	plain := mustResolve(t, root)
	if err := plain.Prepare(); err != nil {
		t.Fatalf("Prepare on marked root: %v", err)
	}
	release, err := plain.Lock()
	if err != nil {
		t.Fatalf("Lock on marked root: %v", err)
	}
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
}

func TestPrepareTightensWorkspacesAndLogs(t *testing.T) {
	l := mustResolve(t, filepath.Join(t.TempDir(), "data"))
	if err := l.Prepare(); err != nil {
		t.Fatalf("first Prepare: %v", err)
	}
	for _, dir := range []string{l.Workspaces, l.Logs} {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	for _, dir := range []string{l.Workspaces, l.Logs} {
		if perm := modeOf(t, dir); perm != 0o700 {
			t.Errorf("%s mode = %o after Prepare, want 700", dir, perm)
		}
	}
}

// --- Lock -----------------------------------------------------------------

func TestLockWritesPidAndReleases(t *testing.T) {
	l := mustResolve(t, filepath.Join(t.TempDir(), "data"))
	release, err := l.Lock()
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	if got := readLockPid(l.LockFile); got != os.Getpid() {
		t.Errorf("lock file pid = %d, want %d", got, os.Getpid())
	}
	if perm := modeOf(t, l.LockFile); perm != 0o600 {
		t.Errorf("lock file mode = %o, want 600", perm)
	}
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := release(); err != nil {
		t.Fatalf("second release: %v", err)
	}
}

func TestLockTwiceIsAlreadyRunning(t *testing.T) {
	l := mustResolve(t, filepath.Join(t.TempDir(), "data"))
	release, err := l.Lock()
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	defer release()

	// flock is per open file description, so a second Lock in this same
	// process models a second process exactly.
	second, err := l.Lock()
	if second != nil {
		second()
		t.Fatal("second Lock returned a release func")
	}
	if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second Lock error = %v, want ErrAlreadyRunning", err)
	}
	if !strings.Contains(err.Error(), "pid "+strconv.Itoa(os.Getpid())) {
		t.Errorf("error %q does not name the holder pid %d", err, os.Getpid())
	}
}

func TestLockAfterRelease(t *testing.T) {
	l := mustResolve(t, filepath.Join(t.TempDir(), "data"))
	release, err := l.Lock()
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	release2, err := l.Lock()
	if err != nil {
		t.Fatalf("Lock after release: %v", err)
	}
	if err := release2(); err != nil {
		t.Fatalf("release 2: %v", err)
	}
}

func TestLockTakesOverStaleFile(t *testing.T) {
	l := mustResolve(t, filepath.Join(t.TempDir(), "data"))
	if err := l.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	// A lock file left behind by a dead process: the inode exists, the flock
	// does not. The stale content is deliberately longer than any real pid, so a
	// Lock that forgets to truncate before writing leaves garbage in front of
	// the pid and readLockPid reports 0 instead of us.
	f, err := os.OpenFile(l.LockFile, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := tryLockFile(f); err != nil {
		t.Fatalf("test setup lock: %v", err)
	}
	if _, err := f.WriteString(strings.Repeat("9", 20) + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := unlockFile(f); err != nil {
		t.Fatalf("test setup unlock: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	release, err := l.Lock()
	if err != nil {
		t.Fatalf("stale lock takeover: %v", err)
	}
	defer release()
	if got := readLockPid(l.LockFile); got != os.Getpid() {
		t.Errorf("lock file pid = %d after takeover, want %d (stale pid must be replaced)", got, os.Getpid())
	}
}

func TestLockCreatesMissingRoot(t *testing.T) {
	l := mustResolve(t, filepath.Join(t.TempDir(), "fresh", "data"))
	release, err := l.Lock()
	if err != nil {
		t.Fatalf("Lock on missing root: %v", err)
	}
	defer release()
	if perm := modeOf(t, l.Root); perm != 0o700 {
		t.Errorf("root mode = %o, want 700", perm)
	}
}

func TestLockTightensExistingRootMode(t *testing.T) {
	// MkdirAll alone leaves the mode of a pre-existing directory untouched and
	// gives a new one 0700&^umask, so without an explicit Chmod the root mode
	// silently follows the developer's umask.
	l := mustResolve(t, filepath.Join(t.TempDir(), "data"))
	if err := os.MkdirAll(l.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(l.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	release, err := l.Lock()
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	defer release()
	if perm := modeOf(t, l.Root); perm != 0o700 {
		t.Errorf("root mode = %o after Lock, want 700", perm)
	}
	if !l.hasMarker() {
		t.Error("Lock must claim the root it created with a marker file")
	}
}

func TestReleaseIsConcurrencySafe(t *testing.T) {
	// The local daemon releases from both its SIGINT handler and a defer, so
	// two goroutines can call release at the same time. Under -race a plain
	// `var done bool` guard is reported as a data race here.
	l := mustResolve(t, filepath.Join(t.TempDir(), "data"))
	release, err := l.Lock()
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}

	const n = 8
	errCh := make(chan error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errCh <- release()
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Errorf("concurrent release returned %v, want nil", err)
		}
	}

	// The lock really is gone, and releasing again stays harmless.
	if err := release(); err != nil {
		t.Fatalf("release after the concurrent round: %v", err)
	}
	release2, err := l.Lock()
	if err != nil {
		t.Fatalf("Lock after concurrent release: %v", err)
	}
	if err := release2(); err != nil {
		t.Fatalf("release 2: %v", err)
	}
}

func TestLockRefusesContendedDescriptor(t *testing.T) {
	// The raw mechanism behind Lock: two independent open file descriptions in
	// one process contend just as two processes would.
	l := mustResolve(t, filepath.Join(t.TempDir(), "data"))
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	a, err := os.OpenFile(l.LockFile, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := tryLockFile(a); err != nil {
		t.Fatalf("first flock: %v", err)
	}
	b, err := os.OpenFile(l.LockFile, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := tryLockFile(b); !errors.Is(err, errLockHeld) {
		t.Fatalf("second flock = %v, want contended", err)
	}
	if err := unlockFile(a); err != nil {
		t.Fatal(err)
	}
	if err := tryLockFile(b); err != nil {
		t.Fatalf("flock after release = %v, want success", err)
	}
}

func TestErrAlreadyRunningMessage(t *testing.T) {
	if !strings.Contains(ErrAlreadyRunning.Error(), "already running") {
		t.Fatalf("ErrAlreadyRunning = %q", ErrAlreadyRunning)
	}
}

// --- helpers --------------------------------------------------------------

func mustResolve(t *testing.T, root string) Layout {
	t.Helper()
	// Resolve points PGCache at the real user cache dir; without this the tests
	// create 0700 directories in the developer's ~/.cache/communication, which
	// concurrent workers share and nothing cleans up.
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	l, err := Resolve(root)
	if err != nil {
		t.Fatalf("Resolve(%q): %v", root, err)
	}
	return l
}

func modeOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return fi.Mode().Perm()
}
