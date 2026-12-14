package postgres

// ADR-0096 § 2.4 (L-D2) guard 3, on the database that makes it real:
// "shared workers never claim a turn carrying `os_user`" is a claim predicate,
// not a comment, and its two halves are one change — refuse by capability alone
// and a local turn would simply never be claimable by anyone.
//
// Everything here is seeded with raw SQL, the way local_policy_test.go seeds the
// profile CHECK arms: the point is what the CLAIM statement does, so nothing in
// the setup may route through the store code under test. The profiles are
// inserted beside an honest enforcement axis (`os_user` needs `permissive-dev`
// or `disabled`, migration 00044's pair CHECK), and the workers differ in ONE
// column — workers.local_profile — because that is the whole difference between
// the runner that may take an `os_user` turn and the runner that may not.
//
// The mirrored copy of the statement in migrate_test.go is pinned equal to the
// live one by TestMigrate0003ClaimQueryPinsTheLiveMirror: a pinned mirror that
// can silently drift pins nothing.

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// localClaimFixture seeds one project, one user and one os_user profile beside
// an enforcement axis that does not contradict it, and returns their ids. The
// project cleanup takes the conversations, turns and journal rows with it; the
// profile is org-scoped and goes in its own deferred delete.
func localClaimFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (projectID, userID, osUserProf, gitProf, orgID string) {
	t.Helper()
	token := migFixtureToken(t)

	if err := pool.QueryRow(ctx, "SELECT id FROM organizations WHERE slug = 'default'").Scan(&orgID); err != nil {
		t.Fatalf("seed org lookup: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (organization_id, display_name)
		VALUES ($1, 'l2b2-user-' || $2) RETURNING id`, orgID, token).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO projects (organization_id, slug, name, created_by)
		VALUES ($1, 'l2b2-proj-' || $2, 'L2-B2 claim guard', $3) RETURNING id`, orgID, token, userID).
		Scan(&projectID); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	// A profile name carries the token: agent_profiles is unique on
	// (organization_id, name) and the lab database is shared with other runs.
	name := func(kind string) string { return "l2b2-" + kind + "-" + token }
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_profiles (organization_id, name, launcher_id, permission_mode, sandbox_enforcement)
		VALUES ($1, $2, 'pi', 'os_user', 'permissive-dev') RETURNING id`, orgID, name("osuser")).
		Scan(&osUserProf); err != nil {
		t.Fatalf("insert os_user profile: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_profiles (organization_id, name, launcher_id, permission_mode, sandbox_enforcement)
		VALUES ($1, $2, 'claude', 'ask', 'required') RETURNING id`, orgID, name("git")).
		Scan(&gitProf); err != nil {
		t.Fatalf("insert ask profile: %v", err)
	}

	t.Cleanup(func() {
		bg := context.Background()
		for _, q := range []string{
			"DELETE FROM permission_requests WHERE conversation_id IN (SELECT id FROM conversations WHERE project_id = $1)",
			"DELETE FROM acp_session_bindings WHERE conversation_id IN (SELECT id FROM conversations WHERE project_id = $1)",
			"DELETE FROM conversation_turns WHERE conversation_id IN (SELECT id FROM conversations WHERE project_id = $1)",
			"DELETE FROM conversation_control WHERE conversation_id IN (SELECT id FROM conversations WHERE project_id = $1)",
			"DELETE FROM domain_events WHERE conversation_id IN (SELECT id FROM conversations WHERE project_id = $1)",
			"DELETE FROM conversations WHERE project_id = $1",
			"DELETE FROM projects WHERE id = $1",
			"DELETE FROM users WHERE id = $1",
		} {
			if _, err := pool.Exec(bg, q, projectID); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
			}
		}
		// The two profiles are org-scoped, so the project cascade cannot reach
		// them; the token keeps the LIKE this run's own.
		if _, err := pool.Exec(bg, `DELETE FROM agent_profile_versions WHERE profile_id IN (
			SELECT id FROM agent_profiles WHERE organization_id = $1 AND name LIKE 'l2b2-%' || $2)`,
			orgID, token); err != nil {
			t.Errorf("cleanup profile versions: %v", err)
		}
		if _, err := pool.Exec(bg,
			`DELETE FROM agent_profiles WHERE organization_id = $1 AND name LIKE 'l2b2-%' || $2`,
			orgID, token); err != nil {
			t.Errorf("cleanup profiles: %v", err)
		}
	})
	return projectID, userID, osUserProf, gitProf, orgID
}

