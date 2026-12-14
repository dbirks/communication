package postgres

// ADR-0054 amendment 1 (server-side APM lock, implementation): the durable
// lock-request queue and its two worker-side fences, plus the control-plane
// reads behind POST /api/v1/agent-profiles/{profileId}/apm/lock and
// GET .../apm/lock.
//
// The rules this file carries are the ones the rest of the package already
// states for the turn and attempt claims, restated for the lock:
//
//   - The permission predicate is part of the SQL. agent_profiles is
//     organization-scoped, so the create read is org-scoped (invisible subject →
//     not-found) and the write right is the organization admin's — the same
//     library-role gate the PATCH triple uses.
//   - State + its journal row in ONE transaction (ADR-0013): the profile's
//     digest + contents summary and the agent.profile.apm_locked append ride the
//     same transaction as the request's done/failed transition. A resolve that
//     failed writes only the failed status — the profile keeps whatever digest
//     (if any) it already holds, and the launch gate stays authoritative.
//   - An invisible profile is not found, never an empty answer (ADR-0014 §3).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dbirks/communication/internal/agent/apm"
	"github.com/dbirks/communication/internal/events"
	"github.com/dbirks/communication/internal/worker"
)

// apmLockStatusClaimed / apmLockStatusDone / apmLockStatusFailed / apmLockStatusQueued
// are the apm_lock_requests.status CHECK values (migration 00013). The empty
// status a "no request yet" read answers is owned by the api layer, not here.
const (
	apmLockStatusQueued  = "queued"
	apmLockStatusClaimed = "claimed"
	apmLockStatusDone    = "done"
	apmLockStatusFailed  = "failed"
)

// apmLockClaimSQL is the lock-request claim, written in the same shape as the
// turn and attempt claims: FOR UPDATE SKIP LOCKED over the due rows, lease from
// now + DefaultAPMLockResolveTimeout, one row. The due predicate re-reads a
// claimed row once its lease has expired, so a worker that died mid-resolve
// leaves the lock to be retried by whoever next asks for it — the lease is the
// same arithmetic the fenced writes use elsewhere.
const apmLockClaimSQL = `
	UPDATE apm_lock_requests r
	SET status = 'claimed',
	    claimed_by = $1::uuid,
	    lease_expires_at = now() + make_interval(secs => $2::double precision),
	    updated_at = now()
	FROM (
		SELECT r2.id AS request_id
		FROM apm_lock_requests r2
		WHERE r2.status = 'queued'
		   OR (r2.status = 'claimed' AND r2.lease_expires_at IS NOT NULL AND r2.lease_expires_at < now())
		ORDER BY r2.created_at, r2.id
		FOR UPDATE OF r2 SKIP LOCKED
		LIMIT 1
	) w
	WHERE r.id = w.request_id
	RETURNING r.id, r.profile_id::text, r.organization_id::text, r.package_ref, r.target, r.claimed_by::text, r.lease_expires_at, r.status, r.deps::text`

// ClaimAPMLockRequest wins at most one due lock request for workerID. The claim
// itself is the pinned single statement; the worker id comes back on the row and
// the caller keys its resolve at the pin the row names.
func (s *TurnStore) ClaimAPMLockRequest(ctx context.Context, workerID string) (worker.APMLockClaim, bool, error) {
	var (
		c          worker.APMLockClaim
		requestID  string
		profileID  string
		orgID      string
		packageRef string
		target     string
		owner      string
		status     string
		depsText   string
	)
	err := s.Pool.QueryRow(ctx, apmLockClaimSQL, workerID, worker.DefaultAPMLockResolveTimeout.Seconds()).
		Scan(&requestID, &profileID, &orgID, &packageRef, &target, &owner, &c.LeaseExpiresAt, &status, &depsText)
	if err != nil && errors.Is(err, pgx.ErrNoRows) {
		return worker.APMLockClaim{}, false, nil
	}
	if err != nil {
		return worker.APMLockClaim{}, false, fmt.Errorf("postgres: claim apm lock: %w", err)
	}
	deps, derr := decodeAPMLockDeps([]byte(depsText))
	if derr != nil {
		return worker.APMLockClaim{}, false, derr
	}
	c.RequestID = requestID
	c.ProfileID = profileID
	c.OrganizationID = orgID
	c.PackageRef = packageRef
	c.Deps = deps
	c.Target = target
	c.WorkerID = owner
	return c, true, nil
}

