package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dbirks/communication/internal/agent/acp"
	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/events"
)

// turnNotice is one system line a turn journals about itself
// (events.TypeConversationNotice): the kind says what it is about, the text is
// what a human reads. It is carried apart from the agent's stream because it
// must never be mistaken for the agent's answer (ADR-0072 § 7 reads only
// conversation.message.agent chunks as the mail answer).
type turnNotice struct {
	kind string
	text string
}

// noticeKindModelUnavailable tags the conversation.notice row that records the
// profile's pinned model not reaching the harness (the harness offers no
// matching model option, or refused the switch). It is a transcript label, not
// an event type: the row stays a conversation.notice. The constant lives here
// rather than in events because the transcript renders an unknown kind as a
// plain notice, never as an error.
const noticeKindModelUnavailable = "model_unavailable"

// modelNotifier is optionally implemented by agent session handles that were
// asked to pin a model and found the harness does not offer it
// (internal/agent/acp's handle). The worker reaches it by type assertion so
// domain.AgentSession stays unchanged.
type modelNotifier interface {
	ModelNotice() string
}

// runningTurn is one claimed turn in flight. It owns the cancel signal that
// unblocks everything (prompt, renewal, permission bridge) and the flags
// that decide the honest terminal state.
type runningTurn struct {
	loop  *TurnLoop
	claim Claim

	sess    atomic.Pointer[liveSession]
	notices []turnNotice
	sinkRef atomic.Pointer[turnSink]

	// turnOrigin is how this turn met its session — new | resumed | reused
	// (events.SessionOrigin*) — set by sessionFor before BeginTurn. It must
	// never claim `new` for a turn that rode a live session (04 "Session
	// reuse semantics", J7 honesty).
	turnOrigin string

	// cancel ends every goroutine working for this turn. Its parent is a
	// detached context, so only drain, lease loss, remote cancel or a
	// wedged harness reach it.
	cancel func()

	shutdown  atomic.Bool // drain/SIGTERM in progress
	lostLease atomic.Bool // a fenced write proved this worker is stale
	// terminal is set just before the terminal write. From then on the turn's
	// lease is expected to go: FinishTurn clears it, so a watcher that reads
	// ErrLeaseLost afterwards is seeing the turn end, not a takeover. Treating
	// it as lost lease abandoned the live session (closing the harness's stdin
	// at every turn end) and left its binding and unit behind (production
	// chat 01a2567b: the next turn failed to prepare its workspace).
	terminal        atomic.Bool
	cancelRequested atomic.Bool // cancel_requested_at observed
	cancelledBy     atomic.Pointer[string]

	// permVoid is closed once the turn's pending permission prompts are
	// moot (a cancel was forwarded, or the turn is winding down). It is
	// separate from the turn context because session/cancel must reach the
	// harness as a protocol notification, not as a dropped JSON-RPC stream:
	// the prompt is still open, but its human answer can no longer matter.
	permVoid chan struct{}
	voidOnce sync.Once
}

func (rt *runningTurn) session(s *liveSession)    { rt.sess.Store(s) }
func (rt *runningTurn) sessionLoad() *liveSession { return rt.sess.Load() }

// voidPermissions releases any bridge still waiting on a human decision.
func (rt *runningTurn) voidPermissions() { rt.voidOnce.Do(func() { close(rt.permVoid) }) }

