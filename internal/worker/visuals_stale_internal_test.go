package worker

// ADR-0097 § 4's flip from the worker's side. Two arms of a conversation turn
// already compute "what did this turn change" at their end, and the loop hands
// exactly that set to the VisualStaleness port once, best effort: the git arm's
// capture manifest (the same names RecordCommit journals and the checkpoint
// artifact carries) and the folder arm's dirty-state delta (the pair of state
// records ADR-0096 § 3.4 already takes). These tests drive the real turn-end
// hook; the git reads under it are the real binary over the fixture's real
// trees, and only the port is faked — which is the thing under test.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/events"
)

// stalenessRecorder is the worker.VisualStaleness fake: every flip call, in
// order, plus an injectable failure.
type stalenessRecorder struct {
	mu    sync.Mutex
	calls []stalenessCall
	err   error
}

type stalenessCall struct {
	project, conversation, turn string
	paths                       []string
}

func (r *stalenessRecorder) MarkStaleForChangedPaths(_ context.Context, projectID, conversationID, turnID string,
	paths []string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return 0, r.err
	}
	r.calls = append(r.calls, stalenessCall{projectID, conversationID, turnID, append([]string(nil), paths...)})
	return len(paths), nil
}

func (r *stalenessRecorder) snapshot() []stalenessCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]stalenessCall(nil), r.calls...)
}

