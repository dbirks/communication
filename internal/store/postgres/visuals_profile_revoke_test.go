package postgres

// ADR-0097 § 2's opt-in write rule, read as a transactional obligation: when a
// profile's `visuals_enabled` goes off, the visuals tokens that flag opted in die
// with it, in that same transaction — not "eventually, because Resolve re-checks
// the flag on every request". The revoke primitive is VisualsTokenStore.
// RevokeForProfile; what this file tests is its transaction-taking form
// (RevokeForProfileTx) and the profile-write path that calls it
// (agent_profiles_write.go's revokeVisualsOnProfileWrite), because a revoke that
// commits on its own would leave the opposite failure: tokens dead while a rolled
// back write says the flag never moved.
//
// One honest limit, stated rather than papered over: no production profile write
// names the `visuals_enabled` column yet (the PATCH body has no such field and the
// version snapshot does not carry it), so the true→false transition below is a raw
// UPDATE — what the ADR's rollback procedure and `internal/local`'s opt-in write
// do — and the store enforces the rule at its next write to that profile row. When
// the API gains the field, the call site is already in that transaction, and the
// first test here is the assertion that must then hold at the moment of the write.
//
// The rows are the visuals-token fixture's, plus a profile of this test's own
// (vis-rev-*): a fixture that mutated the seeded 'Claude Code' row would be a
// fixture moving a row other tests read, and a profile write must be shown on a
// row it owns.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// visRevFixture is the visuals-token fixture with the conversation moved onto a
// profile this test created and opted in.
type visRevFixture struct {
	*visTokFixture
	prof   string // the conversation's current profile, visuals on
	org    string // the organization that profile belongs to (the write's scope)
	caller Caller // f.user as that organization's library-role holder
}

// visRevSetup builds the fixture: profile, conversation on it, one leased turn, the
// membership, and the caller the store's own authorization needs.
func visRevSetup(t *testing.T) *visRevFixture {
	t.Helper()
	f := &visRevFixture{visTokFixture: visTokSetup(t)}
	ctx, pool := f.ctx, f.pool

	if err := pool.QueryRow(ctx,
		`SELECT organization_id::text FROM projects WHERE id = $1::uuid`, f.project).Scan(&f.org); err != nil {
		t.Fatalf("read the fixture's organization: %v", err)
	}
	// The library role is a column, not an assertion (ADR-0030); cleanup puts it
	// back because the user row is the shared fixture's.
	if _, err := pool.Exec(ctx, `UPDATE users SET is_org_admin = true WHERE id = $1::uuid`, f.user); err != nil {
		t.Fatalf("grant the library role: %v", err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(),
			`UPDATE users SET is_org_admin = false WHERE id = $1::uuid`, f.user); err != nil {
			t.Errorf("restore the library role: %v", err)
		}
	})
	f.caller = Caller{UserID: f.user, OrganizationID: f.org, IsOrgAdmin: true}

	// A profile of this test's own, opted in, named by the fixture's token so two
	// runs against the shared lab database cannot see each other's rows.
	name := "vis-rev-" + migFixtureToken(t)
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_profiles (organization_id, name, launcher_id, permission_mode, visuals_enabled)
		VALUES ($1::uuid, $2, 'claude', 'ask', true) RETURNING id::text`, f.org, name).Scan(&f.prof); err != nil {
		t.Fatalf("insert the fixture profile: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		// The conversation goes off this profile first: its FK is NO ACTION, and this
		// cleanup runs BEFORE the fixture's (registered later, so LIFO first), so the
		// conversation row is still standing here.
		if _, err := pool.Exec(bg,
			`UPDATE conversations SET agent_profile_id = $2::uuid WHERE agent_profile_id = $1::uuid`,
			f.prof, f.profile); err != nil {
			t.Errorf("visuals profile cleanup (move the conversation back): %v", err)
		}
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`DELETE FROM outbox WHERE global_seq IN (SELECT global_seq FROM domain_events WHERE payload->>'profile_id' = $1)`, []any{f.prof}},
			{`DELETE FROM domain_events WHERE payload->>'profile_id' = $1`, []any{f.prof}},
			{`DELETE FROM agent_profile_versions WHERE profile_id = $1::uuid`, []any{f.prof}},
			{`DELETE FROM visuals_tokens WHERE profile_id = $1::uuid`, []any{f.prof}},
			{`DELETE FROM agent_profiles WHERE id = $1::uuid`, []any{f.prof}},
		} {
			if _, err := pool.Exec(bg, q.sql, q.args...); err != nil {
				t.Errorf("visuals profile cleanup %q: %v", q.sql, err)
			}
		}
	})

	// The conversation moves onto it: the mint binds the conversation's CURRENT
	// profile, so this is what makes f.prof the mintable one.
	f.setProfile(t, f.prof)
	return f
}

// mintToken mints one token of this fixture's turn on this fixture's profile.
func (f *visRevFixture) mintToken(t *testing.T) string {
	t.Helper()
	token, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.prof, time.Hour)
	if err != nil {
		t.Fatalf("mint on the opted-in profile: %v", err)
	}
	return token
}

// revokedAt reads the stored revocation, which is the difference between "the
// resolver would refuse this" and "a write ended this".
func (f *visRevFixture) revokedAt(t *testing.T, token string) bool {
	t.Helper()
	var revoked *time.Time
	sha := hashVisualsToken(token)
	if err := f.pool.QueryRow(f.ctx,
		`SELECT revoked_at FROM visuals_tokens WHERE token_sha256 = $1`, sha[:]).Scan(&revoked); err != nil {
		t.Fatalf("read the stored revocation: %v", err)
	}
	return revoked != nil
}

// optOut is the true→false transition as it is written today: by the operator's
// hand (ADR-0097's rollback bullet) or the local bootstrap's, not by an API body
// that has no such field.
func (f *visRevFixture) optOut(t *testing.T) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE agent_profiles SET visuals_enabled = false WHERE id = $1::uuid`, f.prof); err != nil {
		t.Fatalf("turn visuals off: %v", err)
	}
}

