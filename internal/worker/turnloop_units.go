package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/dbirks/communication/internal/agent/acp"
	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/environment"
	"github.com/dbirks/communication/internal/events"
	wsgit "github.com/dbirks/communication/internal/workspace/git"
)

// prepareUnit is the loop's M3 path: everything contract § 4.2 steps 1–4 do,
// with the two things a turn cannot do on its own — read the profile axes the
// unit must run under, and translate a sandbox refusal into the event pair the
// contract requires.
//
// The failure rule differs from M2's deliberately and in one respect only:
// a project with no repositories may still chat (the note survives), but a
// workspace that cannot be prepared for a project that *has* repositories fails
// the turn. The difference is whether there was anything to prepare, not whether
// a failure would be inconvenient.
//
// repoReadOnly is ADR-0072 § 12's mount: the asked side of an agent-mail link
// gets `wsgit.AccessReadOnly`, so its repository is read-only because the
// sandbox says so and not because a prompt might have arrived. Every ordinary
// turn passes false.
func (l *TurnLoop) prepareUnit(ctx context.Context, c Claim, repos []Repo, repoReadOnly bool) (*Unit, error) {
	svc := l.units
	if svc == nil {
		return nil, errors.New("worker: no unit service configured")
	}
	axes, err := svc.profileName(ctx, c)
	if err != nil {
		return nil, err
	}
	// ADR-0096 § 2.1: an `os_user` turn's unit is asked for by the CLAIM (the mode
	// and the worker's registered local fact, both read with the lease, never
	// re-derived mid-turn) and is honoured by the unit service only when it names
	// a local OS-user home. A loop whose service was not wired for the local
	// profile gets a refusal out of Prepare, which fails the turn — the mode is
	// never silently degraded to a sandboxed launch whose journal would claim a
	// boundary the mode says is absent.
	osUser := claimRunsOsUser(c)
	repoAccess := ""
	if repoReadOnly {
		repoAccess = wsgit.AccessReadOnly
	}
	// The kind and file the started callback saw, for the progress rows.
	var envKind, envFile string
	ctx = WithEnvStarted(ctx, func(kind, file string) {
		envKind, envFile = kind, file
		if err := l.store.WorkspaceEvent(ctx, c, TurnEvent{
			Type: events.TypeConversationEnvironmentPreparing, ActorKind: events.ActorKindWorker, ActorID: c.WorkerID,
			Payload: events.EnvironmentPreparingPayload{
				ConversationID: c.ConversationID, TurnID: c.TurnID, Kind: kind, File: file,
			},
		}); err != nil {
			l.log.Warn("conversation.environment.preparing could not be journalled", slog.String("error", err.Error()))
		}
	})
	// While it runs, the preparation's progress repeats the preparing row with
	// its redacted log tail (the UI updates the same card in place).
	ctx = WithEnvProgress(ctx, func(tail []string) {
		if envKind == "" {
			return
		}
		redact := l.unitRedact(c.ConversationID)
		if err := l.store.WorkspaceEvent(ctx, c, TurnEvent{
			Type: events.TypeConversationEnvironmentPreparing, ActorKind: events.ActorKindWorker, ActorID: c.WorkerID,
			Payload: events.EnvironmentPreparingPayload{
				ConversationID: c.ConversationID, TurnID: c.TurnID, Kind: envKind, File: envFile,
				LogTail: redactJournalLines(tail, redact),
			},
		}); err != nil {
			l.log.Warn("conversation.environment.preparing progress could not be journalled", slog.String("error", err.Error()))
		}
	})
	orchEnv, orchEgress, err := l.orchestratorUnitExtras(c)
	if err != nil {
		return nil, err
	}
	unit, prepErr := svc.Prepare(ctx, UnitRequest{
		ExtraEnv: orchEnv, ExtraEgressHosts: orchEgress, NoProjectSecrets: c.isOrchestrator(),
		OrganizationID: c.OrganizationID, ProjectID: c.ProjectID,
		ConversationID: c.ConversationID, TurnID: c.TurnID, WorkerID: c.WorkerID,
		Axes: axes, LauncherID: c.LauncherID, FencingToken: c.FencingToken,
		Repos: toProjectRepos(repos), RepoAccess: repoAccess, OsUser: osUser,
	})
	if prepErr != nil {
		// The row is left `preparing` by the service; the loop's job is the
		// transcript note that says so. `workspace.prepared` is *not* emitted —
		// it means the tree is what the rows say it is, and nothing here earned
		// that claim.
		if len(repos) == 0 {
			l.note(c.ConversationID, "This conversation has no repositories, so no workspace was prepared: "+prepErr.Error())
			return nil, nil
		}
		return nil, prepErr
	}
	// workspace.prepared is emitted once per unit, by the loop rather than the
	// service: it is a journal write on a fenced turn, and ADR-0016 § 9 admits
	// exactly one holder of that fence. A service that journalled on its own
	// would have to be handed the fencing token, which is how you get a
	// quarantined worker writing events after its lease was stolen.
	if err := l.store.WorkspaceEvent(ctx, c, TurnEvent{
		Type: events.TypeWorkspacePrepared, ActorKind: events.ActorKindWorker, ActorID: c.WorkerID,
		Payload: events.WorkspacePreparedPayload{
			WorkspaceID: unit.WorkspaceID, ProjectID: c.ProjectID, ScopeKind: "conversation",
			ConversationID: c.ConversationID, WorkerID: c.WorkerID,
			VolumeID: unit.VolumeID(), WorkspaceMode: unit.Profile.WorkspaceMode,
			Repos:        repoFacts(unit),
			BaseCommits:  baseCommits(unit),
			PolicyDigest: unit.policyDigest(),
		},
	}); err != nil {
		// The workspace exists and the journal could not say so. Releasing it is
		// the only honest response: a `ready` row nobody can point at is exactly
		// the topology drift the state machine exists to catch.
		if _, cerr := unit.Cleanup(ctx); cerr != nil {
			l.log.Error("workspace cleanup after a failed journal append also failed", slog.String("error", cerr.Error()))
		}
		return nil, err
	}
	l.rememberUnit(c.ConversationID, unit)
	return unit, nil
}

