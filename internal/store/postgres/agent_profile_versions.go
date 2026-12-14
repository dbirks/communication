package postgres

// ADR-0058 (versioned agent profiles, part 1): the append-only version history
// behind GET /api/v1/agent-profiles/{profileId}/versions and
// GET /api/v1/agent-profiles/{profileId}/versions/{n}, plus the write-side
// helper that lands one version of a profile in a caller's transaction.
//
// The version token lives on the agent_profiles row itself (migration 00014:
// version int NOT NULL DEFAULT 1, the current version = optimistic-concurrency
// token, amended ADR-0030:62) and the history lives in agent_profile_versions
// (UNIQUE (profile_id, version), one row per version, the snapshot frozen at
// that version, the writer and the note). A write that carries a version the
// row no longer has refuses with ErrProfileVersionConflict instead of
// overwriting somebody else's work; the successful write bumps the token and
// appends the history row in the SAME transaction as the state change, so the
// journal and the history can never disagree.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dbirks/communication/internal/api"
	"github.com/jackc/pgx/v5"
)

// ErrAgentProfileVersionNotFound answers a version read that named no such
// version of one profile. The profile itself would have answered not-found
// first (cross-organization profiles are invisible, ADR-0014 §3); this is the
// second arm for "the profile exists and is visible and this version does not".
var ErrAgentProfileVersionNotFound = errors.New("postgres: agent profile version not found")

// AgentProfileVersion is one entry of a profile's version history (ADR-0058):
// the version number, the frozen launch-descriptor snapshot, the writer, the
// optional note and the timestamp. Snapshot is the JSON shape of
// AgentProfileSnapshot — a version is a state, never a delta, because the
// question the history answers is "what did this profile look like when it was
// version n?" and a reader must not have to replay.
type AgentProfileVersion struct {
	ID             string
	ProfileID      string
	OrganizationID string
	Version        int
	Snapshot       []byte
	CreatedBy      string
	CreatedAt      time.Time
	Note           *string
}

// AgentProfileSnapshot is the JSON shape of agent_profile_versions.snapshot.
// It is the profile's launch-descriptor state at one version: the display name,
// the launcher it drove, the permission mode and the APM coordinates — all of
// which are identifiers or references, never secret values (the secret *values*
// live in secret_versions, envelope-encrypted; a profile only ever names the
// secret it may use, which is what the snapshot must never carry).
type AgentProfileSnapshot struct {
	Name           string  `json:"name"`
	LauncherID     string  `json:"launcher_id"`
	PermissionMode string  `json:"permission_mode"`
	APMPackageRef  *string `json:"apm_package_ref"`
	APMTarget      *string `json:"apm_target"`
	APMLockDigest  *string `json:"apm_lock_digest"`
	// Model is the ADR-0068 display-model pin (null = the profile names none).
	// Pre-0068 snapshots have no key at all and decode to nil: restoring one
	// clears the pin, which is exactly "this version named no model".
	Model *string `json:"model"`
	// APMCollectionPins is ADR-0084's ordered attachment list, mirrored into the
	// frozen snapshot the way apm_package_ref is (the rule at the top of this
	// file: a version records state, never a delta). It is the same list in the
	// same order the column carries, because the order is part of the state a
	// version freezes: it decides which package owns a skill two of them ship.
	// Pre-0084 snapshots have no key and decode to nil, which restores as "this
	// version attached no collections" — the truth about that version.
	APMCollectionPins []APMCollectionPin `json:"apm_collections"`
	// VisualsEnabled is ADR-0097 § 2's per-profile visuals opt-in, mirrored into
	// the frozen snapshot like the other columns a version freezes. Pre-0097
	// snapshots have no key and decode to false, which restores as "this version
	// did not opt in" — the truth about that version, and the honest direction of
	// travel: restoring a pre-opt-in version of an opted-in profile turns the tool
	// OFF, and CommitAgentProfileWrite's revoke arm is what makes that turn cost
	// the profile's live tokens in the same commit that lands it.
	VisualsEnabled bool `json:"visuals_enabled"`
}

// Marshal encodes a snapshot into the JSONB column's bytes.
func (s AgentProfileSnapshot) Marshal() ([]byte, error) {
	return json.Marshal(s)
}