// localClaimWorker inserts one worker whose ONLY distinguishing fact is the
// ADR-0096 § 2.4 local flag: same online status, same capacity, same (empty)
// sandbox facts. Two of these differ in nothing else, so a claim that answers
// differently between them is the guard working and nothing else.
func localClaimWorker(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tag string, local bool) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx, `
		INSERT INTO workers (name, hostname, version, status, local_profile)
		VALUES ('l2b2-' || $1 || '-' || $2, 'lab', 'contract-test', 'online', $3)
		RETURNING id`, tag, migFixtureToken(t), local).Scan(&id); err != nil {
		t.Fatalf("insert worker %s: %v", tag, err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		// The turns this test's workers hold leases on go with the worker: the
		// lease-triple CHECK forbids un-owning a live turn, and the fixture's own
		// cleanup (project-scoped, so it runs after this one) would otherwise leave
		// the workers row pinned by the foreign key.
		if _, err := pool.Exec(bg, `
			DELETE FROM permission_requests WHERE turn_id IN (
				SELECT id FROM conversation_turns WHERE worker_id = $1)`, id); err != nil {
			t.Errorf("cleanup permission requests by worker: %v", err)
		}
		if _, err := pool.Exec(bg, `DELETE FROM conversation_turns WHERE worker_id = $1`, id); err != nil {
			t.Errorf("delete turns of worker %s: %v", id, err)
		}
		if _, err := pool.Exec(bg, `DELETE FROM workers WHERE id = $1`, id); err != nil {
			t.Errorf("delete worker %s: %v", id, err)
		}
	})
	return id
}

