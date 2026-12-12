package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/events"
	"github.com/dbirks/communication/internal/worker"
	"github.com/jackc/pgx/v5/pgconn"
)

// orchFixDeadlock reports whether err is a PostgreSQL deadlock (SQLSTATE
// 40P01), by message or by driver code.
func orchFixDeadlock(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "deadlock") || strings.Contains(msg, "40p01")
}

// orchFixFixture creates one project in the default organization with an
// orchestrator profile set, plus one live orchestrator token on a real
// conversation of that project. It returns the store, the caller, the project
// (version already bumped past the set) and the canonical (lowercase) profile
// id.
func orchFixFixture(t *testing.T, slug string) (*ProjectStore, Caller, Project, string) {
	t.Helper()
	store, orgID := prjFixture(t)
	ctx := testCtx(t)
	a, _, _, _ := prjUsers(t, store, orgID)
	p := prjCreateProject(t, store, a, orgID, "OrchFix", slug)
	caller := Caller{UserID: a, OrganizationID: orgID}

	var profileID string
	if err := store.Pool.QueryRow(ctx, `
		INSERT INTO agent_profiles (organization_id, name, launcher_id)
		VALUES ($1::uuid, 'Orch Fix ' || $2::text, 'pi') RETURNING id::text`,
		orgID, slug).Scan(&profileID); err != nil {
		t.Fatalf("insert profile: %v", err)
	}

	got, err := store.SetProjectSettings(ctx, caller, p.ID,
		ProjectSettings{OrchestratorProfileSet: true, OrchestratorProfileID: &profileID}, p.Version)
	if err != nil {
		t.Fatalf("set orchestrator: %v", err)
	}

	// One live token on a project conversation, so a wrongly-detected move is
	// observable as a revocation.
	conv := migM2Conversation(t, ctx, store.Pool, p.ID, a, profileID,
		"orch-fix "+slug+" "+fmt.Sprint(time.Now().UnixNano()))
	if _, err := store.Pool.Exec(ctx, `
		INSERT INTO orchestrator_tokens (id, token_sha256, project_id, conversation_id, user_id, expires_at)
		VALUES (uuidv7(), sha256(uuidv7()::text::bytea), $1::uuid, $2::uuid, $3::uuid, now() + interval '1 hour')`,
		p.ID, conv, a); err != nil {
		t.Fatalf("insert orchestrator token: %v", err)
	}
	return store, caller, got, profileID
}

func orchFixLiveTokens(t *testing.T, store *ProjectStore, projectID string) int64 {
	t.Helper()
	return prjCount(t, store,
		`SELECT count(*) FROM orchestrator_tokens WHERE project_id = $1::uuid AND revoked_at IS NULL`,
		projectID)
}

// TestProjectSettingsUppercaseProfileIDIsNotAMove pins ADR-0095's audit rule
// against case noise: prjValidUUID accepts uppercase hex and the ::uuid cast
// normalises, so a PATCH naming the SAME profile id in uppercase names the
// profile the project already has. It must append no project.orchestrator.changed
// row and revoke no live token — the old predicate compared request text with
// stored canonical text and read the uppercase id as a move.
func TestProjectSettingsUppercaseProfileIDIsNotAMove(t *testing.T) {
	store, caller, p, profileID := orchFixFixture(t, "orch-case-a")
	ctx := testCtx(t)

	// The audit row from the real set exists exactly once. Errorf, not Fatalf:
	// a wrong count here must not hide the token-revocation assertions below.
	if n := len(prjTypedEvents(t, store, p.ID, events.TypeProjectOrchestratorChanged)); n != 1 {
		t.Errorf("orchestrator journal rows after set = %d, want 1", n)
	}
	if n := orchFixLiveTokens(t, store, p.ID); n != 1 {
		t.Fatalf("live tokens before the no-op patch = %d, want 1", n)
	}

	upper := strings.ToUpper(profileID)
	got, err := store.SetProjectSettings(ctx, caller, p.ID,
		ProjectSettings{OrchestratorProfileSet: true, OrchestratorProfileID: &upper}, p.Version)
	if err != nil {
		t.Fatalf("patch with uppercased profile id: %v", err)
	}
	// The ::uuid cast normalised the stored value: still the same profile.
	if got.OrchestratorProfileID == nil || *got.OrchestratorProfileID != profileID {
		t.Fatalf("stored orchestrator after the uppercase patch = %v, want %s",
			got.OrchestratorProfileID, profileID)
	}

	if n := len(prjTypedEvents(t, store, p.ID, events.TypeProjectOrchestratorChanged)); n != 1 {
		t.Fatalf("orchestrator journal rows after an uppercase no-op = %d, want still 1", n)
	}
	if n := orchFixLiveTokens(t, store, p.ID); n != 1 {
		t.Fatalf("live tokens after an uppercase no-op = %d, want still 1 (no revocation)", n)
	}
}

