package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dbirks/communication/internal/agent/acp"
	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/events"
)

// M2 cadence defaults (ADR-0016 §3): a 30 s lease renewed every 10 s, a
// cancel poll no slower than 1 s, and a 300 ms text-coalescing idle window.
const (
	DefaultLeaseTTL      = 30 * time.Second
	DefaultRenewInterval = 10 * time.Second
	DefaultClaimInterval = time.Second
	DefaultCancelPoll    = 500 * time.Millisecond
	DefaultIdleFlush     = 300 * time.Millisecond
	// DefaultQuiesce is how long the runner waits after Prompt returns for
	// trailing stream updates to arrive before closing the transcript, so
	// chunks racing the turn result are not lost.
	DefaultQuiesce = 200 * time.Millisecond
	// DefaultPermissionTTL bounds how long a human prompt stays actionable.
	// It is the human-scale window (docs/testing/claude-ask-mode-2026-11-11):
	// two minutes was a machine timeout wearing a human's job, so the default
	// is ten and the operator can move it with COMMUNICATION_WORKER_PERMISSION_TTL.
	DefaultPermissionTTL  = 10 * time.Minute
	DefaultPermissionPoll = 500 * time.Millisecond
	// DefaultSessionIdle is how long a live agent session may sit between
	// turns before the loop reaps it (ADR-0092 idle timeout): under the
	// kubernetes launcher an idle session is a pod held open, so an unused
	// conversation is reclaimed and its next turn starts a new session.
	DefaultSessionIdle = 30 * time.Minute
	// DefaultMaxChunkBytes bounds one conversation.message.agent row; a
	// longer flush is split into ordered chunks.
	DefaultMaxChunkBytes = 8 * 1024
	// DefaultMaxPreviewBytes bounds tool input/output previews in the
	// journal (payloads carry previews only, ADR-0016 §7).
	DefaultMaxPreviewBytes = 512
)

// TurnConfig tunes the loop; zero values take the defaults above.
type TurnConfig struct {
	LeaseTTL      time.Duration
	RenewInterval time.Duration
	ClaimInterval time.Duration
	CancelPoll    time.Duration
	IdleFlush     time.Duration
	Quiesce       time.Duration
	// PermissionTTL at its zero value comes from EnvPermissionTTL, then
	// DefaultPermissionTTL; the env value is validated against
	// Min/MaxPermissionTTL at startup (a programmatically set value —
	// tests, embedders — is trusted as-is).
	PermissionTTL   time.Duration
	PermissionPoll  time.Duration
	MaxChunkBytes   int
	MaxPreviewBytes int

	// SessionIdle bounds how long a live agent session may sit between
	// turns before reapIdle closes it (ADR-0092); the next turn on the
	// conversation simply starts a new session through sessionFor. The
	// zero value takes DefaultSessionIdle.
	SessionIdle time.Duration

	// AskModeID maps a launcher id to the session mode that makes it send
	// permission requests (the launcher registry's knowledge, injected so
	// this package imports no protocol SDK). It must return "" for
	// launchers with no verified prompting mode; the runner then refuses to
	// run an ask profile on that launcher rather than silently running a
	// never-asks default (docs/compatibility/ACP.md).
	AskModeID func(launcherID string) string
}

// EnvPermissionTTL names the operator knob for the human approval window:
// a Go duration (e.g. "30m"), clamped to Min..MaxPermissionTTL. An
// unparseable or out-of-range value is a startup error naming the variable —
// a worker that silently widened or narrowed its own approval window is how
// a "nobody answered" policy stops being one.
const EnvPermissionTTL = "COMMUNICATION_WORKER_PERMISSION_TTL"

// Min and MaxPermissionTTL bound the operator-configurable approval window:
// below 30 s no human can react, above 1 h the turn is parked past any
// reasonable wait and the agent's session is better spent elsewhere.
const (
	MinPermissionTTL = 30 * time.Second
	MaxPermissionTTL = time.Hour
)

// ParsePermissionTTL resolves one COMMUNICATION_WORKER_PERMISSION_TTL value:
// empty (unset or blank) takes DefaultPermissionTTL; anything else must be a
// Go duration within Min..MaxPermissionTTL, and every error names the
// variable so a failing worker's log says which knob to fix.
func ParsePermissionTTL(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultPermissionTTL, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s %q is not a duration: %w", EnvPermissionTTL, raw, err)
	}
	if d < MinPermissionTTL || d > MaxPermissionTTL {
		return 0, fmt.Errorf("%s %s is outside %s..%s", EnvPermissionTTL, d, MinPermissionTTL, MaxPermissionTTL)
	}
	return d, nil
}

// normalise fills the cadence defaults and resolves the permission window
// (zero → EnvPermissionTTL → DefaultPermissionTTL), rejecting a window
// outside Min..MaxPermissionTTL. withDefaults is the same without the env
// read or the refusal, for callers that only borrow the chunking cadence.
func (c TurnConfig) normalise() (TurnConfig, error) {
	raw := c.PermissionTTL
	c = c.withDefaults()
	if raw <= 0 {
		d, err := ParsePermissionTTL(os.Getenv(EnvPermissionTTL))
		if err != nil {
			return c, err
		}
		c.PermissionTTL = d
	}
	return c, nil
}

func (c TurnConfig) withDefaults() TurnConfig {
	if c.LeaseTTL <= 0 {
		c.LeaseTTL = DefaultLeaseTTL
	}
	if c.RenewInterval <= 0 {
		c.RenewInterval = DefaultRenewInterval
	}
	if c.ClaimInterval <= 0 {
		c.ClaimInterval = DefaultClaimInterval
	}
	if c.CancelPoll <= 0 {
		c.CancelPoll = DefaultCancelPoll
	}
	if c.IdleFlush <= 0 {
		c.IdleFlush = DefaultIdleFlush
	}
	if c.Quiesce <= 0 {
		c.Quiesce = DefaultQuiesce
	}
	if c.PermissionTTL <= 0 {
		c.PermissionTTL = DefaultPermissionTTL
	}
	if c.PermissionPoll <= 0 {
		c.PermissionPoll = DefaultPermissionPoll
	}
	if c.SessionIdle <= 0 {
		c.SessionIdle = DefaultSessionIdle
	}
	if c.MaxChunkBytes <= 0 {
		c.MaxChunkBytes = DefaultMaxChunkBytes
	}
	if c.MaxPreviewBytes <= 0 {
		c.MaxPreviewBytes = DefaultMaxPreviewBytes
	}
	if c.AskModeID == nil {
		c.AskModeID = func(string) string { return "" }
	}
	return c
}

// TurnLoop claims and executes conversation turns for one worker process:
// claim → ensure live session → stream the transcript fenced on the lease
// triple → honest terminal state (ADR-0016 §3/§6, 02 "Scheduling and
// recovery"). It turns are executed one at a time per process — M2 has no
// capacity accounting, and one-active-turn-per-conversation means parallel
// turns would only interleave transcripts on one database.
type TurnLoop struct {
	cfg   TurnConfig
	store TurnStore
	spawn domain.AgentSessionFactory
	work  WorkspacePrep
	// units is the M3 execution-unit service; nil keeps M2's behaviour
	// (workspace.Prepare, an unsandboxed launch). It is a collaborator rather
	// than a replacement of `work` because a worker started without nono,
	// without volumes or in `disabled` mode still has to run turns, and the
	// difference between those two shapes is configuration, not a code fork.
	units *UnitService
	// liveUnits tracks the live unit per conversation so the turn-end hook can
	// capture and clean it up. Guarded by mu; nil when no unit service is wired.
	liveUnits map[string]*Unit
	// liveFolders is the same map for ADR-0096 § 3's in-place turns: no unit is
	// captured at turn end, but the directory's state is recorded, and the record
	// needs the run the turn launched into (its start-of-turn reading is the
	// comparison the end-of-turn line is judged against). Lazily allocated,
	// because a worker that never sees a folder turn never needs the map.
	liveFolders map[string]*folderTurnRecord

	clock Clock
	// nowFn is the wall clock for the idle-session reap (ADR-0092);
	// tests inject a deterministic source via WithTurnNow.
	nowFn func() time.Time
	log   *slog.Logger

	// wake is optional journal-traffic notification (LISTEN); nil falls
	// back to pure polling (ADR-0016: "LISTEN/NOTIFY is only a wake-up
	// optimization"). Same shape as postgres.EventWake.Watch.
	wake func(ctx context.Context) (<-chan struct{}, func(), error)

	// idFn resolves this worker's id after registration (the loop starts
	// when the registry row exists).
	idFn func() string

	// mail is the agent-mail port (ADR-0072): nil unless the store speaks
	// it (the real postgres.TurnStore does once migration 00026 is applied;
	// a fake that does not simply never dispatches). Resolved by a type
	// assertion in NewTurnLoop so no worker wiring names it.
	mail MailPort
	// mailBox is the ADR-0072 § 12 read of a conversation's asked-side state.
	// Resolved by the same kind of type assertion as `mail` (a store that does
	// not speak it leaves every workspace read-write, which is what a worker
	// before migration 00026 has always done).
	mailBox MailSandboxPort
	// orch is the ADR-0095 orchestrator wiring (zero: off).
	orch OrchestratorConfig
	// visuals is the ADR-0097 § 2 wiring: a per-turn token for a profile that
	// opted in (zero: off — no mint, no token file, no word of it in the prompt).
	visuals VisualsConfig

	mu     sync.Mutex
	live   map[string]*liveSession // conversation id → live agent instance
	stopCh chan struct{}           // closed by Drain: stop claiming
	closed bool

	// claimWatch is the stall observer for this loop's claim iterations
	// (stallwatch.go, worker-stall-2): it also marks on the in-flight turn's
	// stream progress, because the claim loop's iteration IS that turn — a
	// turn wedged behind a silent peer is a claim loop that cannot iterate.
	// Set in Start; nil before then (in-process tests that drive runTurn
	// directly) keeps the marks a no-op.
	claimWatch *stallWatch

	// running tracks the in-flight runTurn for drain.
	running sync.WaitGroup
	cur     atomic.Pointer[runningTurn]

	turnsDone atomic.Int64
}

