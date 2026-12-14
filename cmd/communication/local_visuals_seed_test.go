package main

// ADR-0097 § 2 (V-enable) at the one place its team default is deliberately
// inverted: `communication local` opts its profiles into visuals, because the
// single-user box already trusts the operator with the stronger file-based
// token bootstrap. What this pins is the SHAPE of that inversion — it rides
// the production profile-write path, so the seeded enablement lands a version
// whose snapshot freezes the flag and journals its own
// `agent_profile.visuals.changed` row, and it happens on the FIRST run only:
// an opt-out made later through the UI is the operator's, and a relaunch must
// not undo it.
//
// The scratch database is the same bargain the store suite makes: a dedicated
// database on the shared instance, dropped at teardown, so the local bootstrap
// runs against a schema no other test's rows are in.

import (
	"context"
	"fmt"
	neturl "net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dbirks/communication/internal/store/postgres"
)

// seedVisualsScratchURL creates a scratch database on the shared test instance,
// migrates it, and returns its URL (empty when the instance is not configured).
func seedVisualsScratchURL(t *testing.T) string {
	t.Helper()
	shared := os.Getenv("COMMUNICATION_TEST_DATABASE_URL")
	if shared == "" {
		t.Skip("COMMUNICATION_TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, shared)
	if err != nil {
		t.Fatalf("connect to the shared test instance: %v", err)
	}
	t.Cleanup(func() {
		drop := context.Background()
		_, _ = admin.Exec(drop,
			`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`,
			fmt.Sprintf("comm_seed_vis_%d", os.Getpid()))
		_, _ = admin.Exec(drop, "DROP DATABASE IF EXISTS "+
			fmt.Sprintf("comm_seed_vis_%d", os.Getpid())+" WITH (FORCE)")
		_ = admin.Close(drop)
	})
	name := fmt.Sprintf("comm_seed_vis_%d", os.Getpid())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("create scratch database: %v", err)
	}
	url := seedVisualsSwapDatabase(shared, name)
	if err := postgres.Migrate(ctx, url); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return url
}

func seedVisualsSwapDatabase(shared, name string) string {
	u, err := neturl.Parse(shared)
	if err != nil {
		panic(err)
	}
	u.Path = "/" + name
	return u.String()
}

func TestSeedLocalOptsProfilesIntoVisuals(t *testing.T) {
	url := seedVisualsScratchURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := seedLocal(ctx, url); err != nil {
		t.Fatalf("seedLocal: %v", err)
	}

	pool, err := postgres.Open(ctx, url)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer pool.Close()

	// Every profile in the default organization is opted in (the seeded two at
	// minimum), and each one carries an audit row for the move.
	type row struct {
		id      string
		enabled bool
		version int
	}
	rows, err := pool.Query(ctx,
		`SELECT id::text, visuals_enabled, version FROM agent_profiles ORDER BY name`)
	if err != nil {
		t.Fatalf("read profiles: %v", err)
	}
	var profiles []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.enabled, &r.version); err != nil {
			rows.Close()
			t.Fatalf("scan: %v", err)
		}
		profiles = append(profiles, r)
	}
	rows.Close()
	if len(profiles) < 2 {
		t.Fatalf("profiles = %d, want the two migration-seeded ones", len(profiles))
	}
	for _, p := range profiles {
		if !p.enabled {
			t.Errorf("profile %s not opted in by the local bootstrap", p.id)
		}
		// v1 = the migration seed row; the bootstrap's opt-in landed v2.
		if p.version != 2 {
			t.Errorf("profile %s at version %d, want 2 (the opt-in landed a version)", p.id, p.version)
		}
		var audit int
		var prev, now bool
		if err := pool.QueryRow(ctx, `
			SELECT count(*),
			       bool_and((payload->>'previous_visuals_enabled')::boolean = false),
			       bool_and((payload->>'visuals_enabled')::boolean = true)
			FROM domain_events
			WHERE type = 'agent_profile.visuals.changed' AND payload->>'profile_id' = $1`,
			p.id).Scan(&audit, &prev, &now); err != nil {
			t.Fatalf("read audit: %v", err)
		}
		if audit != 1 || !prev || !now {
			t.Errorf("profile %s audit rows=%d false→true=%v true=%v, want exactly one false→true",
				p.id, audit, prev, now)
		}
	}

	// A relaunch changes nothing: seedLocal is idempotent and the write path is
	// only entered for profiles currently OFF (none).
	if err := seedLocal(ctx, url); err != nil {
		t.Fatalf("second seedLocal: %v", err)
	}
	var version int
	if err := pool.QueryRow(ctx,
		`SELECT version FROM agent_profiles ORDER BY name LIMIT 1`).Scan(&version); err != nil {
		t.Fatalf("reread: %v", err)
	}
	if version != 2 {
		t.Errorf("relaunch moved the profile to v%d, want v2 unchanged", version)
	}

	// And an operator opt-out through the production write survives a relaunch —
	// the bootstrap runs in the first-run branch only.
	off := false
	cnv := &postgres.CnvStore{Pool: pool}
	caller, userID := seedVisualsCaller(t, ctx, pool)
	if _, err := cnv.PatchAgentProfileAPMPinned(ctx, caller, profiles[0].id,
		nil, nil, nil, nil, nil, nil, &off); err != nil {
		t.Fatalf("opt out through the write path: %v", err)
	}
	_ = userID
	if err := seedLocal(ctx, url); err != nil {
		t.Fatalf("third seedLocal: %v", err)
	}
	var enabled bool
	if err := pool.QueryRow(ctx,
		`SELECT visuals_enabled FROM agent_profiles WHERE id = $1::uuid`, profiles[0].id).Scan(&enabled); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if enabled {
		t.Error("a relaunch re-opted a profile the operator had turned off")
	}
}

// seedVisualsCaller finds the local principal the bootstrap created and answers
// with the library-role caller `seedLocal` itself uses.
func seedVisualsCaller(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (postgres.Caller, string) {
	t.Helper()
	var orgID, userID string
	if err := pool.QueryRow(ctx,
		`SELECT o.id::text, u.id::text
		 FROM organizations o
		 JOIN users u ON u.organization_id = o.id
		 WHERE o.slug = 'default'
		 ORDER BY u.created_at LIMIT 1`).Scan(&orgID, &userID); err != nil {
		t.Fatalf("find the local principal: %v", err)
	}
	return postgres.Caller{UserID: userID, OrganizationID: orgID, IsOrgAdmin: true}, userID
}