// TestProjectSettingsLowercaseMoveStillAppendsAndRevokes is the guard on the
// other side: a real move to another profile in canonical lowercase still
// appends exactly one project.orchestrator.changed row and revokes every live
// token of the project, in the same transaction.
func TestProjectSettingsLowercaseMoveStillAppendsAndRevokes(t *testing.T) {
	store, caller, p, profileID := orchFixFixture(t, "orch-case-b")
	ctx := testCtx(t)

	var otherProfile string
	if err := store.Pool.QueryRow(ctx, `
		INSERT INTO agent_profiles (organization_id, name, launcher_id)
		VALUES ($1::uuid, 'Orch Fix B2', 'pi') RETURNING id::text`,
		caller.OrganizationID).Scan(&otherProfile); err != nil {
		t.Fatalf("insert second profile: %v", err)
	}

	got, err := store.SetProjectSettings(ctx, caller, p.ID,
		ProjectSettings{OrchestratorProfileSet: true, OrchestratorProfileID: &otherProfile}, p.Version)
	if err != nil {
		t.Fatalf("move orchestrator: %v", err)
	}
	if got.OrchestratorProfileID == nil || *got.OrchestratorProfileID != otherProfile {
		t.Fatalf("stored orchestrator after the move = %v, want %s",
			got.OrchestratorProfileID, otherProfile)
	}

	orchEvents := prjTypedEvents(t, store, p.ID, events.TypeProjectOrchestratorChanged)
	if len(orchEvents) != 2 {
		t.Fatalf("orchestrator journal rows after a real move = %d, want 2 (one per move)", len(orchEvents))
	}
	payload := prjPayloadMap(t, orchEvents[1].Payload)
	if prev := prjStringOr(payload["previous_orchestrator_profile_id"]); prev != profileID {
		t.Errorf("payload previous id = %v, want %s", prev, profileID)
	}
	if next := prjStringOr(payload["orchestrator_profile_id"]); next != otherProfile {
		t.Errorf("payload new id = %v, want %s", next, otherProfile)
	}

	if n := orchFixLiveTokens(t, store, p.ID); n != 0 {
		t.Fatalf("live tokens after a real move = %d, want 0 (all revoked)", n)
	}
}

// TestProjectSettingsClearAlreadyNoneIsANoOp pins the both-nil corner of the
// moved computation: clearing an orchestrator the project never had (or
// already cleared) names no setting that moves, so it appends no
// project.orchestrator.changed row and revokes no token, and still succeeds.
func TestProjectSettingsClearAlreadyNoneIsANoOp(t *testing.T) {
	store, caller, p, _ := orchFixFixture(t, "orch-clear-none")
	ctx := testCtx(t)

	// Clear once: a real move to none, journaled and revoked.
	cleared, err := store.SetProjectSettings(ctx, caller, p.ID,
		ProjectSettings{OrchestratorProfileSet: true, OrchestratorProfileID: nil}, p.Version)
	if err != nil {
		t.Fatalf("clear orchestrator: %v", err)
	}
	if cleared.OrchestratorProfileID != nil {
		t.Fatalf("stored orchestrator after clear = %v, want nil", *cleared.OrchestratorProfileID)
	}

	// Clear again, from none: the nil-to-nil corner.
	before := len(prjTypedEvents(t, store, p.ID, events.TypeProjectOrchestratorChanged))
	live := orchFixLiveTokens(t, store, p.ID)
	got, err := store.SetProjectSettings(ctx, caller, p.ID,
		ProjectSettings{OrchestratorProfileSet: true, OrchestratorProfileID: nil}, cleared.Version)
	if err != nil {
		t.Fatalf("clear an already-none orchestrator: %v", err)
	}
	if got.OrchestratorProfileID != nil {
		t.Errorf("stored orchestrator after a nil-to-nil clear = %v, want nil", *got.OrchestratorProfileID)
	}
	if n := len(prjTypedEvents(t, store, p.ID, events.TypeProjectOrchestratorChanged)); n != before {
		t.Errorf("orchestrator journal rows after a nil-to-nil clear = %d, want still %d", n, before)
	}
	if n := orchFixLiveTokens(t, store, p.ID); n != live {
		t.Errorf("live tokens after a nil-to-nil clear = %d, want still %d", n, live)
	}
}

