package postgres

// ADR-0096 § 2.4's restore half (L2-B2 finding 2), against the database.
//
// A version restore is a WRITE of the frozen snapshot (ADR-0058), and a snapshot
// that names `os_user` moves the permission axis exactly as a create does. Guard
// 1 therefore has to see the deployment fact on this path too — otherwise a local
// profile that was created honestly can never be restored: its own history turns
// into a 422 the moment an operator edits its APM pins and presses "restore
// version 1". The concrete input this file pins is exactly that sequence, run the
// two ways one deployment can answer it:
//
//   - the local store restores its own os_user snapshot and lands it;
//   - the team store refuses the identical snapshot, with the identical code the
//     create path uses, because the mode's refusal is about the deployment and
//     not about the write.
//
// Nothing here weakens the mode's OWN rule: an os_user snapshot on a profile row
// whose enforcement axis says `required` still refuses on both paths (ADR-0096
// § 2.5), which is the assertion that keeps "local = true" from meaning "checks
// off".

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/api"
)

// localRestoreFixture writes a profile whose version 1 names os_user beside an
// honest enforcement axis, then moves its APM pins (version 2), so that
// restoring version 1 is a real restore rather than a no-op re-write of the
// current state. It returns the profile and the caller that owns it.
func localRestoreFixture(t *testing.T, f *profWFixture, suffix string) (CnvProfile, Caller) {
	t.Helper()
	ctx := testCtx(t)
	caller := Caller{UserID: f.alice, OrganizationID: f.orgID, IsOrgAdmin: true}
	profile, err := f.store.CreateAgentProfileFrom(ctx, caller, AgentProfileCreate{
		Name: f.profWName(suffix), LauncherID: "pi",
		PermissionMode: ProfileModeOsUser, SandboxEnforcement: ProfileSandboxEnforcementPermissiveDev,
		Local: true,
	})
	if err != nil {
		t.Fatalf("create the local os_user profile: %v", err)
	}
	if _, err := f.api.PatchAgentProfileAPM(ctx, api.Caller{UserID: f.alice, OrganizationID: f.orgID, IsOrgAdmin: true},
		profile.ID, api.AgentProfileAPMPatch{
			APMPackageRef: ptr("mattpocock/skills#v1.3.1"), APMTarget: ptr("claude"),
			APMLockDigest: ptr("sha256:" + strings.Repeat("a", 64)),
		}); err != nil {
		t.Fatalf("move the profile's APM pins (version 2): %v", err)
	}
	return profile, caller
}

func TestLocalProfileRestoreCarriesTheDeploymentFact(t *testing.T) {
	f := profWSetup(t)
	ctx := testCtx(t)
	profile, caller := localRestoreFixture(t, f, "restore-local")

	// Version 1 named os_user, version 2 moved the pins and kept the mode (the
	// snapshot is state, never a delta), so the restore below moves nothing a
	// launcher can see — it only re-lands what the deployment may admit.
	v1, err := f.store.GetAgentProfileVersion(ctx, caller, profile.ID, 1)
	if err != nil {
		t.Fatalf("read version 1: %v", err)
	}
	state := AgentProfileSnapshot{}
	if err := json.Unmarshal(v1.Snapshot, &state); err != nil {
		t.Fatalf("decode version 1: %v", err)
	}
	if state.PermissionMode != ProfileModeOsUser {
		t.Fatalf("version 1 snapshot mode = %q, want os_user (the fixture wrote the wrong state)", state.PermissionMode)
	}

	// THE TEAM PATH REFUSES. This is the state the brief called a user-visible
	// break: the snapshot exists, the profile is the caller's own, and the write
	// is the deployment's fact that is missing — so it is a named 422, not a
	// silent degrade.
	seam := APIConversationStore{S: f.store}
	apiCaller := api.Caller{UserID: f.alice, OrganizationID: f.orgID, IsOrgAdmin: true}
	_, _, err = seam.RestoreAgentProfileVersion(ctx, apiCaller, profile.ID, 1)
	var problem *api.AgentProfileProblemError
	if !errors.As(err, &problem) || problem.Code != ProfileCodePermissionModeInvalid {
		t.Fatalf("team restore of an os_user snapshot err = %v, want code %q", err, ProfileCodePermissionModeInvalid)
	}
	if !strings.Contains(problem.Detail, "communication local") {
		t.Errorf("refusal %q does not name the deployment it refuses for", problem.Detail)
	}
	var versionNow int
	if err := f.pool.QueryRow(ctx, `SELECT version FROM agent_profiles WHERE id = $1::uuid`, profile.ID).
		Scan(&versionNow); err != nil {
		t.Fatalf("read the profile's version token: %v", err)
	}
	if versionNow != 2 {
		t.Errorf("the refused restore left the profile at version %d, want 2 (a refusal lands no version)", versionNow)
	}

	// THE LOCAL PATH LANDS. Same profile, same snapshot, same caller: only the
	// fact differs, which is the whole content of the finding.
	restored, newVersion, err := seam.RestoreAgentProfileVersionLocal(ctx, apiCaller, profile.ID, 1, true)
	if err != nil {
		t.Fatalf("local restore of the profile's own os_user snapshot: %v (guard 1 armed for create but not for restore)", err)
	}
	if newVersion != 3 || restored.Version != 3 {
		t.Errorf("restored version = %d / view %d, want 3 (v1 create, v2 pins, v3 restore)", newVersion, restored.Version)
	}
	if restored.PermissionMode != ProfileModeOsUser {
		t.Errorf("restored permission_mode = %q, want os_user", restored.PermissionMode)
	}
	v3, err := f.store.GetAgentProfileVersion(ctx, caller, profile.ID, 3)
	if err != nil {
		t.Fatalf("read version 3: %v", err)
	}
	if !json.Valid(v3.Snapshot) || !strings.Contains(string(v3.Snapshot), ProfileModeOsUser) {
		t.Errorf("restored snapshot = %s, want the frozen os_user state re-landed as a NEW version", v3.Snapshot)
	}
	// Append-only: version 1 is still the version it was, and the pins the
	// restore rolled back are readable at version 2 rather than erased.
	if v1Now, err := f.store.GetAgentProfileVersion(ctx, caller, profile.ID, 1); err != nil || v1Now.Version != 1 {
		t.Errorf("version 1 after the restore = %+v err %v, still want the original", v1Now, err)
	}
}

