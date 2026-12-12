package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

// These three tests pin the orchestrator token lifecycle fixes: the mint
// stamps its times from the database clock (a fast worker clock must not
// stretch a token's life), the reconciler sweep revokes tokens whose binding
// ended or vanished even when the revoke write was lost, and a binding may be
// deleted while a token still names it (migration 00041: ON DELETE SET NULL).

// TestOrchestratorTokenMintUsesDatabaseClock: a store whose clock runs six
// hours fast mints a token whose stored expires_at is still within a minute
// of the database's now()+ttl, and the returned scope carries that stored
// expiry (the mint RETURNs it).
func TestOrchestratorTokenMintUsesDatabaseClock(t *testing.T) {
	f := cnvSetup(t)
	orch := f.cnvCreate(t, f.alice, "Orchestrator", "")
	f.exec(t, `UPDATE conversations SET kind = 'orchestrator' WHERE id = $1::uuid`, orch.ID)
	f.exec(t, `UPDATE projects SET orchestrator_profile_id = $2::uuid WHERE id = $1::uuid`, f.project, orch.AgentProfileID)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = f.pool.Exec(bg, `DELETE FROM orchestrator_tokens WHERE conversation_id = $1::uuid`, orch.ID)
		_, _ = f.pool.Exec(bg, `UPDATE projects SET orchestrator_profile_id = NULL WHERE id = $1::uuid`, f.project)
	})
	ctx := f.ctx()

	ttl := 30 * time.Minute
	// A worker clock six hours fast must not stretch the token's life.
	s := &OrchestratorTokenStore{Pool: f.pool, Now: func() time.Time { return time.Now().Add(6 * time.Hour) }}
	token, scope, err := s.MintOrchestratorToken(ctx, f.project, orch.ID, f.alice, ttl)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if token == "" {
		t.Fatal("mint returned an empty token")
	}

	// The stored expiry must be the database clock's now()+ttl, not the
	// worker clock's: within a minute.
	var driftSec float64
	f.queryRow(t, `
		SELECT EXTRACT(EPOCH FROM expires_at - (now() + $2::interval))::float8
		FROM orchestrator_tokens WHERE conversation_id = $1::uuid`, orch.ID, ttl.String()).into(t, &driftSec)
	if driftSec < -60 || driftSec > 60 {
		t.Errorf("stored expires_at drifts %v from the database now()+ttl; want within 60s "+
			"(a 6h-fast worker clock must not stretch the token)", time.Duration(driftSec*float64(time.Second)))
	}
	// The returned scope carries exactly the stored expiry.
	var stored time.Time
	f.queryRow(t, `SELECT expires_at FROM orchestrator_tokens WHERE conversation_id = $1::uuid`, orch.ID).into(t, &stored)
	if !stored.Equal(scope.ExpiresAt) {
		t.Errorf("scope.ExpiresAt = %v, stored expires_at = %v; want equal", scope.ExpiresAt, stored)
	}
}

