package postgres

// ADR-0097 § 2 (V-enable) against the real database: the per-profile visuals
// opt-in written through the production paths. What lives here rather than in a
// handler test is what only Postgres can answer: the column round trip, the
// version snapshot carrying the flag and a restore moving it back, the audit
// row `agent_profile.visuals.changed` riding the same commit as the move, and —
// the rule the mint gate depends on — a write that leaves the row opted out
// ending the profile's live visuals tokens at the moment it lands.
//
// The rows are the profw fixture's (its own token, its own cleanup), with the
// library role granted the way ADR-0030's write tests grant it.

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/dbirks/communication/internal/api"
	"github.com/dbirks/communication/internal/events"
)

// visWriteSetup is profWSetup: a profile fixture whose cleanup deletes by token.
func visWriteSetup(t *testing.T) *profWFixture {
	t.Helper()
	return profWSetup(t)
}

// visFlag reads back the column, so an assertion about the view is always
// paired with the row the view claims to show.
func visFlag(t *testing.T, f *profWFixture, profileID string) bool {
	t.Helper()
	var flag bool
	if err := f.pool.QueryRow(testCtx(t),
		`SELECT visuals_enabled FROM agent_profiles WHERE id = $1::uuid`, profileID).Scan(&flag); err != nil {
		t.Fatalf("read visuals_enabled: %v", err)
	}
	return flag
}

// visAuditRows returns this profile's agent_profile.visuals.changed payloads,
// oldest first: the audit trail the ADR names, read as its payload contract.
func visAuditRows(t *testing.T, f *profWFixture, profileID string) []events.AgentProfileVisualsChangedPayload {
	t.Helper()
	rows, err := f.pool.Query(testCtx(t), `
		SELECT payload FROM domain_events
		WHERE type = $1 AND organization_id = $2::uuid AND payload->>'profile_id' = $3
		ORDER BY global_seq`,
		events.TypeAgentProfileVisualsChanged, f.orgID, profileID)
	if err != nil {
		t.Fatalf("read the visuals audit trail: %v", err)
	}
	defer rows.Close()
	var out []events.AgentProfileVisualsChangedPayload
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan audit row: %v", err)
		}
		var p events.AgentProfileVisualsChangedPayload
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("decode audit payload: %v", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read audit rows: %v", err)
	}
	return out
}

