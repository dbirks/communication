package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// ADR-0093 §5: the node's ONE nix collector. The worker's EnvPreparer roots
// each flake chat's dev shell under /nix/var/nix/gcroots/per-user/<uid> via
// `nix print-dev-env --profile`, and marks use with chat-<id>.used on every
// Prepare. This loop is the other half: it removes the roots of chats whose
// marker is older than MaxAge, then runs `nix store gc` — never two collectors
// at once on one node (the flock below), and only for names starting with
// "chat-", so nothing outside the worker's own roots is ever touched.

// NixGC defaults for the node's collector.
const (
	// nixGCDefaultMaxAge is how long a chat's use marker keeps its profile
	// rooted: two weeks without a Prepare is a chat nobody is turning.
	nixGCDefaultMaxAge = 14 * 24 * time.Hour
	// nixGCDefaultInterval is the cadence between passes.
	nixGCDefaultInterval = 24 * time.Hour
	// nixGCFirstDelay keeps the first pass off the worker's start-up.
	nixGCFirstDelay = 10 * time.Minute
	// nixGCTimeout bounds one `nix store gc`: a node GC over a cold store is
	// minutes, never hours.
	nixGCTimeout = 30 * time.Minute
)

// NixGC is the node's single serialized nix collector (ADR-0093 §5).
type NixGC struct {
	// NixBin is the nix executable, e.g. /nix/var/nix/profiles/default/bin/nix.
	NixBin string
	// RootsDir is the same directory EnvPreparer.NixGCRootDir names: the
	// chat-<id> profile symlinks and chat-<id>.used markers live here.
	RootsDir string
	// LockPath is the node-wide lock file, e.g. /nix/var/nix/communication-gc.lock.
	LockPath string
	// MaxAge is how old a use marker may get before its chat's roots go;
	// default 14 * 24h.
	MaxAge time.Duration
	// Interval is the cadence between passes; default 24h.
	Interval time.Duration
	// Logger replaces the collector logger; nil keeps slog.Default.
	Logger *slog.Logger

	// run is the exec seam: tests replace it to observe the `store gc`
	// invocation without a kernel. Nil means the real exec.
	run func(ctx context.Context, bin string, args ...string) ([]byte, error)
	// now is the clock seam for marker ages. Nil means time.Now.
	now func() time.Time
	// firstDelay overrides the start-up delay before the first pass (tests).
	firstDelay time.Duration
}

// Run starts the collector loop: the first pass after 10 minutes, then every
// Interval, until ctx is done. It never returns an error — a failed pass is a
// logged warning and the next pass tries again.
func (g *NixGC) Run(ctx context.Context) {
	first := nixGCFirstDelay
	if g.firstDelay > 0 {
		first = g.firstDelay
	}
	interval := g.interval()
	if !sleepCtx(ctx, first) {
		return
	}
	for {
		if err := g.Pass(ctx); err != nil {
			g.logger().Warn("nix gc: pass failed", slog.String("error", err.Error()))
		}
		if !sleepCtx(ctx, interval) {
			return
		}
	}
}