// TestReconcilerRevokesTokenOfClosedBinding: a binding ends (closed) but the
// revoke write that should end its token with it was lost; one reconciler
// pass must still revoke the token. Self-healing invariant: a token never
// outlives its session.
func TestReconcilerRevokesTokenOfClosedBinding(t *testing.T) {
	f := cnvSetup(t)
	orch := f.cnvCreate(t, f.alice, "Orchestrator", "")
	f.exec(t, `UPDATE conversations SET kind = 'orchestrator' WHERE id = $1::uuid`, orch.ID)
	ctx := f.ctx()
	binding := f.cnvAttachBinding(t, orch.ID, f.worker, "acp-orch-closed", "")
	// The binding ends without its token being revoked (the lost write).
	f.exec(t, `
		UPDATE acp_session_bindings SET status = 'closed', disconnected_at = now()
		WHERE id = $1::uuid`, binding)
	var tokenID string
	f.queryRow(t, `
		INSERT INTO orchestrator_tokens (id, token_sha256, project_id, conversation_id, user_id, created_at, expires_at, binding_id)
		VALUES (uuidv7(), sha256(uuidv7()::text::bytea), $1::uuid, $2::uuid, $3::uuid, now(), now() + interval '1 hour', $4::uuid)
		RETURNING id::text`, f.project, orch.ID, f.alice, binding).into(t, &tokenID)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM orchestrator_tokens WHERE conversation_id = $1::uuid`, orch.ID)
	})

	r := NewReconciler(f.pool, ReconcilerConfig{LeaseSafety: time.Hour, WorkerHeartbeat: 10 * time.Second, Logger: discardLog()})
	if _, err := r.Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}
	var revoked bool
	f.queryRow(t, `SELECT revoked_at IS NOT NULL FROM orchestrator_tokens WHERE id = $1::uuid`, tokenID).into(t, &revoked)
	if !revoked {
		t.Error("token of a closed binding survived a reconciler pass; want revoked")
	}
}

// TestOrchestratorTokenBindingDeleteNoFKError: deleting a binding a revoked
// token names must succeed (migration 00041 makes the FK ON DELETE SET NULL;
// before it the delete fails with SQLSTATE 23503) and the token row survives,
// unlinked, still revoked.
func TestOrchestratorTokenBindingDeleteNoFKError(t *testing.T) {
	f := cnvSetup(t)
	orch := f.cnvCreate(t, f.alice, "Orchestrator", "")
	f.exec(t, `UPDATE conversations SET kind = 'orchestrator' WHERE id = $1::uuid`, orch.ID)
	binding := f.cnvAttachBinding(t, orch.ID, f.worker, "acp-orch-del", "")
	var tokenID string
	f.queryRow(t, `
		INSERT INTO orchestrator_tokens (id, token_sha256, project_id, conversation_id, user_id, created_at, expires_at, binding_id)
		VALUES (uuidv7(), sha256(uuidv7()::text::bytea), $1::uuid, $2::uuid, $3::uuid, now(), now() + interval '1 hour', $4::uuid)
		RETURNING id::text`, f.project, orch.ID, f.alice, binding).into(t, &tokenID)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM orchestrator_tokens WHERE conversation_id = $1::uuid`, orch.ID)
	})
	f.exec(t, `UPDATE orchestrator_tokens SET revoked_at = now() WHERE id = $1::uuid`, tokenID)

	// The delete is the assertion: it must not fail on the token's FK.
	f.exec(t, `DELETE FROM acp_session_bindings WHERE id = $1::uuid`, binding)
	var unlinked int
	f.queryRow(t, `
		SELECT count(*) FROM orchestrator_tokens
		WHERE id = $1::uuid AND binding_id IS NULL AND revoked_at IS NOT NULL`, tokenID).into(t, &unlinked)
	if unlinked != 1 {
		t.Errorf("token rows unlinked and revoked after the binding delete = %d, want 1", unlinked)
	}
}