// visSnapshot reads one version row's snapshot as the map the history panel reads.
func visSnapshot(t *testing.T, f *profWFixture, profileID string, version int) map[string]any {
	t.Helper()
	var raw []byte
	if err := f.pool.QueryRow(testCtx(t), `
		SELECT snapshot FROM agent_profile_versions
		WHERE profile_id = $1::uuid AND version = $2`, profileID, version).Scan(&raw); err != nil {
		t.Fatalf("read snapshot v%d: %v", version, err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	return m
}

func visBool(v any) bool { b, _ := v.(bool); return b }

// TestAgentProfileVisualsCreateDefaultAndEnabled is the create path's two arms:
// the zero-value create lands opted out (migration 00043's default, ADR-0097's
// team posture) and writes no audit row; a create that names the opt-in lands
// enabled, its version-1 snapshot freezes the flag, and the enablement writes
// its own `agent_profile.visuals.changed` row from false to true with the actor.
func TestAgentProfileVisualsCreateDefaultAndEnabled(t *testing.T) {
	f := visWriteSetup(t)
	ctx := testCtx(t)
	admin := f.caller(f.alice, true)

	off, err := f.api.CreateAgentProfile(ctx, admin, api.AgentProfileCreateInput{
		Name: f.profWName("vis-default"), LauncherID: "claude",
	})
	if err != nil {
		t.Fatalf("create (default): %v", err)
	}
	if off.VisualsEnabled {
		t.Error("a default create came back opted IN")
	}
	if visFlag(t, f, off.ID) {
		t.Error("column reads enabled after a default create")
	}
	if n := len(visAuditRows(t, f, off.ID)); n != 0 {
		t.Errorf("audit rows = %d, want 0: a create that lands OFF changes nothing", n)
	}

	on, err := f.api.CreateAgentProfile(ctx, admin, api.AgentProfileCreateInput{
		Name: f.profWName("vis-on"), LauncherID: "claude", VisualsEnabled: true,
	})
	if err != nil {
		t.Fatalf("create (opted in): %v", err)
	}
	if !on.VisualsEnabled {
		t.Error("create lost the opt-in from the view")
	}
	if !visFlag(t, f, on.ID) {
		t.Error("column reads disabled after a create that opted in")
	}
	// The version-1 snapshot freezes the opt-in: a version records state, and
	// restoring version 1 of this profile must NOT silently turn visuals off.
	if snap := visSnapshot(t, f, on.ID, 1); !visBool(snap["visuals_enabled"]) {
		t.Errorf("version 1's snapshot lost the flag: %v", snap["visuals_enabled"])
	}
	audit := visAuditRows(t, f, on.ID)
	if len(audit) != 1 {
		t.Fatalf("audit rows = %d, want 1 (the create's enablement)", len(audit))
	}
	if audit[0].PreviousVisualsEnabled || !audit[0].VisualsEnabled ||
		audit[0].ProfileID != on.ID || audit[0].Version != 1 || audit[0].ActorUserID != f.alice {
		t.Errorf("audit payload = %+v, want false→true, v1, actor alice", audit[0])
	}
}

// TestAgentProfileVisualsPatchRoundTrip is the PATCH's absent-means-nothing
// rule and its audit in one walk: a body that carries the flag with the value
// the row already has moves nothing and journals nothing; a real opt-in and a
// real opt-out each move the column, each land a snapshot carrying the new
// value, and each write exactly one audit row naming the version and the actor.
func TestAgentProfileVisualsPatchRoundTrip(t *testing.T) {
	f := visWriteSetup(t)
	ctx := testCtx(t)
	admin := f.caller(f.alice, true)
	prof, err := f.api.CreateAgentProfile(ctx, admin, api.AgentProfileCreateInput{
		Name: f.profWName("vis-patch"), LauncherID: "claude",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if visAuditRows(t, f, prof.ID) != nil {
		t.Fatal("a default create wrote an audit row")
	}

	// Value == stored: no move, no journal row. (The version bump still happens
	// — every PATCH lands a version — but the AUDIT is about the value moving.)
	noop, err := f.api.PatchAgentProfileAPM(ctx, admin, prof.ID,
		api.AgentProfileAPMPatch{VisualsEnabled: visBoolPtr(false)})
	if err != nil {
		t.Fatalf("no-op patch: %v", err)
	}
	if noop.VisualsEnabled {
		t.Error("the no-op patch flipped the flag")
	}
	if n := len(visAuditRows(t, f, prof.ID)); n != 0 {
		t.Errorf("audit rows = %d, want 0: false→false changed nothing", n)
	}

	// A real opt-in.
	enabled, err := f.api.PatchAgentProfileAPM(ctx, admin, prof.ID,
		api.AgentProfileAPMPatch{VisualsEnabled: visBoolPtr(true)})
	if err != nil {
		t.Fatalf("opt-in patch: %v", err)
	}
	if !enabled.VisualsEnabled || !visFlag(t, f, prof.ID) {
		t.Fatal("the opt-in did not land")
	}
	// v1 = create, v2 = the no-op patch (every write lands a version, even one
	// that changes nothing — ADR-0058), so this write lands v3.
	if enabled.Version != prof.Version+2 {
		t.Errorf("version = %d, want %d: the opt-in lands a new version (ADR-0058)",
			enabled.Version, prof.Version+2)
	}
	audit := visAuditRows(t, f, prof.ID)
	if len(audit) != 1 || audit[0].PreviousVisualsEnabled || !audit[0].VisualsEnabled ||
		audit[0].Version != enabled.Version || audit[0].ActorUserID != f.alice {
		t.Fatalf("opt-in audit = %+v, want one false→true row for the new version by alice", audit)
	}
	if snap := visSnapshot(t, f, prof.ID, enabled.Version); !visBool(snap["visuals_enabled"]) {
		t.Error("the opt-in's snapshot lost the flag")
	}

	// And the opt-out, journalled false in the payload's `visuals_enabled`.
	disabled, err := f.api.PatchAgentProfileAPM(ctx, admin, prof.ID,
		api.AgentProfileAPMPatch{VisualsEnabled: visBoolPtr(false)})
	if err != nil {
		t.Fatalf("opt-out patch: %v", err)
	}
	if disabled.VisualsEnabled || visFlag(t, f, prof.ID) {
		t.Fatal("the opt-out did not land")
	}
	audit = visAuditRows(t, f, prof.ID)
	if len(audit) != 2 {
		t.Fatalf("audit rows = %d, want 2", len(audit))
	}
	last := audit[1]
	if !last.PreviousVisualsEnabled || last.VisualsEnabled || last.Version != disabled.Version {
		t.Errorf("opt-out audit = %+v, want true→false at v%d", last, disabled.Version)
	}

	// The agent.profile.updated row carries the flag too, so an update that only
	// moved visuals is readable from either journal row.
	var payload events.AgentProfileUpdatedPayload
	if err := f.pool.QueryRow(ctx, `
		SELECT payload FROM domain_events
		WHERE type = $1 AND payload->>'profile_id' = $2
		ORDER BY global_seq DESC LIMIT 1`,
		events.TypeAgentProfileUpdated, prof.ID).Scan(&payload); err != nil {
		t.Fatalf("read the latest update row: %v", err)
	}
	if payload.VisualsEnabled {
		t.Error("the opt-out's agent.profile.updated row says visuals are on")
	}
}

// TestAgentProfileVisualsOnlyWriteKeepsThePin is ADR-0097 § 2's PATCH-shape
// rule: `visuals_enabled` obeys the MODEL's arm, not the triple's. A body
// carrying only the flag must leave a locked pin exactly as it was — clearing
// the pin as a side effect of turning a display capability on is the exact
// silent stage-down ADR-0068's model arm exists to refuse.
func TestAgentProfileVisualsOnlyWriteKeepsThePin(t *testing.T) {
	f := visWriteSetup(t)
	ctx := testCtx(t)
	admin := f.caller(f.alice, true)
	prof, err := f.api.CreateAgentProfile(ctx, admin, api.AgentProfileCreateInput{
		Name: f.profWName("vis-pin"), LauncherID: "claude",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	digest := "sha256:" + repeatHex('a', 64)
	_, err = f.api.PatchAgentProfileAPM(ctx, admin, prof.ID, api.AgentProfileAPMPatch{
		APMPackageRef: ptr("mattpocock/skills#v1.3.1"),
		APMTarget:     ptr("claude"),
		APMLockDigest: ptr(digest),
	})
	if err != nil {
		t.Fatalf("pin the triple: %v", err)
	}
	after, err := f.api.PatchAgentProfileAPM(ctx, admin, prof.ID, api.AgentProfileAPMPatch{
		VisualsEnabled: visBoolPtr(true),
	})
	if err != nil {
		t.Fatalf("visuals-only write: %v", err)
	}
	if after.APMPackageRef == nil || *after.APMPackageRef != "mattpocock/skills#v1.3.1" ||
		after.APMTarget == nil || *after.APMTarget != "claude" ||
		after.APMLockDigest == nil || *after.APMLockDigest != digest {
		t.Errorf("a visuals-only write cleared/mangled the pin: %s", profJSON(t, after))
	}
	if !after.VisualsEnabled {
		t.Error("the same write lost the opt-in")
	}
	// And the {} body STILL clears — the old contract stands for a body that
	// names neither model nor visuals nor the triple.
	cleared, err := f.api.PatchAgentProfileAPM(ctx, admin, prof.ID, api.AgentProfileAPMPatch{})
	if err != nil {
		t.Fatalf("the clear body: %v", err)
	}
	if cleared.APMPackageRef != nil || cleared.APMTarget != nil || cleared.APMLockDigest != nil {
		t.Errorf(`{} stopped being the pin clear: %s`, profJSON(t, cleared))
	}
	if !cleared.VisualsEnabled {
		t.Error("{} silently moved the visuals flag too — the CASE arm must be independent")
	}
}

// TestAgentProfileVisualsRestoreCarriesTheFlag is the ADR-0058 half of the
// contract: the flag is part of what a version freezes, so restoring an older
// version of an opted-in profile turns visuals OFF — and restoring the newer
// version brings them back, each move journalled as its own audit row with the
// version it landed as. This is also the shape of ADR-0097's rollback: the
// history is the way back.
func TestAgentProfileVisualsRestoreCarriesTheFlag(t *testing.T) {
	f := visWriteSetup(t)
	ctx := testCtx(t)
	admin := f.caller(f.alice, true)
	prof, err := f.api.CreateAgentProfile(ctx, admin, api.AgentProfileCreateInput{
		Name: f.profWName("vis-restore"), LauncherID: "claude", VisualsEnabled: true,
	})
	if err != nil {
		t.Fatalf("create opted in: %v", err)
	}
	off, err := f.api.PatchAgentProfileAPM(ctx, admin, prof.ID,
		api.AgentProfileAPMPatch{VisualsEnabled: visBoolPtr(false)})
	if err != nil {
		t.Fatalf("opt out: %v", err)
	}
	if visFlag(t, f, prof.ID) {
		t.Fatal("the opt-out did not land")
	}

	// Restore v1 — the create, opted in. The flag comes back as state, the
	// restore itself lands as v3, and the audit row names v3.
	restored, v, err := f.api.RestoreAgentProfileVersion(ctx, admin, prof.ID, 1)
	if err != nil {
		t.Fatalf("restore v1: %v", err)
	}
	if v != off.Version+1 {
		t.Errorf("restored as v%d, want v%d (append-only history)", v, off.Version+1)
	}
	if !restored.VisualsEnabled || !visFlag(t, f, prof.ID) {
		t.Fatal("restoring the opted-in version did not turn visuals back on")
	}
	if snap := visSnapshot(t, f, prof.ID, v); !visBool(snap["visuals_enabled"]) {
		t.Error("the restore's own snapshot lost the flag")
	}
	audit := visAuditRows(t, f, prof.ID)
	if len(audit) != 3 {
		t.Fatalf("audit rows = %d, want 3 (create, opt-out, restore)", len(audit))
	}
	r := audit[2]
	if r.PreviousVisualsEnabled == r.VisualsEnabled || r.Version != v || r.ActorUserID != f.alice {
		t.Errorf("restore audit = %+v, want a move at v%d by alice", r, v)
	}

	// Restore v2 (opted out): the flag goes back off.
	again, v2, err := f.api.RestoreAgentProfileVersion(ctx, admin, prof.ID, off.Version)
	if err != nil {
		t.Fatalf("restore v2: %v", err)
	}
	if again.VisualsEnabled || visFlag(t, f, prof.ID) {
		t.Error("restoring the opted-out version left visuals on")
	}
	audit = visAuditRows(t, f, prof.ID)
	if len(audit) != 4 || audit[3].VisualsEnabled || audit[3].Version != v2 {
		t.Errorf("restore-off audit = %+v, want a false row at v%d", audit[len(audit)-1], v2)
	}

	// A pre-ADR-0097 snapshot (the key absent) restores as OFF — the honest
	// statement of a version that predates the flag.
	if _, err := f.pool.Exec(ctx, `
		UPDATE agent_profile_versions
		SET snapshot = snapshot - 'visuals_enabled'
		WHERE profile_id = $1::uuid AND version = $2`, prof.ID, v2); err != nil {
		t.Fatalf("strip the key: %v", err)
	}
	stripped, _, err := f.api.RestoreAgentProfileVersion(ctx, admin, prof.ID, v2)
	if err != nil {
		t.Fatalf("restore a snapshot without the key: %v", err)
	}
	if stripped.VisualsEnabled {
		t.Error("restoring a snapshot with no visuals_enabled key came back opted in")
	}
}

// TestAgentProfileVisualsOptOutViaApiRevokesAtTheWrite closes the loop the
// revoke-test file stated in advance: now that the API names the column, the
// true→false transition written THROUGH the production write path must revoke
// the profile's live tokens in that same transaction — the ADR's rollback
// bullet and mint gate agree on nothing else.
func TestAgentProfileVisualsOptOutViaApiRevokesAtTheWrite(t *testing.T) {
	f := visRevSetup(t)
	token := f.mintToken(t)
	if _, err := f.tokens.Resolve(f.ctx, token); err != nil {
		t.Fatalf("resolve before the opt-out: %v", err)
	}

	off := false
	s := &CnvStore{Pool: f.pool}
	if _, err := s.PatchAgentProfileAPMPinned(f.ctx, f.caller, f.prof,
		nil, nil, nil, nil, nil, nil, &off); err != nil {
		t.Fatalf("opt out through the production write: %v", err)
	}
	if !f.revokedAt(t, token) {
		t.Error("the API-path opt-out left a live token standing: the revoke did not ride the write")
	}
	if _, err := f.tokens.Resolve(f.ctx, token); !errors.Is(err, ErrVisualsTokenInvalid) {
		t.Errorf("revoked token err = %v, want ErrVisualsTokenInvalid", err)
	}

	// The audit row names the move: true→false, by the fixture's admin.
	var auditCount int
	var prev, now bool
	if err := f.pool.QueryRow(f.ctx, `
		SELECT count(*) OVER (),
		       (payload->>'previous_visuals_enabled')::boolean,
		       (payload->>'visuals_enabled')::boolean
		FROM domain_events
		WHERE type = $1 AND payload->>'profile_id' = $2
		ORDER BY global_seq DESC LIMIT 1`,
		events.TypeAgentProfileVisualsChanged, f.prof).
		Scan(&auditCount, &prev, &now); err != nil {
		t.Fatalf("read the audit row: %v", err)
	}
	if auditCount != 1 || !prev || now {
		t.Errorf("audit rows=%d move=%v→%v, want exactly one true→false row", auditCount, prev, now)
	}
}

// repeatHex is this file's own digest filler (m4's test uses strings.Repeat).
func repeatHex(b byte, n int) string {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return string(out)
}

// visBoolPtr is this file's own pointer helper — the package-wide `ptr` returns
// a *string, and the visuals arm of the PATCH takes a *bool.
func visBoolPtr(v bool) *bool { return &v }