// profileName resolves the axes a claim runs under. The default reads them from
// the profile revision the conversation is pinned to; tests and `disabled` mode
// install their own.
func (s *UnitService) profileName(ctx context.Context, c Claim) (ProfileAxes, error) {
	if s.Profiles == nil {
		// No profile source configured: the unit runs with the mode default, no
		// packaged context, and no commit grant. That is *not* the same as a
		// profile that says so — it is a worker that was started without the
		// profile reader wired, so it is loud in the log rather than silently
		// less capable.
		s.logger().Warn("no profile source configured; the unit runs with default axes",
			slog.String("launcher_id", c.LauncherID))
		return ProfileAxes{LauncherID: c.LauncherID, WorkspaceMode: "clone"}, nil
	}
	axes, err := s.Profiles.ProfileFor(ctx, c.ConversationID)
	if err != nil {
		return ProfileAxes{}, err
	}
	// ADR-0091: a chat always gets its own clone, so ordinary git (branches,
	// stash, fetch, push -u) works inside the sandbox; the profile's mode
	// governs runs only.
	axes.WorkspaceMode = "clone"
	return axes, nil
}

func toProjectRepos(in []Repo) []ProjectRepo {
	out := make([]ProjectRepo, 0, len(in))
	for _, r := range in {
		out = append(out, ProjectRepo{ID: r.ID, Name: r.Name, GitURL: r.GitURL, DefaultBranch: r.DefaultBranch, CredentialSecretID: r.CredentialSecretID, EnvironmentOverride: r.EnvironmentOverride})
	}
	return out
}

// repoFacts is the per-repository part of workspace.prepared's payload: what the
// tree actually is, as established rather than as requested.
// repoFacts is the per-repository part of workspace.prepared: the run ref and
// the identity it was cut from. Paths are deliberately absent — the event schema
// carries none, and the journal is browser-visible (contract § 3).
func repoFacts(u *Unit) []events.WorkspaceRepoRef {
	out := make([]events.WorkspaceRepoRef, 0, len(u.Repos))
	for _, r := range u.Repos {
		out = append(out, events.WorkspaceRepoRef{
			RepositoryID: r.RepositoryID, Name: r.Name, RunRef: r.RunRef,
		})
	}
	return out
}

// baseCommits maps repository *name* to the commit its worktree was created at,
// per the payload's own comment: a human reading the stream needs the name.
func baseCommits(u *Unit) map[string]string {
	out := make(map[string]string, len(u.Repos))
	for _, r := range u.Repos {
		out[r.Name] = r.BaseCommit
	}
	return out
}