// runTurn executes one claimed turn end to end and always tries to write an
// honest terminal state — unless the fencing token proved us stale, in which
// case writing nothing IS the honest answer (ADR-0016 §9 obligation 2).
func (l *TurnLoop) runTurn(ctx context.Context, c Claim) {
	base := context.WithoutCancel(ctx)
	tctx, tcancel := context.WithCancel(base)
	defer tcancel()

	rt := &runningTurn{loop: l, claim: c, cancel: tcancel, permVoid: make(chan struct{})}
	defer rt.voidPermissions()
	l.cur.Store(rt)
	defer l.cur.Store(nil)

	// The in-flight turn's stall observer (stallwatch.go, worker-stall-2):
	// it marks on stream traffic and on the turn's own milestones, so a peer
	// that is alive but silent is the one shape that trips it — the lab's
	// 17-minute silence, greppable after two minutes with the goroutine dump.
	// The claim loop behind this turn marks through it too, because its
	// iteration IS this turn.
	tw := newStallWatch("turn "+c.TurnID, l.log)
	tw.start()
	defer tw.stop()
	progress := func() {
		tw.mark()
		if cw := l.claimWatch; cw != nil {
			cw.mark()
		}
	}
	progress()

	// Lease renewal: every RenewInterval, fenced. Zero rows = lost. It starts
	// before the session exists because getting one can outlast the lease: a
	// kubernetes chat pod is scheduled, pulled and started first, and an
	// environment may be prepared cold — kind's chat turn lost its 30 s lease
	// to exactly that and was interrupted before the prompt was sent.
	go l.renewLoop(tctx, base, c, rt)

	sess, err := l.sessionFor(base, c, rt)
	if err != nil {
		// The error may quote the agent's stderr; redact it like any journal text.
		msg, _ := l.unitRedact(c.ConversationID)(err.Error())
		l.log.Error("session unavailable",
			slog.String("turn_id", c.TurnID), slog.String("error", msg))
		l.finish(base, c, rt, TurnOutcome{Status: events.TurnStatusFailed, Message: bounded(msg, 1024)}, false)
		return
	}

	beginInfo := sess.info
	beginInfo.Origin = rt.turnOrigin
	if err := l.store.BeginTurn(tctx, c, sess.bindingID, beginInfo); err != nil {
		l.log.Error("begin turn failed", slog.String("turn_id", c.TurnID), slog.String("error", err.Error()))
		if errors.Is(err, ErrLeaseLost) {
			rt.lostLease.Store(true)
			l.abandon(c)
			return
		}
		l.finish(base, c, rt, TurnOutcome{Status: events.TurnStatusFailed, Message: bounded(err.Error(), 512)}, false)
		return
	}

	// Transcript sink: coalesces agent text, writes tool events, all fenced.
	// It writes under the turn context — a terminal write (sink finish at
	// drain) must survive that cancellation, so the finish flush runs on a
	// detached context instead.
	snk := l.newSink(c, tctx, func() {
		// A fenced append failed while the turn was live: we are stale.
		rt.lostLease.Store(true)
		sess.cancelACP(base)
		tcancel()
	})
	rt.sinkRef.Store(snk)
	// Every stream event is turn progress: the sink emits on the dispatcher
	// goroutine, so a live peer's chunks keep the stall watch armed off, and
	// a silent peer is the only shape that lets the watch fire.
	route := snk.emit
	sess.mu.Lock()
	sess.route = func(ev domain.ConversationEvent) {
		route(ev)
		progress()
	}
	sess.turn = rt
	sess.mu.Unlock()
	for _, n := range rt.notices {
		snk.notice(n.kind, n.text)
	}

	// Cancel watch: ≤ CancelPoll plus optional journal wake-ups.
	wake := l.turnWake(tctx)
	go l.cancelWatch(tctx, base, c, rt, wake)

	reason, promptErr := sess.handle.Prompt(tctx, l.turnPrompt(base, c))
	progress()

	// A transport death that outran the turn is the one failure a reader of
	// this log must never have to reconstruct from a bare failed terminal:
	// say which session died mid-turn, so the next "worker went silent after
	// a peer close" is greppable in seconds (lab run 41789603709). Stops we
	// initiated (cancel/drain/lease loss, promptErr context.Canceled) are not
	// peer deaths — their arms already speak for themselves.
	if promptErr != nil && !errors.Is(promptErr, context.Canceled) {
		if info, ok := acp.SessionDisconnect(sess.handle); ok {
			l.log.Warn("acp session died mid-turn; ending the turn failed instead of waiting on a dead harness",
				slog.String("turn_id", c.TurnID),
				slog.String("conversation_id", c.ConversationID),
				slog.String("reason", info.Reason),
				slog.String("detail", bounded(info.Detail, 240)),
			)
		}
	}

	// Let trailing stream updates arrive — still routed to the sink —
	// before the transcript closes; updates racing the turn result would
	// otherwise be dropped.
	<-l.clock.After(l.cfg.Quiesce)
	sess.mu.Lock()
	sess.route = nil
	sess.turn = nil
	sess.mu.Unlock()

	outcome := l.mapOutcome(rt, reason, promptErr)
	finctx, fincancel := context.WithTimeout(context.WithoutCancel(tctx), 15*time.Second)
	snk.finish(finctx, outcome.Status == events.TurnStatusCompleted)
	fincancel()

	// Agent mail (ADR-0072): a completed, mail-allowed turn's whole answer is
	// scanned for mail commands BEFORE the terminal event, so every
	// conversation.mail.asked row precedes conversation.turn.completed in the
	// journal. Rejections are noticed after the finish: the notice is a new
	// turn on this conversation, and this one must be terminal first (the
	// one-active-turn index is the DB saying so).
	var rejected []MailResult
	if outcome.Status == events.TurnStatusCompleted && c.MailAllowed && l.mail != nil && !rt.lostLease.Load() {
		rejected = l.dispatchMail(base, c, rt, snk.fullText())
	}

	l.finish(base, c, rt, outcome, errors.Is(promptErr, context.Canceled) || rt.lostLease.Load())
	// ADR-0092: the turn just used this session — refresh its idle stamp
	// (after the terminal state write) so the reap timer counts only the
	// time the session sits unused.
	if !rt.lostLease.Load() {
		sess.lastUsed.Store(l.nowFn().UnixNano())
	}

	if len(rejected) > 0 && !rt.lostLease.Load() {
		l.mailNotice(base, c.ConversationID, MailRejectionPrompt(rejected), c.SubmittedBy)
	}

	if rt.lostLease.Load() {
		l.abandon(c)
		return
	}
	if outcome.Status == events.TurnStatusFailed || rt.shutdown.Load() {
		// The process is being retired either way (drain) or may be wedged
		// (failure): do not leave a live instance bound.
		l.closeSession(base, sess, outcomeReasonForSession(outcome))
	}
}