// TurnOption customises a TurnLoop.
type TurnOption func(*TurnLoop)

// WithUnits runs the loop on M3 execution units: worktrees from project
// mirrors, APM staging, secret materialization and a sandbox-verified launch.
// Passing nil is not a way to run unsandboxed — it is the M2 path, and the
// worker only takes it when the enforcement mode is `disabled`.
func WithUnits(u *UnitService) TurnOption {
	return func(l *TurnLoop) {
		l.units = u
	}
}

// WithTurnClock replaces the loop's clock (tests drive cadence).
func WithTurnClock(c Clock) TurnOption {
	return func(l *TurnLoop) {
		if c != nil {
			l.clock = c
		}
	}
}

// WithTurnNow replaces the wall clock used by the idle-session reap
// (ADR-0092); tests advance it to drive the idle timeout deterministically.
// It is a separate source from the Clock (which only offers After) and from
// runner.go's now() (whose tests pin TTLs, not times).
func WithTurnNow(f func() time.Time) TurnOption {
	return func(l *TurnLoop) {
		if f != nil {
			l.nowFn = f
		}
	}
}

// WithTurnLogger replaces the loop logger; nil keeps slog.Default.
func WithTurnLogger(l *slog.Logger) TurnOption {
	return func(t *TurnLoop) {
		if l != nil {
			t.log = l
		}
	}
}

// WithJournalWake wires a wake-up source (postgres.EventWake.Watch) so
// cancel requests and permission decisions are noticed between poll ticks.
func WithJournalWake(watch func(ctx context.Context) (<-chan struct{}, func(), error)) TurnOption {
	return func(l *TurnLoop) { l.wake = watch }
}

// WithMail overrides the agent-mail port (ADR-0072). Tests inject a fake;
// production relies on the store assertion in NewTurnLoop.
func WithMail(m MailPort) TurnOption {
	return func(l *TurnLoop) { l.mail = m }
}

// WithMailSandbox overrides the § 12 read-only state reader. Tests inject it;
// production relies on the store assertion in NewTurnLoop.
func WithMailSandbox(p MailSandboxPort) TurnOption {
	return func(l *TurnLoop) { l.mailBox = p }
}

// NewTurnLoop validates its ports and returns an idle loop.
func NewTurnLoop(cfg TurnConfig, store TurnStore, spawn domain.AgentSessionFactory, work WorkspacePrep, workerID func() string, opts ...TurnOption) (*TurnLoop, error) {
	if store == nil {
		return nil, errors.New("worker: turn loop requires a store")
	}
	if spawn == nil {
		return nil, errors.New("worker: turn loop requires a session factory")
	}
	if work == nil {
		return nil, errors.New("worker: turn loop requires a workspace preparer")
	}
	if workerID == nil {
		return nil, errors.New("worker: turn loop requires a worker-id provider")
	}
	cfg, err := cfg.normalise()
	if err != nil {
		return nil, fmt.Errorf("worker: turn loop config: %w", err)
	}
	l := &TurnLoop{
		cfg:    cfg,
		store:  store,
		spawn:  spawn,
		work:   work,
		clock:  realClock{},
		nowFn:  time.Now,
		log:    slog.Default(),
		idFn:   workerID,
		live:   map[string]*liveSession{},
		stopCh: make(chan struct{}),
	}
	if m, ok := store.(MailPort); ok {
		l.mail = m
	}
	if p, ok := store.(MailSandboxPort); ok {
		l.mailBox = p
	}
	for _, o := range opts {
		o(l)
	}
	return l, nil
}

// Start runs the claim loop until ctx ends or Drain is called. It returns
// nil after a clean stop; it is meant to run on its own goroutine, started
// once the worker registration produced an id.
func (l *TurnLoop) Start(ctx context.Context) error {
	workerID := l.idFn()
	if workerID == "" {
		return errors.New("worker: turn loop started before the worker registered")
	}
	if ctx == nil {
		return errors.New("worker: Start requires a context")
	}
	l.log.Info("turn loop starting",
		slog.String("worker_id", workerID),
		slog.Duration("lease_ttl", l.cfg.LeaseTTL),
		slog.Duration("renew", l.cfg.RenewInterval),
	)
	// The claim loop's stall observer (stallwatch.go): one WARN, with the
	// process's goroutine dump, if this loop stops iterating — the lab's
	// 17-minute silence must be greppable in two minutes, not discovered at
	// teardown.
	l.claimWatch = newStallWatch("turn claim loop", l.log)
	l.claimWatch.start()
	defer l.claimWatch.stop()
	// Journal wake-ups (cancel/permission decisions) refresh both watches
	// early; without them the ≤1 s polls carry the load.
	wakeCtx, wakeStop := context.WithCancel(ctx)
	defer wakeStop()
	var wakes <-chan struct{}
	if l.wake != nil {
		if ch, stop, err := l.wake(wakeCtx); err == nil {
			wakes = ch
			defer stop()
		} else {
			l.log.Warn("journal wake-up unavailable; polling only", slog.String("error", err.Error()))
		}
	}

	for {
		if l.stopping() {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-l.stopCh:
			return nil
		default:
		}

		// One claim iteration is one progress mark: a claim that cannot even
		// reach the store (a wedged database) stops the marks and the watch
		// speaks for the loop.
		l.claimWatch.mark()
		claim, ok, err := l.store.ClaimTurn(ctx, workerID)
		if err != nil {
			if ctx.Err() != nil || l.stopping() {
				return nil
			}
			l.log.Warn("claim failed", slog.String("error", err.Error()))
		} else if ok {
			l.running.Add(1)
			l.runTurn(ctx, claim)
			l.running.Done()
			l.turnsDone.Add(1)
			continue
		}

		// Idle: reclaim live sessions that have sat past SessionIdle
		// (ADR-0092), then wait for the next claim tick, a wake-up or shutdown.
		l.reapIdle(ctx)
		timer := l.clock.After(l.cfg.ClaimInterval)
		select {
		case <-ctx.Done():
			return nil
		case <-l.stopCh:
			return nil
		case <-timer:
		case <-wakes:
		}
	}
}

// Drain implements the shutdown hook of the M1 worker loop: stop claiming,
// give the in-flight turn a chance to end honestly (ACP cancel), then cancel
// it and require runTurn to have written the interrupted terminal state
// before returning (ADR-0016 §6 "Worker graceful drain", §9 obligation 2).
// The passed ctx is already detached from the run context.
func (l *TurnLoop) Drain(ctx context.Context) error {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		close(l.stopCh)
	}
	l.mu.Unlock()

	rt := l.cur.Load()
	if rt != nil {
		l.log.Info("drain: cancelling in-flight turn",
			slog.String("turn_id", rt.claim.TurnID), slog.String("reason", "shutdown"))
		rt.shutdown.Store(true)
		if s := rt.sessionLoad(); s != nil {
			s.cancelACP(context.WithoutCancel(ctx))
		}
		rt.cancel()
	}

	done := make(chan struct{})
	go func() {
		l.running.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		return errors.New("worker: drain ended before the in-flight turn wrote its terminal state")
	}

	// Close every live session with an honest disconnected event and mark
	// the conversations idle (ADR-0016 §6).
	l.mu.Lock()
	sessions := make([]*liveSession, 0, len(l.live))
	for _, s := range l.live {
		sessions = append(sessions, s)
	}
	l.live = map[string]*liveSession{}
	l.mu.Unlock()

	for _, s := range sessions {
		l.closeSession(ctx, s, "shutdown")
	}
	return nil
}

// stopping reports whether Drain has begun.
func (l *TurnLoop) stopping() bool {
	select {
	case <-l.stopCh:
		return true
	default:
		return false
	}
}

// Completed turns this loop finished (integration tests poll it).
func (l *TurnLoop) turnsCompleted() int64 { return l.turnsDone.Load() }