// localClaimQueuedTurn queues one turn of one conversation, stamped to one
// profile exactly as the API's enqueue does (the conversation carries it; the
// turn row itself carries no profile and no override, so the claim resolves the
// mode through the same COALESCE the detail read uses).
func localClaimQueuedTurn(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	projectID, userID, profileID, prompt string) string {
	t.Helper()
	conv := migM2Conversation(t, ctx, pool, projectID, userID, profileID, prompt)
	var turnID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO conversation_turns (conversation_id, prompt, submitted_by)
		VALUES ($1, $2, $3) RETURNING id`, conv, prompt, userID).Scan(&turnID); err != nil {
		t.Fatalf("queue turn %q: %v", prompt, err)
	}
	return turnID
}

// TestLocalClaimGuardRoutesOSUserToLocalWorkerOnly is the whole of guard 3: the
// same queued `os_user` turn is invisible to a shared worker and claimable by
// the local one, and the mode is never degraded on the way.
func TestLocalClaimGuardRoutesOSUserToLocalWorkerOnly(t *testing.T) {
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)
	projectID, userID, osUserProf, _, _ := localClaimFixture(t, ctx, pool)

	shared := localClaimWorker(t, ctx, pool, "shared", false)
	local := localClaimWorker(t, ctx, pool, "local", true)
	turnID := localClaimQueuedTurn(t, ctx, pool, projectID, userID, osUserProf, "touch my files")

	// The shared runner: nothing to claim, and no error — the turn is not this
	// worker's to run, which is the same honest answer the affinity rule gives.
	//
	// The claim picks the globally oldest queued turn, so a `true` here is NOT
	// automatically the guard failing: if this run fell back to the shared `ci`
	// database (migrate_test.go's TestMain) another run's queued turn can be
	// handed over first. The failure must therefore name the turn actually
	// claimed and say which of the two happened, the way turns_test.go's race test
	// names a stray — otherwise the guard gets blamed for a fixture collision.
	st := &TurnStore{Pool: pool}
	if c, ok, err := st.ClaimTurn(ctx, shared); err != nil {
		t.Fatalf("shared worker ClaimTurn: %v", err)
	} else if ok {
		if c.TurnID == turnID {
			t.Fatalf("shared worker claimed THIS fixture's os_user turn %s: guard 3 let a non-local runner lease an unsandboxed turn", turnID)
		}
		t.Fatalf("shared worker claimed %s while this fixture's os_user turn %s stayed queued; a stray queued turn from a concurrent run means the guard's answer cannot be read on this database (run against an isolated one)",
			trnTurnSummary(ctx, pool, c.TurnID), turnID)
	}
	var stillQueued string
	if err := pool.QueryRow(ctx, `
		SELECT status FROM conversation_turns WHERE id = $1::uuid`, turnID).Scan(&stillQueued); err != nil {
		t.Fatalf("read turn status: %v", err)
	}
	if stillQueued != "queued" {
		t.Errorf("refusal left the turn %q, want queued (a refused claim must not lease or fail anything)", stillQueued)
	}

	// The local runner: the same claim statement, the same turn, and it lands —
	// with the detail read carrying the worker's local fact to the loop, so the
	// turn-loop arm (L2-B3) can fail closed without a second read.
	c, ok, err := st.ClaimTurn(ctx, local)
	if err != nil || !ok {
		t.Fatalf("local worker claimed nothing (ok=%v err=%v)", ok, err)
	}
	if c.TurnID != turnID {
		t.Errorf("local claim = %s, want the os_user turn %s", c.TurnID, turnID)
	}
	if c.PermissionMode != "os_user" {
		t.Errorf("claimed PermissionMode = %q, want os_user (the claim read must state the mode the loop runs)", c.PermissionMode)
	}
	if !c.WorkerLocal {
		t.Error("claimed WorkerLocal = false on the local worker's own claim: the loop would refuse a turn it legitimately holds")
	}
}

// TestLocalClaimGuardLeavesGitTurnsToEveryWorker is the guard's cost side: an
// ordinary turn is still claimable by both, so the arm routes os_user work and
// nothing else.
func TestLocalClaimGuardLeavesGitTurnsToEveryWorker(t *testing.T) {
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)
	projectID, userID, _, gitProf, _ := localClaimFixture(t, ctx, pool)

	for _, tc := range []struct {
		tag   string
		local bool
	}{
		{"shared", false},
		{"local", true},
	} {
		w := localClaimWorker(t, ctx, pool, tc.tag+"-git", tc.local)
		turnID := localClaimQueuedTurn(t, ctx, pool, projectID, userID, gitProf, "ordinary git turn")
		st := &TurnStore{Pool: pool}
		c, ok, err := st.ClaimTurn(ctx, w)
		if err != nil || !ok {
			t.Fatalf("%s worker claimed nothing for an ask turn (ok=%v err=%v)", tc.tag, ok, err)
		}
		if c.TurnID != turnID {
			t.Errorf("%s worker claimed %s, want %s", tc.tag, c.TurnID, turnID)
		}
		if c.PermissionMode != "ask" {
			t.Errorf("%s worker claimed PermissionMode = %q, want ask", tc.tag, c.PermissionMode)
		}
		if c.WorkerLocal != tc.local {
			t.Errorf("%s worker claimed WorkerLocal = %v, want %v", tc.tag, c.WorkerLocal, tc.local)
		}
	}
}

// TestLocalClaimGuardReadsTheTurnsOwnOverride pins the COALESCE's first arm,
// and the database's limit on it. Migration 00026 CHECKs
// conversation_turns.permission_override to NULL or 'ask' — the agent-mail arm
// is the only writer and it always de-escalates — so the honest statement of
// "an override of os_user is guarded too" today is the READ, not a row: the
// claim states COALESCE(t2.permission_override, ap.permission_mode), a turn
// overriding DOWN to ask on an os_user conversation is claimable by anyone
// (because the turn will really run `ask`), and the CHECK is what makes the
// escalation case impossible rather than unguarded. A migration that widens the
// override CHECK therefore meets a claim predicate that is already right — and
// TestLocalClaimGuardRoutesOSUserToLocalWorkerOnly is the arm that refuses.
func TestLocalClaimGuardReadsTheTurnsOwnOverride(t *testing.T) {
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)
	projectID, userID, osUserProf, _, _ := localClaimFixture(t, ctx, pool)

	shared := localClaimWorker(t, ctx, pool, "override-shared", false)
	st := &TurnStore{Pool: pool}

	// An os_user conversation whose TURN says ask is an ask turn, and any worker
	// may take it: the guard reads the mode the turn runs, not the profile's.
	conv := migM2Conversation(t, ctx, pool, projectID, userID, osUserProf, "override down to ask")
	if _, err := pool.Exec(ctx, `
		INSERT INTO conversation_turns (conversation_id, prompt, submitted_by, permission_override)
		VALUES ($1, 'de-escalated', $2, 'ask')`, conv, userID); err != nil {
		t.Fatalf("queue the de-escalated turn: %v", err)
	}
	c, ok, err := st.ClaimTurn(ctx, shared)
	if err != nil || !ok {
		t.Fatalf("shared worker refused a turn whose override says ask (ok=%v err=%v)", ok, err)
	}
	if c.PermissionMode != "ask" {
		t.Errorf("de-escalated claim read PermissionMode = %q, want ask", c.PermissionMode)
	}

	// And the escalation the CHECK refuses is refused by the database, so no
	// writer can put a shared worker one override away from an unsandboxed run.
	if _, err := pool.Exec(ctx, `
		INSERT INTO conversation_turns (conversation_id, prompt, submitted_by, permission_override)
		VALUES ($1, 'escalate me', $2, 'os_user')`, conv, userID); err == nil {
		t.Fatal("permission_override='os_user' was accepted: 00026's CHECK stopped pinning the override")
	}
}

// TestMigrate0003ClaimQueryPinsTheLiveMirror is why a pinned copy earns its
// keep: the contract-layer statement migrate_test.go exercises must be the
// statement the worker runs, character for character. A drift here would let
// the ADR's claim be exercised against a query no code ever executes.
func TestMigrate0003ClaimQueryPinsTheLiveMirror(t *testing.T) {
	if trnClaimSQL != migClaimSQL {
		t.Errorf("the claim statement drifted from its pinned mirror:\n live:   %s\n pinned: %s",
			trnClaimSQL, migClaimSQL)
	}
}

// TestLocalRegistryRecordsTheLocalFact is the write half of guard 3: Register
// publishes the Go-side fact, UpdateSandboxState refreshes it (so the Runners
// page and the claim predicate cannot disagree), the read reports it, and a
// re-register clears it — a name last held by the local worker that comes back
// as a team runner must not keep the local claim.
func TestLocalRegistryRecordsTheLocalFact(t *testing.T) {
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)
	token := migFixtureToken(t)
	name := "l2b2-reg-" + token
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM workers WHERE name = $1`, name); err != nil {
			t.Errorf("cleanup worker %s: %v", name, err)
		}
	})

	readLocal := func(who string) bool {
		t.Helper()
		var id string
		var local bool
		if err := pool.QueryRow(ctx,
			`SELECT id::text, local_profile FROM workers WHERE name = $1`, name).Scan(&id, &local); err != nil {
			t.Fatalf("read worker %s: %v", who, err)
		}
		return local
	}

	reg := &WorkerRegistry{Pool: pool, Capacity: 2, LocalProfile: true}
	if _, err := reg.Register(ctx, name, "lab", "0.1.0"); err != nil {
		t.Fatalf("Register(local): %v", err)
	}
	if !readLocal("local register") {
		t.Error("Register wrote local_profile = false for a local registry")
	}
	// The sandbox write refreshes the same column: a worker's registration is
	// one statement about one process, not two that can drift.
	id, err := reg.Register(ctx, name, "lab", "0.1.0")
	if err != nil {
		t.Fatalf("re-Register(local): %v", err)
	}
	if err := reg.UpdateSandboxState(ctx, id, "none", "", "permissive-dev", false, nil); err != nil {
		t.Fatalf("UpdateSandboxState: %v", err)
	}
	if !readLocal("after UpdateSandboxState") {
		t.Error("UpdateSandboxState lost the local fact (the Runners page would disagree with the claim guard)")
	}

	// The read side carries it too, and says so per row.
	ws, err := reg.ListWorkers(ctx)
	if err != nil {
		t.Fatalf("ListWorkers: %v", err)
	}
	var found bool
	for _, w := range ws {
		if w.Name == name {
			found = true
			if !w.LocalProfile {
				t.Error("ListWorkers reported LocalProfile = false for the local worker")
			}
		}
	}
	if !found {
		t.Fatalf("ListWorkers did not return %s at all", name)
	}

	// And the HTTP view carries it, because that is the only way the
	// `/manage/runners` page learns which runner is the installation's own
	// (ADR-0096 § 2.4) — the row alone answers nothing the UI can read.
	views, err := APIWorkerStore{R: reg}.ListWorkers(ctx)
	if err != nil {
		t.Fatalf("APIWorkerStore.ListWorkers: %v", err)
	}
	var apiFound bool
	for _, v := range views {
		if v.Name == name {
			apiFound = true
			if !v.LocalProfile {
				t.Error("the Worker view dropped local_profile: the Runners page would show the machine's own runner as a shared one")
			}
		}
	}
	if !apiFound {
		t.Fatalf("the Worker view did not return %s at all", name)
	}

	// The same name, registered by a team worker: the fact goes back to false.
	team := &WorkerRegistry{Pool: pool, Capacity: 1}
	if _, err := team.Register(ctx, name, "lab", "0.1.0"); err != nil {
		t.Fatalf("Register(team): %v", err)
	}
	if readLocal("team re-register") {
		t.Error("a team Register left a stale local_profile = true on the row")
	}
	// Zero capacity took no capacity columns and still wrote the fact: the
	// pre-M4 registration path is unchanged in every OTHER column.
	var capacity int
	if err := pool.QueryRow(ctx, `SELECT capacity FROM workers WHERE name = $1`, name).Scan(&capacity); err != nil {
		t.Fatalf("read capacity: %v", err)
	}
	if capacity != 1 {
		t.Errorf("capacity = %d after the zero-capacity Register, want the CHECK default 1 untouched", capacity)
	}
}