// policyDigest is the digest of the policy this unit would launch under, or ""
// for a unit that runs without a sandbox. An empty string in a
// workspace.prepared event is meaningful — it says no policy was in play — and
// must not be backfilled with a placeholder that looks like a digest.
func (u *Unit) policyDigest() string {
	if u.Verified != nil {
		return u.Verified.PolicyDigest
	}
	// The unit's own file, if it built a launch spec: the digest of the policy
	// this unit materialized for itself, not of a file some other unit happens
	// to have written at a shared path.
	if d := u.materializedDigest(); d != "" {
		return d
	}
	if u.Enforcement == domain.EnforceDisabled || u.Enforcement == domain.EnforcePermissiveDev {
		return ""
	}
	d, err := u.svc.ProfileDigestFor(u.svc.kind())
	if err != nil {
		return ""
	}
	return d
}

// VolumeID is the identity of the storage root the workspace lives on — the
// value case 20 compares against the worker's current measurement. It comes from
// the prepare that established the tree, not from a fresh measure.
func (u *Unit) VolumeID() string { return u.workspaceVolume }

// rememberUnit keeps the live unit for capture/cleanup at the turn boundary.
func (l *TurnLoop) rememberUnit(conversationID string, u *Unit) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.liveUnits == nil {
		l.liveUnits = map[string]*Unit{}
	}
	l.liveUnits[conversationID] = u
}

func (l *TurnLoop) forgetUnit(conversationID string) *Unit {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.liveUnits == nil {
		return nil
	}
	u := l.liveUnits[conversationID]
	delete(l.liveUnits, conversationID)
	return u
}

// unitFor reads the live unit without taking it out of the map: the turn sink
// asks it for the secret-redaction hook on every flush, which is a read of
// state the unit owns, not a claim on its lifecycle.
func (l *TurnLoop) unitFor(conversationID string) *Unit {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.liveUnits == nil {
		return nil
	}
	return l.liveUnits[conversationID]
}

// note appends a transcript-visible line without going through a turn's stream,
// for the shapes where there is no turn content to attach to.
func (l *TurnLoop) note(conversationID, text string) {
	l.log.Warn("workspace note", slog.String("conversation_id", conversationID), slog.String("note", text))
}

// captureAndRelease is the loop's M3 turn-end hook: capture what the unit did,
// then clean it up, on every exit path.
//
// It runs *after* the turn's terminal event is journalled, and never blocks it:
// ordering the other way would make a capture failure able to erase the fact that
// a turn happened, and would let a slow artifact store hold a turn lease. The
// edits themselves are already durable — that is the whole point of ADR-0017 D8's
// capture-only design (deviation D9: an M3 failure loses artifacts, not edits).
// cleanupTimeout bounds the post-turn capture and cleanup. It is generous rather
// than tight because the work is local file removal plus a small number of git
// reads, and a *short* deadline here would silently skip the secret-removal
// assertion — which is the one thing in this path that has a security
// consequence. The upper bound exists so a wedged filesystem cannot hold a worker
// forever.
const cleanupTimeout = 90 * time.Second