// reapIdle closes live sessions that have sat unused for longer than
// SessionIdle (ADR-0092 idle timeout): under the kubernetes launcher an
// idle session is a pod held open, so the worker reclaims it and the next
// turn on the conversation simply starts a new session through sessionFor.
// It runs from the claim loop's idle branch, when no turn of this loop is
// in flight; the in-flight turn's session is excluded anyway, for safety.
func (l *TurnLoop) reapIdle(ctx context.Context) {
	if l.cfg.SessionIdle <= 0 {
		return
	}
	now := l.nowFn().UnixNano()
	l.mu.Lock()
	var victims []*liveSession
	for id, s := range l.live {
		last := s.lastUsed.Load()
		if last == 0 || now-last < int64(l.cfg.SessionIdle) {
			continue
		}
		if rt := l.cur.Load(); rt != nil && rt.sessionLoad() == s {
			continue
		}
		delete(l.live, id)
		victims = append(victims, s)
	}
	l.mu.Unlock()
	for _, s := range victims {
		l.log.Info("live session closed after idle",
			slog.String("conversation_id", s.conversationID),
			slog.Duration("idle", time.Duration(now-s.lastUsed.Load())))
		l.closeSession(ctx, s, "idle")
	}
}

// liveSession is one agent instance kept alive across turns for a
// conversation (ADR-0016: one live instance per conversation; the live map
// is this worker's view, acp_session_bindings is the cluster's).
type liveSession struct {
	loop           *TurnLoop
	conversationID string
	handle         domain.AgentSession
	info           domain.SessionInfo
	bindingID      string
	// unit is the workspace unit this process was launched into (nil without
	// a unit service). It lives as long as the process does: a turn that ends
	// with the session still live captures the unit and leaves it in place,
	// and closeSession cleans it up (ADR-0092: the chat pod and the harness in
	// it outlive the turn, so its HOME, policy file and worktree must too).
	unit *Unit
	// folder is the in-place folder turn this process was launched into
	// (ADR-0096 § 3), the counterpart of `unit` for a conversation bound to a
	// `local_folder` repository. Exactly one of the two is set for a launched
	// session: a folder turn has no workspace unit, because there is no tree the
	// product built and nothing of its own to clean up. It lives as long as the
	// process does — the scratch tree it names is the agent's TMPDIR and must
	// outlive one turn — and closeSession removes it.
	folder *LocalFolderRun
	// profileID is the agent profile this instance was launched on
	// (ADR-0068). A turn that claims a different profile must not ride this
	// process: the profile is the launcher, permission and packaged-context
	// decision, and a live instance carries all three from its launch.
	profileID string
	// orchFiles is the ADR-0095 token file this orchestrator session's agent
	// reads (zero for every other session); closeSession revokes and removes it.
	orchFiles OrchestratorTurnFiles
	// orchToken is this session's token, kept in memory only so a losing
	// racer that overwrote the shared token file can put it back. Never
	// logged.
	orchToken string
	// vis is this conversation turn's ADR-0097 visuals credential: the minted
	// token's id, the file it was delivered at, and the goroutine that keeps it
	// bounded to the turn's lease. nil (or a closed handle) means this turn has no
	// visuals tool, and the prompt brief says nothing about one. Reached by atomic
	// pointer because the session outlives the turn that launched it and the reap
	// path reads it while another turn writes it.
	vis atomic.Pointer[visualsTurn]

	// lastUsed is the unix-nano stamp (TurnLoop.nowFn) of the session's
	// creation or last finished turn; reapIdle closes sessions that sat
	// past TurnConfig.SessionIdle (ADR-0092).
	lastUsed atomic.Int64
	// dead is set once the event stream closed (process gone).
	dead atomic.Bool
	// done is closed when the dispatcher exits.
	done chan struct{}

	// mu guards route/turn swapping: the dispatcher calls route under it,
	// and the runner swaps the sink/turn per turn.
	mu sync.Mutex
	// route receives normalized events for the current turn; nil between
	// turns (updates are dropped — there is no turn to attribute them to).
	route func(domain.ConversationEvent)
	turn  *runningTurn
}

// currentTurn returns the session's in-flight turn, nil between turns.
func (s *liveSession) currentTurn() *runningTurn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turn
}

// visualsLive reports whether this session holds a visuals credential minted for
// turnID: the one question the launch brief asks before it tells the agent about a
// tool the turn may not have (ADR-0097 § 2 — an advertised tool that always 401s is
// a trap, so the brief is derived from the credential rather than from the flag).
func (s *liveSession) visualsLive(turnID string) bool {
	v := s.vis.Load()
	return v != nil && v.claim.TurnID == turnID && v.alive()
}

// emitEvent is the acp handle callback path: route one normalized event to
// the current turn's sink or drop it.
func (s *liveSession) emitEvent(ev domain.ConversationEvent) {
	s.mu.Lock()
	route := s.route
	s.mu.Unlock()
	if route != nil {
		route(ev)
	}
}

// cancelACP asks the harness to stop the in-flight turn; safe to call from
// drain with a detached context.
func (s *liveSession) cancelACP(ctx context.Context) {
	if s.dead.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := s.handle.Cancel(ctx); err != nil {
		s.loop.log.Warn("acp cancel failed",
			slog.String("conversation_id", s.conversationID), slog.String("error", err.Error()))
	}
}

// dispatch pumps the handle's normalized event stream to the current turn
// until the process dies (channel close).
func (s *liveSession) dispatch() {
	defer close(s.done)
	for ev := range s.handle.Events() {
		s.emitEvent(ev)
	}
	s.dead.Store(true)
	// Why the harness went away is otherwise unrecoverable once its pod is
	// deleted: log the redacted tail of what it said on stderr.
	tail, _ := s.loop.unitRedact(s.conversationID)(acp.StderrTail(s.handle, 1024))
	s.loop.log.Info("live session process ended",
		slog.String("conversation_id", s.conversationID),
		slog.String("stderr_tail", maskTokenRuns(tail)))
}

// tokenRun matches anything long enough to be a credential (an OAuth token, a
// key, a JWT segment) and short of the separators ordinary text and paths use.
var tokenRun = regexp.MustCompile(`[A-Za-z0-9_\-+=.]{32,}`)

// maskTokenRuns is the second guard for harness stderr in the worker log: the
// unit's redactor covers what it materialized, and this covers a credential
// it never saw.
func maskTokenRuns(s string) string {
	// A tail cut from the front can begin inside a token: a leading run of
	// token characters, however short, is masked too.
	s = leadingTokenRun.ReplaceAllString(s, "<masked>")
	return tokenRun.ReplaceAllString(s, "<masked>")
}

var leadingTokenRun = regexp.MustCompile(`^[A-Za-z0-9_\-]{8,}`)