// mapOutcome picks the honest terminal status from the turn's flags and the
// harness answer.
func (l *TurnLoop) mapOutcome(rt *runningTurn, reason domain.StopReason, promptErr error) TurnOutcome {
	switch {
	case rt.lostLease.Load():
		return TurnOutcome{} // nothing is ours to write any more
	case rt.shutdown.Load():
		// ACP may answer anything when we initiated the stop; the honest
		// word is "interrupted" — we are leaving, outcome unknown (J7).
		return TurnOutcome{Status: events.TurnStatusInterrupted, Reason: events.InterruptShutdown}
	case promptErr != nil:
		return TurnOutcome{Status: events.TurnStatusFailed, Message: bounded(rt.redactLabel(promptErr.Error()), 512)}
	case rt.cancelRequested.Load() || reason == domain.StopCancelled:
		requestedBy := ""
		if p := rt.cancelledBy.Load(); p != nil {
			requestedBy = *p
		}
		stop := string(reason)
		if reason == domain.StopEndTurn {
			stop = "cancelled" // the cancel is why this turn stopped, not the harness
		}
		return TurnOutcome{Status: events.TurnStatusCancelled, StopReason: stop, RequestedBy: requestedBy}
	default:
		return TurnOutcome{Status: events.TurnStatusCompleted, StopReason: string(reason)}
	}
}

// finish writes the terminal state + event. The write is fenced; ErrLeaseLost
// here means a newer owner already spoke for this turn, so we log and stop.
func (l *TurnLoop) finish(base context.Context, c Claim, rt *runningTurn, o TurnOutcome, forceInterruptedOnCtxErr bool) {
	if rt != nil && rt.lostLease.Load() {
		return
	}
	if o.Status == "" {
		return
	}
	ctx, cancel := context.WithTimeout(base, 10*time.Second)
	defer cancel()
	if rt != nil {
		rt.terminal.Store(true)
	}
	if err := l.store.FinishTurn(ctx, c, o); err != nil {
		if errors.Is(err, ErrLeaseLost) {
			l.log.Warn("terminal write rejected: lease lost", slog.String("turn_id", c.TurnID))
			rt.lostLease.Store(true)
			return
		}
		l.log.Error("terminal write failed", slog.String("turn_id", c.TurnID), slog.String("error", err.Error()))
	}
	// The M3 unit boundary. It runs *after* the terminal write and never
	// interferes with it: contract deviation D9 says an M3 failure loses
	// artifacts, not edits, and the edits are durable in the run ref the moment
	// the turn is. Cleanup itself is unconditional — the secret-removal assertion
	// does not care whether the turn completed, failed or was cancelled.
	if l.units != nil {
		l.captureAndRelease(base, c)
	}
}