// Write is one profile state transition under ADR-0058: the whole launch
// descriptor the new version freezes, the expected version token (the CAS loser
// answers ErrProfileVersionConflict rather than overwriting), and the audit
// fields.
type AgentProfileWrite struct {
	State           AgentProfileSnapshot
	ExpectedVersion *int
	CreatedBy       string
	Note            *string
	// Local is ADR-0096 § 2.4's deployment fact, the same one the create path
	// carries (AgentProfileCreate.Local). A restore MOVES the permission axis,
	// so it needs the fact too: a frozen snapshot naming os_user is a snapshot
	// only a local deployment may land, and restoring it anywhere else is the
	// same permission_mode_invalid refusal as writing it. The team restore path
	// passes false; the local deployment passes true through the same seam the
	// create uses (api/server.go's LocalProfileStore, whose
	// RestoreAgentProfileVersion arms this field and nothing else).
	Local bool
}

// CommitAgentProfileWrite lands one version of one profile inside the caller's
// transaction: it reads the profile's current version, refuses a stale expected
// token, writes the state, bumps agent_profiles.version to the new version and
// appends the version row — state and history in ONE transaction (ADR-0013), so
// after the commit the token and the history can never disagree.
//
// The returned version is the one that was written; the caller decides whether
// it is a create's version 1, a patch's bumped version or a restore's re-write of
// an older snapshot (a restore is just a new write whose snapshot equals the
// version it restores — history is append-only, so it gains a new row).
func CommitAgentProfileWrite(ctx context.Context, q prjQuerier, profileID, orgID string, w AgentProfileWrite) (CnvProfile, int, error) {
	var p CnvProfile
	var sandboxEnforcement string
	err := q.QueryRow(ctx, `
		SELECT id::text, organization_id::text, name, launcher_id, permission_mode, created_at, version,
		       COALESCE(apm_package_ref, ''), COALESCE(apm_target, ''), COALESCE(apm_lock_digest, ''),
		       COALESCE(model, ''), sandbox_enforcement
		FROM agent_profiles
		WHERE id = $1::uuid AND organization_id = $2::uuid`, profileID, orgID).
		Scan(&p.ID, &p.OrganizationID, &p.Name, &p.LauncherID, &p.PermissionMode, &p.CreatedAt, &p.Version,
			&p.APMPackageRef, &p.APMTarget, &p.APMLockDigest, &p.Model, &sandboxEnforcement)
	if errors.Is(err, pgx.ErrNoRows) {
		return CnvProfile{}, 0, ErrProfileNotFound
	}
	if err != nil {
		return CnvProfile{}, 0, fmt.Errorf("postgres: read agent profile for version write: %w", err)
	}
	p.CreatedAt = p.CreatedAt.UTC()

	// ADR-0069: a version restore writes permission_mode, so the mode's own
	// rules are checked here rather than left to the launch gate. An unknown
	// mode is refused, and autonomous_within_sandbox is refused unless the
	// profile's sandbox axis is `required` — the mode claims the sandbox is
	// the boundary, and a profile whose row says otherwise has no boundary to
	// claim (the same rule migration 00025 states as a DB CHECK; this names
	// it as a 422 code before Postgres sees the statement). ADR-0096 § 2 adds
	// the local pair: os_user is refused unless the deployment says it is
	// local, and beside an enforcement axis that claims a boundary.
	if err := checkAgentProfilePermissionMode(w.State.PermissionMode, sandboxEnforcement, w.Local); err != nil {
		return CnvProfile{}, 0, err
	}

	if w.ExpectedVersion != nil && *w.ExpectedVersion != p.Version {
		return CnvProfile{}, 0, ErrProfileVersionConflict
	}
	// A restore writes the snapshot's attachment list, and the published-only rule
	// is re-checked rather than trusted: a frozen snapshot is a statement about
	// 2026, and the rule it must still satisfy today is the one that keeps a draft
	// from reaching a launch because an old version happened to name it.
	if err := checkProfileAPMCollections(ctx, q, orgID, w.State.APMCollectionPins); err != nil {
		return CnvProfile{}, 0, err
	}
	collectionsJSON, cerr := ValidateAPMCollectionPins(w.State.APMCollectionPins)
	if cerr != nil {
		return CnvProfile{}, 0, cerr
	}
	newVersion := p.Version + 1
	snapshot, err := w.State.Marshal()
	if err != nil {
		return CnvProfile{}, 0, fmt.Errorf("postgres: encode agent profile version snapshot: %w", err)
	}
	if _, err := q.Exec(ctx, `
		UPDATE agent_profiles
		SET version = $1, name = $2, launcher_id = $3, permission_mode = $4,
		    apm_package_ref = $5, apm_target = $6, apm_lock_digest = $7, model = $8,
		    apm_collections = $12::jsonb, visuals_enabled = $13::boolean
		WHERE id = $9::uuid AND organization_id = $10::uuid AND version = $11::int`,
		newVersion, w.State.Name, w.State.LauncherID, w.State.PermissionMode,
		apmNullToAny(w.State.APMPackageRef), apmNullToAny(w.State.APMTarget), apmNullToAny(w.State.APMLockDigest),
		apmNullToAny(w.State.Model),
		profileID, orgID, p.Version, string(collectionsJSON), w.State.VisualsEnabled); err != nil {
		return CnvProfile{}, 0, fmt.Errorf("postgres: write agent profile version %d: %w", newVersion, err)
	}
	// ADR-0097 § 2's opt-in rule applies to a restore exactly as to a PATCH: the
	// snapshot freezes the flag, so a version-restore write that names the column
	// owes the same revoke the profile-write path runs — a write leaving the row
	// opted out ends the profile's live visuals tokens in the SAME transaction
	// (RevokeForProfileTx takes the caller's querier, so on a rolled-back restore
	// both the flag and the revocation are undone together; Resolve re-checks the
	// flag every call regardless, and the revoke is what makes the revocation a
	// fact of the write rather than a window until the next request).
	if !w.State.VisualsEnabled {
		if _, err := RevokeForProfileTx(ctx, q, profileID); err != nil {
			return CnvProfile{}, 0, err
		}
	}
	if _, err := q.Exec(ctx, `
		INSERT INTO agent_profile_versions
			(profile_id, organization_id, version, snapshot, created_by, created_at, note)
		VALUES ($1::uuid, $2::uuid, $3, $4::jsonb, $5, now(), $6)`,
		profileID, orgID, newVersion, snapshot, w.CreatedBy, w.Note); err != nil {
		return CnvProfile{}, 0, fmt.Errorf("postgres: append agent profile version %d: %w", newVersion, err)
	}
	p.Version = newVersion
	p.Name = w.State.Name
	p.LauncherID = w.State.LauncherID
	p.PermissionMode = w.State.PermissionMode
	p.APMPackageRef = apmAnyToStr(w.State.APMPackageRef)
	p.APMTarget = apmAnyToStr(w.State.APMTarget)
	p.APMLockDigest = apmAnyToStr(w.State.APMLockDigest)
	p.Model = apmAnyToStr(w.State.Model)
	p.APMCollectionPins = w.State.APMCollectionPins
	if p.APMCollectionPins == nil {
		p.APMCollectionPins = []APMCollectionPin{}
	}
	p.VisualsEnabled = w.State.VisualsEnabled
	return p, newVersion, nil
}