func (l *TurnLoop) captureAndRelease(ctx context.Context, c Claim) {
	// ADR-0096 § 3: an in-place folder turn has no unit to capture, and the last
	// thing it does is say what the directory looks like now. Both halves of that
	// sentence matter. Capture is skipped because there is no tree the product owns
	// and no run ref to write to — the user's working copy is the user's, and the
	// same § 3.3 rule that forbids committing it forbids pretending to have
	// checkpointed it. The record is written because the transcript's promise is
	// that a folder turn says what it found and what it left, read-only, and a turn
	// that journalled only its start line would be describing a directory as it was
	// before anyone edited it.
	if f := l.forgetFolder(c.ConversationID); f != nil {
		l.folderTurnEnd(ctx, c, f) // the folder's staleness flip rides its own delta
	}
	u := l.forgetUnit(c.ConversationID)
	if u == nil {
		return
	}
	// Context: a killed turn must still clean up, so the removal runs on a fresh
	// context with a deadline rather than the cancelled one. The journal appends
	// inside Cleanup are the fenced ones the loop already owns.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()

	// The unit arm is the same contract under every policy, `os_user` included.
	// Capture is the mirror-write half of the unit contract — it commits the
	// agent's work onto the run ref in the project's mirror — and the tree this
	// turn wrote is a DERIVED worktree the product owns: prepared from the
	// project mirror and pinned to a run ref, never the operator's own checkout.
	// ADR-0096 § 3.3 (the product never commits, pushes, stashes, resets or
	// cleans the operator's working copy) has nothing to bite on here. The arm
	// that rule describes is the folder arm, and the folder arm never reaches
	// this code: a folder turn carries no unit (a session's unit and folder are
	// exactly one of the two), folderTurnEnd above has already written its
	// record and its staleness flip, and forgetUnit above returns nil for it.
	// Skipping capture for an unsandboxed `os_user` unit instead would silently
	// discard the agent's edits — Cleanup below removes the worktree, and a
	// tree nobody captured is a tree whose work is gone with it.
	outcomes, err := u.Capture(cleanupCtx)
	if err != nil {
		l.log.Warn("unit capture failed",
			slog.String("turn_id", c.TurnID), slog.String("error", err.Error()))
	}
	for _, res := range outcomes {
		if !res.Committed {
			continue
		}
		// workspace.committed is the post-transaction readback, so it reports a
		// ref that git says exists. A commit whose ref update silently failed
		// (probe P8: exit 128 with a plausible command) cannot produce this event.
		if err := l.store.WorkspaceEvent(ctx, c, TurnEvent{
			Type: events.TypeWorkspaceCommitted, ActorKind: events.ActorKindWorker, ActorID: c.WorkerID,
			Payload: events.WorkspaceCommittedPayload{
				WorkspaceID: u.WorkspaceID, ProjectID: c.ProjectID,
				RepositoryID: res.RepositoryID, RunRef: res.RunRef, HeadCommit: res.HeadCommit,
			},
		}); err != nil {
			l.log.Warn("workspace.committed could not be journalled", slog.String("error", err.Error()))
		}
	}
	// ADR-0097 § 4's staleness flip: the checkpoint's modified-path manifest
	// is the turn's changed-path set already computed for the capture, and an
	// uncommitted edit lives in that same manifest. Best effort, logged, never
	// journalled: the flag is advisory, the turn's terminal row is durable,
	// and a flip that blinks costs a marker and not the work. Every unit arm
	// flips from its own capture manifest, the unsandboxed `os_user` arm
	// included; the folder arm flips from its own delta in folderTurnEnd above.
	l.markTurnStale(cleanupCtx, c, captureChangedPaths(outcomes))
	// ADR-0035's evidence read, the conversation path's half of it. It lands here
	// rather than in the ACP runtime because this is the loop's turn-end hook: the
	// turn's terminal row is already durable (so a lost audit read can cost a label
	// and never the turn), the append is fenced on the claim it belongs to, and it
	// runs before Cleanup because a wedged teardown must not be able to swallow the
	// one row that says what this turn's allowlist did. It is a no-op unless this
	// turn launched the unit and its profile committed to a host set — and an
	// unsandboxed `os_user` turn ran no sandbox chain, so there is no nono audit
	// journal to read and no label to earn.
	if !u.OsUserUnsandoxed() {
		l.journalTurnEgressAudit(cleanupCtx, c, u)
	}
	// Cleanup below still runs: the unit's own trees (scratch, the per-unit agent
	// home when the sandbox owned one, the private policy file) are worker-owned
	// and are the only thing u.Cleanup removes — the operator's HOME is a path in
	// the launch environment, never an argument to a removal.
	if l.keepsUnit(c.ConversationID, u) {
		// ADR-0092: the harness process (and under the kubernetes launcher its
		// chat pod) outlives this turn, so the tree, HOME and policy file it
		// runs in stay until its session closes (closeSession releases them).
		return
	}
	if _, err := u.Cleanup(cleanupCtx); err != nil {
		l.log.Error("unit cleanup failed", slog.String("workspace_id", u.WorkspaceID), slog.String("error", err.Error()))
	}
}