func (r *stalenessRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// staleCommitStore adds the one WorkspaceStore method a real capture calls that
// the os_user fixture's fake does not implement, so the turn-end hook can run
// the production capture over the fixture's real repository.
type staleCommitStore struct {
	*osUserTopoStore
}

func (s *staleCommitStore) RecordCommit(_ context.Context, _ CommitRecord) error { return nil }

// TestCaptureAndReleaseFlipsTheWorktreeTurn is the git arm end to end: an
// untracked edit over the unit's real checkout reaches the port at the turn-end
// hook under the claim's project/conversation/turn, because it is the capture's
// own manifest the hook already computed.
func TestCaptureAndReleaseFlipsTheWorktreeTurn(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	fx.svc.SandboxVerified = true // the § 2.3 sandboxed arm: an os_user turn that DOES capture
	unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	fx.svc.Store = &staleCommitStore{fx.topo}
	const edited = "agent-edit.txt"
	if err := os.WriteFile(filepath.Join(unit.Repos[0].CheckoutPath, edited), []byte("the agent wrote this\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := &stalenessRecorder{}
	l, err := NewTurnLoop(TurnConfig{LeaseTTL: defaultStaleTestTTL, RenewInterval: defaultStaleTestTTL},
		&visLaunchStore{}, &spawnStub{}, visNoWorkPrep{}, func() string { return visTestWorker },
		WithUnits(fx.svc), WithVisuals(VisualsConfig{Staleness: rec}),
		WithTurnLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("new turn loop: %v", err)
	}
	l.rememberUnit(fx.conv, unit)
	c := fx.claim("claude")

	l.captureAndRelease(context.Background(), c)

	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("flip calls = %d, want exactly one per captured turn: %+v", len(calls), calls)
	}
	got := calls[0]
	if got.project != c.ProjectID || got.conversation != c.ConversationID || got.turn != c.TurnID {
		t.Errorf("flip carried (%s, %s, %s), want the claim's (%s, %s, %s)",
			got.project, got.conversation, got.turn, c.ProjectID, c.ConversationID, c.TurnID)
	}
	if strings.Join(got.paths, ",") != edited {
		t.Errorf("flip paths = %v, want the capture manifest [%s]", got.paths, edited)
	}
}

// TestCaptureAndReleaseFlipSurvivesAFailedCapture: a capture that fails flips
// nothing it never measured and fails no turn — the hook returns void, the
// cleanup still runs, and the terminal state was written before any of it.
func TestCaptureAndReleaseFlipSurvivesACaptureFailure(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	fx.svc.SandboxVerified = true
	unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	fx.svc.Store = &staleCommitStore{fx.topo}
	// Break the capture's read, not the fixture: the mirror walks away.
	mirror := unit.Repos[0].MirrorPath
	if mirror == "" {
		t.Skip("fixture repositories carry no mirror to remove")
	}
	if err := os.RemoveAll(mirror); err != nil {
		t.Fatal(err)
	}

	rec := &stalenessRecorder{}
	l, err := NewTurnLoop(TurnConfig{LeaseTTL: defaultStaleTestTTL, RenewInterval: defaultStaleTestTTL},
		&visLaunchStore{}, &spawnStub{}, visNoWorkPrep{}, func() string { return visTestWorker },
		WithUnits(fx.svc), WithVisuals(VisualsConfig{Staleness: rec}),
		WithTurnLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("new turn loop: %v", err)
	}
	l.rememberUnit(fx.conv, unit)

	l.captureAndRelease(context.Background(), fx.claim("claude"))

	if n := rec.count(); n != 0 {
		t.Errorf("flip calls after a failed capture = %d, want 0: unmeasured paths flip nothing", n)
	}
	// The failed capture did not stop the cleanup either.
	for _, ev := range fx.topo.events {
		if ev == events.TypeWorkspaceReleased {
			return
		}
	}
	t.Error("a failed capture left the unit uncleaned: best effort covers the flip, not the lifecycle")
}

// TestCaptureAndReleaseFlipErrorIsOnlyLogged: the port answering with an error
// costs the flag and never the turn (the hook already returned when the terminal
// row was durable; a Warn is the whole consequence).
func TestCaptureAndReleaseFlipErrorIsOnlyLogged(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	fx.svc.SandboxVerified = true
	unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	fx.svc.Store = &staleCommitStore{fx.topo}
	if err := os.WriteFile(filepath.Join(unit.Repos[0].CheckoutPath, "a.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := &stalenessRecorder{err: errors.New("database gone")}
	l, err := NewTurnLoop(TurnConfig{LeaseTTL: defaultStaleTestTTL, RenewInterval: defaultStaleTestTTL},
		&visLaunchStore{}, &spawnStub{}, visNoWorkPrep{}, func() string { return visTestWorker },
		WithUnits(fx.svc), WithVisuals(VisualsConfig{Staleness: rec}),
		WithTurnLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("new turn loop: %v", err)
	}
	l.rememberUnit(fx.conv, unit)
	l.captureAndRelease(context.Background(), fx.claim("claude"))
	// Reaching the line below at all is the assertion: the loop survived it.
}

// staleFakeRunner answers the folder recorder with fixed readings so the two
// records a turn takes can name exactly the paths a flip must carry.
type staleFakeRunner struct{ endStatus string }

func (r *staleFakeRunner) run(_ context.Context, _ string, argv ...string) (string, error) {
	joined := strings.Join(argv, " ")
	switch {
	case strings.Contains(joined, "--is-inside-work-tree"):
		return "true\n/work/folder\n", nil
	case strings.Contains(joined, "status"):
		return r.endStatus, nil
	case strings.Contains(joined, "rev-parse"):
		return "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111\n", nil
	}
	return "", errors.New("unexpected argv " + joined)
}

// nulJoin builds one `status --porcelain=v1 -z` body with a branch line. The XY
// pair of porcelain is two status columns and one space, so tracked entries
// carry the gap and the recorder's `f[3:]` lands on the path.
func nulJoin(fields ...string) string {
	return strings.Join(append([]string{"## main"}, fields...), "\x00") + "\x00"
}

// TestFolderTurnEndFlipsTheDirtyDelta is the folder arm: the flip is exactly the
// symmetric difference of the two state records the turn itself took. The
// operator's dirt that did not move (pre.txt) appears in neither direction and
// flips nothing; the dirt that moved — added, deleted, and BOTH sides of an
// unstaged rename (git says `D old` plus `?? new`) — arrives; so does the path
// that went dirty-to-clean (reverted or committed during the turn).
func TestFolderTurnEndFlipsTheDirtyDelta(t *testing.T) {
	end := nulJoin("M  pre.txt", "?? new.txt", "D  gone.txt", "D  moved-old.txt", "?? moved-new.txt")
	start := LocalFolderState{
		Path: "/work/folder", Repo: true, Branch: "main",
		Head:  "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111",
		Dirty: []string{"pre.txt", "reverted.txt"},
	}
	rec := &stalenessRecorder{}
	l := loopWithFolder(&UnitService{
		FolderGit: (&staleFakeRunner{endStatus: end}).run,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	l.visuals.Staleness = rec

	l.folderTurnEnd(context.Background(), folderClaim(t, "os_user", true, "/work/folder", 1),
		&folderTurnRecord{dir: "/work/folder", vcs: "git", start: start})

	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("flip calls = %d, want one: %+v", len(calls), calls)
	}
	want := []string{"new.txt", "gone.txt", "moved-old.txt", "moved-new.txt", "reverted.txt"}
	if got := strings.Join(calls[0].paths, ","); got != strings.Join(want, ",") {
		t.Errorf("flip paths = %s, want %s (newly dirty and no-longer-dirty, both sides of the move, "+
			"never the dirt that did not move)", got, strings.Join(want, ","))
	}
}

// TestFolderTurnEndUnreadableFlipsNothing: a directory the recorder cannot read
// hands the flip nothing rather than a guess.
func TestFolderTurnEndUnreadableFlipsNothing(t *testing.T) {
	rec := &stalenessRecorder{}
	l := loopWithFolder(&UnitService{
		FolderGit: (&recordingGitRunner{answers: func([]string) (string, error) {
			return "", errors.New("permission denied")
		}}).run,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	l.visuals.Staleness = rec
	l.folderTurnEnd(context.Background(), folderClaim(t, "os_user", true, "/work/gone", 1),
		&folderTurnRecord{dir: "/work/gone", vcs: "git", start: LocalFolderState{Path: "/work/gone", Unreadable: "gone"}})
	if n := rec.count(); n != 0 {
		t.Errorf("flip calls for an unreadable folder = %d, want 0", n)
	}
}

// TestMarkTurnStaleGate: the no-op arms must not panic and must not call — no
// port wired (every loop before this feature, and every test that never asks),
// and an empty path set (a turn that changed nothing).
func TestMarkTurnStaleGate(t *testing.T) {
	l := loopWithFolder(nil)
	c := Claim{TurnID: "t", ConversationID: "c", ProjectID: "p"}
	l.markTurnStale(context.Background(), c, []string{"a.txt"}) // no port: no panic
	rec := &stalenessRecorder{}
	l.visuals.Staleness = rec
	l.markTurnStale(context.Background(), c, nil)
	l.markTurnStale(context.Background(), c, []string{})
	if n := rec.count(); n != 0 {
		t.Errorf("empty path set reached the port %d times, want 0", n)
	}
}

// TestFolderDirtyDeltaPairs walks the delta function's arms the end-to-end
// reading shapes cannot separate.
func TestFolderDirtyDeltaPairs(t *testing.T) {
	if got := folderDirtyDelta(
		LocalFolderState{Dirty: []string{"a"}},
		LocalFolderState{Unreadable: "boom", Dirty: []string{"a"}},
	); got != nil {
		t.Errorf("delta with an unreadable side = %v, want nil", got)
	}
	if got := folderDirtyDelta(
		LocalFolderState{Dirty: []string{"a", "b"}},
		LocalFolderState{Dirty: []string{"a", "b"}},
	); len(got) != 0 {
		t.Errorf("unchanged dirt = %v, want nothing", got)
	}
	got := folderDirtyDelta(
		LocalFolderState{Dirty: []string{"a", "b"}},
		LocalFolderState{Dirty: []string{"a", "c"}},
	)
	if strings.Join(got, ",") != "c,b" {
		t.Errorf("delta = %v, want the newly-dirty path then the no-longer-dirty one", got)
	}
}

// TestCaptureChangedPathsFlattensManifests pins the unit arm's one-line
// flattening: multi-repo captures flip their manifests in order, and an
// outcome with no manifest contributes nothing.
func TestCaptureChangedPathsFlattensManifests(t *testing.T) {
	out := captureChangedPaths([]CaptureOutcome{
		{Manifest: []string{"a.txt"}},
		{},
		{Manifest: []string{"b/c.txt", "d.txt"}},
	})
	if strings.Join(out, ",") != "a.txt,b/c.txt,d.txt" {
		t.Errorf("flattened = %v", out)
	}
}

const defaultStaleTestTTL = 30 * time.Second
