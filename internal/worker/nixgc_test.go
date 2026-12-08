package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// nixGCLogger is the collector's logger in tests: everything discarded.
func nixGCLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// ADR-0093 §5: the node's one nix collector. The tests drive Pass through the
// run/now seams in a temp roots dir: a stale chat's profile root goes, a fresh
// chat stays, names outside "chat-" are never touched, and the flock keeps
// two collectors on one node from ever running at once.

// nixGCFixture lays out a roots dir with one stale chat, one fresh chat and
// two non-chat names. It returns the roots dir and the now-func the fake
// marker ages are measured against.
func nixGCFixture(t *testing.T) (rootsDir string, now func() time.Time) {
	t.Helper()
	rootsDir = t.TempDir()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Stale chat: marker 20 days old, with a profile root and two numbered
	// generation links beside it.
	stale := filepath.Join(rootsDir, "chat-stale")
	mustWrite(t, stale, "profile")
	mustWrite(t, stale+"-1-link", "profile")
	mustWrite(t, stale+"-2-link", "profile")
	marker := filepath.Join(rootsDir, "chat-stale.used")
	mustWrite(t, marker, "")
	old := base.Add(-20 * 24 * time.Hour)
	if err := os.Chtimes(marker, old, old); err != nil {
		t.Fatal(err)
	}

	// Fresh chat: marker 1 hour old, kept.
	fresh := filepath.Join(rootsDir, "chat-fresh")
	mustWrite(t, fresh, "profile")
	mustWrite(t, filepath.Join(rootsDir, "chat-fresh.used"), "")
	recent := base.Add(-1 * time.Hour)
	if err := os.Chtimes(fresh, recent, recent); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(rootsDir, "chat-fresh.used"), recent, recent); err != nil {
		t.Fatal(err)
	}

	// Non-chat names: never touched, whatever their age.
	for _, name := range []string{"default", "chatx-not-a-root", "other.used"} {
		mustWrite(t, filepath.Join(rootsDir, name), "keep")
	}
	if err := os.Chtimes(filepath.Join(rootsDir, "chatx-not-a-root"), base.Add(-100*24*time.Hour), base.Add(-100*24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	return rootsDir, func() time.Time { return base }
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestNixGCPassRemovesOnlyStaleChats: the stale chat's profile root, its
// numbered generations and its marker are removed; the fresh chat and every
// non-chat name stay; `nix store gc` runs exactly once with the fixed argv.
func TestNixGCPassRemovesOnlyStaleChats(t *testing.T) {
	rootsDir, now := nixGCFixture(t)
	lockPath := filepath.Join(t.TempDir(), "communication-gc.lock")

	var gcCalls int
	var lastArgs []string
	var lastBin string
	g := &NixGC{
		NixBin:   "/nix/var/nix/profiles/default/bin/nix",
		RootsDir: rootsDir,
		LockPath: lockPath,
		MaxAge:   14 * 24 * time.Hour,
		now:      now,
		Logger:   nixGCLogger(),
		run: func(_ context.Context, bin string, args ...string) ([]byte, error) {
			gcCalls++
			lastArgs = args
			lastBin = bin
			return []byte("deleting...\n12 store paths deleted, 345 MiB freed\n"), nil
		},
	}
	if err := g.Pass(context.Background()); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	for _, name := range []string{"chat-stale", "chat-stale-1-link", "chat-stale-2-link", "chat-stale.used"} {
		if _, err := os.Lstat(filepath.Join(rootsDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stale root %s still exists after the pass", name)
		}
	}
	for _, name := range []string{"chat-fresh", "chat-fresh.used", "default", "chatx-not-a-root", "other.used"} {
		if _, err := os.Lstat(filepath.Join(rootsDir, name)); err != nil {
			t.Errorf("kept name %s is gone: %v", name, err)
		}
	}
	if gcCalls != 1 {
		t.Errorf("gc invocations = %d, want exactly 1 per pass", gcCalls)
	}
	if len(lastArgs) != 2 || lastArgs[0] != "store" || lastArgs[1] != "gc" {
		t.Errorf("gc argv = %v, want [store gc]", lastArgs)
	}
	if lastBin != "/nix/var/nix/profiles/default/bin/nix" {
		t.Errorf("gc bin = %q, want the configured NixBin", lastBin)
	}
}

// TestNixGCPassHonoursNowSeam: with a marker exactly at MaxAge the chat is
// still young enough; one tick older and it goes.
func TestNixGCPassHonoursNowSeam(t *testing.T) {
	rootsDir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "communication-gc.lock")
	mustWrite(t, filepath.Join(rootsDir, "chat-1"), "profile")
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	marker := filepath.Join(rootsDir, "chat-1.used")
	mustWrite(t, marker, "")
	if err := os.Chtimes(marker, base.Add(-14*24*time.Hour), base.Add(-14*24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	atEdge := func() time.Time { return base } // age == MaxAge exactly
	g := &NixGC{
		NixBin: "nix", RootsDir: rootsDir, LockPath: lockPath,
		MaxAge: 14 * 24 * time.Hour, now: atEdge, Logger: nixGCLogger(),
		run: func(context.Context, string, ...string) ([]byte, error) { return nil, nil },
	}
	if err := g.Pass(context.Background()); err != nil {
		t.Fatalf("Pass at the age edge: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(rootsDir, "chat-1")); err != nil {
		t.Error("a marker exactly at MaxAge must still keep its chat rooted")
	}

	g.now = func() time.Time { return base.Add(time.Second) } // one second past the edge
	if err := g.Pass(context.Background()); err != nil {
		t.Fatalf("Pass past the age edge: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(rootsDir, "chat-1")); !errors.Is(err, os.ErrNotExist) {
		t.Error("a marker older than MaxAge must lose its chat root")
	}
}

// TestNixGCPassSkipsWhenLockHeld: when another process (another fd here)
// holds the flock, Pass answers quietly — no removals, no gc call, no error.
func TestNixGCPassSkipsWhenLockHeld(t *testing.T) {
	rootsDir, now := nixGCFixture(t)
	lockPath := filepath.Join(t.TempDir(), "communication-gc.lock")

	// Another collector holds the lock.
	other, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	var gcCalls int
	g := &NixGC{
		NixBin: "nix", RootsDir: rootsDir, LockPath: lockPath,
		now: now, Logger: nixGCLogger(),
		run: func(context.Context, string, ...string) ([]byte, error) {
			gcCalls++
			return nil, nil
		},
	}
	if err := g.Pass(context.Background()); err != nil {
		t.Fatalf("a held lock must be a quiet skip, got %v", err)
	}
	if gcCalls != 0 {
		t.Errorf("gc invocations = %d, want 0 while another collector holds the lock", gcCalls)
	}
	if _, err := os.Lstat(filepath.Join(rootsDir, "chat-stale")); err != nil {
		t.Error("the stale chat was removed while another collector held the lock")
	}
}

// TestNixGCExecErrorIsReported: a failing `nix store gc` is a returned error
// (the loop logs it and tries the next pass); the stale removals still happen.
func TestNixGCExecErrorIsReported(t *testing.T) {
	rootsDir, now := nixGCFixture(t)
	lockPath := filepath.Join(t.TempDir(), "communication-gc.lock")
	g := &NixGC{
		NixBin: "nix", RootsDir: rootsDir, LockPath: lockPath,
		now: now, Logger: nixGCLogger(),
		run: func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("nix: cannot open nix store")
		},
	}
	err := g.Pass(context.Background())
	if err == nil || !strings.Contains(err.Error(), "cannot open nix store") {
		t.Fatalf("Pass error = %v, want the gc failure carried through", err)
	}
	if _, err := os.Lstat(filepath.Join(rootsDir, "chat-stale")); !errors.Is(err, os.ErrNotExist) {
		t.Error("the stale chat must still be removed when the gc itself failed")
	}
}

// TestNixGCRunPassesOnInterval: the loop passes once per interval until the
// context is done — first pass after firstDelay, then every Interval.
func TestNixGCRunPassesOnInterval(t *testing.T) {
	rootsDir := t.TempDir()
	lockPath := filepath.Join(t.TempDir(), "communication-gc.lock")

	var passes int
	g := &NixGC{
		NixBin: "nix", RootsDir: rootsDir, LockPath: lockPath,
		Interval:   5 * time.Millisecond,
		firstDelay: time.Millisecond,
		Logger:     nixGCLogger(),
		run: func(context.Context, string, ...string) ([]byte, error) {
			passes++
			return nil, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	g.Run(ctx)
	if passes < 2 {
		t.Errorf("passes = %d, want the loop to run repeatedly within the interval window", passes)
	}
}

// TestNixGCLastNonEmptyLine picks the summary line out of gc output.
func TestNixGCLastNonEmptyLine(t *testing.T) {
	got := lastNonEmptyLine("deleting...\n12 store paths deleted, 345 MiB freed\n\n")
	if got != "12 store paths deleted, 345 MiB freed" {
		t.Errorf("lastNonEmptyLine = %q", got)
	}
}