// writeProfile is one ordinary, authorized profile write — the PATCH path's model
// pin — whose transaction must carry the visuals revoke with it.
func (f *visRevFixture) writeProfile(t *testing.T, model string) error {
	t.Helper()
	s := &CnvStore{Pool: f.pool}
	_, err := s.PatchAgentProfileAPM(f.ctx, f.caller, f.prof, nil, nil, nil, nil, &model)
	return err
}

// TestVisualsProfileWriteRevokesOnOptOut is the rule and its scoping in one run: a
// write to an opted-in profile leaves its token live; once the flag is off, the
// next write to that profile ends the token in its own transaction, so the row
// carries a revoked_at the request did not have to discover; and a write that
// refuses (a stale version token) revokes nothing, because the revoke rode a
// transaction that never committed.
func TestVisualsProfileWriteRevokesOnOptOut(t *testing.T) {
	f := visRevSetup(t)
	token := f.mintToken(t)
	if _, err := f.tokens.Resolve(f.ctx, token); err != nil {
		t.Fatalf("resolve before any opt-out: %v", err)
	}

	// An ordinary write with the flag ON: no revoke, the token still resolves.
	if err := f.writeProfile(t, "gpt-5"); err != nil {
		t.Fatalf("model write on an opted-in profile: %v", err)
	}
	if f.revokedAt(t, token) {
		t.Error("a profile write revoked a token while the profile was still opted in")
	}
	if _, err := f.tokens.Resolve(f.ctx, token); err != nil {
		t.Errorf("token after a write that left the flag on: %v, want valid", err)
	}

	// The flag goes off; the token row is untouched so far, and the next write to
	// the profile is what makes the revocation a fact of the data.
	f.optOut(t)
	if f.revokedAt(t, token) {
		t.Fatal("the opt-out itself revoked the token; no profile write has run since it")
	}
	// A write carrying a version the row does not have refuses, and its transaction —
	// revoke included — does not land. The token is refused by Resolve (the flag is
	// off) but is NOT yet revoked: a refused write may not spend a revocation it
	// never committed.
	stale := f.version(t) + 1
	s := &CnvStore{Pool: f.pool}
	if _, err := s.PatchAgentProfileAPM(f.ctx, f.caller, f.prof, nil, nil, nil, &stale, visRevPtr("gpt-4")); !errors.Is(err, ErrProfileVersionConflict) {
		t.Fatalf("stale write err = %v, want ErrProfileVersionConflict", err)
	}
	if f.revokedAt(t, token) {
		t.Error("a refused profile write revoked a token")
	}

	// The write that lands does.
	if err := f.writeProfile(t, "gpt-5-mini"); err != nil {
		t.Fatalf("model write on the opted-out profile: %v", err)
	}
	if !f.revokedAt(t, token) {
		t.Error("the profile write after the opt-out left the token live: the revoke did not ride the transaction")
	}
	if _, err := f.tokens.Resolve(f.ctx, token); !errors.Is(err, ErrVisualsTokenInvalid) {
		t.Errorf("revoked token err = %v, want ErrVisualsTokenInvalid", err)
	}

	// Idempotent, and scoped: a second write finds nothing to revoke, and another
	// profile's live token is none of this transaction's business.
	if err := f.writeProfile(t, "gpt-5.1"); err != nil {
		t.Fatalf("third model write: %v", err)
	}
	other := f.mintOnOtherProfile(t)
	if _, err := f.tokens.Resolve(f.ctx, other); err != nil {
		t.Errorf("a token of another opted-in profile err = %v, want valid (the revoke is scoped to one profile)", err)
	}
}

