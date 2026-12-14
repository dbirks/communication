package postgres

// ADR-0096 § 2.4 (guard 3, pipeline half) on the attempt claim: a workflow
// attempt that would run `os_user` is never claimed, and the refusal is per
// NODE — the predicate reads the run's PINNED plan snapshot, the ADR-0008
// authority for what this attempt executes, not the organization at large.
//
// The distinction is the difference between a refusal and a stall. An org-wide
// arm would wedge every unrelated agent node the moment one `os_user` profile
// existed in the organization (the queue would sit 'queued' forever, which is a
// worse answer than an honest one), so this file asserts BOTH halves: the named
// node is refused, and the node beside it still runs.
//
// Same discipline as turns_local_test.go: everything is seeded with raw SQL or
// the store's own public write primitives, so what answers is the claim
// statement and not the fixture's opinion.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

// localAttemptProfile inserts one profile of the fixture's organization with
// raw SQL — named after the calling test and this run's nanosecond token, so
// two runs against the shared lab database cannot decide each other's outcome —
// and returns the NAME the plan snapshot will cite. The cleanup takes the row
// (and its version history) out again.
func localAttemptProfile(t *testing.T, f *m4Fixture, ctx context.Context, suffix, mode, enforcement string) string {
	t.Helper()
	name := "l2b2-" + suffix + "-" + migFixtureToken(t)
	var id string
	if err := f.pool.QueryRow(ctx, `
		INSERT INTO agent_profiles (organization_id, name, launcher_id, permission_mode, sandbox_enforcement)
		VALUES ($1::uuid, $2, 'pi', $3, $4) RETURNING id`, f.orgID, name, mode, enforcement).Scan(&id); err != nil {
		t.Fatalf("insert profile %q (%s/%s): %v", name, mode, enforcement, err)
	}
	f.rtProfileIDs = append(f.rtProfileIDs, id)
	t.Cleanup(func() {
		bg := context.Background()
		if _, err := f.pool.Exec(bg, `DELETE FROM agent_profile_versions WHERE profile_id = $1`, id); err != nil {
			t.Errorf("cleanup profile versions: %v", err)
		}
		if _, err := f.pool.Exec(bg, `DELETE FROM agent_profiles WHERE id = $1`, id); err != nil {
			t.Errorf("cleanup profile %s: %v", id, err)
		}
	})
	return name
}