// apmNullToAny converts a nullable APm coordinate into the ""-means-NULL
// encoding the agent_profiles columns use, or nil for JSON null.
func apmNullToAny(s *string) any {
	if s == nil || *s == "" {
		return nil
	}
	return *s
}

// apmAnyToStr converts a ""-means-NULL coordinate back into the nullable twin.
func apmAnyToStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// apmAnyToPtr converts a ""-means-NULL coordinate into the nullable twin.
func apmAnyToPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ListAgentProfileVersions answers GET /api/v1/agent-profiles/{profileId}/versions:
// every version of one profile, oldest first, for the app-shell's version
// history panel. Visible to any member of the owning organization (the listing
// is not a write), invisible to everybody else (cross-organization → not-found).
func (s *CnvStore) ListAgentProfileVersions(ctx context.Context, c Caller, profileID string) ([]AgentProfileVersion, error) {
	if err := prjRequireCaller(c); err != nil {
		return nil, err
	}
	if !prjValidUUID(profileID) {
		return nil, ErrProfileNotFound
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT v.id::text, v.profile_id::text, v.organization_id::text, v.version,
		       v.snapshot, v.created_by, v.created_at, v.note
		FROM agent_profile_versions v
		WHERE v.profile_id = $1::uuid AND v.organization_id = $2::uuid
		ORDER BY v.version ASC`, profileID, c.OrganizationID)
	if err != nil {
		return nil, fmt.Errorf("postgres: list agent profile versions: %w", err)
	}
	defer rows.Close()
	var out []AgentProfileVersion
	for rows.Next() {
		var v AgentProfileVersion
		var snapshot []byte
		if err := rows.Scan(&v.ID, &v.ProfileID, &v.OrganizationID, &v.Version,
			&snapshot, &v.CreatedBy, &v.CreatedAt, &v.Note); err != nil {
			return nil, fmt.Errorf("postgres: scan agent profile version: %w", err)
		}
		v.Snapshot = snapshot
		v.CreatedAt = v.CreatedAt.UTC()
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: read agent profile versions: %w", err)
	}
	return out, nil
}

// GetAgentProfileVersion answers GET /api/v1/agent-profiles/{profileId}/versions/{version}:
// one frozen version of one profile. The version is a key into the history, not
// a mutable row; a version that no profile carried answers not-found.
func (s *CnvStore) GetAgentProfileVersion(ctx context.Context, c Caller, profileID string, version int) (AgentProfileVersion, error) {
	if err := prjRequireCaller(c); err != nil {
		return AgentProfileVersion{}, err
	}
	if !prjValidUUID(profileID) || version < 1 {
		return AgentProfileVersion{}, ErrAgentProfileVersionNotFound
	}
	var v AgentProfileVersion
	var snapshot []byte
	err := s.Pool.QueryRow(ctx, `
		SELECT v.id::text, v.profile_id::text, v.organization_id::text, v.version,
		       v.snapshot, v.created_by, v.created_at, v.note
		FROM agent_profile_versions v
		WHERE v.profile_id = $1::uuid AND v.organization_id = $2::uuid AND v.version = $3::int`,
		profileID, c.OrganizationID, version).
		Scan(&v.ID, &v.ProfileID, &v.OrganizationID, &v.Version, &snapshot, &v.CreatedBy, &v.CreatedAt, &v.Note)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return AgentProfileVersion{}, ErrAgentProfileVersionNotFound
		}
		return AgentProfileVersion{}, fmt.Errorf("postgres: get agent profile version: %w", err)
	}
	v.Snapshot = snapshot
	v.CreatedAt = v.CreatedAt.UTC()
	return v, nil
}

// RestoreAgentProfileVersion is the write behind POST
// /api/v1/agent-profiles/{profileId}/versions/{version}/restore (ADR-0058):
// "restore version n" is a new write whose snapshot equals version n's snapshot
// and lands as the profile's next version — history is append-only, so the
// restore gains a version rather than rewriting one, and the version it restored
// from stays readable as the state the new version froze.
//
// The restore carries the caller's current optimistic token (the same CAS the
// patch path applies, ADR-0058): it reads the version's snapshot, asks to write
// it under the token the profile row currently holds, and CommitAgentProfileWrite
// refuses with ErrProfileVersionConflict when a concurrent write moved the token
// in between — the client then re-reads the history instead of retrying blind.
//
// Because a restore WRITES the launch descriptor, it moves the permission axis,
// so it is ADR-0096 § 2.4's guard-1 subject exactly as a create is: this method
// is the TEAM restore, and a frozen snapshot naming `os_user` refuses it with
// permission_mode_invalid. A local deployment restores through
// RestoreAgentProfileVersionLocal with the fact true — armed by the same
// deployment seam that arms a create (internal/api/server.go's
// LocalProfileStore), which is what lets a local profile's own history come
// back without letting any other deployment land it.
func (s *CnvStore) RestoreAgentProfileVersion(ctx context.Context, c Caller, profileID string, version int) (CnvProfile, int, error) {
	return s.restoreAgentProfileVersion(ctx, c, profileID, version, false)
}

// RestoreAgentProfileVersionLocal is the restore with ADR-0096 § 2.4's
// deployment fact in hand. `local` false is byte-identical to
// RestoreAgentProfileVersion; true admits a snapshot naming `os_user`, and the
// mode's OWN pair rule still applies — a profile row whose enforcement axis
// says `required` refuses the mode however the deployment answers, because the
// contradiction is the row's, not the deployment's.
func (s *CnvStore) RestoreAgentProfileVersionLocal(ctx context.Context, c Caller, profileID string, version int, local bool) (CnvProfile, int, error) {
	return s.restoreAgentProfileVersion(ctx, c, profileID, version, local)
}

func (s *CnvStore) restoreAgentProfileVersion(ctx context.Context, c Caller, profileID string, version int, local bool) (CnvProfile, int, error) {
	if err := prjRequireCaller(c); err != nil {
		return CnvProfile{}, 0, err
	}
	if !prjValidUUID(profileID) || version < 1 {
		return CnvProfile{}, 0, ErrAgentProfileVersionNotFound
	}
	var v AgentProfileVersion
	var snapshot []byte
	err := s.Pool.QueryRow(ctx, `
		SELECT v.id::text, v.profile_id::text, v.organization_id::text, v.version,
		       v.snapshot, v.created_by, v.created_at, v.note
		FROM agent_profile_versions v
		WHERE v.profile_id = $1::uuid AND v.organization_id = $2::uuid AND v.version = $3::int`,
		profileID, c.OrganizationID, version).
		Scan(&v.ID, &v.ProfileID, &v.OrganizationID, &v.Version, &snapshot, &v.CreatedBy, &v.CreatedAt, &v.Note)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CnvProfile{}, 0, ErrAgentProfileVersionNotFound
		}
		return CnvProfile{}, 0, fmt.Errorf("postgres: get agent profile version for restore: %w", err)
	}
	var state AgentProfileSnapshot
	if err := json.Unmarshal(snapshot, &state); err != nil {
		return CnvProfile{}, 0, fmt.Errorf("postgres: decode agent profile version snapshot: %w", err)
	}
	var current CnvProfile
	if err := s.Pool.QueryRow(ctx, `
		SELECT version, visuals_enabled FROM agent_profiles
		WHERE id = $1::uuid AND organization_id = $2::uuid`, profileID, c.OrganizationID).
		Scan(&current.Version, &current.VisualsEnabled); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return CnvProfile{}, 0, ErrProfileNotFound
		}
		return CnvProfile{}, 0, fmt.Errorf("postgres: read agent profile version for restore: %w", err)
	}
	p, newVersion, err := CommitAgentProfileWrite(ctx, s.Pool, profileID, c.OrganizationID, AgentProfileWrite{
		State:           state,
		ExpectedVersion: &current.Version,
		CreatedBy:       c.UserID,
		Note:            nil,
		// The deployment fact this write needs, from the caller (ADR-0096 § 2.4).
		// False is the team restore, where a snapshot naming os_user refuses;
		// true is the local deployment restoring its own history.
		Local: local,
	})
	if err != nil {
		return CnvProfile{}, 0, err
	}
	// ADR-0097 § 2's audit rule reads a restore like any other move of the flag:
	// "every enablement change writes agent_profile.visuals.changed", and a
	// restore that lands a snapshot with the flag the other way IS a change.
	// CommitAgentProfileWrite already revoked the profile's live tokens inside
	// this same transaction when the restore landed off; the audit row is
	// appended on the success path — a restore's state, history and revoke are
	// one CAS-guarded write, and a journal row that names a version the history
	// never landed would be worse than none. The flag comparison uses the
	// pre-write read above and the landed p; a concurrent move lost the CAS (the
	// write refused), so the pair cannot disagree.
	if p.VisualsEnabled != current.VisualsEnabled {
		audit, err := s.Pool.Begin(ctx)
		if err != nil {
			return CnvProfile{}, 0, fmt.Errorf("postgres: begin visuals restore audit: %w", err)
		}
		defer func() { _ = audit.Rollback(ctx) }()
		if _, err := AppendEvent(ctx, audit, visualsChangedEvent(
			c.OrganizationID, profileID, newVersion, current.VisualsEnabled, p.VisualsEnabled, c.UserID)); err != nil {
			return CnvProfile{}, 0, err
		}
		if err := audit.Commit(ctx); err != nil {
			return CnvProfile{}, 0, fmt.Errorf("postgres: commit visuals restore audit: %w", err)
		}
	}
	return p, newVersion, nil
}

// RestoreAgentProfileVersionLocal is internal/api's profileLocalRestorer seam:
// the restore route's write with ADR-0096 § 2.4's deployment fact attached.
//
// It exists because the fact has no request body to ride in on. The restore
// route calls ProfileStore.RestoreAgentProfileVersion, whose signature is the
// contract's; only the WRAPPER the local mount puts on that store (api's
// LocalProfileStore) knows which deployment it is on, and this is the door it
// walks through. A store that implements nothing keeps the team behaviour, so
// the seam arms the local profile's own history and widens nothing else: the
// mode's pair rule (a row saying `required` may not carry `os_user`) is the
// store's own and applies to both arms alike.
func (a APIConversationStore) RestoreAgentProfileVersionLocal(ctx context.Context, c api.Caller, profileID string, version int, local bool) (api.AgentProfileView, int, error) {
	s, err := a.store()
	if err != nil {
		return api.AgentProfileView{}, 0, err
	}
	profile, newVersion, err := s.RestoreAgentProfileVersionLocal(ctx, prjAPICaller(c), profileID, version, local)
	if err != nil {
		return api.AgentProfileView{}, 0, cnvProfileAPIErr(err)
	}
	return cnvProfileView(profile), newVersion, nil
}
