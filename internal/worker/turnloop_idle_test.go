package worker_test

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/events"
	"github.com/dbirks/communication/internal/worker"
)

// idleClock is a deterministic wall clock for the idle-session reap
// (ADR-0092): tests pin the instant and advance it, while the loop's
// Clock (After) stays real and fast.
type idleClock struct {
	nowNanos atomic.Int64 // unix nanos
}

func (c *idleClock) startAt(t time.Time) { c.nowNanos.Store(t.UnixNano()) }
func (c *idleClock) now() time.Time      { return time.Unix(0, c.nowNanos.Load()) }
func (c *idleClock) advance(d time.Duration) {
	c.nowNanos.Add(int64(d))
}

// newIdleLoop builds a turn loop with the injectable idle clock, like
// newLoop but with WithTurnNow (the fakes otherwise come from turns_test.go).
func newIdleLoop(t *testing.T, cfg worker.TurnConfig, st *fakeStore, ff *fakeFactory, clock *idleClock) *worker.TurnLoop {
	t.Helper()
	l, err := worker.NewTurnLoop(cfg, st, ff, &fakeWork{dir: t.TempDir()}, func() string { return "worker-1" },
		worker.WithTurnNow(clock.now),
		worker.WithTurnLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("NewTurnLoop: %v", err)
	}
	return l
}

func idleClaim(id string) worker.Claim {
	c := testClaim()
	c.TurnID = id
	c.PermissionMode = "deny"
	return c
}

func idleSession(id string) *fakeSession {
	s := newFakeSession(domain.SessionInfo{ACPSessionID: id, Origin: "new", LauncherID: "claude"})
	s.promptFn = func(ctx context.Context, s *fakeSession) (domain.StopReason, error) {
		s.send(domain.ConversationEvent{Kind: "message_chunk", Text: "ok"})
		return domain.StopEndTurn, nil
	}
	return s
}

// TestIdleSessionReapedThenNextTurnStartsFresh proves ADR-0092's idle
// timeout: a session that sits unused past SessionIdle is closed with
// reason idle (conversation back to idle), and the next turn on the
// conversation starts a NEW session through sessionFor.
func TestIdleSessionReapedThenNextTurnStartsFresh(t *testing.T) {
	const idleWindow = 30 * time.Minute
	clock := &idleClock{}
	clock.startAt(time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC))

	st := newFakeStore()
	st.claims = []worker.Claim{idleClaim("turn-1")}
	ff := &fakeFactory{sessions: []*fakeSession{idleSession("acp-1")}}

	cfg := fastCfg()
	cfg.SessionIdle = idleWindow
	l := newIdleLoop(t, cfg, st, ff, clock)
	startLoop(t, l)

	// Turn 1 launches a fresh session and completes.
	recvStatus(t, st.convStatus, "active", "conversation active on turn 1")
	out := recv(t, st.finishing, "turn 1 FinishTurn")
	if out.Status != events.TurnStatusCompleted {
		t.Fatalf("turn 1 outcome = %+v, want completed", out)
	}
	if ff.count() != 1 {
		t.Fatalf("launched %d sessions after turn 1, want 1", ff.count())
	}
	// Let turn 1's turn-end idle stamp land before the clock moves: the
	// stamp runs microseconds after the terminal write in the same goroutine.
	time.Sleep(10 * time.Millisecond)

	// No turn for longer than SessionIdle: the idle branch reaps the
	// session (binding closed with reason idle, conversation idle).
	clock.advance(idleWindow + time.Minute)
	cb := recv(t, st.closedBinds, "idle session close")
	if cb.conversation != "conv-1" || cb.reason != "idle" {
		t.Fatalf("session close = %+v, want conv-1/idle", cb)
	}
	recvStatus(t, st.convStatus, "idle", "conversation idle after reap")

	// The next turn on the conversation starts a NEW session.
	ff.sessions = append(ff.sessions, idleSession("acp-2"))
	st.mu.Lock()
	st.claims = append(st.claims, idleClaim("turn-2"))
	st.mu.Unlock()

	recvStatus(t, st.convStatus, "active", "conversation active on turn 2")
	out2 := recv(t, st.finishing, "turn 2 FinishTurn")
	if out2.Status != events.TurnStatusCompleted {
		t.Fatalf("turn 2 outcome = %+v, want completed", out2)
	}
	if ff.count() != 2 {
		t.Fatalf("launched %d sessions after turn 2, want 2 (the reaped session must not be reused)", ff.count())
	}
}

// TestLiveSessionSurvivesWithinIdleWindow proves the other arm: a session
// still used inside SessionIdle is not reaped — the second turn rides the
// SAME session, no new launch.
func TestLiveSessionSurvivesWithinIdleWindow(t *testing.T) {
	const idleWindow = 30 * time.Minute
	clock := &idleClock{}
	clock.startAt(time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC))

	st := newFakeStore()
	st.claims = []worker.Claim{idleClaim("turn-1")}
	ff := &fakeFactory{sessions: []*fakeSession{idleSession("acp-1")}}

	cfg := fastCfg()
	cfg.SessionIdle = idleWindow
	l := newIdleLoop(t, cfg, st, ff, clock)
	startLoop(t, l)

	recvStatus(t, st.convStatus, "active", "conversation active on turn 1")
	out := recv(t, st.finishing, "turn 1 FinishTurn")
	if out.Status != events.TurnStatusCompleted {
		t.Fatalf("turn 1 outcome = %+v, want completed", out)
	}
	// Same as the reap test: let the turn-end idle stamp land first.
	time.Sleep(10 * time.Millisecond)

	// A second turn within the window: the turn-end stamp keeps the
	// session inside the idle budget, so it is reused, not closed.
	clock.advance(5 * time.Minute)
	st.mu.Lock()
	st.claims = append(st.claims, idleClaim("turn-2"))
	st.mu.Unlock()

	out2 := recv(t, st.finishing, "turn 2 FinishTurn")
	if out2.Status != events.TurnStatusCompleted {
		t.Fatalf("turn 2 outcome = %+v, want completed", out2)
	}
	if ff.count() != 1 {
		t.Fatalf("launched %d sessions after two in-window turns, want 1 (reuse, not a new launch)", ff.count())
	}
	// Give the claim loop a few idle ticks: no reap may have happened.
	select {
	case cb := <-st.closedBinds:
		t.Fatalf("session closed with reason %q inside the idle window", cb.reason)
	case <-time.After(100 * time.Millisecond):
	}
}