// sleepCtx waits for d unless ctx is done first; it reports whether the wait
// completed (false = the loop should stop).
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Pass runs one collection: take the node lock (refuse quietly when another
// collector holds it), remove the stale chat roots, then run `nix store gc`.
func (g *NixGC) Pass(ctx context.Context) error {
	lock, err := g.acquireLock()
	if err != nil {
		return err
	}
	if lock == nil {
		// Another collector holds the lock on this node: never two at once.
		return nil
	}
	defer func() {
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		_ = lock.Close()
	}()

	g.removeStaleChats()

	gcCtx, cancel := context.WithTimeout(ctx, nixGCTimeout)
	defer cancel()
	out, err := g.exec(gcCtx, "store", "gc")
	if err != nil {
		g.logger().Warn("nix gc: store gc failed", slog.String("error", err.Error()))
		return err
	}
	// `nix store gc` ends with "N store paths deleted, X MiB freed"; the last
	// non-empty line is the summary worth journalling.
	g.logger().Info("nix gc: store gc finished", slog.String("summary", lastNonEmptyLine(string(out))))
	return nil
}

// acquireLock takes an exclusive, NON-blocking flock on the lock file (created
// 0644). It returns the locked file, or nil when another process holds the
// lock — that is the quiet "another collector is running" answer, never an
// error.
func (g *NixGC) acquireLock() (*os.File, error) {
	if g.LockPath == "" {
		return nil, errors.New("nix gc: no lock path is configured")
	}
	if err := os.MkdirAll(filepath.Dir(g.LockPath), 0o755); err != nil {
		return nil, fmt.Errorf("nix gc: the lock directory could not be created: %w", err)
	}
	f, err := os.OpenFile(g.LockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("nix gc: the lock file could not be opened: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		g.logger().Info("nix gc: another collector holds the lock")
		return nil, nil
	}
	return f, nil
}

// removeStaleChats deletes the roots of every chat whose use marker is older
// than MaxAge: the chat-<id> profile symlink, every chat-<id>-<n>-link beside
// it (nix's numbered profile generations), and the marker itself. Only names
// starting with "chat-" are ever touched; symlinks are removed as links
// (os.Remove), never followed.
func (g *NixGC) removeStaleChats() {
	entries, err := os.ReadDir(g.RootsDir)
	if err != nil {
		// An absent or unreadable roots dir simply roots nothing: the store
		// gc below still runs and frees whatever the node accumulated.
		g.logger().Warn("nix gc: the roots directory could not be read",
			slog.String("dir", g.RootsDir), slog.String("error", err.Error()))
		return
	}
	now := g.nowFn()
	maxAge := g.maxAge()
	var stale []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "chat-") || !strings.HasSuffix(name, ".used") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) > maxAge {
			stale = append(stale, strings.TrimSuffix(name, ".used"))
		}
	}
	for _, base := range stale {
		g.removeChatRoots(base)
	}
}

// removeChatRoots removes one chat's profile symlink, its numbered generation
// links, and its marker — each with os.Remove on the name itself, so a
// symlink is never followed.
func (g *NixGC) removeChatRoots(base string) {
	entries, err := os.ReadDir(g.RootsDir)
	if err != nil {
		return
	}
	profile := base           // chat-<id>
	generations := base + "-" // chat-<id>-<n>-link
	marker := base + ".used"
	for _, e := range entries {
		name := e.Name()
		if name != profile && name != marker && !strings.HasPrefix(name, generations) {
			continue
		}
		if err := os.Remove(filepath.Join(g.RootsDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			g.logger().Warn("nix gc: a stale chat root could not be removed",
				slog.String("path", name), slog.String("error", err.Error()))
			continue
		}
		g.logger().Info("nix gc: removed a stale chat root", slog.String("path", name))
	}
}

// exec runs the nix invocation: the seam when a test replaced it, else the
// real exec with the collector's timeout.
func (g *NixGC) exec(ctx context.Context, args ...string) ([]byte, error) {
	if g.run != nil {
		return g.run(ctx, g.NixBin, args...)
	}
	bin := g.NixBin
	if bin == "" {
		bin = "nix"
	}
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // fixed argv
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: %s", err, boundedEnvText(envStripLines(stderr.String())))
	}
	return stdout.Bytes(), nil
}

// lastNonEmptyLine is the last non-blank line of a command's output.
func lastNonEmptyLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\r\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			return strings.TrimSpace(lines[i])
		}
	}
	return ""
}

func (g *NixGC) maxAge() time.Duration {
	if g.MaxAge > 0 {
		return g.MaxAge
	}
	return nixGCDefaultMaxAge
}

func (g *NixGC) interval() time.Duration {
	if g.Interval > 0 {
		return g.Interval
	}
	return nixGCDefaultInterval
}

func (g *NixGC) nowFn() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *NixGC) logger() *slog.Logger {
	if g.Logger != nil {
		return g.Logger
	}
	return slog.Default()
}