// abandon drops a session whose worker no longer owns the turn: never write
// for the turn again, and retire the process without touching bindings
// (the new owner's recordBinding closes ours honestly).
func (l *TurnLoop) abandon(c Claim) {
	l.mu.Lock()
	s := l.live[c.ConversationID]
	if s != nil {
		delete(l.live, c.ConversationID)
	}
	l.mu.Unlock()
	if s != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			s.cancelACP(ctx)
			_ = s.handle.Close()
		}()
	}
}

// renewLoop renews the lease every RenewInterval; a rejected renewal is the
// authoritative word that we are stale.
func (l *TurnLoop) renewLoop(tctx, base context.Context, c Claim, rt *runningTurn) {
	// The renewal loop's own stall observer: it marks on every iteration, so
	// it fires only when the renewal itself cannot iterate (a wedged store
	// contact) — the in-flight turn's silence is the turn watch's job.
	rw := newStallWatch("lease renewal "+c.TurnID, l.log)
	rw.start()
	defer rw.stop()
	for {
		select {
		case <-tctx.Done():
			return
		case <-l.clock.After(l.cfg.RenewInterval):
		}
		rw.mark()
		ctx, cancel := context.WithTimeout(base, l.cfg.RenewInterval)
		err := l.store.RenewLease(ctx, c)
		cancel()
		if errors.Is(err, ErrLeaseLost) && rt.terminal.Load() {
			return // the terminal write released the lease
		}
		if errors.Is(err, ErrLeaseLost) {
			l.log.Warn("lease lost; stopping all writes for the turn", slog.String("turn_id", c.TurnID))
			rt.lostLease.Store(true)
			if s := rt.sessionLoad(); s != nil {
				s.cancelACP(base)
			}
			rt.cancel()
			return
		}
		if err != nil {
			l.log.Warn("lease renewal failed (retrying next tick)",
				slog.String("turn_id", c.TurnID), slog.String("error", err.Error()))
		}
	}
}

// cancelWatch re-reads this turn's cancel flag on a ≤1 s tick and on journal
// wake-ups, and forwards the first sighting into ACP session/cancel.
func (l *TurnLoop) cancelWatch(tctx, base context.Context, c Claim, rt *runningTurn, wake <-chan struct{}) {
	for {
		at, ok, err := l.store.CancelRequested(tctx, c)
		switch {
		case errors.Is(err, ErrLeaseLost) && rt.terminal.Load():
			return // the terminal write released the lease: the turn is over
		case errors.Is(err, ErrLeaseLost):
			l.log.Warn("lease lost (cancel watch); stopping all writes for the turn", slog.String("turn_id", c.TurnID))
			rt.lostLease.Store(true)
			if s := rt.sessionLoad(); s != nil {
				s.cancelACP(base)
			}
			rt.cancel()
			return
		case err != nil:
			if tctx.Err() != nil {
				return
			}
		case ok && !at.IsZero():
			if !rt.cancelRequested.Swap(true) {
				l.log.Info("cancel requested; forwarding session/cancel",
					slog.String("turn_id", c.TurnID), slog.String("requested_at", at.UTC().Format(time.RFC3339)))
				// Attribute the cancel to whoever holds the control lock now:
				// both /cancel and a takeover route through it (ADR-0016 §5),
				// and the transfer happens before the worker can observe the
				// flag.
				if uid, found, err := l.store.ControllerUser(base, c.ConversationID); err == nil && found && uid != "" {
					rt.cancelledBy.Store(&uid)
				}
				if s := rt.sessionLoad(); s != nil {
					s.cancelACP(base)
				}
				// The controller said stop; a human decision still pending on
				// this turn's prompt is moot the moment we forward the cancel.
				rt.voidPermissions()
			}
			// Keep watching: a second sighting adds nothing, and the
			// harness closing the turn ends Prompt().
		}
		select {
		case <-tctx.Done():
			return
		case <-wake:
		case <-l.clock.After(l.cfg.CancelPoll):
		}
	}
}

