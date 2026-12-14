package postgres

// ADR-0096 § 2–3 (L-D2/L-D3), migration 00044, contract layer only: what the
// database will and will not hold, and what the store will and will not write.
//
// `os_user` — "runs as your OS user", the local profile's execution policy — is a
// value of the PERMISSION axis, and the two facts it carries are both enforced
// here rather than trusted to a writer: it claims NO sandbox boundary, so it may
// only stand beside an enforcement axis that claims none (migration 00044's pair
// CHECK, mirroring 00025's for autonomous_within_sandbox); and it belongs to one
// deployment profile, so the store refuses it unless the write itself says the
// deployment is local (guard 1 of the ADR's § 2.4). The second is the interesting
// test, because nothing in a launcher, a name or a caller role implies it: the
// same mode is a named 422 on one path and a landed row on the other.
//
// `workers.local_profile` and the repositories folder columns get the same
// treatment: read from the schema, not from the file that wrote it. The rollback
// round trip proves Down is a real reversal and not a wish, and it proves BOTH
// refusals that make the file's claim true: restoring the four-value CHECK leaves
// Postgres refusing the reset while an os_user row exists, and — because a DROP
// COLUMN validates nothing at all — a DO block refuses it while any repositories row
// is a local_folder, so no test reset can silently delete a live folder's recorded
// policy. And the API→store seam is asserted too, because that is where the
// deployment fact is either carried or dropped on the floor.
//
// No behaviour is claimed by this file: no worker registers itself local here, no
// claim reads the column, and no folder binds. Those are L2-B2/L2-B4.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/api"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"
)

// localProf inserts one profile row with raw SQL, so the CHECK is what answers —
// not the store. The name rides the fixture's token so the fixture's own cleanup
// takes the row with it.
func localProf(t *testing.T, f *profWFixture, ctx context.Context, suffix, mode, enforcement string) error {
	t.Helper()
	_, err := f.pool.Exec(ctx, `
		INSERT INTO agent_profiles (organization_id, name, launcher_id, permission_mode, sandbox_enforcement)
		VALUES ($1::uuid, $2, 'pi', $3, $4)`, f.orgID, f.profWName(suffix), mode, enforcement)
	return err
}

// localPgConstraint names the CHECK that refused an insert, which is the
// difference between "a constraint fired" and "the pair constraint fired".
func localPgConstraint(t *testing.T, err error) (code, constraint string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code, pgErr.ConstraintName
	}
	if err == nil {
		return "nil", "nil"
	}
	return "other", err.Error()
}

// localDeleteProf takes one of this fixture's profiles out of the way, versions
// with it, so a later assertion about WHY something refuses has exactly one live row
// to point at.
func localDeleteProf(t *testing.T, f *profWFixture, suffix string) {
	t.Helper()
	for _, q := range []string{
		`DELETE FROM agent_profile_versions WHERE profile_id IN (
			SELECT id FROM agent_profiles WHERE organization_id = $1::uuid AND name = $2)`,
		`DELETE FROM agent_profiles WHERE organization_id = $1::uuid AND name = $2`,
	} {
		if _, err := f.pool.Exec(context.Background(), q, f.orgID, f.profWName(suffix)); err != nil {
			t.Fatalf("delete profile %s: %v", suffix, err)
		}
	}
}

// profWVersionNote reads the NOTE of one version row: where a write that resolved
// its own launch axes records whose answer it was. nil is the ordinary `ask` create,
// which had nothing to explain.
func profWVersionNote(t *testing.T, f *profWFixture, ctx context.Context, profileID string, version int) *string {
	t.Helper()
	var note *string
	if err := f.pool.QueryRow(ctx,
		`SELECT note FROM agent_profile_versions WHERE profile_id = $1::uuid AND version = $2`,
		profileID, version).Scan(&note); err != nil {
		t.Fatalf("read version %d note of %s: %v", version, profileID, err)
	}
	return note
}

