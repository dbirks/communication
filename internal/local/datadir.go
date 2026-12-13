package local

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// ErrAlreadyRunning reports that another live process already holds the
// single-instance lock for this data directory.
var ErrAlreadyRunning = errors.New("communication local is already running with this data dir")

// markerName is the file Prepare writes into Root to record that the directory
// belongs to a Communication local installation. markerText is its content.
// A directory that already holds other data and carries no marker is refused
// (see Layout.guardRoot) unless the operator opted in with Layout.Force.
const (
	markerName = ".communication-data"
	markerText = "communication local data dir"
)

// Layout is the on-disk layout of a local installation. All paths absolute.
type Layout struct {
	Root       string // data dir root
	PGData     string // Root/pg/data   (PostgreSQL cluster)
	PGRuntime  string // Root/pg/run    (embedded-postgres work dir)
	PGCache    string // user cache dir/communication/pg, outside Root (downloaded PG bundles)
	Secrets    string // Root/secrets   (0700; generated DB password, session key)
	Workspaces string // Root/workspaces
	Logs       string // Root/logs
	LockFile   string // Root/communication.lock

	// The directories the serve/worker stack needs and that the team deployment
	// mounts as volumes. They are siblings under Root, never nested
	// in one another, because the worker refuses a workspace root that holds
	// foreign entries (ADR-0017 D4's AssertNothingBut) and measures the repos
	// tree as its own volume.
	Artifacts     string // Root/artifacts      (COMMUNICATION_ARTIFACT_ROOT)
	Keyring       string // Root/secrets/keyring (COMMUNICATION_SECRET_KEYRING)
	Repos         string // Root/repos           (COMMUNICATION_REPOS_ROOT)
	SandboxHome   string // Root/sandbox-home    (COMMUNICATION_SANDBOX_HOME)
	SandboxPolicy string // Root/sandbox-policy  (COMMUNICATION_SANDBOX_POLICY_DIR)

	// Force lets Prepare and Lock adopt a non-empty Root that carries no
	// marker file. The command maps --force to it. It never allows "/" or the
	// user home directory as a data dir.
	Force bool
}

// dirs are the directories Prepare creates, in creation order.
func (l Layout) dirs() []string {
	return []string{l.Root, l.PGData, l.PGRuntime, l.PGCache, l.Secrets, l.Keyring,
		l.Workspaces, l.Artifacts, l.Repos, l.SandboxHome, l.SandboxPolicy, l.Logs}
}

// DefaultRoot returns the platform user data dir for Communication:
// $XDG_DATA_HOME/communication, else $HOME/.local/share/communication on
// Linux; $HOME/Library/Application Support/Communication on darwin. Error if
// no home.
func DefaultRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("local: cannot resolve the user home directory: %w", err)
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "Communication"), nil
	}
	// XDG-basedir spec: an absolute $XDG_DATA_HOME wins; a relative or empty
	// value is not a data directory and the fallback applies.
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" && filepath.IsAbs(xdg) {
		return filepath.Join(xdg, "communication"), nil
	}
	return filepath.Join(home, ".local", "share", "communication"), nil
}

// Resolve builds the Layout for root ("" = DefaultRoot()). PGCache is
// os.UserCacheDir()/communication/pg (shared between data dirs), not under
// Root — a re-created data dir should not mean re-downloading PostgreSQL.
// Resolve refuses a root that is the filesystem root or the user home
// directory; it cannot see Layout.Force, so the "not empty and not ours"
// refusal lives in Prepare and Lock.
func Resolve(root string) (Layout, error) {
	if root == "" {
		var err error
		if root, err = DefaultRoot(); err != nil {
			return Layout{}, err
		}
	}
	if !filepath.IsAbs(root) {
		abs, err := filepath.Abs(root)
		if err != nil {
			return Layout{}, fmt.Errorf("local: cannot resolve data dir %q: %w", root, err)
		}
		root = abs
	}
	root = filepath.Clean(root)
	if err := refuseImportantRoot(root); err != nil {
		return Layout{}, err
	}

	cache, err := os.UserCacheDir()
	if err != nil {
		return Layout{}, fmt.Errorf("local: cannot resolve the user cache directory: %w", err)
	}

	return Layout{
		Root:       root,
		PGData:     filepath.Join(root, "pg", "data"),
		PGRuntime:  filepath.Join(root, "pg", "run"),
		PGCache:    filepath.Join(cleanAbs(cache), "communication", "pg"),
		Secrets:    filepath.Join(root, "secrets"),
		Workspaces: filepath.Join(root, "workspaces"),
		Logs:       filepath.Join(root, "logs"),
		LockFile:   filepath.Join(root, "communication.lock"),

		Artifacts:     filepath.Join(root, "artifacts"),
		Keyring:       filepath.Join(root, "secrets", "keyring"),
		Repos:         filepath.Join(root, "repos"),
		SandboxHome:   filepath.Join(root, "sandbox-home"),
		SandboxPolicy: filepath.Join(root, "sandbox-policy"),
	}, nil
}