// turnWake subscribes to journal notifications for one turn's lifetime.
func (l *TurnLoop) turnWake(ctx context.Context) <-chan struct{} {
	if l.wake == nil {
		return nil
	}
	ch, stop, err := l.wake(ctx)
	if err != nil {
		return nil
	}
	go func() {
		<-ctx.Done()
		stop()
	}()
	return ch
}

// decidePermission is the durable bridge for one permission prompt. Under
// `ask` it is the human bridge: insert + event, wait for the controller's
// decision (wake/poll), and close honestly on deadline or turn cancel. Only
// this worker ever speaks ACP, so the DB row is the handoff point.
//
// Under `deny`, `preapproved_within_sandbox`, `autonomous_within_sandbox`
// (ADR-0069; its launcher sends no prompt, so this arm is defensive) and,
// defensively, any mode that reaches here without a human owner, the answer
// is policy, not a person: the request is still opened — so conversation.permission.requested
// is journaled and the verdict is visible — and then closed immediately
// `decided` with the policy's own option, the row naming the policy as
// decider (ADR-0039 Option A). Nobody is ever asked, so the turn must not
// sit pending until expiry waiting for a controller who was never consulted
// (that is how a deny became an ask in a live run).
// redactTitle masks a permission prompt's title like every journalled text
// (materialized secrets, orchestrator tokens): the title is stored and shown
// to every reader of the chat.
//
// Redaction rewrites the text the orchestrator answer gate later classifies
// (it reads the stored title), so a title that lost a secret is marked
// unverified: the gate must not judge a command it cannot see whole.
func (rt *runningTurn) redactTitle(title string) string {
	out, n := rt.redactText(title)
	if n > 0 {
		out = domain.MarkUnverified(out, "a secret was redacted from the title")
	}
	return out
}

// redactText masks journalled text that is not a permission title (option
// labels, failure messages): no unverified note, which would be false there.
func (rt *runningTurn) redactText(text string) (string, int) {
	return rt.loop.unitRedact(rt.claim.ConversationID)(text)
}

// redactLabel is redactText for a call site that only needs the text.
func (rt *runningTurn) redactLabel(text string) string {
	out, _ := rt.redactText(text)
	return out
}