// sessionFor returns the conversation's live session, launching (or
// resuming) one when the process is gone. It prepares the workspace first
// (agent cwd = workspace root) and records the binding row.
func (l *TurnLoop) sessionFor(ctx context.Context, c Claim, rt *runningTurn) (*liveSession, error) {
	// ADR-0096 § 2.4, before anything else this turn could touch: a non-local
	// worker holding an `os_user` lease is the claim guard failing (a defence in
	// depth, since `trnClaimSQL` already refuses it), and the honest answer is a
	// refusal that names what is missing — never a session reused from a prior
	// launch, and never the workspace prepare below.
	if err := refuseOsUserOffLocalWorker(c); err != nil {
		return nil, err
	}
	// ADR-0096 § 2.4 names the whole set of things that must reject this policy,
	// and a project orchestrator is one of them for a reason the mode string alone
	// does not show: an orchestrator turn (ADR-0095) reads the project's other
	// chats, posts agent mail and fans work out to whoever picks it up, and it runs
	// for whoever the *project* points at — not for the person who typed into this
	// chat. Under `os_user` that reach is the operator's own account, so one
	// project-level prompt could have a process wearing someone's whole home answer
	// on the project's behalf. The mode is a person's decision about their own
	// machine and it stays attached to a chat a person started: refuse here, before
	// anything is prepared or spawned. (The team API's 422 on the same write lives
	// in internal/api/projects.go, which this worker does not own — see NOTES.)
	if err := refuseOsUserAsOrchestrator(c); err != nil {
		return nil, err
	}
	// ADR-0096 § 2.1 shows the label "again on the chat", and § 2.5 is the reason
	// the line is journalled from the UNIT rather than from the claim: it states
	// what this turn really ran as, and § 2.3's fork can make that something other
	// than "your OS user" on a worker whose sandbox verified. So each arm that has
	// decided a unit says so — the reuse arm below, and the `os_user` arm of the
	// mode switch — always before the prompt goes out, one line per turn, standing
	// beside the sandbox read rather than replacing it: the notice is the policy
	// this launch ran under, the panel is what the journal observed.
	//
	// ADR-0072 § 12's answer is read HERE rather than after the workspace arm, because
	// two decisions above that arm need it: a reused folder session must not ride a turn
	// that turned out read-only, and a fresh folder turn must be refused by § 12's
	// sentence rather than by ADR-0096 § 3's mode pair when both apply — a claim whose
	// mode moved out of os_user is a bind that broke, while a claim whose repository is
	// mounted read-only is a chat doing exactly what mail asked it to do, and the second
	// story is the one worth telling. Memoized so a turn reads the mail link's answer at
	// most once, and only on the arms that ask: the git path asks below, exactly as it
	// always did, and nothing else pays for the read.
	var (
		mailOnce  sync.Once
		mailState MailRepoAccess
		mailErr   error
	)
	repoAccess := func() (MailRepoAccess, error) {
		mailOnce.Do(func() { mailState, mailErr = l.mailRepoAccess(ctx, c) })
		return mailState, mailErr
	}
	l.mu.Lock()
	if s := l.live[c.ConversationID]; s != nil && s.dead.Load() {
		// The process died between turns (an evicted or idle-killed pod, a
		// harness that exits after its turn): retire it honestly and release
		// the unit it held before a new one is prepared below.
		l.mu.Unlock()
		l.closeSession(ctx, s, "process_exited")
		l.mu.Lock()
	}
	if s := l.live[c.ConversationID]; s != nil && !s.dead.Load() {
		// ADR-0068: continue_live reuse is a same-profile decision. The
		// controller switched the conversation's agent since this process
		// launched, so the switch is honored here — honestly, by closing the
		// old instance (binding closed, agent.session.disconnected journalled,
		// conversation moved to idle) and falling through to a NEW session on
		// the new profile in the SAME prepared workspace/branch.
		sameProfile := s.profileID == c.AgentProfileID || c.AgentProfileID == ""
		switch {
		case sameProfile && acp.PeerGone(s.handle):
			// The peer may have gone in the meantime: a harness that exits
			// after its turn (the lab's pi-acp) leaves the instance in the map
			// with its process gone. Reuse is a same-PROCESS promise — riding
			// a dead one claims a `reused` origin for a launch that did not
			// happen and fails the next turn on a connection that is already
			// closed (worker-stall-2, lab run 41921504494). Retire it the same
			// way the switch retires it, then start fresh below.
			l.mu.Unlock()
			l.closeSession(ctx, s, "process_exited")
			l.mu.Lock()
		case sameProfile && !l.orchTokenAlive(ctx, s):
			// The orchestrator's token died (turned off and on, moved, or past
			// its TTL): its agent's tools would all answer 401, and the MCP
			// header is fixed at session/new, so relaunch with a fresh token.
			l.mu.Unlock()
			l.closeSession(ctx, s, "token_revoked")
			l.mu.Lock()
		case sameProfile:
			l.mu.Unlock()
			// ADR-0096 § 3: a folder session is a promise about a DIRECTORY, and
			// ADR-0068's same-profile test says nothing about the directory. The person
			// who moved this chat to another folder, or to a git repository, made a
			// scope decision — the same kind of decision the profile switch two lines
			// above is retired for — and riding would answer it with the previous
			// turn's working directory while the row, the panel and the next turn's
			// record all say the new one. Checked here, at the one place a live folder
			// session can be found out, because every guard the fresh path runs is a
			// guard this turn would skip by riding.
			moved, err := l.folderScopeMoved(ctx, c, s, repoAccess)
			if err != nil {
				l.mu.Lock()
				return nil, err
			}
			if moved {
				l.closeSession(ctx, s, "scope_changed")
				l.mu.Lock()
				break
			}
			if s.unit != nil {
				// The turn rides the unit the process lives in: its capture at
				// turn end reads this tree, and the sink redacts with its
				// secrets.
				l.rememberUnit(c.ConversationID, s.unit)
			}
			if claimRunsOsUser(c) && s.unit.OsUserUnsandoxed() {
				// The line is per-launch rather than per-conversation: a session
				// that has been alive since before the person switched the chat's
				// policy is not that policy, and § 2.1's label belongs to the launch
				// this turn actually rode.
				rt.notices = append(rt.notices, turnNotice{
					kind: events.NoticeKindExecutionPolicy,
					text: osUserExecutionPolicyNotice,
				})
			}
			if claimRunsOsUser(c) && s.folder != nil {
				// A folder session rides the same directory the last turn ran in, and
				// the directory is the user's, so it may have changed since: the line
				// saying where this turn's edits land is re-stated (ADR-0096 § 2.5:
				// the label belongs to the turn that rode it) and the state is read
				// again rather than remembered (ADR-0096 § 3.4: the note describes
				// this turn, not the last one).
				n, err := l.folderTurnStart(ctx, c, s.folder)
				if err != nil {
					return nil, err
				}
				rt.notices = append(rt.notices, n...)
			}
			// ADR-0097 § 2: the launch env is fixed at session/new, so a turn that
			// rides a live session re-mints into the file that env names — the
			// previous turn's credential is already revoked, so the rewrite
			// replaces nothing live.
			l.refreshVisualsTurn(ctx, c, s, rt)
			rt.session(s)
			// Honest turn origin: this turn rides a session an earlier turn
			// created — no new binding, no new agent.session.connected (04
			// "Session reuse semantics": continue_live).
			rt.turnOrigin = events.SessionOriginReused
			return s, nil
		default:
			stale := s
			l.mu.Unlock()
			l.closeSession(ctx, stale, "agent_switched")
			l.mu.Lock()
		}
	}
	l.mu.Unlock()

	if err := l.orchestratorReady(c); err != nil {
		return nil, err
	}
	// ADR-0072 § 12: on the asked side of an agent-mail link, read-only is a
	// filesystem rule decided BEFORE the launch rather than a prompt that may
	// never come. The store answers it; a store that cannot (§ 12's port is
	// optional) leaves the workspace read-write exactly as it always was, and an
	// `ask` turn on a never-asks launcher keeps failing closed under ADR-0069 —
	// a missing read can only ever cost a turn, never widen a sandbox.
	access, err := repoAccess()
	if err != nil {
		return nil, err
	}
	readOnlyRepo := access.ReadOnlyRepo()
	if c.isOrchestrator() {
		// ADR-0095: the orchestrator reads the project's repositories; it
		// changes them only through the chats it drives.
		readOnlyRepo = true
	}
	// § 12's read-only mount is a sandbox rule, and a bound folder has no sandbox over
	// it (ADR-0096 § 3.1 makes the directory itself the workspace, in a local-only
	// exception to the grant model). An asked turn on a folder-bound chat therefore
	// cannot be made read-only by anything the worker controls, so it is refused rather
	// than quietly answered read-write under a prompt that said otherwise. The refusal is
	// decided from the CLAIM, before the folder is prepared: ADR-0016's rule that a turn
	// decides from its lease, and § 12's sentence is the better answer for a claim that
	// broke ADR-0096 § 3's pair at the same time. It reaches a reused session through
	// folderScopeMoved, which is where the one live folder session can be found out.
	if err := l.refuseFolderReadOnly(c, readOnlyRepo); err != nil {
		return nil, err
	}
	var (
		folder  *LocalFolderRun
		repos   []Repo
		workDir string
		notes   []string
		notices []turnNotice
		unit    *Unit
		vis     *visualsTurn
		// visToken is this turn's minted visuals credential, held only until the
		// session is up: it is the one memory of the token string the launch needs,
		// to build the MCP entry's Authorization header (an MCP header is fixed at
		// session/new; the agent's own copy is the 0400 file, and the handle keeps
		// no credential). Empty whenever vis is nil.
		visToken string
	)
	// ADR-0096 § 3: a claim that names a bound folder runs IN that directory, and
	// nothing in the `else` below applies to it. The arm is decided from the claim and
	// from nothing else (ADR-0016's rule that a worker does not re-read the facts its
	// lease was granted on), before the repository list is read: the list has no folder
	// rows in it by design, and a turn that consulted it would be asking a git question
	// about a directory that is not a git workspace.
	folderAdopted := false
	if folder, err = l.localFolderFor(ctx, c); err != nil {
		return nil, err
	} else if folder != nil {
		// L2-B4b finding 14: a scratch tree the arm created for a turn that never
		// launched is the arm's to take back, and nothing else will — the release that
		// normally removes it belongs to a session, and this turn never got one. Each
		// return below that can still fail the turn after the preparation calls this
		// first; a turn that launches gives up the debt by adopting the run.
		// `defer l.reap(...)` would defer the CALL that BUILDS the closure and throw
		// its result away; the teardown has to be named before it is deferred.
		reapFolder := l.reapFolderScratchOnFailure(c, folder, &folderAdopted)
		defer reapFolder()
		workDir = folder.Dir
		notices = append(notices,
			turnNotice{kind: events.NoticeKindExecutionPolicy, text: folder.ExecutionPolicyNotice},
			turnNotice{kind: events.NoticeKindWorkspace, text: folder.Start.Note()})
	} else {
		repos, err = l.store.ProjectRepos(ctx, c.ProjectID)
		if err != nil {
			return nil, err
		}
		repos = boundRepos(repos, c.RepositoryID)
		if c.RepositoryID != "" && c.ProjectFolderCount > 0 && !reposCarryID(repos, c.RepositoryID) {
			// A chat bound to a repository the worker's list does not carry, in a project
			// that binds folders, is the fail-open ADR-0096 § 3.2's closed claim was meant
			// to close: the binding almost certainly names a `local_folder` row whose path
			// the claim could not decode, and `boundRepos` answering with EVERY git
			// repository in the project would prepare exactly the half-workspace the
			// whole-project refusal exists to prevent. The turn dies naming the id.
			return nil, errBindingNotInList{conversation: c.ConversationID, repository: c.RepositoryID, project: c.ProjectID}
		}
	}
	if folder == nil && l.units != nil {
		unit, err = l.prepareUnit(ctx, c, repos, readOnlyRepo)
		if err != nil {
			return nil, err
		}
		workDir = unit.WorkDir()
	} else if folder == nil {
		workDir, notes, err = l.work.Prepare(ctx, c.ConversationID, repos)
		if err != nil {
			return nil, err
		}
		// A workspace note (a clone that failed) is the worker talking, not the
		// agent answering: it goes to the transcript as a system line, because
		// a mailed answer turn's agent chunks are quoted verbatim to the asking
		// chat (ADR-0072 § 7) and must stay the agent's own words.
		for _, n := range notes {
			notices = append(notices, turnNotice{kind: events.NoticeKindWorkspace, text: n})
		}
	}
	// The mount is the guarantee only if there is a sandbox to hold it. A turn
	// that reached here with no unit has no repository grant to narrow, so the
	// § 12 arm does not apply to it and nothing is claimed about it.
	if readOnlyRepo && unit == nil {
		readOnlyRepo = false
	}

	// ADR-0097 § 2: the turn's visuals credential is minted and written here, before
	// the sandbox chain, because both halves of its delivery are launch-time facts:
	// the agent's env has to name the token file, and the unit's egress allowlist has
	// to admit serve. A worker with no visuals wiring, a profile with the flag off
	// and a turn with no execution unit to hold the file all mean the same answer —
	// no env entry, no egress host, and not one word about the tool in the prompt.
	if unit != nil {
		// A blip costs this launch its tool and nothing more: the environment cannot be
		// shaped after the fact, so the session goes without the credential until it is
		// relaunched, and `start` logged what blinked. A refusal is the profile's flag,
		// which the next launch is welcome to pick up.
		//
		// The path is the unit's AGENT home, not its layout home: under
		// ADR-0096 § 2.1's `os_user` the two differ (the launch environment names the
		// operator's real account directory), and ADR-0097 § 2 puts the file under
		// whatever the agent's HOME is — a token written where the env does not point
		// is a tool the agent cannot find and a file nobody told it to write.
		if v, tok, _ := l.startVisualsTurn(ctx, c, unit.AgentHome(), nil); v != nil {
			vis = v
			visToken = tok
			unit.appendAgentEnv(vis.files.Env, []string{vis.files.EgressHost})
		}
	} else if folder != nil {
		// ADR-0096 § 3.1's sentence — that the folder arm carries no tool a unit's
		// grant would have to narrow — is about the grant, not about the tool. The
		// credential's placement rule (ADR-0097 § 2) is "under the agent's HOME", and
		// this launch's HOME is the operator's own account directory, which is where
		// ADR-0096 § 2.1's exception for a turn-scoped credential says it goes: a file
		// the worker writes into an account it was told to run as, and removes when
		// the turn ends. `os_user` is an arm that predates the visuals tool, and a
		// folder chat's profile can turn the flag on; what it gets is the tool with no
		// egress allowlist over it, which is what the mode already promises.
		if v, tok, _ := l.startVisualsTurn(ctx, c, folder.AgentHome(), nil); v != nil {
			vis = v
			visToken = tok
			folder.appendAgentEnv(vis.files.Env)
		}
	}

	// `ask`, `deny` and `preapproved_within_sandbox` all need the launcher's
	// prompting mode: the harness must actually send session/request_permission
	// for any verdict to be produced — the turn's permission bridge answers
	// `ask` with the human, and `deny`/`preapproved_within_sandbox` with the
	// profile's policy immediately (decidePermission, ADR-0039 Option A: the
	// policy verdict is a durable `decided` row naming the policy). Leaving
	// modeID empty would pin the adapter to its never-asks default
	// (docs/compatibility/ACP.md), which sends no session/request_permission
	// at all, so a policy conversation would silently allow every tool call
	// (ADR-0036 (a)) and journal no verdict (preapproved).
	modeID := ""
	switch c.PermissionMode {
	case "ask":
		// ADR-0072 § 12 is the arm that changed here. Where the launcher has a
		// verified prompting mode, `ask` stays exactly as it was — and on the
		// asked side it is now the SECOND layer, because the repository is also
		// mounted read-only. Where the launcher has none (pi, ADR-0069), there is
		// nothing to prompt with, and a turn whose read-only is a mount rather
		// than a promise has no review claim to make: it runs the never-asks
		// default, which is what `autonomous_within_sandbox` says. That word is
		// only honest over a real boundary, so the same `required` gate the
		// autonomous arm below applies is checked here too; without it the turn
		// fails closed rather than running never-asks under an unenforced
		// read-only label.
		modeID = l.cfg.AskModeID(c.LauncherID)
		if modeID != "" {
			break
		}
		if !readOnlyRepo {
			// Fail closed: without a verified prompting mode the adapter's
			// default answers every permission itself — the recorded mode
			// would be a lie (docs/compatibility/ACP.md: prompting is a
			// mode property).
			return nil, errNoAskMode{launcher: c.LauncherID, mode: c.PermissionMode}
		}
		if err := l.requireRequiredSandbox(c.LauncherID); err != nil {
			return nil, err
		}
		// The transcript says what the launch is, because the stamped mode no
		// longer does: no prompt will ever arrive on this launcher. The line is
		// a system notice, never agent text — this turn's answer is quoted to
		// the asking chat from its conversation.message.agent chunks alone.
		notices = append(notices, turnNotice{kind: events.NoticeKindMailReadOnly, text: "this chat is answering another chat's mail: its repository is mounted read-only in the sandbox, and it runs without asking because the sandbox is the boundary (ADR-0072 § 12). A person's approval lifts the mount to read-write."})
	case "deny", "preapproved_within_sandbox":
		modeID = l.cfg.AskModeID(c.LauncherID)
		if modeID == "" {
			// Fail closed, as above: these modes claim a policy verdict, and a
			// launcher that sends no prompt produces none to record.
			return nil, errNoAskMode{launcher: c.LauncherID, mode: c.PermissionMode}
		}
	case "autonomous_within_sandbox":
		// ADR-0069: the never-asks launcher's only honest mode. modeID stays
		// empty — the adapter's never-asks default IS what this mode says it
		// runs, and the mode makes no review claim: no prompt, no verdict
		// row, and the journal/UI wording is "runs without asking; the
		// sandbox is the boundary". That sentence is only true when the
		// launch really runs inside a verified nono sandbox: on this path
		// that is the unit's `required` enforcement chain (launchPlanFor →
		// Unit.Verify, ADR-0019 D6 — an unverified launch fails the turn,
		// there is no fallback branch). A loop without the unit service, or
		// a worker configured below `required`, has no boundary to point at
		// and refuses before any spawn.
		if err := l.requireRequiredSandbox(c.LauncherID); err != nil {
			return nil, err
		}
	case "os_user":
		// ADR-0096 § 2.1's `os_user` is the local profile's execution policy: the
		// agent process IS the operator's own OS account, with that account's whole
		// filesystem reach, and there is no sandbox to point at. modeID stays empty
		// for the reason ADR-0069 words for `autonomous_within_sandbox`: the
		// adapter's never-asks default IS what this mode says it runs — the mode
		// makes no review claim, so there is no prompt to wait for and no verdict
		// row to journal.
		//
		// What it DOES claim is the absence of a boundary, so it must not pass
		// `requireRequiredSandbox`: that gate exists to prove a boundary exists,
		// and a local worker runs `permissive-dev` (ADR-0096 § 1.10: never
		// `required` locally), so the check would refuse the very launch the mode
		// describes — or, worse, a future `required` local worker would pass it and
		// journal a `sandbox.verified` the policy denies. The launch itself is the
		// unit arm in internal/worker/unit.go, and § 2.3's fork decides its shape:
		// with no verified sandbox the plan is labelled `os_user`, HOME is the
		// operator's own, and nothing is seeded or materialized into it; with one,
		// the turn runs inside the sandbox and records that instead. Both worker
		// kinds were checked above, so reaching here means a local worker on its own
		// lease.
		if folder != nil {
			// ADR-0096 § 3: the folder arm built its own plan (there is no unit to
			// verify), so the mode switch has nothing left to decide — the plan it
			// would describe is already the one on the context, and its label is
			// already journalled by folderTurnNotices. Break with no mode id for the
			// reason ADR-0069 words for a never-asks launcher: this mode makes no
			// review claim, so there is no prompt to wait for and no verdict row.
			break
		}
		if unit == nil {
			// No unit service, or a prepare that built no unit: there is no
			// workspace, no temp root and no recorded label, so there is no honest
			// environment to launch with and guessing one is the failure this file
			// exists to prevent. (A service WITHOUT a configured local home refused
			// the prepare already, and that refusal reached here as an error.)
			return nil, errOsUserWithoutLocalWorker{launcher: c.LauncherID}
		}
		if !unit.OsUser() {
			// Defence in depth: the loop asked for a local unit and got an ordinary
			// one, which means the claim's facts and the unit's disagree. Refuse
			// rather than launch a sandboxed turn under a mode that says there is no
			// boundary (ADR-0096 § 2.5).
			return nil, errOsUserWithoutLocalWorker{launcher: c.LauncherID}
		}
		if unit.OsUserUnsandoxed() {
			// The turn's honest line about itself, journalled now that the unit says
			// which arm it took (§ 2.3's fork) and before the prompt goes out — and
			// not at all when the turn ran inside a verified sandbox, where the
			// ordinary `sandbox.verified` row is the evidence and this label would be
			// the lie § 2.5 forbids.
			notices = append(notices, turnNotice{
				kind: events.NoticeKindExecutionPolicy,
				text: osUserExecutionPolicyNotice,
			})
		}
	default:
		return nil, errors.New("worker: unknown permission mode " + c.PermissionMode)
	}

	req := domain.SessionRequest{
		LauncherID: c.LauncherID,
		WorkDir:    workDir,
		ModeID:     modeID,
		// Prompts always route to the conversation's *current* turn bridge,
		// consulted through the live map, so the callback installed at
		// launch never pins a finished turn.
		Decider: func(ctx context.Context, p domain.PermissionPrompt) (domain.PermissionChoice, error) {
			l.mu.Lock()
			s := l.live[c.ConversationID]
			l.mu.Unlock()
			if s == nil {
				return domain.PermissionChoice{}, errors.New("worker: permission prompt for an unbound conversation")
			}
			rt := s.currentTurn()
			if rt == nil {
				return domain.PermissionChoice{}, errors.New("worker: permission prompt with no turn in flight")
			}
			return rt.decidePermission(ctx, p)
		},
	}
	// A prior live binding on *this* worker whose process died (restart
	// before the reconciler noticed) is the only thing worth attempting a
	// session/load for; both adapters must have advertised it.
	if prev, ok, err := l.store.ResumableSession(ctx, c.ConversationID, c.WorkerID, c.AgentProfileID); err == nil && ok {
		req.LoadSessionID = prev.ACPSessionID
	}

	// The M3 sandbox gate. On this path the launch either gets a verified plan
	// in its context or the session is never created — there is no third branch
	// (ADR-0019 D6: a sandbox refusal fails the turn, it does not fall back).
	//
	// The order is the contract's: prepare → stage → materialize → *verify* →
	// exec. Nothing after this point can run unsandboxed in `required` mode
	// because the factory refuses a missing plan when RequirePlan is set.
	if folder != nil {
		// The folder's plan was built by PrepareLocalFolder, from the same
		// registry, environment channel and credential rules unit.go's unsandboxed
		// arm uses, and it carries the label that arm carries: Unsandboxed
		// "os_user", no RunProfile. It goes on the context here because this is the
		// one place that decides what the spawn will exec (ADR-0019 D6's shape: the
		// launch either gets a plan in its context or the session is never created).
		ctx = acp.WithLaunchPlan(ctx, folder.Plan)
		ctx = acp.WithModel(ctx, folder.Model)
	} else if unit != nil {
		launcher, ok := acp.LookupLauncher(c.LauncherID)
		if !ok {
			return nil, fmt.Errorf("worker: launcher %q is not a known launcher, so no sandbox plan can name its adapter", c.LauncherID)
		}
		ctx, err = l.launchPlanFor(ctx, c, unit, launcher)
		if err != nil {
			return nil, err
		}
		// ADR-0068's model axis, from the profile revision the conversation is
		// pinned to: the session setup offers it to the harness through the
		// same context carrier the launch plan uses. "" means the profile
		// names no model, and the harness runs its default.
		// pi takes its model from the provider config the unit wrote into its
		// HOME (WriteProviderConfigModel), so no ACP option is asked for.
		if !launcher.ModelFromProviderConfig() {
			ctx = acp.WithModel(ctx, unit.Profile.Model)
		}
	}

	var orchFiles OrchestratorTurnFiles
	var orchToken string
	if c.isOrchestrator() {
		if unit == nil {
			return nil, errors.New("worker: a project orchestrator needs a sandboxed workspace (the project has no repository, or this worker runs without execution units)")
		}
		files, token, err := l.startOrchestratorSession(ctx, c, unit.Layout.Home)
		if err != nil {
			return nil, err
		}
		orchFiles, orchToken = files, token
		if l.orch.MCP {
			if u, err := orchestratorURLParts(l.orch.URL); err != nil {
				l.log.Warn("orchestrator MCP URL is invalid; omitting the MCP server", slog.String("error", err.Error()))
			} else {
				req.MCPServers = []domain.MCPServer{{
					Name:    "communication",
					URL:     u.url + OrchestratorMCPPath,
					Headers: map[string]string{"Authorization": "Bearer " + token},
				}}
			}
		}
	}
	// ADR-0097 § 2: the visuals door joins the launch the same way the
	// orchestrator's does — one mcpServers entry, URL plus the Authorization
	// header, fixed at session/new. It is offered only when this turn holds a
	// credential (an MCP server that always 401s is a trap), and only a launcher
	// that advertises mcpCapabilities.http receives it: the gate is the ACP
	// adapter's (sessionMCPServers), one layer down, exactly as it is for the
	// orchestrator's entry. The CLI path stays as it is — the token file the
	// launch env names — and stays current across a reused session's turns, which
	// the fixed header cannot be.
	if vis != nil && visToken != "" {
		if u, _, err := VisualsURLParts(l.visuals.URL); err != nil {
			l.log.Warn("visuals MCP URL is invalid; omitting the MCP server", slog.String("error", err.Error()))
		} else {
			req.MCPServers = append(req.MCPServers, domain.MCPServer{
				Name:    VisualsMCPName,
				URL:     u + VisualsMCPPath,
				Headers: map[string]string{"Authorization": "Bearer " + visToken},
			})
		}
	}
	sess, err := l.spawn.NewSession(ctx, req)
	if err != nil {
		if c.isOrchestrator() {
			l.stopOrchestratorSession(ctx, c.ConversationID, orchFiles)
		}
		if vis != nil {
			vis.Close(ctx)
		}
		// A harness that will not start without a sign-in is not a workspace
		// failure: say which component refused, in words a reader cannot
		// mistake for the repository's git address (launchfailure.go).
		return nil, describeLaunchFailure(c.LauncherID, err)
	}
	// The profile pinned a model the harness does not offer (or refused to
	// switch to): the turn runs, but the transcript says so — the same system
	// notice shape a workspace note takes, never agent text.
	if mn, ok := sess.(modelNotifier); ok {
		if text := mn.ModelNotice(); text != "" {
			notices = append(notices, turnNotice{kind: noticeKindModelUnavailable, text: text})
		}
	}
	info := sess.Info()
	info.OrchestratorTokenID = orchFiles.TokenID

	bindingID, closedPrior, err := l.store.RecordBinding(ctx, c, info)
	if err != nil {
		_ = sess.Close()
		if orchFiles.TokenPath != "" {
			l.stopOrchestratorSession(ctx, c.ConversationID, orchFiles)
		}
		if vis != nil {
			vis.Close(ctx)
		}
		return nil, err
	}
	for _, id := range closedPrior {
		l.appendSessionEvent(ctx, c.ConversationID, sessionDisconnectedEvent(c.ConversationID, id, c.WorkerID, "", "replaced"))
	}
	l.appendSessionEvent(ctx, c.ConversationID, sessionConnectedEvent(c, bindingID, info))
	if err := l.store.SetConversationStatus(ctx, c.ConversationID, "active"); err != nil {
		l.log.Warn("conversation status write failed", slog.String("error", err.Error()))
	}

	ls := &liveSession{
		loop:           l,
		conversationID: c.ConversationID,
		profileID:      c.AgentProfileID,
		handle:         sess,
		info:           info,
		bindingID:      bindingID,
		unit:           unit,
		folder:         folder,
		orchFiles:      orchFiles,
		orchToken:      orchToken,
		done:           make(chan struct{}),
	}
	if vis != nil {
		ls.vis.Store(vis)
	}
	// The idle clock starts at birth (ADR-0092): a session that is launched
	// but whose turn then fails is still a process someone must reclaim.
	ls.lastUsed.Store(l.nowFn().UnixNano())
	l.mu.Lock()
	if existing := l.live[c.ConversationID]; existing != nil && !existing.dead.Load() {
		l.mu.Unlock()
		_ = sess.Close()
		// The losing session's token is revoked (the live one keeps its own),
		// and the shared token file, which the loser overwrote, is written
		// back with the live session's token.
		if orchFiles.TokenPath != "" {
			l.stopOrchestratorSession(ctx, c.ConversationID, orchFiles)
			if existing.orchToken != "" && unit != nil {
				if _, err := WriteOrchestratorTurnFiles(unit.Layout.Home, l.orch.URL, existing.orchToken); err != nil {
					l.log.Warn("orchestrator token file restore failed", slog.String("conversation_id", c.ConversationID), slog.String("error", err.Error()))
				}
			}
		}
		if vis != nil {
			// The winning session's own credential stays; this turn's mint is
			// revoked with its file, so no second turn ever leaves a live token in
			// the same HOME (ADR-0097 § 2).
			vis.Close(ctx)
		}
		// The turn then rides the live session the way every reused session's
		// turn does: a fresh credential for this turn, in the file that session's
		// launch env names.
		// The scratch this turn prepared is the winner's too — the layout is scoped to
		// the conversation, not to the session — so this turn's cleanup defers to it.
		folderAdopted = true
		l.refreshVisualsTurn(ctx, c, existing, rt)
		rt.session(existing)
		rt.turnOrigin = events.SessionOriginReused
		return existing, nil
	}
	l.live[c.ConversationID] = ls
	l.mu.Unlock()
	// From this line the run belongs to a live session, and releasing it is that
	// session's business (releaseSessionUnit), not this turn's.
	folderAdopted = true
	if vis != nil {
		// The credential lives exactly as long as the turn that minted it: the beat
		// extends it on the lease's cadence and ends it when the turn is over, on
		// every exit path (runningTurn's permVoid is closed by runTurn's defer, and
		// it also closes the moment a cancel is forwarded — a cancelled turn loses its
		// credential at once, which is the direction the bound runs).
		go vis.beatUntil(context.WithoutCancel(ctx), rt.permVoid)
	}
	go ls.dispatch()
	rt.session(ls)
	// The session was created (new) or restored (resumed) *for this turn*,
	// with the matching agent.session.connected just emitted; turn.started
	// says the same word about this turn.
	rt.turnOrigin = info.Origin
	// APPEND, never assign: the notices this function collected (a workspace note,
	// the mail read-only line, a model that did not reach the harness) join the ones
	// the turn started with — today only ADR-0096 § 2.1's execution-policy line, but
	// an assignment here would drop whatever the reuse arms add next.
	rt.notices = append(rt.notices, notices...)
	return ls, nil
}

