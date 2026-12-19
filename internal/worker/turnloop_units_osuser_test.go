package worker

// The reviewer's finding on the os_user capture skip, pinned from the unit arm's
// side. The unit arm's tree is a DERIVED worktree the product owns — prepared
// from the project mirror and pinned to a run ref — never the operator's own
// checkout, so ADR-0096 § 3.3's "the product never commits the user's working
// copy" has nothing to bite on here and capture runs for an unsandboxed `os_user`
// unit exactly as it does for a sandboxed one. The folder arm — the shape the
// rule actually describes — carries no unit and is untouched: its record and its
// staleness flip are folderTurnEnd's.
//
// The failure this test prevents: an `os_user` profile bound to a git-repo chat
// (the bind coupling does not confine `os_user` to folders) runs the unit arm;
// the agent edits the derived worktree; the skip discarded every edit at session
// end (Cleanup → RemoveWorktrees) with no run-ref commit and no staleness flip.

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/events"
)

// TestOsUserUnitArmTurnCapturesAndFlipsStaleness drives the real turn-end hook
// over an unsandboxed `os_user` unit on the unit arm (a git-repo chat claim, not
// a bound folder — the fixture's claim carries no folder binding and the unit
// service prepared a worktree-mode workspace). The agent leaves one committed
// change and one dirty edit in the derived worktree; the turn end must capture
// both: the commit reaches the run ref and is journalled as workspace.committed,
// and the staleness flip carries the capture's manifest — the dirty edit's path
// — under the claim's identity.
func TestOsUserUnitArmTurnCapturesAndFlipsStaleness(t *testing.T) {
	fx := newOsUserFixture(t, "claude")
	credEnvVars(t, fx, "claude")
	fx.svc.Store = &staleCommitStore{fx.topo}
	unit, err := fx.svc.Prepare(context.Background(), fx.request("claude", true))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !unit.OsUserUnsandoxed() {
		t.Fatal("the fixture is no longer on the unsandboxed os_user arm this test is about")
	}
	checkout := unit.Repos[0].CheckoutPath

	// The agent's committed change: a real commit in the derived worktree, the
	// way an agent with commit granted would leave one.
	const committed = "agent-commit.txt"
	if err := os.WriteFile(filepath.Join(checkout, committed), []byte("the agent committed this\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitIn(t, checkout, "add", committed)
	runGitIn(t, checkout, "-c", "user.name=Communication Test",
		"-c", "user.email=test@communication.test", "commit", "-m", "agent work")

	// The agent's dirty edit: uncommitted, so it lives only in the capture's
	// modified-path manifest — the same set the flip consumes.
	const edited = "agent-edit.txt"
	if err := os.WriteFile(filepath.Join(checkout, edited), []byte("the agent wrote this\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := &stalenessRecorder{}
	store := &visLaunchStore{}
	l, err := NewTurnLoop(TurnConfig{LeaseTTL: defaultStaleTestTTL, RenewInterval: defaultStaleTestTTL},
		store, &spawnStub{}, visNoWorkPrep{}, func() string { return visTestWorker },
		WithUnits(fx.svc), WithVisuals(VisualsConfig{Staleness: rec}),
		WithTurnLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("new turn loop: %v", err)
	}
	l.rememberUnit(fx.conv, unit)
	c := fx.claim("claude")

	l.captureAndRelease(context.Background(), c)

	// The capture ran and the commit moved the run ref: the loop journalled
	// workspace.committed exactly as it does for a sandboxed turn's commit.
	var committedRows int
	for _, ev := range osUserStoreEventTypes(store) {
		if ev == events.TypeWorkspaceCommitted {
			committedRows++
		}
	}
	if committedRows != 1 {
		t.Errorf("workspace.committed rows = %d, want 1: an os_user unit-arm turn's commit was silently discarded", committedRows)
	}

	// The flip ran with the capture's manifest: the committed file is clean now
	// (it is on the run ref), so the manifest carries the dirty edit, under the
	// claim's project/conversation/turn.
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("flip calls = %d, want exactly one: %+v", len(calls), calls)
	}
	got := calls[0]
	if got.project != c.ProjectID || got.conversation != c.ConversationID || got.turn != c.TurnID {
		t.Errorf("flip carried (%s, %s, %s), want the claim's (%s, %s, %s)",
			got.project, got.conversation, got.turn, c.ProjectID, c.ConversationID, c.TurnID)
	}
	if strings.Join(got.paths, ",") != edited {
		t.Errorf("flip paths = %v, want the capture manifest [%s]", got.paths, edited)
	}

	// Cleanup still disposed of the unit's own trees afterwards: the capture is
	// an extra step at the boundary, not a reason to keep the tree alive.
	if len(fx.topo.released) != 1 || fx.topo.released[0] != unit.WorkspaceID {
		t.Errorf("workspace release = %v, want this unit's tree released once", fx.topo.released)
	}
}

// runGitIn is the test's own git argv for the fixture worktree: an identity is
// passed per-command (the unsandboxed arm deliberately exports none of its own —
// TestOsUserLaunchCarriesNoCommitAttribution), and a failure aborts the test
// rather than being swallowed into a capture assertion.
func runGitIn(t *testing.T, dir string, argv ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, argv...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(argv, " "), err, out)
	}
}
