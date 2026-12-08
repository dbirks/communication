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

// TestTurnEndLeaseReleaseKeepsTheLiveSession: the terminal write releases the
// turn's lease, so the cancel watch and lease renewal read ErrLeaseLost a
// moment later. That is the turn ending, not a takeover. Treating it as lost
// lease abandoned the session, closing the harness's stdin at every turn end
// (production chats exited 0 within 100 ms of turn.completed) and leaving its
// binding and unit behind, so the next turn failed to prepare.
func TestTurnEndLeaseReleaseKeepsTheLiveSession(t *testing.T) {
	st := newFakeStore()
	st.leaseEndsAtFinish = true
	st.claims = []worker.Claim{idleClaim("turn-1")}

	sess := newFakeSession(domain.SessionInfo{ACPSessionID: "acp-1", Origin: "new"})
	sess.promptFn = func(_ context.Context, s *fakeSession) (domain.StopReason, error) {
		s.send(domain.ConversationEvent{Kind: "message_chunk", Text: "ok"})
		return domain.StopEndTurn, nil
	}
	ff := &fakeFactory{sessions: []*fakeSession{sess}}

	l, err := worker.NewTurnLoop(fastCfg(), st, ff, &fakeWork{dir: t.TempDir()}, func() string { return "worker-1" },
		worker.WithTurnLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("NewTurnLoop: %v", err)
	}
	startLoop(t, l)

	if out := recv(t, st.finishing, "turn 1 FinishTurn"); out.Status != events.TurnStatusCompleted {
		t.Fatalf("turn 1 outcome = %+v, want completed", out)
	}
	// Many cancel polls (5 ms) and renewals (20 ms) after the lease is gone.
	time.Sleep(200 * time.Millisecond)
	if sess.closed.Load() {
		t.Fatal("the live session was closed after a completed turn: the post-terminal lease release was taken for a lost lease")
	}
	select {
	case b := <-st.closedBinds:
		t.Fatalf("binding closed after a completed turn (%+v), want it kept for the next turn", b)
	default:
	}

	st.mu.Lock()
	st.claims = append(st.claims, idleClaim("turn-2"))
	st.mu.Unlock()
	if out := recv(t, st.finishing, "turn 2 FinishTurn"); out.Status != events.TurnStatusCompleted {
		t.Fatalf("turn 2 outcome = %+v, want completed", out)
	}
	if ff.count() != 1 {
		t.Fatalf("launched %d sessions over two turns, want 1 (turn 2 rides the live process)", ff.count())
	}
}