func (rt *runningTurn) decidePermission(ctx context.Context, p domain.PermissionPrompt) (domain.PermissionChoice, error) {
	l := rt.loop
	c := rt.claim
	options := make([]events.PermissionOption, 0, len(p.Options))
	for _, o := range p.Options {
		options = append(options, events.PermissionOption{OptionID: o.OptionID, Label: rt.redactLabel(o.Label), Kind: o.Kind})
	}
	deadline := l.now().Add(l.cfg.PermissionTTL)
	requestID, err := l.store.OpenPermission(ctx, c, PermissionOpen{
		// The ACP JSON-RPC request id never reaches the client handler, so
		// the durable row invents one: unique per prompt by construction
		// (UNIQUE (turn_id, acp_request_id) is the backstop).
		ACPRequestID: fmt.Sprintf("%s-%d", safeKey(p.ToolCallID), l.now().UnixNano()),
		ToolCallID:   p.ToolCallID,
		Title:        boundedTitle(rt.redactTitle(p.Title), 200),
		Kind:         p.Kind,
		Options:      options,
		Deadline:     deadline,
	})
	if err != nil {
		return domain.PermissionChoice{}, err
	}

	if c.PermissionMode != "ask" {
		// Answered by policy (ADR-0039 Option A): the request is still opened —
		// so conversation.permission.requested is journaled and the verdict is
		// visible — and then closed `decided` with the policy's own option, the
		// row naming the policy as decider (decided_by_kind='policy'). Nobody
		// is ever asked, so the turn must not sit pending until expiry waiting
		// for a controller who was never consulted (that is how a deny became
		// an ask in a live run).
		//
		// Option selection is by KIND, never label or id (domain.PermissionOption
		//'s rule, mirrored from pickKind in agentturn_seams.go): deny prefers
		// reject_once then reject_always; preapproved prefers allow_once then
		// allow_always. No option of the policy's kinds (or a mode the policy
		// knows no option for) falls back to today's cancelled close — the
		// honest "nobody said yes", never a fabricated option id.
		kinds := policyOptionKinds(c.PermissionMode)
		if optionID := pickPolicyOption(p.Options, kinds); optionID != "" {
			final, _, cerr := l.store.DecidePermissionByPolicy(ctx, c, requestID, optionID, c.PermissionMode)
			if cerr != nil {
				l.log.Warn("recording policy permission decision failed",
					slog.String("request_id", requestID),
					slog.String("permission_mode", c.PermissionMode),
					slog.String("error", cerr.Error()))
				return domain.PermissionChoice{}, nil
			}
			return domain.PermissionChoice{OptionID: final.OptionID}, nil
		}
		_, _, cerr := l.store.ClosePermission(ctx, c, requestID, events.PermissionStatusCancelled)
		if cerr != nil {
			l.log.Warn("closing policy-denied permission failed",
				slog.String("request_id", requestID),
				slog.String("permission_mode", c.PermissionMode),
				slog.String("error", cerr.Error()))
		}
		return domain.PermissionChoice{}, nil
	}

	// ADR-0016 § 5: an `ask` verdict belongs to this conversation's
	// controller, and the answer route is controller-only (a prompt raised
	// while control is held by `none` has nobody who can legally answer it).
	// Parking it for the full PermissionTTL anyway is what made a mailed chat
	// look wedged — the design-3d leg watched `git ls-files` prompts expire
	// twice, two minutes apiece, before the asked agent answered a one-sentence
	// question. Nobody driving IS the answer "no", so it is said now, and
	// journalled with the rule that said it.
	//
	// A person who means to approve an edit takes control first — that is
	// ADR-0072 § 4's own instruction — and every prompt raised while they hold
	// the wheel keeps waiting the whole TTL for their answer.
	if !l.someoneIsDriving(ctx, c) {
		if optionID := pickPolicyOption(p.Options, policyOptionKinds("deny")); optionID != "" {
			final, _, cerr := l.store.DecidePermissionByPolicy(ctx, c, requestID, optionID, policyNobodyDriving)
			if cerr != nil {
				l.log.Warn("recording the no-controller refusal failed",
					slog.String("request_id", requestID), slog.String("error", cerr.Error()))
				return domain.PermissionChoice{}, nil
			}
			return domain.PermissionChoice{OptionID: final.OptionID}, nil
		}
		// The harness offered nothing to refuse with. That is the same honest
		// "nobody said yes" the policy branch already closes with, never a
		// fabricated option.
		if _, _, cerr := l.store.ClosePermission(ctx, c, requestID, events.PermissionStatusCancelled); cerr != nil {
			l.log.Warn("closing the unanswerable prompt failed",
				slog.String("request_id", requestID), slog.String("error", cerr.Error()))
		}
		return domain.PermissionChoice{}, nil
	}

	wake := l.turnWake(ctx)
	tick := l.clock.After(l.cfg.PermissionPoll)
	for {
		state, err := l.store.PermissionState(ctx, requestID)
		if err != nil && ctx.Err() == nil {
			l.log.Warn("permission state read failed; retrying", slog.String("request_id", requestID), slog.String("error", err.Error()))
		}
		if err == nil && state.Status != events.PermissionStatusPending {
			switch state.Status {
			case events.PermissionStatusDecided:
				return domain.PermissionChoice{OptionID: state.OptionID}, nil
			default: // expired/closed by someone else: nobody will answer
				return domain.PermissionChoice{}, nil
			}
		}

		expired := l.now().After(deadline)
		var moot bool
		select {
		case <-ctx.Done():
			moot = true
		case <-rt.permVoid:
			moot = true
		case <-wake:
		case <-tick:
			expired = expired || l.now().After(deadline)
		}
		if moot {
			// Turn cancelled or ending while the prompt was open: close it
			// as cancelled with a detached write (ADR-0016 §5).
			dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer dcancel()
			final, _, cerr := l.store.ClosePermission(dctx, c, requestID, events.PermissionStatusCancelled)
			if cerr != nil {
				l.log.Warn("closing pending permission failed", slog.String("request_id", requestID), slog.String("error", cerr.Error()))
			} else if final.Status == events.PermissionStatusDecided {
				return domain.PermissionChoice{OptionID: final.OptionID}, nil
			}
			return domain.PermissionChoice{}, errors.New("worker: permission prompt cancelled with the turn")
		}
		if expired {
			dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			final, closed, cerr := l.store.ClosePermission(dctx, c, requestID, events.PermissionStatusExpired)
			dcancel()
			if cerr != nil {
				l.log.Warn("expiring permission failed", slog.String("request_id", requestID), slog.String("error", cerr.Error()))
			}
			if final.Status == events.PermissionStatusDecided {
				return domain.PermissionChoice{OptionID: final.OptionID}, nil
			}
			_ = closed
			// Expired → offer the agent a rejection it can act on rather
			// than a fabricated option: the cancelled outcome is the honest
			// "nobody said yes".
			return domain.PermissionChoice{}, nil
		}
		tick = l.clock.After(l.cfg.PermissionPoll)
	}
}