// folderScopeMoved is ADR-0096 § 3's answer to "may this claim ride that session?".
// ADR-0068's same-profile rule alone cannot ask the question, because the profile says
// who the agent is and the folder says WHERE THE AGENT WRITES: a chat moved to a second
// bound folder, or moved back to a git repository, has changed the one fact a folder
// session is a promise about, and riding would spend the turn in the first directory
// while the conversation's row, the execution panel and the next turn's record all name
// the second.
//
// The claim and the session have to agree in all three directions, and each of them is
// a different way for the pair to break:
//
//   - one side holds a folder and the other does not — the scope moved between a
//     directory and a repository, which is ADR-0067's scope move seen from the side the
//     workspace cares about;
//   - both hold one but name different directories, including the case where the row's
//     path re-resolved differently (a traded symlink), which the guard answers the same
//     way a fresh turn would refuse it;
//   - the claim no longer runs `os_user`, which means the process being ridden has an
//     environment the new mode never agreed to;
//   - the turn arrived read-only (ADR-0072 § 12), which no folder session can honour.
//
// Anything else reuses the session as ordinary, and the fresh path runs every guard
// itself, so nothing is checked twice and nothing is checked in only one arm.
func (l *TurnLoop) folderScopeMoved(ctx context.Context, c Claim, s *liveSession, repoAccess func() (MailRepoAccess, error)) (bool, error) {
	if s.folder == nil && c.LocalFolderPath == "" {
		return false, nil // the ordinary turn this method was not written for
	}
	if s.folder == nil || c.LocalFolderPath == "" || s.folder.Dir != c.LocalFolderPath {
		return true, nil
	}
	if !claimRunsOsUser(c) {
		return true, nil
	}
	// A folder session holds a read-write directory; a turn that came in through
	// agent mail with the read-only answer cannot ride into it, and § 12's own refusal
	// is what the fresh path has waiting (ADR-0072 § 12's mount is a sandbox rule, and
	// the folder arm has no sandbox to mount). The read is only taken on the arm that
	// needs it, so an ordinary git turn riding a session still costs nothing.
	access, err := repoAccess()
	if err != nil {
		return false, err
	}
	return access.ReadOnlyRepo(), nil
}