// decodeAPMLockDeps reads an apm_lock_requests.deps column into the dependency
// list the resolve installs. A malformed row refuses the CLAIM rather than
// resolving a smaller set than the request recorded: a digest computed over
// something else would then be stored as this profile's lock.
func decodeAPMLockDeps(raw []byte) ([]apm.Dep, error) {
	if len(raw) == 0 || string(raw) == "[]" || string(raw) == "null" {
		return nil, nil
	}
	var deps []apm.Dep
	if err := json.Unmarshal(raw, &deps); err != nil {
		return nil, fmt.Errorf("postgres: decode apm lock deps: %w", err)
	}
	return deps, nil
}

// apmLockRequest is one apm_lock_requests row as the store answers it: the
// pending/claimed/done/failed state plus the bounded failure detail.
type apmLockRequest struct {
	RequestID string
	ProfileID string
	Status    string
	Error     string
}

// apmLockContentsJSON is the wire shape of agent_profiles.apm_contents_summary
// (migration 00013): the names-only lock summary the resolve computed, in the
// {skills, instructions, mcp_servers, skill_refs, truncated} shape the
// AgentProfileView exposes. It is a summary, not a payload.
//
// skill_refs is ADR-0084's addition: per-skill attribution, [{skill, from_ref}],
// naming which dependency of the flattened set owns each deployed skill name. It
// exists because two attached collections CAN ship one skill name and APM settles
// that by install order rather than by an error — so the app can show which one
// won ("overridden by …") instead of hiding a rule the operator can neither see
// nor guess. What APM decided is reported, never reinterpreted: the list below is
// the lock's own, and the order that decided it is the profile's attach order.
type apmLockContentsJSON struct {
	Skills       []string          `json:"skills"`
	Instructions []string          `json:"instructions"`
	MCPServers   []string          `json:"mcp_servers"`
	SkillRefs    []apmSkillRefJSON `json:"skill_refs,omitempty"`
	Truncated    bool              `json:"truncated"`
}

// apmSkillRefJSON is one attribution row. `from_ref` is empty when the lock named
// no owning dependency for that skill — honest, not a guess.
type apmSkillRefJSON struct {
	Skill   string `json:"skill"`
	FromRef string `json:"from_ref"`
}

func (c apmLockContentsJSON) marshal() ([]byte, error) {
	return json.Marshal(c)
}

// apmLockBoundedError caps the failure detail a worker-reported resolve error
// may carry into the apm_lock_requests.error column: a resolve's stderr tail is
// already bounded upstream, and this is the second bound so a long stream can
// never become a journal-adjacent row.
func apmLockBoundedError(err error) string {
	return boundedErrorText(err, 512)
}