func TestLocalPolicyOSUserCheckArms(t *testing.T) {
	f := profWSetup(t)
	ctx := f.ctx()

	// The mode is a legal value now: an `os_user` row with an honest enforcement
	// axis lands through raw SQL, which is what makes the pair arm (below) the
	// thing doing the refusing rather than the vocabulary.
	for _, enforcement := range []string{"permissive-dev", "disabled"} {
		if err := localProf(t, f, ctx, "db-ok-"+enforcement, "os_user", enforcement); err != nil {
			t.Errorf("os_user + %s refused: %v", enforcement, err)
		}
	}

	// And the contradiction is refused by the pair CHECK by name, not by the mode
	// CHECK: `required` says the sandbox is the boundary and os_user says there is
	// none, so the row would relabel an unsandboxed run as a sandboxed one — the
	// exact reading ADR-0096 § 2.5 exists to make impossible.
	err := localProf(t, f, ctx, "db-required", "os_user", "required")
	code, constraint := localPgConstraint(t, err)
	if code != "23514" {
		t.Fatalf("os_user + required code = %s, want 23514 (%v)", code, err)
	}
	if constraint != "agent_profiles_os_user_needs_unsandboxed_enforcement" {
		t.Errorf("refused by constraint %q, want the pair constraint by name", constraint)
	}

	// An unrecorded mode is still an unrecorded mode: widening the vocabulary to
	// five values must not turn the CHECK into a shape test.
	if err := localProf(t, f, ctx, "db-unknown", "yolo", "required"); migPgCode(t, err) != "23514" {
		t.Errorf("unrecorded mode code = %s, want 23514", migPgCode(t, err))
	}
	// ADR-0069's own pair is unchanged by this migration: autonomous still needs
	// `required`, so the mode that claims a boundary cannot ride a permissive axis.
	if err := localProf(t, f, ctx, "db-auton-loose", "autonomous_within_sandbox", "permissive-dev"); migPgCode(t, err) != "23514" {
		t.Errorf("autonomous + permissive-dev code = %s, want 23514 (00025's pair must survive 00044)", migPgCode(t, err))
	}

	var landed int
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_profiles
		 WHERE organization_id = $1::uuid AND permission_mode = 'os_user'
		   AND name LIKE 'profw-' || $2 || '-db-%'`, f.orgID, f.token).Scan(&landed); err != nil {
		t.Fatalf("count os_user rows: %v", err)
	}
	if landed != 2 {
		t.Errorf("os_user rows = %d, want 2 (the two honest enforcement axes only)", landed)
	}
}

func TestLocalPolicyWorkerLocalProfileDefault(t *testing.T) {
	f := profWSetup(t)
	ctx := f.ctx()
	name := "local-worker-" + f.token
	t.Cleanup(func() {
		if _, err := f.pool.Exec(context.Background(), `DELETE FROM workers WHERE name = $1`, name); err != nil {
			t.Errorf("worker cleanup: %v", err)
		}
	})

	// A registration that names nothing writes the column implicitly, so a worker
	// registered by code that predates this migration reads as non-local rather
	// than as unknown — the claim guard of L2-B2 needs that difference, and "I do
	// not know" is not a state it can act on: the column is NOT NULL, default false.
	var id string
	if err := f.pool.QueryRow(ctx, `
		INSERT INTO workers (name, hostname, version, status) VALUES ($1, 'lab', 'dev', 'online') RETURNING id::text`, name).
		Scan(&id); err != nil {
		t.Fatalf("insert worker: %v", err)
	}
	var local bool
	if err := f.pool.QueryRow(ctx,
		`SELECT local_profile FROM workers WHERE id = $1::uuid`, id).Scan(&local); err != nil {
		t.Fatalf("read local_profile: %v", err)
	}
	if local {
		t.Error("a worker registered without the flag reads local_profile = true, want false")
	}

	// NOT NULL with a server-side default: an unset flag is an unanswered opt-in.
	var notNull bool
	var def string
	if err := f.pool.QueryRow(ctx, `
		SELECT a.attnotnull, COALESCE(pg_get_expr(d.adbin, d.adrelid), '')
		FROM pg_attribute a
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		WHERE a.attrelid = 'workers'::regclass AND a.attname = 'local_profile'`).
		Scan(&notNull, &def); err != nil {
		t.Fatalf("read local_profile shape: %v", err)
	}
	if !notNull {
		t.Error("workers.local_profile is nullable, want NOT NULL")
	}
	if def != "false" {
		t.Errorf("workers.local_profile default = %q, want false", def)
	}
}

func TestLocalPolicyLocalFolderPairChecks(t *testing.T) {
	f := profWSetup(t)
	ctx := f.ctx()
	names := []string{}
	t.Cleanup(func() {
		for _, n := range names {
			if _, err := f.pool.Exec(context.Background(),
				`DELETE FROM repositories WHERE project_id = $1 AND name = $2`, f.project, n); err != nil {
				t.Errorf("repository cleanup %s: %v", n, err)
			}
		}
	})
	repo := func(suffix, kind, vcs, policy string) error {
		name := "localpol-" + f.token + "-" + suffix
		names = append(names, name)
		// git_url keeps holding the folder's file:// URL for a local folder (an
		// accepted form already, internal/api/projects.go); the new columns say
		// what kind of thing it is, never where it lives. The URL is derived from
		// the row's own name rather than fixed, because migration 00047 makes one
		// path bind once per project — the constraint this ADR's contract states —
		// and a fixture that reused one URL across rows would be testing that index
		// by violating it. Every CHECK arm below is unaffected: which path a folder
		// row names is not what any of them is about.
		_, err := f.pool.Exec(ctx, `
			INSERT INTO repositories (project_id, name, git_url, created_by,
			                          kind, local_vcs, execution_policy)
			VALUES ($1::uuid, $2, 'file:///srv/' || $2, $3::uuid,
			        COALESCE(NULLIF($4, ''), 'git'), NULLIF($5, ''), NULLIF($6, ''))`,
			f.project, name, f.alice, kind, vcs, policy)
		return err
	}

	// The honest folder: opt-in policy chosen at the moment it was added (L-D2
	// § 2), and an explicit answer about its version control (L-D3 § 4).
	if err := repo("folder-git", "local_folder", "git", "os_user"); err != nil {
		t.Errorf("local_folder + git + os_user refused: %v", err)
	}
	if err := repo("folder-none", "local_folder", "none", "os_user"); err != nil {
		t.Errorf("local_folder + none + os_user refused: %v", err)
	}
	// A team repository is exactly what it was: the default kind with neither
	// folder column set, which the pair CHECK requires in that direction too.
	if err := repo("plain-git", "", "", ""); err != nil {
		t.Errorf("plain git repository refused: %v", err)
	}

	// Both refusal directions, named: a folder with no recorded policy is a
	// folder somebody chats in without opting in, and a git repository carrying a
	// folder's columns is a row that lies about which entity it is.
	cases := []struct {
		label, kind, vcs, policy, want string
	}{
		{"no policy", "local_folder", "git", "", "repositories_local_folder_pair"},
		{"no vcs answer", "local_folder", "", "os_user", "repositories_local_folder_pair"},
		{"git with policy", "git", "", "os_user", "repositories_local_folder_pair"},
		{"git with vcs", "git", "git", "", "repositories_local_folder_pair"},
		{"policy is not a menu", "local_folder", "git", "permissive-dev", "repositories_execution_policy_check"},
		{"vcs is not a menu", "local_folder", "hg", "os_user", "repositories_local_vcs_check"},
		{"kind is not a menu", "mounted", "git", "os_user", "repositories_kind_check"},
	}
	for _, tc := range cases {
		err := repo("bad-"+tc.label, tc.kind, tc.vcs, tc.policy)
		code, constraint := localPgConstraint(t, err)
		if code != "23514" {
			t.Errorf("%s: code = %s, want 23514 (%v)", tc.label, code, err)
			continue
		}
		if constraint != tc.want {
			t.Errorf("%s: refused by %q, want %q", tc.label, constraint, tc.want)
		}
	}
}

// TestLocalPolicyStoreWriteGate is guard 1 (ADR-0096 § 2.4) where it is real: at
// the store write, with the deployment fact as an argument and no request body in
// sight. The two arms differ by ONE field, which is the point — the mode is not
// the thing under test, the deployment is. The HTTP seam gets the same two arms:
// the route writes through APIConversationStore, so a seam that dropped
// AgentProfileCreateInput.Local would leave the handler refusing a fact the write
// never received.
func TestLocalPolicyStoreWriteGate(t *testing.T) {
	f := profWSetup(t)
	ctx := f.ctx()
	caller := Caller{UserID: f.alice, OrganizationID: f.orgID, IsOrgAdmin: true}

	// The team create path has no local fact to pass, so os_user is a named 422
	// and nothing lands — the same code the pair rule uses, because the ADR
	// refuses the value rather than degrading it.
	_, err := f.store.CreateAgentProfile(ctx, caller, f.profWName("write-team-os"), "pi", "",
		ProfileModeOsUser, ProfileSandboxEnforcementPermissiveDev)
	var problem *AgentProfileProblem
	if !errors.As(err, &problem) || problem.Code != ProfileCodePermissionModeInvalid {
		t.Fatalf("team create of os_user err = %v, want code %q", err, ProfileCodePermissionModeInvalid)
	}

	// Local, wrong pair: the deployment admits the mode and the enforcement axis
	// still does not. ADR-0096 § 2.5 is not relaxed by § 2.4.
	_, err = f.store.CreateAgentProfileFrom(ctx, caller, AgentProfileCreate{
		Name: f.profWName("write-local-required"), LauncherID: "pi",
		PermissionMode: ProfileModeOsUser, SandboxEnforcement: ProfileSandboxEnforcementRequired,
		Local: true,
	})
	if !errors.As(err, &problem) || problem.Code != ProfileCodePermissionModeInvalid {
		t.Fatalf("local create of os_user + required err = %v, want code %q", err, ProfileCodePermissionModeInvalid)
	}

	// The honest local write: one row, the mode it names, the enforcement it
	// claims, and the version-1 history entry every profile write appends.
	profile, err := f.store.CreateAgentProfileFrom(ctx, caller, AgentProfileCreate{
		Name: f.profWName("write-local-os"), LauncherID: "pi",
		PermissionMode: ProfileModeOsUser, SandboxEnforcement: ProfileSandboxEnforcementPermissiveDev,
		Local: true,
	})
	if err != nil {
		t.Fatalf("local create of os_user: %v", err)
	}
	if profile.PermissionMode != ProfileModeOsUser {
		t.Errorf("landed permission_mode = %q, want %q", profile.PermissionMode, ProfileModeOsUser)
	}
	var enforcement string
	if err := f.pool.QueryRow(ctx, `
		SELECT sandbox_enforcement FROM agent_profiles WHERE id = $1::uuid`, profile.ID).
		Scan(&enforcement); err != nil {
		t.Fatalf("read enforcement: %v", err)
	}
	if enforcement != ProfileSandboxEnforcementPermissiveDev {
		t.Errorf("landed sandbox_enforcement = %q, want %q: `local` registers permissive-dev, "+
			"so this is the pair a real local profile carries", enforcement, ProfileSandboxEnforcementPermissiveDev)
	}

	// The version-1 note is the durable answer to WHICH AUTHORITY SPOKE. Both a
	// never-asks autonomous row and an os_user row arrive with axes nobody typed,
	// so the history has to say which one: ADR-0069's launcher registry, or
	// ADR-0096's local folder opt-in. An os_user snapshot whose note cited the
	// launcher registry would be a record that a boundary was claimed by the mode —
	// the reading § 2.5 exists to make impossible — so the assertion is negative as
	// well as positive.
	note := profWVersionNote(t, f, ctx, profile.ID, 1)
	if note == nil {
		t.Fatal("an os_user create landed no version-1 note; the mode was not the server's answer to nothing")
	}
	for _, want := range []string{"os_user", "permissive-dev", "local profile's folder opt-in", "ADR-0096", "never from the request body"} {
		if !strings.Contains(*note, want) {
			t.Errorf("version-1 note %q omits %q", *note, want)
		}
	}
	if strings.Contains(*note, "launcher registry") {
		t.Errorf("version-1 note %q credits the launcher registry, which is ADR-0069's authority, not this mode's", *note)
	}

	// The contrasting pair, in the same test so the difference is the assertion:
	// ADR-0069's autonomous mode IS the registry's answer, and its note must say so
	// without borrowing the local sentence.
	auton, err := f.store.CreateAgentProfile(ctx, caller, f.profWName("write-note-auton"), "pi", "",
		ProfileModeAutonomousWithinSandbox, ProfileSandboxEnforcementRequired)
	if err != nil {
		t.Fatalf("autonomous create for the note contrast: %v", err)
	}
	autonNote := profWVersionNote(t, f, ctx, auton.ID, 1)
	if autonNote == nil || !strings.Contains(*autonNote, "launcher registry") ||
		strings.Contains(*autonNote, "ADR-0096") {
		t.Errorf("autonomous version-1 note = %v, want the ADR-0069 registry sentence and not the local one", autonNote)
	}

	// A non-admin local os_user create is refused with launcher_needs_operator (the
	// mode is an operator's declaration) and the SENTENCE names this mode: refusing
	// an os_user attempt with a story about prompting modes and
	// autonomous_within_sandbox would send the caller off to read the wrong ADR, so
	// the code is shared and the detail is not.
	member := Caller{UserID: f.alice, OrganizationID: f.orgID}
	_, err = f.store.CreateAgentProfileFrom(ctx, member, AgentProfileCreate{
		Name: f.profWName("write-member-os"), LauncherID: "pi",
		PermissionMode: ProfileModeOsUser, SandboxEnforcement: ProfileSandboxEnforcementPermissiveDev,
		Local: true,
	})
	if !errors.As(err, &problem) || problem.Code != ProfileCodeLauncherNeedsOperator {
		t.Fatalf("non-admin local create of os_user err = %v, want code %q", err, ProfileCodeLauncherNeedsOperator)
	}
	if !strings.Contains(problem.Detail, "os_user") || strings.Contains(problem.Detail, "autonomous_within_sandbox") {
		t.Errorf("non-admin os_user refusal says %q, want this mode's own reason", problem.Detail)
	}

	// The seam the HTTP write actually rides: the same input through
	// APIConversationStore, with the deployment fact the handler set, lands rather
	// than being refused — and the team-shaped input through the SAME seam is
	// refused. Without the first arm this file would only prove that a positional
	// wrapper no HTTP request calls can carry the fact (finding 3: the API→store seam
	// dropped it, so api.AgentProfileCreateInput.Local was dead and B2's local writer
	// would have been refused for its own mode).
	seam, err := f.api.CreateAgentProfile(ctx, f.caller(f.alice, true), api.AgentProfileCreateInput{
		Name: f.profWName("write-seam-local"), LauncherID: "pi",
		PermissionMode: ProfileModeOsUser, SandboxEnforcement: ProfileSandboxEnforcementPermissiveDev,
		Local: true,
	})
	if err != nil {
		t.Fatalf("API seam create of os_user with Local=true: %v", err)
	}
	if seam.PermissionMode != ProfileModeOsUser {
		t.Errorf("the API seam wrote %q, want the os_user it was handed", seam.PermissionMode)
	}
	var seamProblem *api.AgentProfileProblemError
	if _, err := f.api.CreateAgentProfile(ctx, f.caller(f.alice, true), api.AgentProfileCreateInput{
		Name: f.profWName("write-seam-team"), LauncherID: "pi",
		PermissionMode: ProfileModeOsUser, SandboxEnforcement: ProfileSandboxEnforcementPermissiveDev,
	}); !errors.As(err, &seamProblem) || seamProblem.Code != ProfileCodePermissionModeInvalid {
		t.Errorf("API seam create of os_user without the local fact err = %v, want code %q",
			err, ProfileCodePermissionModeInvalid)
	}

	// A restore moves the same axis, so the same guard applies to it: an os_user
	// snapshot restored on a deployment that is not local refuses, and the profile
	// keeps the mode it had.
	if _, _, err := CommitAgentProfileWrite(ctx, f.pool, profile.ID, f.orgID, AgentProfileWrite{
		State:     AgentProfileSnapshot{Name: profile.Name, LauncherID: "pi", PermissionMode: "ask"},
		CreatedBy: f.alice,
	}); err != nil {
		t.Fatalf("restore to ask: %v", err)
	}
	if _, _, err := CommitAgentProfileWrite(ctx, f.pool, profile.ID, f.orgID, AgentProfileWrite{
		State:     AgentProfileSnapshot{Name: profile.Name, LauncherID: "pi", PermissionMode: ProfileModeOsUser},
		CreatedBy: f.alice,
	}); !errors.As(err, &problem) || problem.Code != ProfileCodePermissionModeInvalid {
		t.Errorf("team restore of an os_user snapshot err = %v, want code %q", err, ProfileCodePermissionModeInvalid)
	}
	var modeNow string
	if err := f.pool.QueryRow(ctx,
		`SELECT permission_mode FROM agent_profiles WHERE id = $1::uuid`, profile.ID).Scan(&modeNow); err != nil {
		t.Fatalf("read mode after the refused restore: %v", err)
	}
	if modeNow != "ask" {
		t.Errorf("permission_mode after a refused restore = %q, want the landed ask", modeNow)
	}
}

// TestLocalProfileMigration00044RoundTrip reads the schema on both sides of the
// migration: Down to 43 must undo all four shapes, and re-applying must restore
// them — including the pair CHECK, whose absence below is what makes the raw
// os_user + required insert land while the schema is at 43.
func TestLocalProfileMigration00044RoundTrip(t *testing.T) {
	// The fixture first: it migrates the database and owns the cleanup, and a
	// fixture built WHILE the schema is at 43 would migrate it back under the test.
	f := profWSetup(t)
	ctx := testCtx(t)
	url := mustMigrate(t)
	db, err := openSQLDB(ctx, url)
	if err != nil {
		t.Fatalf("openSQLDB: %v", err)
	}
	// Whatever the assertions below decide, the schema ends migrated: a shared lab
	// database left at version 43 would fail every other run in this package.
	t.Cleanup(func() {
		if err := Migrate(context.Background(), url); err != nil {
			t.Errorf("re-apply migrations: %v", err)
		}
		db.Close()
	})

	shapes := func(want bool) {
		t.Helper()
		checks := []struct {
			what string
			sql  string
		}{
			{"os_user in the permission_mode CHECK", `SELECT count(*) FROM pg_constraint
				WHERE conname = 'agent_profiles_permission_mode_check'
				  AND pg_get_constraintdef(oid) LIKE '%os_user%'`},
			{"the os_user pair CHECK", `SELECT count(*) FROM pg_constraint
				WHERE conname = 'agent_profiles_os_user_needs_unsandboxed_enforcement'`},
			{"workers.local_profile", `SELECT count(*) FROM information_schema.columns
				WHERE table_schema = 'public' AND table_name = 'workers' AND column_name = 'local_profile'`},
			{"repositories.kind", `SELECT count(*) FROM information_schema.columns
				WHERE table_schema = 'public' AND table_name = 'repositories' AND column_name = 'kind'`},
			{"repositories.local_vcs", `SELECT count(*) FROM information_schema.columns
				WHERE table_schema = 'public' AND table_name = 'repositories' AND column_name = 'local_vcs'`},
			{"repositories.execution_policy", `SELECT count(*) FROM information_schema.columns
				WHERE table_schema = 'public' AND table_name = 'repositories' AND column_name = 'execution_policy'`},
			{"the local-folder pair CHECK", `SELECT count(*) FROM pg_constraint
				WHERE conname = 'repositories_local_folder_pair'`},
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
	shapes(true)

	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("goose dialect: %v", err)
	}
	goose.SetBaseFS(migrationFS)
	if err := goose.DownToContext(ctx, db, migrationsDir, 43); err != nil {
		t.Fatalf("goose down to 43: %v", err)
	}
	shapes(false)

	// Down is a real reversal, and at 43 `os_user` is simply not a recorded mode:
	// the same insert 00044 refuses with the PAIR constraint is refused here by the
	// vocabulary CHECK, which is the assertion that the round trip moved the
	// constraint and not merely the data.
	if err := localProf(t, f, f.ctx(), "roundtrip-at-43", "os_user", "required"); migPgCode(t, err) != "23514" {
		t.Errorf("os_user at schema 43: code %s, want 23514 (an unrecorded mode)", migPgCode(t, err))
	} else if _, constraint := localPgConstraint(t, err); constraint != "agent_profiles_permission_mode_check" {
		t.Errorf("os_user at schema 43 refused by %q, want the vocabulary CHECK", constraint)
	}

	if err := Migrate(ctx, url); err != nil {
		t.Fatalf("re-migrate: %v", err)
	}
	shapes(true)
	if err := localProf(t, f, f.ctx(), "roundtrip-at-44", "os_user", "required"); migPgCode(t, err) != "23514" {
		t.Errorf("os_user + required after re-migrate: code %s, want 23514", migPgCode(t, err))
	} else if _, constraint := localPgConstraint(t, err); constraint != "agent_profiles_os_user_needs_unsandboxed_enforcement" {
		t.Errorf("after re-migrate the refusal came from %q, want the pair CHECK by name", constraint)
	}
	// And the honest pair lands again after the round trip, so the cycle did not
	// leave the mode writable-but-refused.
	if err := localProf(t, f, f.ctx(), "roundtrip-at-44-ok", "os_user", "permissive-dev"); err != nil {
		t.Errorf("os_user + permissive-dev after re-migrate: %v", err)
	}
	// Deleted before the Down test below, so the ONLY os_user row alive when the
	// reset is attempted is the one seeded to block it. Without this the refusal
	// could be attributed to either row, and "Down refuses" would not be a proof of
	// anything about the row this test claims it is a proof of.
	localDeleteProf(t, f, "roundtrip-at-44-ok")

	// Down refuses rather than deletes. With exactly one `os_user` profile row
	// alive, the reset that would drop the mode it carries fails, and — because goose
	// runs one migration's Down in one transaction — the schema is left exactly as it
	// was. That is ADR-0013's forward-only rule stated as a test instead of a
	// comment: nobody gets a rollback that silently erases a live launch descriptor.
	if err := localProf(t, f, f.ctx(), "roundtrip-blocks-down", "os_user", "permissive-dev"); err != nil {
		t.Fatalf("honest os_user row ahead of the Down test: %v", err)
	}
	err = goose.DownToContext(ctx, db, migrationsDir, 43)
	if err == nil {
		t.Error("Down to 43 succeeded while an os_user profile row existed; it must fail")
	} else if !strings.Contains(err.Error(), "agent_profiles_permission_mode_check") {
		t.Errorf("Down failed with %v, want the restored four-value permission_mode CHECK to be what refused", err)
	}
	shapes(true)
	var stillThere int
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_profiles WHERE organization_id = $1::uuid AND name = $2`,
		f.orgID, f.profWName("roundtrip-blocks-down")).Scan(&stillThere); err != nil {
		t.Fatalf("read the refused row back: %v", err)
	}
	if stillThere != 1 {
		t.Errorf("the blocking os_user row survived the refused Down %d times, want 1 (a refused reset deletes nothing)", stillThere)
	}
	localDeleteProf(t, f, "roundtrip-blocks-down")
}