// reapFolderScratchOnFailure is the folder arm's half of the release promise: the
// scratch and meta home under the worker's OWN root are the files this turn created,
// and a turn that prepared them and never launched a process would otherwise leave them
// in the workspaces tree with nothing left to remove them — the session release is what
// normally does it, and there is no session. `adopted` is read when the deferred call
// runs rather than when it is registered, because the question "did a session take this
// run?" is only answered at the end of the launch.
func (l *TurnLoop) reapFolderScratchOnFailure(c Claim, folder *LocalFolderRun, adopted *bool) func() {
	return func() {
		if *adopted || l.units == nil || l.units.Workspaces == nil {
			return
		}
		if err := RemoveLocalFolderScratch(l.units.Workspaces.WorkspaceRoot, c.ConversationID); err != nil {
			l.log.Warn("the in-place turn's scratch tree could not be removed after a failed launch",
				slog.String("conversation_id", c.ConversationID), slog.String("error", err.Error()))
		}
	}
}

// errBindingNotInList refuses a turn whose claim binds a repository the worker's
// project list does not carry, in a project that binds at least one local folder.
type errBindingNotInList struct {
	conversation string
	repository   string
	project      string
}

func (e errBindingNotInList) Error() string {
	return "worker: conversation " + e.conversation + " is bound to repository " + e.repository +
		", which is not among project " + e.project + "'s git repositories, and the project binds local " +
		"folders: a bound folder reaches a turn as a path on the claim (ADR-0096 § 3.2), so a binding that " +
		"names neither a git repository nor a readable folder is refused rather than answered against every " +
		"repository the project has"
}