// TestOrchestratorAnswerLockOrder is the regression test for the ADR-0095
// lock-order fix in conversations.go: the orchestrator answer path takes the
// project's journal advisory lock BEFORE its share locks on the repository
// and project rows, matching every other journal writer (SetProjectSettings,
// PutMember, ...), which append first and UPDATE the project row after.
// Without that ordering, an answer holding the share locks while waiting for
// the journal lock deadlocks (SQLSTATE 40P01) against a settings write that
// holds the journal lock while waiting for the project row. The test runs
// 30 rounds of a fresh pending prompt answered by the orchestrator against a
// concurrent settings append, a concurrent member-role write and a
// concurrent PatchRepository answer-level toggle; any deadlock error fails
// the test.
func TestOrchestratorAnswerLockOrder(t *testing.T) {
	f := cnvSetup(t)
	ctx := f.ctx()

	var repoID string
	f.queryRow(t, `
		INSERT INTO repositories (project_id, name, git_url, default_branch, created_by, orchestrator_answers)
		VALUES ($1::uuid, 'lock-repo', 'https://example.invalid/lock.git', 'main', $2::uuid, 'routine')
		RETURNING id::text`, f.project, f.alice).into(t, &repoID)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = f.pool.Exec(bg, `UPDATE conversations SET repository_id = NULL WHERE repository_id = $1`, repoID)
		_, _ = f.pool.Exec(bg, `DELETE FROM repositories WHERE id = $1`, repoID)
	})

	orch := f.cnvCreate(t, f.alice, "Orchestrator", "")
	f.exec(t, `UPDATE conversations SET kind = 'orchestrator' WHERE id = $1::uuid`, orch.ID)
	f.exec(t, `UPDATE projects SET orchestrator_profile_id = $2::uuid WHERE id = $1::uuid`, f.project, f.profile)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `UPDATE projects SET orchestrator_profile_id = NULL WHERE id = $1::uuid`, f.project)
	})
	decider := OrchestratorDecider{ProjectID: f.project, ConversationID: orch.ID}
	settingsCaller := f.caller(f.alice)

	const rounds = 30
	for round := 0; round < rounds; round++ {
		// A fresh chat in lock-repo with one pending one-shot prompt, exactly
		// the shape conversations_orchestrator_test.go answers.
		chat := f.cnvCreate(t, f.alice, fmt.Sprintf("lock worker %d", round), "go")
		f.exec(t, `UPDATE conversations SET repository_id = $2::uuid WHERE id = $1::uuid`, chat.ID, repoID)
		turn := f.mustActiveTurn(t, chat.ID)
		f.cnvClaim(t, turn, f.worker, time.Hour)
		req := f.cnvAskPermission(t, f.orgID, f.project, chat.ID, turn,
			fmt.Sprintf("acp-lock-%d-%d", round, time.Now().UnixNano()), time.Hour)
		f.exec(t, `UPDATE permission_requests SET tool_kind = 'execute', tool_title = 'go test ./...' WHERE id = $1::uuid`, req)

		// Four writers race on the project: the answer (journal lock, then
		// share locks), a settings append (journal lock, then the project-row
		// UPDATE), a member-role write (journal lock, then the same bump), and
		// a PatchRepository toggle of the answer level on the SAME repository
		// the chat is bound to (journal lock, then the repository row FOR
		// UPDATE). The answer may legitimately see the other level or be
		// refused; only a deadlock (40P01) fails the test.
		start := make(chan struct{})
		var wg sync.WaitGroup
		var ansErr, setErr, memErr, patchErr error

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, ansErr = f.store.DecidePermissionAsOrchestrator(ctx, settingsCaller, decider, chat.ID, req, "allow_once")
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			// The member writer below bumps the version the settings CAS
			// needs, so a conflict is retried; a deadlock never is.
			for attempt := 0; attempt < 25; attempt++ {
				cur, err := f.events.GetProject(ctx, settingsCaller, f.project)
				if err != nil {
					setErr = err
					return
				}
				_, err = f.events.SetProjectSettings(ctx, settingsCaller, f.project,
					ProjectSettings{DefaultAgentProfileSet: true, DefaultAgentProfileID: &f.profile}, cur.Version)
				if err == nil {
					return
				}
				if errors.Is(err, ErrConflict) {
					continue
				}
				setErr = err
				return
			}
			setErr = fmt.Errorf("SetProjectSettings kept conflicting after 25 attempts")
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			role := "viewer"
			if round%2 == 0 {
				role = "contributor"
			}
			_, memErr = f.events.PutMember(ctx, settingsCaller, f.project, f.bob, role)
		}()
		level := "all"
		if round%2 == 0 {
			level = "routine"
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, patchErr = f.events.PatchRepository(ctx, settingsCaller, f.project, repoID,
				RepositoryPatch{OrchestratorAnswers: &level})
		}()

		close(start)
		wg.Wait()

		if orchFixDeadlock(ansErr) {
			t.Fatalf("round %d: orchestrator answer deadlocked (40P01): %v", round, ansErr)
		}
		if orchFixDeadlock(setErr) {
			t.Fatalf("round %d: SetProjectSettings deadlocked (40P01): %v", round, setErr)
		}
		if orchFixDeadlock(memErr) {
			t.Fatalf("round %d: PutMember deadlocked (40P01): %v", round, memErr)
		}
		if orchFixDeadlock(patchErr) {
			t.Fatalf("round %d: PatchRepository deadlocked (40P01): %v", round, patchErr)
		}
		// Non-deadlock errors are failures too, but reported as errors so one
		// round's noise does not mask other rounds' deadlocks.
		if ansErr != nil {
			t.Errorf("round %d: orchestrator answer: %v", round, ansErr)
		}
		if setErr != nil {
			t.Errorf("round %d: SetProjectSettings: %v", round, setErr)
		}
		if memErr != nil {
			t.Errorf("round %d: PutMember: %v", round, memErr)
		}
		// A PatchRepository error other than a deadlock is tolerated when the
		// refusal is the answer level the answer path legitimately saw change
		// under it; here the levels only ever toggle between routine and all,
		// so any error is worth reporting but the deadlock check above is the
		// contract.
		if patchErr != nil {
			t.Errorf("round %d: PatchRepository: %v", round, patchErr)
		}
	}
}