// sandboxFailureEvents is the pair ADR-0019 D6 requires on a refusal:
// sandbox.enforcement_failed and then conversation.turn.failed with
// reason="sandbox_enforcement_failed" — never "interrupted", which would report
// the crash of a process that never started, and never a fallback run.
func (l *TurnLoop) sandboxFailureEvents(ctx context.Context, c Claim, d *DenialError) {
	if d == nil {
		return
	}
	stage := d.Stage
	if !events.ValidSandboxStage(stage) {
		stage = events.SandboxStageGrantAssert
	}
	reason := d.Reason
	if !events.ValidSandboxFailureReason(reason) {
		reason = events.SandboxReasonGrantMismatch
	}
	if err := l.store.WorkspaceEvent(ctx, c, TurnEvent{
		Type: events.TypeSandboxEnforcementFailed, ActorKind: events.ActorKindWorker, ActorID: c.WorkerID,
		Payload: events.SandboxEnforcementFailedPayload{
			WorkspaceID: c.ConversationID, ProjectID: c.ProjectID, TurnID: c.TurnID,
			WorkerID: c.WorkerID,
			Backend:  "nono", Stage: stage, Reason: reason,
			PolicyDigest: d.PolicyDigest, ChildStarted: d.ChildStarted,
			// Detail is the bounded diagnostic field, and it is fed the *class* of
			// failure rather than the error text: nono's own messages quote grant
			// paths, and a browser-visible stream must carry role names only
			// (contract § 3). The full message goes to the worker log below.
			Detail: d.Class(),
		},
	}); err != nil {
		l.log.Error("sandbox.enforcement_failed could not be journalled", slog.String("error", err.Error()))
	}
	l.log.Error("sandbox refused the launch; the turn fails rather than running unsandboxed",
		slog.String("turn_id", c.TurnID), slog.String("stage", stage), slog.String("reason", reason))
}

// verifiedEvent is sandbox.verified: the row that makes "this turn really ran
// under required" answerable from the journal. The fields are the *observed*
// ones from the chain, not the configured ones — which is why a unit that has not
// run the chain has no event to emit at all.
func (l *TurnLoop) verifiedEvent(ctx context.Context, c Claim, u *Unit) error {
	if u == nil || u.Verified == nil {
		return nil
	}
	network, enforced := u.Verified.EgressReport()
	return l.store.WorkspaceEvent(ctx, c, TurnEvent{
		Type: events.TypeSandboxVerified, ActorKind: events.ActorKindWorker, ActorID: c.WorkerID,
		Payload: events.SandboxVerifiedPayload{
			ProjectID: c.ProjectID, TurnID: c.TurnID, WorkspaceID: u.WorkspaceID,
			WorkerID:        c.WorkerID,
			PolicyDigest:    u.Verified.PolicyDigest,
			Backend:         u.Verified.Backend,
			BackendVersion:  u.Verified.Version,
			AfUnixMediation: u.Verified.AfUnixMediation,
			NetworkEnforced: enforced,
			Network:         network,
			Grants:          eventGrants(u.Plan),
			CommitGranted:   u.Plan.CommitGranted,
			// Verified is the payload's own honesty field: true only when this
			// unit ran the chain, so a reader never has to infer it from absence.
			Verified: u.Verified.Verified,
		},
	})
}

// launchPlanFor returns the ctx-carrying spawn shape: the loop hands the session
// factory a context with the verified plan attached, and the factory's runtime
// execs argv[0] = the sandbox binary. A plan that was never verified cannot get
// into a context, because there is exactly one place that calls WithLaunchPlan.
func (l *TurnLoop) launchPlanFor(ctx context.Context, c Claim, u *Unit, launcher acp.Launcher) (context.Context, error) {
	if u == nil {
		return ctx, nil // no repositories: no workspace, therefore no sandbox
	}
	// ADR-0093: the environment events describe a fact that happened during
	// unit prepare, before the sandbox chain runs — journal them here, next to
	// the sandbox.verified journaling, so a turn that is later refused still
	// carries the record of what its environment preparation did.
	l.journalEnvironment(ctx, c, u)
	plan, err := u.Verify(ctx, launcher)
	if err != nil {
		var d *DenialError
		if errors.As(err, &d) {
			l.sandboxFailureEvents(ctx, c, d)
		}
		return ctx, fmt.Errorf("worker: sandbox verification for turn %s: %w", c.TurnID, err)
	}
	// u.Verify records the chain's own result on the unit; the event is written
	// from that record rather than from the plan, so a plan assembled without
	// running the chain (a configured non-required mode) produces no
	// sandbox.verified at all.
	if u.Verified != nil {
		if err := l.verifiedEvent(ctx, c, u); err != nil {
			l.log.Warn("sandbox.verified could not be journalled", slog.String("error", err.Error()))
		}
	}
	return acp.WithLaunchPlan(ctx, plan), nil
}