// reposCarryID reports whether the prepared list includes the repository the
// conversation is bound to. boundRepos answers with the WHOLE list for an id it does
// not recognise, which is right for a project of git repositories and wrong beside a
// folder, so this is the question the refusal asks first.
func reposCarryID(repos []Repo, id string) bool {
	for _, r := range repos {
		if r.ID == id {
			return true
		}
	}
	return false
}

// closeSession closes a live session's binding honestly and terminates the
// process.
func (l *TurnLoop) closeSession(ctx context.Context, s *liveSession, reason string) {
	ids, err := l.store.CloseBinding(ctx, s.conversationID, s.loop_workerID(), reason)
	if err != nil {
		l.log.Warn("closing session binding failed",
			slog.String("conversation_id", s.conversationID), slog.String("error", err.Error()))
	} else {
		for _, id := range ids {
			l.appendSessionEvent(ctx, s.conversationID, sessionDisconnectedEvent(s.conversationID, id, s.loop_workerID(), s.info.ACPSessionID, reason))
		}
	}
	l.mu.Lock()
	if l.live[s.conversationID] == s {
		delete(l.live, s.conversationID)
	}
	l.mu.Unlock()
	if err := l.store.SetConversationStatus(ctx, s.conversationID, "idle"); err != nil {
		l.log.Warn("conversation idle write failed", slog.String("error", err.Error()))
	}
	if err := s.handle.Close(); err != nil {
		l.log.Warn("agent process close", slog.String("error", err.Error()))
	}
	if s.orchFiles.TokenPath != "" {
		l.stopOrchestratorSession(ctx, s.conversationID, s.orchFiles)
	}
	// ADR-0097 § 2: the visuals credential goes with the session it was delivered
	// to, and with the turn that minted it (runVisualsBeat's own exit is the
	// turn-end arm; this one covers a session closed while its turn still runs —
	// an agent switch, an idle reap, or a failed turn).
	if v := s.vis.Swap(nil); v != nil {
		v.Close(ctx)
	}
	l.releaseSessionUnit(ctx, s)
}

// releaseSessionUnit cleans up the unit a closed session lived in, after its
// process is gone. A unit the current turn still holds (a failed turn closes
// its session after finish) is taken out of the live map first, so nothing
// redacts with or captures a released tree. Cleanup is idempotent, and it runs
// on a fresh deadline for captureAndRelease's reason: a cancelled caller must
// not skip the secret-removal assertion.
func (l *TurnLoop) releaseSessionUnit(ctx context.Context, s *liveSession) {
	// ADR-0096 § 3: an in-place session's release removes the scratch tree the
	// worker created and nothing else. The bound directory is not an argument to
	// any removal in this function's body, and the sentence a reader should take
	// from that is the ADR's own: the product cleans up after itself, never after
	// the user.
	if f := s.folder; f != nil && l.units != nil && l.units.Workspaces != nil {
		// The turn record in the live map belongs to whichever turn last rode this
		// session, not to the session, so closing the session drops it by conversation:
		// an end-of-turn hook that runs after the process is gone would otherwise be
		// handed a record for a directory whose session no longer exists. (The record is
		// dropped rather than journalled here: a session that closes mid-idle is not a
		// turn ending, and inventing a turn's record for it would be inventing a turn.)
		l.mu.Lock()
		delete(l.liveFolders, s.conversationID)
		l.mu.Unlock()
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		_ = cctx
		if err := RemoveLocalFolderScratch(l.units.Workspaces.WorkspaceRoot, s.conversationID); err != nil {
			l.log.Warn("the in-place turn's scratch tree could not be removed",
				slog.String("conversation_id", s.conversationID), slog.String("error", err.Error()))
		}
	}
	u := s.unit
	if u == nil {
		return
	}
	l.mu.Lock()
	if l.liveUnits[s.conversationID] == u {
		delete(l.liveUnits, s.conversationID)
	}
	l.mu.Unlock()
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if _, err := u.Cleanup(cctx); err != nil {
		l.log.Error("unit cleanup failed", slog.String("workspace_id", u.WorkspaceID), slog.String("error", err.Error()))
	}
}