// TestLocalProfileRestoreKeepsTheModeOwnPairRule is the boundary of the fix
// above: passing the local fact does NOT relax what `os_user` claims about the
// sandbox. The mode may only stand beside an enforcement axis that makes no
// boundary claim (ADR-0096 § 2.5, migration 00044's pair CHECK), so restoring a
// snapshot that names it onto a row whose axis says `required` refuses on the
// LOCAL path too — the contradiction is the row's, and no deployment fact cancels
// it. The state is seeded by writing the snapshot row directly, because neither
// the create path nor the database lets a row carry the pair.
func TestLocalProfileRestoreKeepsTheModeOwnPairRule(t *testing.T) {
	f := profWSetup(t)
	ctx := testCtx(t)
	caller := Caller{UserID: f.alice, OrganizationID: f.orgID, IsOrgAdmin: true}

	// A team-shaped row: `ask` beside `required`, the honest ADR-0069 pairing.
	profile, err := f.store.CreateAgentProfile(ctx, caller, f.profWName("restore-pair"),
		"claude", "", ProfileModeAsk, ProfileSandboxEnforcementRequired)
	if err != nil {
		t.Fatalf("create the ask/required profile: %v", err)
	}
	// A frozen snapshot naming os_user, appended by hand: history records state,
	// and the ONLY way to ask a row to land a mode its own axis forbids is a
	// version that was honest when it was written and is not now (a moved axis,
	// a restored history).
	snap, err := json.Marshal(AgentProfileSnapshot{
		Name: profile.Name, LauncherID: "claude", PermissionMode: ProfileModeOsUser,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO agent_profile_versions
			(profile_id, organization_id, version, snapshot, created_by, created_at, note)
		VALUES ($1::uuid, $2::uuid, 2, $3::jsonb, $4, now(), 'hand-seeded pair probe')`,
		profile.ID, f.orgID, string(snap), f.alice); err != nil {
		t.Fatalf("seed the os_user snapshot: %v", err)
	}

	_, _, err = f.store.RestoreAgentProfileVersionLocal(ctx, caller, profile.ID, 2, true)
	var problem *AgentProfileProblem
	if !errors.As(err, &problem) || problem.Code != ProfileCodePermissionModeInvalid {
		t.Fatalf("local restore of an os_user snapshot onto a `required` row err = %v, want code %q",
			err, ProfileCodePermissionModeInvalid)
	}
	if !strings.Contains(problem.Detail, "no sandbox boundary") {
		t.Errorf("refusal %q does not name the pair rule it refuses for", problem.Detail)
	}
	var modeNow string
	if err := f.pool.QueryRow(ctx,
		`SELECT permission_mode FROM agent_profiles WHERE id = $1::uuid`, profile.ID).Scan(&modeNow); err != nil {
		t.Fatalf("read the mode after the refused restore: %v", err)
	}
	if modeNow != ProfileModeAsk {
		t.Errorf("permission_mode after the refused restore = %q, want the row's own ask", modeNow)
	}
}