// TestOrchestratorTokenBindingDeleteRevokesLiveToken: deleting a still
// connected binding whose token is live revokes that token in the same
// transaction (migration 00041's BEFORE DELETE trigger), with no reconciler
// pass needed: the FK's ON DELETE SET NULL nulls binding_id before any sweep
// could match on the vanished binding, so the trigger is what makes the
// "a token never outlives its session" invariant hold for deletes.
func TestOrchestratorTokenBindingDeleteRevokesLiveToken(t *testing.T) {
	f := cnvSetup(t)
	orch := f.cnvCreate(t, f.alice, "Orchestrator", "")
	f.exec(t, `UPDATE conversations SET kind = 'orchestrator' WHERE id = $1::uuid`, orch.ID)
	binding := f.cnvAttachBinding(t, orch.ID, f.worker, "acp-orch-trig", "")
	var tokenID string
	f.queryRow(t, `
		INSERT INTO orchestrator_tokens (id, token_sha256, project_id, conversation_id, user_id, created_at, expires_at, binding_id)
		VALUES (uuidv7(), sha256(uuidv7()::text::bytea), $1::uuid, $2::uuid, $3::uuid, now(), now() + interval '1 hour', $4::uuid)
		RETURNING id::text`, f.project, orch.ID, f.alice, binding).into(t, &tokenID)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM orchestrator_tokens WHERE conversation_id = $1::uuid`, orch.ID)
	})
	// The token is live and linked; the binding is still connected.
	f.exec(t, `DELETE FROM acp_session_bindings WHERE id = $1::uuid`, binding)
	var revoked, unlinked bool
	f.queryRow(t, `
		SELECT revoked_at IS NOT NULL, binding_id IS NULL
		FROM orchestrator_tokens WHERE id = $1::uuid`, tokenID).into(t, &revoked, &unlinked)
	if !revoked {
		t.Error("token of a deleted binding survived the delete; want revoked_at set " +
			"by the BEFORE DELETE trigger (no reconciler pass ran)")
	}
	if !unlinked {
		t.Error("token still names the deleted binding after the delete; want binding_id NULL (ON DELETE SET NULL)")
	}
}

// TestOrchestratorTokenBindingDeleteIgnoresShadowTable: a same-named
// orchestrator_tokens table in a schema ahead of the real one on the deleting
// session's search_path does not take the trigger's UPDATE; the real token is
// still revoked.
func TestOrchestratorTokenBindingDeleteIgnoresShadowTable(t *testing.T) {
	f := cnvSetup(t)
	ctx := testCtx(t)
	orch := f.cnvCreate(t, f.alice, "Orchestrator", "")
	f.exec(t, `UPDATE conversations SET kind = 'orchestrator' WHERE id = $1::uuid`, orch.ID)
	binding := f.cnvAttachBinding(t, orch.ID, f.worker, "acp-orch-shadow", "")
	var tokenID string
	f.queryRow(t, `
		INSERT INTO orchestrator_tokens (id, token_sha256, project_id, conversation_id, user_id, created_at, expires_at, binding_id)
		VALUES (uuidv7(), sha256(uuidv7()::text::bytea), $1::uuid, $2::uuid, $3::uuid, now(), now() + interval '1 hour', $4::uuid)
		RETURNING id::text`, f.project, orch.ID, f.alice, binding).into(t, &tokenID)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM orchestrator_tokens WHERE conversation_id = $1::uuid`, orch.ID)
	})
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// The shadow schema is named after the deleting role, so even the
	// default "$user", public path reaches it first (all rolled back).
	for _, q := range []string{
		`DO $$ BEGIN EXECUTE format('CREATE SCHEMA %I', current_user); END $$`,
		`DO $$ BEGIN EXECUTE format('CREATE TABLE %I.orchestrator_tokens (binding_id uuid, revoked_at timestamptz)', current_user); END $$`,
		`SET LOCAL search_path = "$user", public`,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO orchestrator_tokens (binding_id) VALUES ($1::uuid)`, binding); err != nil {
		t.Fatalf("shadow row: %v", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM public.acp_session_bindings WHERE id = $1::uuid`, binding); err != nil {
		t.Fatalf("delete binding: %v", err)
	}
	var revoked bool
	if err := tx.QueryRow(ctx, `SELECT revoked_at IS NOT NULL FROM public.orchestrator_tokens WHERE id = $1::uuid`, tokenID).Scan(&revoked); err != nil {
		t.Fatalf("read token: %v", err)
	}
	if !revoked {
		t.Error("a shadow orchestrator_tokens table on the search_path took the trigger's UPDATE; the real token stayed live")
	}
}