// cleanAbs best-effort absolutises a path; os.UserCacheDir returns absolute
// paths on every supported platform, so this only guards against a hostile
// environment.
func cleanAbs(p string) string {
	if !filepath.IsAbs(p) {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
	}
	return filepath.Clean(p)
}

// realpath resolves symlinks best-effort: a data dir passed as a symlink to a
// protected directory must be recognised as that directory. An unresolvable
// path (it does not exist yet) falls back to its absolutised form.
func realpath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return cleanAbs(r)
	}
	return cleanAbs(p)
}

// refuseImportantRoot protects directories that are far too important to be
// chmod-ed to 0700 and filled with pg/, secrets/, workspaces/ and logs/: the
// filesystem root and the user's home directory, whether named directly or
// reached through a symlink.
func refuseImportantRoot(root string) error {
	if root == "" {
		return errors.New("local: data dir root is empty")
	}
	if realpath(root) == string(filepath.Separator) {
		return fmt.Errorf("local: refusing to use %q as the data dir: it is the filesystem root", root)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && realpath(root) == realpath(home) {
		return fmt.Errorf("local: refusing to use %q as the data dir: it is the user home directory", root)
	}
	return nil
}

func (l Layout) markerPath() string { return filepath.Join(l.Root, markerName) }

// hasMarker reports whether Root carries our marker file with our content.
func (l Layout) hasMarker() bool {
	b, err := os.ReadFile(l.markerPath())
	return err == nil && strings.TrimSpace(string(b)) == markerText
}

// writeMarker records that Root is ours, at 0600.
func (l Layout) writeMarker() error {
	path := l.markerPath()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("local: cannot write marker %s: %w", path, err)
	}
	if _, err := f.WriteString(markerText + "\n"); err != nil {
		f.Close()
		return fmt.Errorf("local: cannot write marker %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("local: cannot write marker %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("local: cannot set 0600 on %s: %w", path, err)
	}
	return nil
}

// guardRoot refuses to adopt a directory that is either too important to be a
// data dir or already holds something else and has never been claimed by us.
// Empty and missing roots are fine — that is the normal first run.
func (l Layout) guardRoot() error {
	if err := refuseImportantRoot(l.Root); err != nil {
		return err
	}
	if l.Force || l.hasMarker() {
		return nil
	}
	entries, err := os.ReadDir(l.Root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("local: cannot inspect %s: %w", l.Root, err)
	}
	if len(entries) == 0 {
		return nil
	}
	return fmt.Errorf("local: refusing to use %s: the directory is not empty and is not marked as a Communication local data dir (%s); pass --force to adopt it anyway",
		l.Root, l.markerPath())
}

// claimRoot creates Root at 0700 and writes the marker file, in that order:
// once the guards have passed the directory is safe to adopt, and claiming it
// before any subdirectory exists means an interrupted run leaves a retryable
// data dir rather than a non-empty one the next run refuses.
func (l Layout) claimRoot() error {
	if err := os.MkdirAll(l.Root, 0o700); err != nil {
		return fmt.Errorf("local: cannot create %s: %w", l.Root, err)
	}
	return l.writeMarker()
}

// Prepare claims Root (0700, plus the 0600 marker file) and creates every
// directory at 0700, tightening an existing one that is group/world accessible.
// Refuses (error) a Root that is "/", the user home dir, non-empty without our
// marker (unless Layout.Force), or owned by another uid (unix).
func (l Layout) Prepare() error {
	if err := l.guardRoot(); err != nil {
		return err
	}
	if err := assertOwnedByUs(l.Root); err != nil {
		return err
	}
	if err := l.claimRoot(); err != nil {
		return err
	}
	for _, dir := range l.dirs() {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("local: cannot create %s: %w", dir, err)
		}
	}
	// MkdirAll keeps the existing mode of a pre-existing directory and applies
	// the umask to new ones, so set the mode explicitly on everything we care
	// about. Root, Secrets and the work dirs are tightened even when already
	// present: a group/world-readable data dir would expose the generated DB
	// password and every workspace in it. PGCache is left alone — it is shared
	// between data dirs and holds no secrets.
	for _, dir := range []string{l.Root, l.Secrets, l.Keyring, l.PGData, l.PGRuntime, l.Workspaces,
		l.Artifacts, l.Repos, l.SandboxHome, l.SandboxPolicy, l.Logs} {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("local: cannot set 0700 on %s: %w", dir, err)
		}
	}
	return nil
}