// CompleteAPMLockRequest closes a claimed lock request in one transaction and
// reports the resolve outcome. The fence is the same one a turn fence uses: the
// request row is locked and the (status, worker) pair must still be ours, or the
// write is refused with ErrLeaseLost and nothing lands.
func (s *TurnStore) CompleteAPMLockRequest(ctx context.Context, c worker.APMLockClaim, result *apm.ResolveResult, resolveErr error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin complete apm lock: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var status, claimedBy string
	var lease *time.Time
	if err := tx.QueryRow(ctx,
		`SELECT status, claimed_by::text, lease_expires_at FROM apm_lock_requests WHERE id = $1::uuid FOR UPDATE`,
		c.RequestID).Scan(&status, &claimedBy, &lease); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return worker.ErrLeaseLost
		}
		return fmt.Errorf("postgres: fence apm lock %s: %w", c.RequestID, err)
	}
	if status != apmLockStatusClaimed || claimedBy != c.WorkerID {
		return worker.ErrLeaseLost
	}

	if resolveErr != nil {
		if _, err := tx.Exec(ctx,
			`UPDATE apm_lock_requests SET status = $2, error = $3, updated_at = now() WHERE id = $1::uuid`,
			c.RequestID, apmLockStatusFailed, apmLockBoundedError(resolveErr)); err != nil {
			return fmt.Errorf("postgres: fail apm lock %s: %w", c.RequestID, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("postgres: commit fail apm lock %s: %w", c.RequestID, err)
		}
		return nil
	}
	if result == nil {
		if _, err := tx.Exec(ctx,
			`UPDATE apm_lock_requests SET status = $2, error = $3, updated_at = now() WHERE id = $1::uuid`,
			c.RequestID, apmLockStatusFailed, apmLockBoundedError(errors.New("apm: resolve reported success without a result"))); err != nil {
			return fmt.Errorf("postgres: fail apm lock %s: %w", c.RequestID, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("postgres: commit fail apm lock %s: %w", c.RequestID, err)
		}
		return nil
	}

	refs := make([]apmSkillRefJSON, 0, len(result.Contents.SkillRefs))
	for _, r := range result.Contents.SkillRefs {
		refs = append(refs, apmSkillRefJSON{Skill: r.Skill, FromRef: r.FromRef})
	}
	contents := apmLockContentsJSON{
		Skills:       result.Contents.Skills,
		Instructions: result.Contents.Instructions,
		MCPServers:   result.Contents.MCPServers,
		SkillRefs:    refs,
		Truncated:    result.Contents.Truncated,
	}
	contentsJSON, err := contents.marshal()
	if err != nil {
		return fmt.Errorf("postgres: encode apm lock contents summary: %w", err)
	}
	// ADR-0058: recording a lock is a profile write — it lands the pin the
	// resolve just verified (the digest it reported) and appends the version row
	// in this same transaction, so a lock that lands also moves the token.
	var lockP CnvProfile
	var lockPinsText string
	if err := tx.QueryRow(ctx, `
		SELECT id::text, organization_id::text, name, launcher_id, permission_mode, created_at, version,
		       COALESCE(apm_package_ref, ''), COALESCE(apm_target, ''), COALESCE(apm_lock_digest, ''),
		       COALESCE(apm_collections, '[]'::jsonb)::text, visuals_enabled
		FROM agent_profiles
		WHERE id = $1::uuid AND organization_id = $2::uuid`,
		c.ProfileID, c.OrganizationID).Scan(&lockP.ID, &lockP.OrganizationID, &lockP.Name, &lockP.LauncherID,
		&lockP.PermissionMode, &lockP.CreatedAt, &lockP.Version,
		&lockP.APMPackageRef, &lockP.APMTarget, &lockP.APMLockDigest, &lockPinsText,
		&lockP.VisualsEnabled); err != nil {
		return fmt.Errorf("postgres: read agent profile for apm lock %s: %w", c.RequestID, err)
	}
	lockPins, err := DecodeAPMCollectionPins([]byte(lockPinsText))
	if err != nil {
		return err
	}
	lockVersion := lockP.Version + 1
	// The version this lock lands freezes the attachment list too (ADR-0084):
	// a digest is meaningless without the list it covers, and a version row that
	// recorded the digest but not the list would be a version that could not be
	// re-resolved — which is the whole reason the history freezes the ref.
	//
	// The DIGEST is the resolve's own value, not the row's. `lockP` was read
	// before the UPDATE below, so its digest member is the state this write is
	// leaving, and freezing it wrote a version whose whole content — the lock —
	// it did not record. Deployed finding 2026-11-11: every lock version of a
	// profile read `no change` in the app's history, because the version beside
	// the digest really did carry the pre-lock state (ADR-0058: a version
	// records the state it landed, never the state it found).
	frozenDigest := result.LockDigest
	lockSnapshot, err := AgentProfileSnapshot{
		Name:              lockP.Name,
		LauncherID:        lockP.LauncherID,
		PermissionMode:    lockP.PermissionMode,
		APMPackageRef:     apmAnyToPtr(lockP.APMPackageRef),
		APMTarget:         apmAnyToPtr(lockP.APMTarget),
		APMLockDigest:     &frozenDigest,
		APMCollectionPins: lockPins,
		// ADR-0097 § 2 (V-enable): the version a lock records freezes the
		// profile's real visuals flag. The worker's digest write carries no model
		// (that gap predates this change and rides the restore's null-means-clear
		// rule); the flag is NOT NULL, so omitting it here would make restoring
		// this version silently opt an opted-in profile out of visuals — and the
		// restore's own revoke arm would spend its live tokens for it.
		VisualsEnabled: lockP.VisualsEnabled,
	}.Marshal()
	if err != nil {
		return fmt.Errorf("postgres: encode apm lock version snapshot: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE agent_profiles
		SET apm_lock_digest = $1, apm_contents_summary = $2::jsonb, version = $3
		WHERE id = $4::uuid AND organization_id = $5::uuid`,
		result.LockDigest, contentsJSON, lockVersion, c.ProfileID, c.OrganizationID); err != nil {
		return fmt.Errorf("postgres: record apm lock %s: %w", c.RequestID, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO agent_profile_versions
			(profile_id, organization_id, version, snapshot, created_by, created_at, note)
		VALUES ($1::uuid, $2::uuid, $3, $4::jsonb, $5, now(), $6)`,
		c.ProfileID, c.OrganizationID, lockVersion, lockSnapshot, c.WorkerID, nil); err != nil {
		return fmt.Errorf("postgres: append apm lock version %s: %w", c.RequestID, err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE apm_lock_requests SET status = $2, error = NULL, updated_at = now() WHERE id = $1::uuid`,
		c.RequestID, apmLockStatusDone); err != nil {
		return fmt.Errorf("postgres: complete apm lock %s: %w", c.RequestID, err)
	}
	if _, err := AppendEvent(ctx, tx, events.New{
		Type:           events.TypeAgentProfileAPMLocked,
		OrganizationID: c.OrganizationID,
		Actor:          events.Actor{Kind: events.ActorKindWorker, ID: c.WorkerID},
		Payload: events.AgentProfileAPMLockedPayload{
			ProfileID:     c.ProfileID,
			APMPackageRef: c.PackageRef,
			APMTarget:     c.Target,
			APMLockDigest: result.LockDigest,
			// The set this digest covers (ADR-0084), in install order. One
			// digest now summarizes many packages; without the list the row
			// would say "something was locked" instead of what.
			Deps:        apm.RefsOf(c.Deps),
			ResolvedRef: result.ResolvedRef,
			Commit:      result.Commit,
			APMVersion:  result.APMVersion,
		},
	}); err != nil {
		return fmt.Errorf("postgres: append apm lock event %s: %w", c.RequestID, err)
	}
	// ADR-0058: the lock's digest write landed a version — recorded on the
	// state event it moved, in the same transaction as the lock outcome.
	if _, err := AppendEvent(ctx, tx, events.New{
		Type:           events.TypeAgentProfileUpdated,
		OrganizationID: c.OrganizationID,
		Actor:          events.Actor{Kind: events.ActorKindWorker, ID: c.WorkerID},
		Payload: events.AgentProfileUpdatedPayload{
			ProfileID:      c.ProfileID,
			Version:        lockVersion,
			APMPackageRef:  c.PackageRef,
			APMTarget:      c.Target,
			APMLockDigest:  result.LockDigest,
			APMPinCleared:  c.PackageRef == "" && len(c.Deps) == 0,
			APMCollections: collectionPinPayloads(lockPins),
		},
	}); err != nil {
		return fmt.Errorf("postgres: append apm lock version event %s: %w", c.RequestID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres: commit complete apm lock %s: %w", c.RequestID, err)
	}
	return nil
}

// boundedErrorText caps err's message into the bounded failure detail.
func boundedErrorText(err error, max int) string {
	text := err.Error()
	if len(text) > max {
		return text[:max]
	}
	return text
}

// --- control-plane reads: create + latest status -----------------------

// CreateAPMLockRequest queues an APM lock resolve for one profile: the caller
// must hold the organization admin's write right (the library role), the profile
// must carry an apm_target, and it must carry SOMETHING to lock — its own
// apm_package_ref, an attached collection, or both. The missing coordinate stays
// the ADR-0030 half-pin refusal under the ADR-0030 code, so a lock can never be
// dispatched for a pin that does not exist.
//
// What the row stores is the FLATTENED dependency list (ADR-0084), computed here
// through the same apm.FlattenProfile the worker stages with. That is deliberate:
// the request then states a fixed set of pinned coordinates, so editing a
// collection between queueing a lock and claiming it cannot move the digest under
// somebody's feet. The operator locks the set they looked at; Stage later refuses
// any checkout whose lock does not agree with it.
func (s *CnvStore) CreateAPMLockRequest(ctx context.Context, c Caller, profileID string) (apmLockRequest, error) {
	if err := prjRequireCaller(c); err != nil {
		return apmLockRequest{}, err
	}
	p, err := cnvProfileRow(ctx, s.Pool, profileID, c.OrganizationID)
	if err != nil {
		return apmLockRequest{}, err
	}
	if !c.IsOrgAdmin {
		return apmLockRequest{}, ErrProfileForbidden
	}
	if p.APMTarget == "" || (p.APMPackageRef == "" && len(p.APMCollectionPins) == 0) {
		return apmLockRequest{}, profileRefused(ProfileCodeAPMIncomplete,
			"an apm lock needs an apm_target and something to lock — an apm_package_ref, an attached collection, or both (ADR-0084).")
	}
	// The attachments are resolved to their entries and flattened BEFORE the row
	// is inserted: a revision row that has gone refuses the queueing here, with
	// the collection's identity in the message, rather than landing a request a
	// worker would fail minutes later with a resolve error nobody can read.
	revisions, err := APMCollectionRevisionsFor(ctx, s.Pool, c.OrganizationID, p.APMCollectionPins)
	if err != nil {
		return apmLockRequest{}, err
	}
	deps, err := apm.FlattenProfile(revisions, p.APMPackageRef)
	if err != nil {
		return apmLockRequest{}, err
	}
	depsJSON, err := json.Marshal(deps)
	if err != nil {
		return apmLockRequest{}, fmt.Errorf("postgres: encode apm lock deps: %w", err)
	}
	var req apmLockRequest
	var errText *string
	if err := s.Pool.QueryRow(ctx, `
		INSERT INTO apm_lock_requests (organization_id, profile_id, package_ref, target, status, deps)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6::jsonb)
		RETURNING id::text, status, error`,
		c.OrganizationID, p.ID, p.APMPackageRef, p.APMTarget, apmLockStatusQueued, string(depsJSON)).
		Scan(&req.RequestID, &req.Status, &errText); err != nil {
		return apmLockRequest{}, fmt.Errorf("postgres: create apm lock: %w", err)
	}
	req.ProfileID = p.ID
	if errText != nil {
		req.Error = *errText
	}
	return req, nil
}

// GetAPMLockRequest returns the latest lock request of one profile, newest
// first (created_at, then id — uuidv7 ids are time-ordered). The answer is
// org-scoped through the same profile read the write paths use, so a profile in
// another organization is not found rather than read.
func (s *CnvStore) GetAPMLockRequest(ctx context.Context, c Caller, profileID string) (apmLockRequest, error) {
	if err := prjRequireCaller(c); err != nil {
		return apmLockRequest{}, err
	}
	if _, err := cnvProfileRow(ctx, s.Pool, profileID, c.OrganizationID); err != nil {
		return apmLockRequest{}, err
	}
	var req apmLockRequest
	var errorText *string
	err := s.Pool.QueryRow(ctx, `
		SELECT id::text, status, error FROM apm_lock_requests
		WHERE profile_id = $1::uuid AND organization_id = $2::uuid
		ORDER BY created_at DESC, id DESC
		LIMIT 1`, profileID, c.OrganizationID).Scan(&req.RequestID, &req.Status, &errorText)
	if errors.Is(err, pgx.ErrNoRows) {
		// No lock request has ever been made for this profile: the honest answer is
		// the unlocked state, which the caller already reads off apm_contents.
		return apmLockRequest{RequestID: "", Status: "", Error: ""}, nil
	}
	if err != nil {
		return apmLockRequest{}, fmt.Errorf("postgres: get apm lock: %w", err)
	}
	req.ProfileID = profileID
	if errorText != nil {
		req.Error = *errorText
	}
	return req, nil
}