// now is clock-adjacent: durations come from Clock.After, instants for
// deadlines from the wall clock (tests pin TTLs, not times).
func (l *TurnLoop) now() time.Time { return time.Now() }

// policyNobodyDriving is the `decided_by_policy` name on a prompt the worker
// closed because the conversation had no controller: ADR-0039 keeps a policy
// verdict as durable as a human one, and this names the rule, never a person.
const policyNobodyDriving = "ask_without_controller"

// someoneIsDriving reports whether a person holds the wheel on this turn's
// conversation — the only party the answer route accepts (ADR-0016 § 5, and
// `POST …/permissions/{requestId}` is controller-only). A control read that
// failed answers as if someone IS driving: a database blip must not refuse an
// agent's tool call on a human's behalf, and the prompt then simply waits the
// deadline it was opened with.
func (l *TurnLoop) someoneIsDriving(ctx context.Context, c Claim) bool {
	uid, _, err := l.store.ControllerUser(ctx, c.ConversationID)
	if err != nil {
		l.log.Warn("permission prompt: control read failed; waiting the deadline out",
			slog.String("conversation_id", c.ConversationID), slog.String("error", err.Error()))
		return true
	}
	return uid != ""
}

// pickPolicyOption mirrors the attempt path's pickKind
// (internal/store/postgres/agentturn_seams.go): choose by KIND, never label
// or id — observed harness ids disagree with their kinds (Codex names its
// reject option literally "cancel") — trying each kind in the policy's
// preference order and returning the matching option's id ("" when no option
// offers the policy a compatible choice).
func pickPolicyOption(options []domain.PermissionOption, kinds []string) string {
	for _, k := range kinds {
		for _, o := range options {
			if o.Kind == k {
				return o.OptionID
			}
		}
	}
	return ""
}

// policyOptionKinds names the option kinds each recorded permission mode
// prefers, in order. `ask` never reaches the policy bridge (a human owns
// it); an unknown mode gets no kinds and falls to the honest cancelled
// close.
func policyOptionKinds(mode string) []string {
	switch mode {
	case "deny":
		return []string{"reject_once", "reject_always"}
	case "preapproved_within_sandbox":
		return []string{"allow_once", "allow_always"}
	case "autonomous_within_sandbox":
		// ADR-0069: the never-asks launcher sends no prompt, so this arm is
		// defensive — but if one arrives, the MODE answers it and the row
		// names the mode (never a person): the claim is the sandbox.
		return []string{"allow_once", "allow_always"}
	}
	return nil
}

func safeKey(s string) string {
	if s == "" {
		return "request"
	}
	return s
}

func bounded(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) { // never split a rune
		cut--
	}
	return s[:cut] + "…"
}