// keepsUnit reports whether u is the unit of the conversation's live session
// and that session can carry another turn, in which case the turn end leaves
// the unit in place for it (closeSession releases it later).
func (l *TurnLoop) keepsUnit(conversationID string, u *Unit) bool {
	l.mu.Lock()
	s := l.live[conversationID]
	l.mu.Unlock()
	return s != nil && s.unit == u && !s.dead.Load() && !acp.PeerGone(s.handle)
}

// loop_workerID caches the loop's identity for session bookkeeping.
func (s *liveSession) loop_workerID() string {
	return s.loop.idFn()
}

// appendSessionEvent appends a conversation-scoped session event. These are
// not turn-scoped (no lease triple exists around them), which is why the
// store exposes a separate unfenced-but-scoped append (ADR-0016 §9
// obligation 2 covers turn-scoped writes).
func (l *TurnLoop) appendSessionEvent(ctx context.Context, conversationID string, ev TurnEvent) {
	if err := l.store.AppendConversationEvent(ctx, conversationID, ev); err != nil {
		l.log.Warn("session event append failed",
			slog.String("conversation_id", conversationID), slog.String("error", err.Error()))
	}
}

// errOsUserOffLocalWorker reports an `os_user` turn that reached a worker which
// is NOT this installation's local worker (ADR-0096 § 2.4). The claim guard
// (`internal/store/postgres/turns.go`'s `trnClaimSQL`) should have made this
// unreachable, so the refusal names the guard as what failed rather than
// offering a fallback: the mode is never degraded to `ask` (nothing here would
// prompt) nor to `autonomous_within_sandbox` (which would claim a boundary this
// mode says is absent).
type errOsUserOffLocalWorker struct {
	launcher string
}

func (e errOsUserOffLocalWorker) Error() string {
	return "worker: permission mode os_user is refused on this worker: it is NOT this installation's local worker (workers.local_profile is false), so the claim guard (ADR-0096 § 2.4) let through a turn it must not have; launcher " + e.launcher + " runs no turn under a mode whose boundary the worker cannot record"
}

// errOsUserAsOrchestrator reports an `os_user` turn that is a project
// orchestrator's turn (ADR-0095) rather than a chat a person is reading. See
// refuseOsUserAsOrchestrator for why the mode may not travel that far.
type errOsUserAsOrchestrator struct{ conversation string }

func (e errOsUserAsOrchestrator) Error() string {
	return "worker: permission mode os_user is refused for an orchestrator turn: the mode runs the agent as the operator's own OS user (ADR-0096 § 2.1) and an orchestrator acts for the whole project rather than for the person who chose that mode, so no project-level assignment may point it at a machine it could read entirely; conversation " + e.conversation + " runs no turn"
}

// refuseOsUserAsOrchestrator is ADR-0096 § 2.4's rejection of everything that is
// not a local chat, in the one place the conversation path can see it: an
// orchestrator turn (ADR-0095) is launched by the project, reads and writes other
// chats, and fans agent mail out, so its reach is not the reach of whoever chose
// `os_user` for their own laptop. Refusing it here is defence in depth for the
// write that should never have paired the two; the team server's 422 on that write
// lives in internal/api/projects.go, outside this worker's file boundaries — see
// NOTES in the worker's report.
func refuseOsUserAsOrchestrator(c Claim) error {
	if c.PermissionMode != "os_user" || !c.isOrchestrator() {
		return nil
	}
	return errOsUserAsOrchestrator{conversation: c.ConversationID}
}

// errOsUserWithoutLocalWorker reports an `os_user` turn on a worker that IS the
// installation's local worker but whose unit service cannot build the local
// launch: no unit service at all, or one configured without a local OS-user home
// (ADR-0096 § 2.4). The refusal is the mode's own, not a sandbox complaint —
// `os_user` claims no sandbox — and it fails the turn rather than launching the
// adapter with a HOME this process guessed.
type errOsUserWithoutLocalWorker struct {
	launcher string
}

func (e errOsUserWithoutLocalWorker) Error() string {
	return "worker: permission mode os_user is refused on this worker: it is the installation's local worker but has no execution-unit service with a configured local OS-user home, so there is no honest environment to launch the agent in (ADR-0096 § 2.4); launcher " + e.launcher + " is not started"
}

// claimRunsOsUser is the ONE reading of ADR-0096 § 2.1 on the conversation path:
// the mode from the claim, the local fact from the claim, both read with the
// lease rather than re-derived mid-turn (ADR-0016's rule). Every arm that treats
// an `os_user` turn differently asks this rather than pattern-matching the mode
// string in two places.
func claimRunsOsUser(c Claim) bool {
	return c.WorkerLocal && c.PermissionMode == "os_user"
}

// refuseOsUserOffLocalWorker is the defence in depth the claim guard is not:
// a worker whose registered fact says "shared" must not run an `os_user` turn
// even if a lease arrived. It returns the typed refusal and nothing else — no
// session reuse, no workspace prepare, no launch — and returns nil for every
// turn that is not an `os_user` one.
func refuseOsUserOffLocalWorker(c Claim) error {
	if c.PermissionMode != "os_user" || c.WorkerLocal {
		return nil
	}
	return errOsUserOffLocalWorker{launcher: c.LauncherID}
}

// osUserExecutionPolicyNotice is the transcript line an `os_user` turn journals
// when it really ran with no boundary (ADR-0096 § 2.1's label, § 2.4's
// requirement that the chat says it). It states the policy in the mode's own
// words and points at what the person opted into; the machine kind
// (`execution_policy`) is what the transcript renders its UI words from, so the
// sentence here is the fallback for a viewer that knows the kind but nothing
// more. It names no ADR section: the transcript is read by a person, and the
// pointer belongs in this file rather than in their chat.
const osUserExecutionPolicyNotice = "Runs as your OS user — no sandbox. This agent can use everything your account can."

// errNoAskMode reports a profile whose recorded permission mode needs a
// prompting mode, on a launcher that has none verified. mode names the
// recorded mode so the failure is honest about which one was refused.
type errNoAskMode struct {
	launcher string
	mode     string
}

func (e errNoAskMode) Error() string {
	mode := e.mode
	if mode == "" {
		mode = "ask"
	}
	return "worker: permission mode " + mode + " needs a prompting mode for launcher " + e.launcher + "; none is verified (docs/compatibility/ACP.md)"
}

// requireRequiredSandbox is the one gate every never-asks launch passes: the
// boundary the mode points at must be the unit path's verified `required`
// chain, or there is nothing to be honest about (ADR-0069). ADR-0072 § 12's
// asked-side turn on a never-asks launcher runs under that same sentence, so it
// passes under this same check rather than a copy of it.
func (l *TurnLoop) requireRequiredSandbox(launcherID string) error {
	if l.units == nil {
		return errAutonomousWithoutSandbox{launcher: launcherID, mode: "none (no unit service)"}
	}
	if mode := l.units.enforcement(); mode != domain.EnforceRequired {
		return errAutonomousWithoutSandbox{launcher: launcherID, mode: string(mode)}
	}
	return nil
}

// mailRepoAccess reads the ADR-0072 § 12 state of a conversation. A loop whose
// store cannot answer it gets "ordinary conversation", which is the shape this
// path had before the § 12 arm existed: read-write grants, and an `ask` turn
// that fails closed on a never-asks launcher.
func (l *TurnLoop) mailRepoAccess(ctx context.Context, c Claim) (MailRepoAccess, error) {
	if l.mailBox == nil {
		return MailRepoAccess{}, nil
	}
	access, err := l.mailBox.MailRepoAccess(ctx, c)
	if err != nil {
		return MailRepoAccess{}, fmt.Errorf("worker: read the agent-mail state of turn %s: %w", c.TurnID, err)
	}
	return access, nil
}

// errAutonomousWithoutSandbox reports an autonomous_within_sandbox profile on
// a worker that has no enforced sandbox to be its boundary (ADR-0069). The
// mode deliberately makes no review claim, so the refusal names the missing
// sandbox, not a missing prompt.
type errAutonomousWithoutSandbox struct {
	launcher string
	mode     string
}

func (e errAutonomousWithoutSandbox) Error() string {
	return "worker: permission mode autonomous_within_sandbox is only honest under sandbox enforcement \"required\" (ADR-0069); launcher " + e.launcher + " runs on a worker with enforcement " + e.mode + ", so the attempt is refused"
}

// boundRepos narrows a project's repositories to the one a conversation was
// created bound to (ADR-0067). An unbound chat, or a binding that no longer
// names a project repository, keeps every repository as before.
func boundRepos(repos []Repo, repositoryID string) []Repo {
	if repositoryID == "" {
		return repos
	}
	for _, r := range repos {
		if r.ID == repositoryID {
			return []Repo{r}
		}
	}
	return repos
}
