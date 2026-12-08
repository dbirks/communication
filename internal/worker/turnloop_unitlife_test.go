package worker_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/events"
	"github.com/dbirks/communication/internal/worker"
)

func countType(types []string, want string) int {
	n := 0
	for _, ty := range types {
		if ty == want {
			n++
		}
	}
	return n
}

// TestLiveSessionKeepsItsUnitUntilClosed is ADR-0092's chat lifetime on the
// unit path: a harness that stays alive between turns keeps the workspace unit
// it was launched into (its HOME, policy file and tree), so turn 2 rides the
// same process and nothing is released at turn 1's end. Production chat
// 01a25616 lost its chat pod at turn end because the unit was cleaned up under
// the live harness. The unit is released once, when the idle reap closes the
// session.
func TestLiveSessionKeepsItsUnitUntilClosed(t *testing.T) {
	const idleWindow = 30 * time.Minute
	clock := &idleClock{}
	clock.startAt(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))

	fx := newUnitFixture(t)
	fx.svc.LauncherAuth = launcherCredentialDirs

	st := newFakeStore()
	claim := func(turn string) worker.Claim {
		c := idleClaim(turn)
		c.LauncherID = "claude"
		c.ConversationID = fx.request().ConversationID
		c.ProjectID = fx.request().ProjectID
		c.OrganizationID = fx.request().OrganizationID
		return c
	}
	st.claims = []worker.Claim{claim("turn-1")}
	st.repos = []worker.Repo{{ID: uuidFor("repo"), Name: "backend", GitURL: fx.seedRepo(), DefaultBranch: "main"}}

	sess := newFakeSession(domain.SessionInfo{ACPSessionID: "acp-1", Origin: "new", LauncherID: "claude"})
	sess.promptFn = func(_ context.Context, s *fakeSession) (domain.StopReason, error) {
		s.send(domain.ConversationEvent{Kind: "message_chunk", Text: "ok"})
		return domain.StopEndTurn, nil
	}
	ff := &fakeFactory{sessions: []*fakeSession{sess}}

	cfg := fastCfg()
	cfg.SessionIdle = idleWindow
	l, err := worker.NewTurnLoop(cfg, st, ff, &fakeWork{dir: t.TempDir()}, func() string { return "worker-1" },
		worker.WithUnits(fx.svc), worker.WithTurnNow(clock.now),
		worker.WithTurnLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("NewTurnLoop: %v", err)
	}
	startLoop(t, l)

	if out := recv(t, st.finishing, "turn 1 FinishTurn"); out.Status != events.TurnStatusCompleted {
		t.Fatalf("turn 1 outcome = %+v, want completed", out)
	}
	time.Sleep(50 * time.Millisecond)
	if n := countType(fx.store.eventTypes(), events.TypeWorkspaceReleased); n != 0 {
		t.Fatalf("workspace.released journalled %d time(s) after turn 1 while its harness is still live, want 0", n)
	}

	st.mu.Lock()
	st.claims = append(st.claims, claim("turn-2"))
	st.mu.Unlock()
	if out := recv(t, st.finishing, "turn 2 FinishTurn"); out.Status != events.TurnStatusCompleted {
		t.Fatalf("turn 2 outcome = %+v, want completed", out)
	}
	if ff.count() != 1 {
		t.Fatalf("launched %d sessions over two turns, want 1 (turn 2 rides the live process)", ff.count())
	}
	time.Sleep(50 * time.Millisecond)
	if n := countType(fx.store.eventTypes(), events.TypeWorkspaceReleased); n != 0 {
		t.Fatalf("workspace.released journalled %d time(s) after turn 2 while its harness is still live, want 0", n)
	}

	// The turn-end idle stamp lands after the unit capture, which does real git
	// work: advance until the reap sees an idle session rather than racing it.
	var closed bool
	for i := 0; i < 50 && !closed; i++ {
		clock.advance(idleWindow + time.Minute)
		select {
		case cb := <-st.closedBinds:
			if cb.reason != "idle" {
				t.Fatalf("session close reason = %q, want idle", cb.reason)
			}
			closed = true
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !closed {
		t.Fatal("the idle reap never closed the session")
	}
	deadline := time.Now().Add(5 * time.Second)
	for countType(fx.store.eventTypes(), events.TypeWorkspaceReleased) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := countType(fx.store.eventTypes(), events.TypeWorkspaceReleased); n != 1 {
		t.Fatalf("workspace.released journalled %d time(s) after the idle close, want exactly 1", n)
	}
}