// TestTransferControlTurnLockOrder is the regression test for the take-control
// lock-order fix in conversations.go: transferControl must take the active
// turn row lock (cnvActiveTurnForUpdate) BEFORE the project's journal advisory
// lock, matching every fenced worker write, whose first lock is the turn row
// (trnCheckFence, turns.go) and whose second is the journal lock
// (trnAppendTx). With the journal lock taken first, a take-control racing a
// worker transcript append or finish on the same turn inverted the pair and
// deadlocked (SQLSTATE 40P01): the worker held the turn row while waiting for
// the journal lock the takeover already held, and the takeover then waited
// for the turn row. Each round races one TakeControl against a burst of
// AppendTurnEvent writes plus a FinishTurn on the same turn; any deadlock
// error fails the test.
func TestTransferControlTurnLockOrder(t *testing.T) {
	f := cnvSetup(t)
	ctx := f.ctx()
	st := amStore(f)

	const (
		rounds  = 40
		appends = 25
	)
	for round := 0; round < rounds; round++ {
		chat := f.cnvCreate(t, f.alice, fmt.Sprintf("transfer lock %d", round), "go")
		turn := f.mustActiveTurn(t, chat.ID)
		claim := amClaimExact(t, f, turn)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var takeErr, workerErr error

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, takeErr = f.store.TakeControl(ctx, f.caller(f.bob), chat.ID, chat.Control.Version)
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < appends; i++ {
				err := st.AppendTurnEvent(ctx, claim, worker.TurnEvent{
					Type:      events.TypeConversationMessageAgent,
					ActorKind: events.ActorKindWorker,
					ActorID:   f.worker,
					Payload: events.MessageAgentPayload{
						ConversationID: chat.ID, TurnID: turn,
						ChunkSeq: i + 1, Text: "transfer-lock chunk", Final: false,
					},
				})
				if err != nil {
					workerErr = err
					return
				}
			}
			// The finish is the same fenced pair as the appends (turn row,
			// then journal), and it is the write a real takeover races.
			if err := st.FinishTurn(ctx, claim, worker.TurnOutcome{
				Status: events.TurnStatusCompleted, StopReason: "end_turn",
			}); err != nil {
				workerErr = err
			}
		}()

		close(start)
		wg.Wait()

		if orchFixDeadlock(takeErr) {
			t.Fatalf("round %d: TakeControl deadlocked (40P01): %v", round, takeErr)
		}
		if orchFixDeadlock(workerErr) {
			t.Fatalf("round %d: worker turn write deadlocked (40P01): %v", round, workerErr)
		}
		// Non-deadlock errors are reported too: the append burst and finish
		// are fenced on owner+token+status, none of which a take-control
		// changes, so any other error here is a bug the test should see.
		if takeErr != nil {
			t.Errorf("round %d: TakeControl: %v", round, takeErr)
		}
		if workerErr != nil {
			t.Errorf("round %d: worker turn write: %v", round, workerErr)
		}
	}
}