// TestLocalProfileMigration00044DownRefusesFolderRows is the OTHER half of why
// Down is not a wish. A `DROP COLUMN` validates nothing, so the plain-ALTER
// version of this Down silently deleted a local_folder row's kind, local_vcs and
// execution_policy — a live folder's recorded opt-in (ADR-0096 § 2.5's explicit
// per-folder choice, L-D3 § 4's "no checkpoint, no rollback" answer) erased by a
// test reset, and a later `up` handed the same row back as a `kind='git'`
// repository whose git_url is a path. 00044's Down therefore begins with a DO block
// that REFUSES while any repositories row is a local_folder, and this test is what
// proves it: the refusal names the guard, the schema and the row are untouched, and
// once the folder row is gone the same Down goes through — which is the assertion
// that the guard was the blocker and not something else in the database.
func TestLocalProfileMigration00044DownRefusesFolderRows(t *testing.T) {
	f := profWSetup(t) // migrates, and owns the token-scoped cleanup
	ctx := testCtx(t)
	url := mustMigrate(t)
	db, err := openSQLDB(ctx, url)
	if err != nil {
		t.Fatalf("openSQLDB: %v", err)
	}
	t.Cleanup(func() {
		if err := Migrate(context.Background(), url); err != nil {
			t.Errorf("re-apply migrations: %v", err)
		}
		db.Close()
	})

	repoName := "localpol-down-" + f.token
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO repositories (project_id, name, git_url, created_by, kind, local_vcs, execution_policy)
		VALUES ($1::uuid, $2, 'file:///srv/below', $3::uuid, 'local_folder', 'none', 'os_user')`,
		f.project, repoName, f.alice); err != nil {
		t.Fatalf("seed the local_folder row: %v", err)
	}
	defer func() {
		if _, err := f.pool.Exec(context.Background(),
			`DELETE FROM repositories WHERE project_id = $1 AND name = $2`, f.project, repoName); err != nil {
			t.Errorf("repository cleanup: %v", err)
		}
	}()

	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("goose dialect: %v", err)
	}
	goose.SetBaseFS(migrationFS)

	err = goose.DownToContext(ctx, db, migrationsDir, 43)
	if err == nil {
		t.Fatal("Down to 43 succeeded while a repositories row was a local_folder; 00044's guard must refuse it")
	}
	if !strings.Contains(err.Error(), "local_folder") {
		t.Errorf("Down failed with %v, want the guard's own sentence naming local_folder", err)
	}

	// The refused reset changed nothing: the folder columns are still there and the
	// row still says what kind of thing it is and what its policy is.
	var kind, vcs, policy string
	if err := f.pool.QueryRow(ctx,
		`SELECT kind, local_vcs, execution_policy FROM repositories WHERE project_id = $1 AND name = $2`,
		f.project, repoName).Scan(&kind, &vcs, &policy); err != nil {
		t.Fatalf("read the folder row back after the refused Down: %v", err)
	}
	if kind != "local_folder" || vcs != "none" || policy != "os_user" {
		t.Errorf("folder row = (%q,%q,%q), want (local_folder,none,os_user) — a refused rollback deletes nothing",
			kind, vcs, policy)
	}
	for _, col := range []string{"kind", "local_vcs", "execution_policy"} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'repositories' AND column_name = $1`, col).Scan(&n); err != nil {
			t.Fatalf("check repositories.%s: %v", col, err)
		}
		if n != 1 {
			t.Errorf("repositories.%s present = %d after the refused Down, want 1", col, n)
		}
	}

	// Isolation: with the folder row gone, the same Down goes through, so what was
	// refusing above was this guard and not the state of the database. The one
	// another fixture could still be holding is an os_user profile row (the other
	// refusal this file proves), so the precondition is stated rather than assumed.
	var otherBlockers int
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM agent_profiles WHERE permission_mode = 'os_user'`).Scan(&otherBlockers); err != nil {
		t.Fatalf("count the os_user rows left: %v", err)
	}
	if otherBlockers != 0 {
		t.Fatalf("%d os_user profile rows are alive in this test database, so the reset below could be "+
			"refused by 00044's OTHER guard; a fixture did not clean up after itself", otherBlockers)
	}
	if _, err := f.pool.Exec(ctx,
		`DELETE FROM repositories WHERE project_id = $1 AND name = $2`, f.project, repoName); err != nil {
		t.Fatalf("delete the folder row: %v", err)
	}
	if err := goose.DownToContext(ctx, db, migrationsDir, 43); err != nil {
		t.Fatalf("Down to 43 with no folder row: %v", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'repositories' AND column_name = 'kind'`).Scan(&n); err != nil {
		t.Fatalf("check repositories.kind at schema 43: %v", err)
	}
	if n != 0 {
		t.Errorf("repositories.kind present at schema 43, want the column gone once nothing blocks the reset")
	}
}