// journalEnvironment writes ADR-0093's environment events from the unit's
// recorded preparation: conversation.environment.prepared only when a
// preparation actually ran (a cached hit journals nothing), and
// conversation.environment.failed when the preparation failed — which never
// failed the turn, so both are facts about a turn that went on. Log tails and
// the error are redacted the way every other journal text is (the unit's
// materialized-secret redactor, via unitRedact).
func (l *TurnLoop) journalEnvironment(ctx context.Context, c Claim, u *Unit) {
	if u == nil {
		return
	}
	redact := l.unitRedact(c.ConversationID)
	if u.EnvErr != nil {
		// The card reads the failure's own line when the preparation ran and
		// failed; any other error (a refused launch, a bad override) is
		// already one sentence.
		text := u.EnvErr.Error()
		var failure *EnvFailure
		if errors.As(u.EnvErr, &failure) {
			text = failure.Line
		}
		errText, _ := redact(stripANSI(text))
		if err := l.store.WorkspaceEvent(ctx, c, TurnEvent{
			Type: events.TypeConversationEnvironmentFailed, ActorKind: events.ActorKindWorker, ActorID: c.WorkerID,
			Payload: events.EnvironmentFailedPayload{
				ConversationID: c.ConversationID, TurnID: c.TurnID,
				Kind: string(u.Env.Kind), File: u.Env.File,
				Error:   errText,
				LogTail: redactJournalLines(u.EnvLog, redact),
			},
		}); err != nil {
			l.log.Warn("conversation.environment.failed could not be journalled", slog.String("error", err.Error()))
		}
		return
	}
	if u.Env.Kind == "" || u.Env.Kind == environment.KindNone {
		return // a none-kind repository journals nothing
	}
	// A cached hit is journalled too (cached: true, no log tail): the
	// transcript's environment line comes from this row; only the
	// "Preparing environment" card is skipped, because no preparing row
	// was written for it.
	if err := l.store.WorkspaceEvent(ctx, c, TurnEvent{
		Type: events.TypeConversationEnvironmentPrepared, ActorKind: events.ActorKindWorker, ActorID: c.WorkerID,
		Payload: events.EnvironmentPreparedPayload{
			ConversationID: c.ConversationID, TurnID: c.TurnID,
			Kind: string(u.Env.Kind), File: u.Env.File,
			Versions:   u.Env.Versions,
			Cached:     u.Env.Cached,
			DurationMS: u.Env.DurationMS,
			LogTail:    redactJournalLines(u.EnvLog, redact),
		},
	}); err != nil {
		l.log.Warn("conversation.environment.prepared could not be journalled", slog.String("error", err.Error()))
	}
}

// redactJournalLines applies the journal redactor to each log line, the way
// the notice emitter redacts every piece of journal text.
func redactJournalLines(lines []string, redact func(string) (string, int)) []string {
	if len(lines) == 0 {
		return nil
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		t, _ := redact(stripANSI(line))
		out = append(out, t)
	}
	return out
}

// eventGrants is the grant set in the shape the journal carries: role + access,
// never a path. Every role is checked against the event vocabulary here rather
// than trusted from the plan builder, because a role the schema does not know
// would reach a browser as an unrenderable label — and an unrenderable security
// label is one nobody reviewed.
func eventGrants(p wsgit.LaunchPlan) []events.SandboxGrant {
	out := make([]events.SandboxGrant, 0, len(p.Grants))
	for _, g := range p.Grants {
		if !events.ValidGrantRole(g.Role) || !events.ValidGrantAccess(g.Access()) {
			continue
		}
		out = append(out, events.SandboxGrant{Role: g.Role, Access: g.Access()})
	}
	return out
}

// ansiEscape matches terminal escape sequences (CSI colour and cursor codes,
// OSC titles): tools like devenv colour their errors, and the chat shows the
// journalled text as plain text.
var ansiEscape = regexp.MustCompile(`\x1b(\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\))`)

// stripANSI removes terminal escape sequences from a journal line.
func stripANSI(s string) string { return ansiEscape.ReplaceAllString(s, "") }