// mintOnOtherProfile mints one token on the visuals fixture's second opted-in
// profile, through a conversation moved onto it, so the scoping assertion names a
// real live token rather than an absent row.
func (f *visRevFixture) mintOnOtherProfile(t *testing.T) string {
	t.Helper()
	f.setProfile(t, f.otherProf)
	t.Cleanup(func() { f.setProfile(t, f.prof) })
	token, _, err := f.tokens.Mint(f.ctx, f.project, f.conv, f.turn, f.user, f.otherProf, time.Hour)
	if err != nil {
		t.Fatalf("mint on the other opted-in profile: %v", err)
	}
	return token
}

// visRevPtr is this file's own pointer helper (the package's `ptr` lives in
// another worker's test file; a local one keeps the dependency inside the file).
func visRevPtr(s string) *string { return &s }

// version reads the fixture profile's current version token, the number a write
// must carry to land and the number this test must be wrong by to be refused.
func (f *visRevFixture) version(t *testing.T) int {
	t.Helper()
	var v int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT version FROM agent_profiles WHERE id = $1::uuid`, f.prof).Scan(&v); err != nil {
		t.Fatalf("read the profile's version token: %v", err)
	}
	return v
}

// TestVisualsRevokeForProfileTxIsTransactional is the transaction form on its own:
// the revoke and the flag write commit together, and a rollback leaves both the
// flag and the live token alone. That is the property the profile-write call site
// depends on — and the property a pool-level revoke cannot give.
func TestVisualsRevokeForProfileTxIsTransactional(t *testing.T) {
	f := visRevSetup(t)
	token := f.mintToken(t)

	// Roll it back: nothing happened.
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(f.ctx,
		`UPDATE agent_profiles SET visuals_enabled = false WHERE id = $1::uuid`, f.prof); err != nil {
		t.Fatalf("opt out inside the tx: %v", err)
	}
	n, err := RevokeForProfileTx(f.ctx, tx, f.prof)
	if err != nil || n != 1 {
		t.Fatalf("RevokeForProfileTx = %d, %v; want 1, nil", n, err)
	}
	if err := tx.Rollback(f.ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if f.revokedAt(t, token) {
		t.Error("a rolled-back transaction revoked a token")
	}
	if _, err := f.tokens.Resolve(f.ctx, token); err != nil {
		t.Errorf("token after the rolled-back opt-out: %v, want valid", err)
	}

	// Commit it: the flag is off and the token is ended by the same commit.
	tx, err = f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatalf("begin (second): %v", err)
	}
	if _, err := tx.Exec(f.ctx,
		`UPDATE agent_profiles SET visuals_enabled = false WHERE id = $1::uuid`, f.prof); err != nil {
		t.Fatalf("opt out inside the tx: %v", err)
	}
	if n, err := RevokeForProfileTx(f.ctx, tx, f.prof); err != nil || n != 1 {
		t.Fatalf("RevokeForProfileTx = %d, %v; want 1, nil", n, err)
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if !f.revokedAt(t, token) {
		t.Error("the committed opt-out transaction left the token live")
	}
	if _, err := f.tokens.Resolve(f.ctx, token); !errors.Is(err, ErrVisualsTokenInvalid) {
		t.Errorf("token after the committed opt-out err = %v, want ErrVisualsTokenInvalid", err)
	}

	// The tx form refuses what the pool form refuses, for the same reason, and it
	// refuses on a live transaction — a malformed id never reaches the statement.
	tx, err = f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatalf("begin (third): %v", err)
	}
	if _, err := RevokeForProfileTx(f.ctx, tx, "not-a-uuid"); err == nil {
		t.Error("RevokeForProfileTx accepted a malformed id; want a refusal")
	}
	if err := tx.Rollback(f.ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	// A finished transaction cannot run the statement, so a caller that hands one
	// over hears the database say so rather than a silent zero.
	if _, err := RevokeForProfileTx(f.ctx, tx, f.prof); err == nil {
		t.Error("RevokeForProfileTx on a committed tx err = nil, want the driver's refusal")
	} else if !errors.Is(err, pgx.ErrTxClosed) {
		t.Errorf("RevokeForProfileTx on a committed tx err = %v, want it to carry pgx.ErrTxClosed", err)
	}
}