// localAttemptRun seeds a RUNNING run whose pinned plan snapshot carries the
// given nodes, then a ready worker-kind node execution with one queued attempt
// — the exact state ClaimAttempts selects on (ADR-0023 § 4).
func localAttemptRun(t *testing.T, f *m4Fixture, ctx context.Context, nodesJSON string) (runID, nodeID, attemptID string) {
	t.Helper()
	run, _, err := f.runs.CreateRun(ctx, NewRun{
		OrganizationID: f.orgID, ProjectID: f.projectID, PipelineID: f.pipelineID,
		PipelineRevisionID: f.revisionID, RevisionDigest: f.digest, PlanDigest: f.planDigest,
		PlanSnapshot:     json.RawMessage(`{"nodes":` + nodesJSON + `}`),
		PoliciesSnapshot: json.RawMessage(`{}`),
		TriggeredBy:      f.userID, Depth: 0,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := f.runs.SetRunStatus(ctx, run.ID, RunStatusInput{Status: "running"}); err != nil {
		t.Fatalf("start run: %v", err)
	}
	node, err := f.runs.InsertNodeExecution(ctx, NewNodeExecution{
		RunID: run.ID, NodeID: "implement", Kind: "agent.acp",
		NodeInstanceKey: "/implement", ExecutionLocation: "worker",
	})
	if err != nil {
		t.Fatalf("InsertNodeExecution: %v", err)
	}
	if _, err := f.runs.SetNodeStatus(ctx, node.ID, NodeStatusInput{Status: "ready"}); err != nil {
		t.Fatalf("ready node: %v", err)
	}
	attempt, err := f.runs.QueueAttempt(ctx, NewAttempt{NodeExecutionID: node.ID, AttemptNumber: 1})
	if err != nil {
		t.Fatalf("QueueAttempt: %v", err)
	}
	return run.ID, node.ID, attempt.ID
}

// TestLocalAttemptClaimRefusesOsUserPlanNode is the refusal: one `os_user`
// profile named by the pinned plan node, a live online worker with free
// capacity, and nothing to claim.
func TestLocalAttemptClaimRefusesOsUserPlanNode(t *testing.T) {
	ctx := testCtx(t)
	f := m4Setup(t)
	store := &RunStore{Pool: f.pool, LeaseTTL: 2 * time.Second}
	workerID := m4Worker(t, ctx, f.pool, "claim-osuser", 3)

	name := localAttemptProfile(t, f, ctx, "osuser-node", "os_user", "permissive-dev")
	_, _, attemptID := localAttemptRun(t, f, ctx,
		`[{"id":"implement","kind":"agent.acp","scope":"/","profile":"`+name+`"}]`)

	claims, err := store.ClaimAttempts(ctx, workerID, 3)
	if err != nil {
		t.Fatalf("ClaimAttempts: %v", err)
	}
	if len(claims) != 0 {
		t.Fatalf("claimed %d attempts for an os_user plan node, want 0 (%+v)", len(claims), claims)
	}
	var status string
	if err := f.pool.QueryRow(ctx, `SELECT status FROM attempts WHERE id = $1::uuid`, attemptID).
		Scan(&status); err != nil {
		t.Fatalf("read attempt status: %v", err)
	}
	if status != "queued" {
		t.Errorf("refused attempt is %q, want queued (a refusal must not consume the attempt)", status)
	}
}

// TestLocalAttemptClaimRunsTheNodeBesideIt is the half that keeps the guard from
// being a wedge: the SAME organization, the same `os_user` profile in the
// catalog, a plan whose agent node names an ordinary profile — and the attempt
// claims normally.
func TestLocalAttemptClaimRunsTheNodeBesideIt(t *testing.T) {
	ctx := testCtx(t)
	f := m4Setup(t)
	store := &RunStore{Pool: f.pool, LeaseTTL: 2 * time.Second}
	workerID := m4Worker(t, ctx, f.pool, "claim-ask-node", 3)

	localAttemptProfile(t, f, ctx, "osuser-catalog", "os_user", "permissive-dev")
	_, _, attemptID := localAttemptRun(t, f, ctx,
		`[{"id":"implement","kind":"agent.acp","scope":"/","profile":"Claude Code"}]`)

	claims, err := store.ClaimAttempts(ctx, workerID, 3)
	if err != nil {
		t.Fatalf("ClaimAttempts: %v", err)
	}
	if len(claims) != 1 || claims[0].AttemptID != attemptID {
		t.Fatalf("claims = %+v, want exactly the ask-profile attempt %s", claims, attemptID)
	}
}

// TestLocalAttemptClaimIgnoresAnUnrelatedOsUserName covers the other way the
// guard could be too wide: the plan node's `profile` must be the match, not the
// mere presence of the string somewhere in the snapshot (a prompt that happens
// to mention the name is not a claim to run as the operator).
func TestLocalAttemptClaimIgnoresAnUnrelatedOsUserName(t *testing.T) {
	ctx := testCtx(t)
	f := m4Setup(t)
	store := &RunStore{Pool: f.pool, LeaseTTL: 2 * time.Second}
	workerID := m4Worker(t, ctx, f.pool, "claim-mention", 3)

	name := localAttemptProfile(t, f, ctx, "mentioned-only", "os_user", "permissive-dev")
	localAttemptRun(t, f, ctx, `[{"id":"implement","kind":"agent.acp","scope":"/",`+
		`"profile":"Claude Code","prompt":"do not use the profile `+name+` here"}]`)

	claims, err := store.ClaimAttempts(ctx, workerID, 3)
	if err != nil {
		t.Fatalf("ClaimAttempts: %v", err)
	}
	if len(claims) != 1 {
		t.Fatalf("claims = %+v, want 1: an os_user profile NAME appearing in another field is not a claim to run it", claims)
	}
}

// TestLocalAttemptClaimMatchesThePlanNodeByScopeAndID is why the arm reads the
// node's SCOPE and not only its id: a node id is unique only within its scope
// (compiler.go's per-scope `s.ids`), so a plan may hold a root `implement` and a
// for_each body `implement` at once. Matching on id alone refused the ROOT
// attempt forever whenever a body node of the same name named an os_user
// profile — the unrelated node wedged, which is the exact failure the per-node
// arm exists to avoid. The hydration matches (scope, id) the same way
// (attempt_worker.go's planShape.find), so this is one rule read two ways.
func TestLocalAttemptClaimMatchesThePlanNodeByScopeAndID(t *testing.T) {
	ctx := testCtx(t)
	f := m4Setup(t)
	store := &RunStore{Pool: f.pool, LeaseTTL: 2 * time.Second}
	workerID := m4Worker(t, ctx, f.pool, "claim-scope-pair", 3)

	osUser := localAttemptProfile(t, f, ctx, "same-id-other-scope", "os_user", "permissive-dev")
	run, _, err := f.runs.CreateRun(ctx, NewRun{
		OrganizationID: f.orgID, ProjectID: f.projectID, PipelineID: f.pipelineID,
		PipelineRevisionID: f.revisionID, RevisionDigest: f.digest, PlanDigest: f.planDigest,
		PlanSnapshot: json.RawMessage(`{"nodes":[
			{"id":"implement","kind":"agent.acp","scope":"/","profile":"Claude Code"},
			{"id":"implement","kind":"agent.acp","scope":"/outer","profile":"` + osUser + `"}]}`),
		PoliciesSnapshot: json.RawMessage(`{}`),
		TriggeredBy:      f.userID, Depth: 0,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := f.runs.SetRunStatus(ctx, run.ID, RunStatusInput{Status: "running"}); err != nil {
		t.Fatalf("start run: %v", err)
	}

	// The two node executions the advancer would hold: the root's scope key is
	// '/', the body instance's carries its runtime [0] (ADR-0023 § 1), which the
	// arm must strip before comparing against the plan's declared scope.
	root, err := f.runs.InsertNodeExecution(ctx, NewNodeExecution{
		RunID: run.ID, NodeID: "implement", Kind: "agent.acp",
		NodeInstanceKey: "/implement", ExecutionLocation: "worker",
	})
	if err != nil {
		t.Fatalf("insert the root node: %v", err)
	}
	body, err := f.runs.InsertNodeExecution(ctx, NewNodeExecution{
		RunID: run.ID, NodeID: "implement", Kind: "agent.acp",
		NodeInstanceKey: "/outer[0]/implement", ScopeKey: "/outer[0]", ExecutionLocation: "worker",
	})
	if err != nil {
		t.Fatalf("insert the body node: %v", err)
	}
	for _, n := range []NodeExecution{root, body} {
		if _, err := f.runs.SetNodeStatus(ctx, n.ID, NodeStatusInput{Status: "ready"}); err != nil {
			t.Fatalf("ready node %s: %v", n.NodeInstanceKey, err)
		}
		if _, err := f.runs.QueueAttempt(ctx, NewAttempt{NodeExecutionID: n.ID, AttemptNumber: 1}); err != nil {
			t.Fatalf("queue attempt on %s: %v", n.NodeInstanceKey, err)
		}
	}

	claims, err := store.ClaimAttempts(ctx, workerID, 3)
	if err != nil {
		t.Fatalf("ClaimAttempts: %v", err)
	}
	if len(claims) != 1 || claims[0].NodeExecutionID != root.ID {
		t.Fatalf("claims = %+v, want exactly the ROOT /implement attempt: its own node names an ask profile, and the body node of the same id is a DIFFERENT plan node", claims)
	}
	var bodyStatus string
	if err := f.pool.QueryRow(ctx, `SELECT status FROM attempts WHERE node_execution_id = $1::uuid`, body.ID).
		Scan(&bodyStatus); err != nil {
		t.Fatalf("read the body attempt: %v", err)
	}
	if bodyStatus != "queued" {
		t.Errorf("the os_user body attempt is %q, want queued (refused, not consumed)", bodyStatus)
	}
}

// TestLocalProfileOsUserIndex00046RoundTrip is migration 00046's rollback proof
// and the shape claim behind it: the index the two claim guards probe exists,
// is PARTIAL on `permission_mode = 'os_user'`, keys on `organization_id` (the
// one column both predicates always constrain), and disappears when the
// migration goes back — while 00044's own shapes stay standing, because a
// downgrade of the access path must not touch the mode or the column.
//
// The point of pinning the partial arm is the cost claim in the file's own
// comment: on a team deployment there are no `os_user` rows at all (guard 1), so
// a full index would be an empty index that every profile write maintains. A
// partial one is the shape that is free where the mode does not exist.
func TestLocalProfileOsUserIndex00046RoundTrip(t *testing.T) {
	f := m4Setup(t) // the fixture migrates the database and owns the cleanup
	ctx := testCtx(t)
	url := mustMigrate(t)
	db, err := openSQLDB(ctx, url)
	if err != nil {
		t.Fatalf("openSQLDB: %v", err)
	}
	t.Cleanup(func() {
		// Whatever the assertions decide, the schema ends migrated: a shared lab
		// database left at 45 would fail every other run in this package.
		if err := Migrate(context.Background(), url); err != nil {
			t.Errorf("re-apply migrations: %v", err)
		}
		db.Close()
	})

	shapes := func(want bool) {
		t.Helper()
		checks := []struct {
			what, sql string
			mine      bool
		}{
			{"agent_profiles_org_os_user_idx",
				`SELECT count(*) FROM pg_indexes WHERE tablename = 'agent_profiles'
				   AND indexname = 'agent_profiles_org_os_user_idx'`, true},
			{"its partial arm on permission_mode",
				`SELECT count(*) FROM pg_indexes WHERE indexname = 'agent_profiles_org_os_user_idx'
				   AND indexdef ILIKE '%WHERE%permission_mode%os_user%'`, true},
			{"its key being the organization",
				`SELECT count(*) FROM pg_index i
				   JOIN pg_class c ON c.oid = i.indexrelid
				   JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
				   WHERE c.relname = 'agent_profiles_org_os_user_idx' AND a.attname = 'organization_id'`, true},
			// Not this migration's: the mode, the pair CHECK and the worker column
			// are 00044's, and a downgrade of an access path leaves them standing.
			{"workers.local_profile",
				`SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public'
				   AND table_name = 'workers' AND column_name = 'local_profile'`, false},
			{"the os_user pair CHECK",
				`SELECT count(*) FROM pg_constraint
				   WHERE conname = 'agent_profiles_os_user_needs_unsandboxed_enforcement'`, false},
		}
		for _, c := range checks {
			var n int
			if err := db.QueryRowContext(ctx, c.sql).Scan(&n); err != nil {
				t.Fatalf("check %s: %v", c.what, err)
			}
			want := want || !c.mine
			if (n > 0) != want {
				t.Errorf("%s present = %v, want %v", c.what, n > 0, want)
			}
		}
	}
	shapes(true)

	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("goose dialect: %v", err)
	}
	goose.SetBaseFS(migrationFS)
	if err := goose.DownToContext(ctx, db, migrationsDir, 45); err != nil {
		t.Fatalf("goose down to 45: %v", err)
	}
	shapes(false)

	// And the guard this index serves still refuses with the schema at 45: the
	// index is a cost, never the guarantee (AGENTS.md: no mocked green substitutes
	// for the real thing — here the real thing is the claim, run without it).
	store := &RunStore{Pool: f.pool, LeaseTTL: 2 * time.Second}
	workerID := m4Worker(t, ctx, f.pool, "claim-idx-down", 3)
	name := localAttemptProfile(t, f, ctx, "osuser-idx-down", "os_user", "permissive-dev")
	localAttemptRun(t, f, ctx,
		`[{"id":"implement","kind":"agent.acp","scope":"/","profile":"`+name+`"}]`)
	claims, err := store.ClaimAttempts(ctx, workerID, 3)
	if err != nil {
		t.Fatalf("ClaimAttempts with the index dropped: %v", err)
	}
	if len(claims) != 0 {
		t.Fatalf("claimed %d attempts for an os_user plan node without the index, want 0", len(claims))
	}

	if err := Migrate(ctx, url); err != nil {
		t.Fatalf("re-apply 00046: %v", err)
	}
	shapes(true)
}

// TestLocalAttemptClaimRefusesTheLocalWorkerToo states the ADR's sentence the
// pipeline half is written for: os_user is refused, never degraded. A worker
// registered as this installation's local worker — the one runner the CHAT path
// would let take the mode — claims nothing here either: a workflow attempt has
// no controller to accept what the mode claims about the operator's account.
func TestLocalAttemptClaimRefusesTheLocalWorkerToo(t *testing.T) {
	ctx := testCtx(t)
	f := m4Setup(t)
	store := &RunStore{Pool: f.pool, LeaseTTL: 2 * time.Second}
	workerID := m4Worker(t, ctx, f.pool, "claim-local-worker", 3)
	if _, err := f.pool.Exec(ctx,
		`UPDATE workers SET local_profile = true WHERE id = $1::uuid`, workerID); err != nil {
		t.Fatalf("arm the worker's local fact: %v", err)
	}

	name := localAttemptProfile(t, f, ctx, "osuser-local-worker", "os_user", "permissive-dev")
	localAttemptRun(t, f, ctx,
		`[{"id":"implement","kind":"agent.acp","scope":"/","profile":"`+name+`"}]`)

	claims, err := store.ClaimAttempts(ctx, workerID, 3)
	if err != nil {
		t.Fatalf("ClaimAttempts: %v", err)
	}
	if len(claims) != 0 {
		t.Fatalf("local worker claimed %d attempts, want 0: the pipeline path refuses os_user whatever registered", len(claims))
	}
}