// TestMigration00041BindingFKRollsBack: 00041 applies (the binding FK is ON
// DELETE SET NULL, confdeltype 'n', with the revoke trigger, its function and
// the plain binding_id index in place), rolls back cleanly (the plain FK of
// 00040 returns and Down leaves no trigger, function or index behind), and
// re-applying recreates all of it.
func TestMigration00041BindingFKRollsBack(t *testing.T) {
	ctx := testCtx(t)
	url := mustMigrate(t)
	db, err := openSQLDB(ctx, url)
	if err != nil {
		t.Fatalf("openSQLDB: %v", err)
	}
	// Whatever happens, the schema ends migrated and the handle closed.
	t.Cleanup(func() {
		if err := Migrate(context.Background(), url); err != nil {
			t.Errorf("re-apply migrations: %v", err)
		}
		db.Close()
	})
	confdel := func(want string) {
		t.Helper()
		var got string
		if err := db.QueryRowContext(ctx, `
			SELECT confdeltype FROM pg_constraint WHERE conname = 'orchestrator_tokens_binding_id_fkey'`).Scan(&got); err != nil {
			t.Fatalf("read binding FK: %v", err)
		}
		if got != want {
			t.Errorf("binding FK on-delete = %q, want %q (a = NO ACTION, n = SET NULL)", got, want)
		}
	}
	// exists reports whether the trigger, its function and 00041's plain
	// binding_id index are all present (want true) or all gone (want false).
	exists := func(want bool) {
		t.Helper()
		checks := []struct {
			what string
			sql  string
		}{
			{"trigger", `
				SELECT count(*) FROM pg_trigger
				WHERE tgname = 'orchestrator_tokens_revoke_on_binding_delete_trigger'
				  AND NOT tgisinternal`},
			{"function", `
				SELECT count(*) FROM pg_proc WHERE proname = 'orchestrator_tokens_revoke_on_binding_delete'`},
			{"index", `
				SELECT count(*) FROM pg_indexes
				WHERE tablename = 'orchestrator_tokens' AND indexname = 'orchestrator_tokens_binding_id_all_idx'`},
			// The trigger function pins search_path to pg_catalog and names the
			// tokens table through TG_TABLE_SCHEMA: a same-named table in a
			// schema on the deleting session's path would otherwise take the
			// UPDATE, and the real token would stay live.
			{"function search_path", `
				SELECT count(*) FROM pg_proc WHERE proname = 'orchestrator_tokens_revoke_on_binding_delete'
				  AND proconfig @> ARRAY['search_path=pg_catalog']`},
		}
		for _, c := range checks {
			var n int
			if err := db.QueryRowContext(ctx, c.sql).Scan(&n); err != nil {
				t.Fatalf("check %s: %v", c.what, err)
			}
			if (n > 0) != want {
				t.Errorf("%s present = %v, want %v", c.what, n > 0, want)
			}
		}
	}

	// definer reports 00042's state: the function runs as its owner and PUBLIC
	// may not execute it.
	definer := func(want bool) {
		t.Helper()
		var secdef, publicExec bool
		if err := db.QueryRowContext(ctx, `
			SELECT prosecdef, has_function_privilege('public', oid, 'EXECUTE')
			FROM pg_proc WHERE proname = 'orchestrator_tokens_revoke_on_binding_delete'`).Scan(&secdef, &publicExec); err != nil {
			t.Fatalf("read trigger function: %v", err)
		}
		if secdef != want || publicExec == want {
			t.Errorf("SECURITY DEFINER = %v, PUBLIC execute = %v; want definer %v", secdef, publicExec, want)
		}
	}

	// Head: deleting a binding cannot fail on a token that still names it, and
	// the trigger function is 00042's definer.
	confdel("n")
	exists(true)
	definer(true)

	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("goose dialect: %v", err)
	}
	goose.SetBaseFS(migrationFS)
	if err := goose.DownToContext(ctx, db, migrationsDir, 41); err != nil {
		t.Fatalf("goose down to 41: %v", err)
	}
	// 00042 rolled back: 00041's invoker function, executable by PUBLIC.
	confdel("n")
	exists(true)
	definer(false)
	if err := goose.DownToContext(ctx, db, migrationsDir, 40); err != nil {
		t.Fatalf("goose down to 40: %v", err)
	}
	// Rolled back: the plain FK of 00040 returns and Down removed everything
	// 00041 added — trigger, function and the plain binding_id index.
	confdel("a")
	exists(false)

	if err := Migrate(ctx, url); err != nil {
		t.Fatalf("re-migrate: %v", err)
	}
	confdel("n")
	exists(true)
	definer(true)
}