// Lock takes an exclusive, non-blocking flock on LockFile and writes the PID.
// It applies the same root guards and ownership check as Prepare, creates Root
// at 0700 when missing and tightens an existing Root to 0700, so a foreign
// root never receives our lock file and the root mode never follows the umask.
// A second Lock while the first is held returns ErrAlreadyRunning (wrapping the
// holder's pid if readable). The returned func releases it and is safe to call
// more than once and from several goroutines at once. A stale file from a dead
// process (no flock held) is taken over.
func (l Layout) Lock() (release func() error, err error) {
	if err := l.guardRoot(); err != nil {
		return nil, err
	}
	if err := assertOwnedByUs(l.Root); err != nil {
		return nil, err
	}
	if err := l.claimRoot(); err != nil {
		return nil, err
	}
	// MkdirAll keeps the mode of a pre-existing directory and applies the umask
	// to a new one, so set 0700 explicitly: a foreign-owned or group-readable
	// root must never hold our lock file, whatever the operator's umask is.
	if err := os.Chmod(l.Root, 0o700); err != nil {
		return nil, fmt.Errorf("local: cannot set 0700 on %s: %w", l.Root, err)
	}
	// No O_TRUNC: truncating before the lock is held would erase the live
	// holder's pid. The file is rewritten only once the lock is ours.
	f, err := os.OpenFile(l.LockFile, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("local: cannot open lock file %s: %w", l.LockFile, err)
	}
	if err := tryLockFile(f); err != nil {
		f.Close()
		if errors.Is(err, errLockHeld) {
			if pid := readLockPid(l.LockFile); pid > 0 {
				return nil, fmt.Errorf("%w (pid %d)", ErrAlreadyRunning, pid)
			}
			return nil, ErrAlreadyRunning
		}
		return nil, fmt.Errorf("local: cannot lock %s: %w", l.LockFile, err)
	}

	pid := strconv.Itoa(os.Getpid())
	if err := f.Truncate(0); err != nil {
		unlockFile(f)
		f.Close()
		return nil, fmt.Errorf("local: cannot write lock file %s: %w", l.LockFile, err)
	}
	if _, err := f.WriteString(pid + "\n"); err != nil {
		unlockFile(f)
		f.Close()
		return nil, fmt.Errorf("local: cannot write lock file %s: %w", l.LockFile, err)
	}
	_ = f.Sync() // best effort: the pid is diagnostic only, the flock is the lock

	// once, not a bool: the daemon releases from both the signal handler and a
	// defer, so two goroutines can race here.
	var once sync.Once
	return func() error {
		var ul, cl error
		once.Do(func() {
			ul = unlockFile(f)
			cl = f.Close()
		})
		return errors.Join(ul, cl)
	}, nil
}

// readLockPid returns the pid recorded in the lock file, or 0 when the file is
// missing, unreadable or holds something that is not a pid.
func readLockPid(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}