// boundedTitle bounds a permission prompt's title to max bytes and ALWAYS
// ends the result with an unverified note, so a cut title can never be
// classified routine by domain.ClassifyPrompt: the cut hides whatever was
// cut off, and the gate (which sees only the stored, cut title) must refuse.
// The note is either the title's own trailing " (unverified: …)" note that
// domain.MarkUnverified appends (kept only when it ends with ")" and fits
// within max/2), or the generic " (unverified: the title was cut)" note.
// Agent text shaped like a note is thus only kept as display: the gate still
// refuses, because the note marks the title unverified. The head (the title
// without a kept note suffix) is cut like bounded with the budget that is
// left after the note and the "…" marker, so the result is <= max bytes; a
// budget that is too small yields just "…" (also never routine).
func boundedTitle(s string, max int) string {
	if len(s) <= max {
		return s
	}
	generic := domain.UnverifiedNote + "the title was cut)"
	note := generic
	head := s
	if i := strings.LastIndex(s, domain.UnverifiedNote); i >= 0 && strings.HasSuffix(s[i:], ")") && len(s[i:])+len(generic) <= max/2 {
		// The title's own trailing note is kept (it may be agent text shaped
		// like a note), and the generic note always follows it, so the card
		// never shows only words the agent chose.
		note = s[i:] + generic
		head = s[:i]
	}
	budget := max - len(note) - len("…")
	if budget <= 0 {
		return "…" // too small for a note; a cut title is still never routine
	}
	return bounded(head, budget) + note
}

// outputPreview is a tool update's journaled output. Only the final update
// (completed or failed) keeps its end: each update is redacted on its own, so
// an in-progress update's tail next to the following update's head could
// rebuild a secret split across the two (the UI joins update previews), and a
// head-only cut keeps that exposure where it was before ADR-0095.
func outputPreview(output, status string, max int) string {
	if isTerminalToolStatus(status) {
		return boundedHeadTail(output, max)
	}
	return bounded(output, max)
}

func isTerminalToolStatus(status string) bool { return status == "completed" || status == "failed" }

// boundedHeadTail bounds a tool's output preview to max bytes but keeps its
// end: a command's result (go test's ok/FAIL lines, an exit status) is last,
// so a head-only cut hid exactly what a reader (the orchestrator, ADR-0095)
// needs. A quarter of the budget keeps the start, the rest the end, and both
// cuts fall on UTF-8 boundaries.
func boundedHeadTail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	const gap = "\n…\n"
	if max <= len(gap)+8 {
		return bounded(s, max)
	}
	head := (max - len(gap)) / 4
	tail := max - len(gap) - head
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	from := len(s) - tail
	for from < len(s) && !utf8.RuneStart(s[from]) {
		from++
	}
	return s[:head] + gap + s[from:]
}

// --------------------------------------------------------- event builders

func sessionConnectedEvent(c Claim, bindingID string, info domain.SessionInfo) TurnEvent {
	return TurnEvent{
		Type:      events.TypeAgentSessionConnected,
		ActorKind: events.ActorKindWorker,
		ActorID:   c.WorkerID,
		Payload: events.SessionConnectedPayload{
			ConversationID:    c.ConversationID,
			BindingID:         bindingID,
			WorkerID:          c.WorkerID,
			ACPSessionID:      info.ACPSessionID,
			ProtocolVersion:   info.ProtocolVersion,
			LauncherID:        info.LauncherID,
			LauncherVersion:   info.LauncherVersion,
			SessionOrigin:     info.Origin,
			AgentCapabilities: info.AgentCapabilities,
		},
	}
}

func sessionDisconnectedEvent(conversationID, bindingID, workerID, acpSessionID, reason string) TurnEvent {
	return TurnEvent{
		Type:      events.TypeAgentSessionDisconnected,
		ActorKind: events.ActorKindWorker,
		ActorID:   workerID,
		Payload: events.SessionDisconnectedPayload{
			ConversationID: conversationID,
			BindingID:      bindingID,
			WorkerID:       workerID,
			ACPSessionID:   acpSessionID,
			Reason:         reason,
		},
	}
}

func outcomeReasonForSession(o TurnOutcome) string {
	switch o.Status {
	case events.TurnStatusInterrupted:
		return events.InterruptShutdown
	default:
		return "process_exited"
	}
}
