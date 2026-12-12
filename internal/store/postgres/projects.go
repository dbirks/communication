package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dbirks/communication/internal/api"
	"github.com/dbirks/communication/internal/authz"
	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/events"
)

// Errors returned by the project store. Callers map these to HTTP statuses;
// everything else is an infrastructure failure worth logging.
var (
	// ErrProjectNotFound means the project does not exist, or the caller may
	// not be told that it does: the two cases return the same error so that
	// project existence never leaks across membership (ADR-0014 §3).
	ErrProjectNotFound = errors.New("postgres: project not found")

	// ErrConflict means a unique constraint stopped the write — a duplicate
	// project slug in the organization or a duplicate repository name in the
	// project.
	ErrConflict = errors.New("postgres: unique constraint violation")

	// ErrInvalidAgentProfile is ADR-0086's reference-rule refusal: the
	// default_agent_profile_id a project patch named is not an agent profile
	// of that project's organization (another organization's profile, a deleted
	// one, or an id that names nothing). The API maps it to
	// 400 invalid_agent_profile — never 404, because a project patch may say
	// "no such profile" without revealing which organization owns one.
	ErrInvalidAgentProfile = errors.New("postgres: agent profile is not in this project's organization")
)

// Caller identifies the human on the other side of a store call. It carries
// no secrets and is never built from client-supplied ids: the API layer fills
// it from the authenticated principal.
type Caller struct {
	UserID         string
	OrganizationID string
	IsOrgAdmin     bool
}

// Project is a project plus the calling user's role in it (MyRole). An
// organization admin with no explicit membership is reported as maintainer,
// matching Project.my_role in api/openapi.yaml.
type Project struct {
	ID             string
	OrganizationID string
	Slug           string
	Name           string
	Description    string
	CreatedAt      time.Time
	Version        int
	MyRole         string
	// AgentMailEnabled is the ADR-0072 project setting: chats in this
	// project may ask the agent of another repo in the project. Default off.
	AgentMailEnabled bool
	// Color is `projects.color` as stored: "" means nobody chose one yet
	// (ADR-0078 — the column is NULLable precisely so an invented default is
	// never mistaken for a maintainer's pick). The wire view renders that
	// absence through the deterministic palette fallback.
	Color string
	// DefaultAgentProfileID is ADR-0086's project default: `projects.
	// default_agent_profile_id` as stored, nil for "no default". The two are
	// pointers precisely because absence is the state the UI branches on (fall
	// back to the person's last choice, then the first profile) and a "" would
	// make an unset default look like a corrupt id.
	DefaultAgentProfileID *string
	// DefaultAgentProfileName is the joined display name of that profile
	// (agent_profiles.name), nil when there is no default. Read-only: the write
	// path takes the id, and the name travels so one read answers the chip
	// without a second round-trip to /agent-profiles.
	DefaultAgentProfileName *string
	// OrchestratorProfileID / OrchestratorProfileName are ADR-0095's project
	// orchestrator profile (nil: no orchestrator) and its joined name.
	OrchestratorProfileID   *string
	OrchestratorProfileName *string
}

// Repository is a git remote attached to a project.
type Repository struct {
	ID            string
	ProjectID     string
	Name          string
	GitURL        string
	DefaultBranch string
	CreatedAt     time.Time
	// CredentialSecretID is the ADR-0061 GitHub credential: the
	// integration_broker secret this repository's clone/fetch/issue reads
	// resolve through. Empty means none — anonymous, today's default.
	CredentialSecretID string
	// EnvironmentOverride is ADR-0093's repository environment override as
	// stored: "auto" (detection), "none" (never prepare) or one kind. The
	// column is NOT NULL DEFAULT 'auto' (migration 00037), so this is always
	// one of those words, never empty.
	EnvironmentOverride string
	// OrchestratorAnswers is ADR-0095's answer level (off | routine | all).
	OrchestratorAnswers string
}

// Member is a project membership with the member's display name resolved.
type Member struct {
	UserID      string
	DisplayName string
	Role        string
}

// RepositoryPatch is the body of the repository PATCH route in store form
// (ADR-0061's credential and ADR-0093's environment override). Every field is
// nil when the request did not name it — "absent" is a state distinct from
// every value — and a body naming neither is refused before any write. A
// non-nil CredentialSecretID of "" is the explicit clear (JSON null); a non-
// nil EnvironmentOverride carries the canonical override word, already
// validated by environment.ParseOverride ("" is not canonical here: it is
// "absent", and the default is "auto").
type RepositoryPatch struct {
	CredentialSecretID  *string
	EnvironmentOverride *string
	// OrchestratorAnswers is ADR-0095's answer level, already validated.
	OrchestratorAnswers *string
}

// ProjectStore reads and writes projects, repositories and memberships and
// appends the journal rows that accompany every one of those writes. It is
// stateless: any replica may run it against the same pool (ADR-0014).
type ProjectStore struct {
	Pool *pgxpool.Pool
}

// prjQuerier is the narrow shape ProjectStore needs: *pgxpool.Pool and pgx.Tx
// both satisfy it, so one read path serves both the standalone case and the
// case where the read happens inside a write transaction.
type prjQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// prjProjectSelect is the shared visibility-scoped project read. $1 is the
// caller's user id (the membership join), $2 the caller's organization and $3
// whether the caller is an organization admin, which lets an admin see every
// project in the organization without holding a membership.
// The agent_profiles LEFT JOIN (ADR-0086) is on a primary key and never
// multiplies rows: a project names at most one profile, and the FK
// (migration 00036) makes that one row exist or the column is NULL.
const prjProjectSelect = `
	SELECT p.id, p.organization_id, p.slug, p.name, p.description, p.created_at, p.version,
	       p.agent_mail_enabled,
	       COALESCE(m.role, 'maintainer'),
	       COALESCE(p.color, ''),
	       p.default_agent_profile_id::text,
	       ap.name,
	       p.orchestrator_profile_id::text,
	       op.name
	FROM projects p
	LEFT JOIN memberships m ON m.project_id = p.id AND m.user_id = $1::uuid
	LEFT JOIN agent_profiles ap ON ap.id = p.default_agent_profile_id
	LEFT JOIN agent_profiles op ON op.id = p.orchestrator_profile_id
	WHERE p.organization_id = $2::uuid
	  AND ($3::boolean OR m.user_id IS NOT NULL)`

// prjProjectSelectOne is the same read narrowed to one project id ($4).
const prjProjectSelectOne = prjProjectSelect + `
	  AND p.id = $4::uuid`

const prjRepositorySelect = `
	SELECT id, project_id::text, name, git_url, default_branch, created_at,
	       COALESCE(credential_secret_id::text, ''), environment_override, orchestrator_answers
	FROM repositories
	WHERE project_id = $1::uuid
	ORDER BY name, id`

const prjMemberSelect = `
	SELECT m.user_id::text, u.display_name, m.role
	FROM memberships m
	JOIN users u ON u.id = m.user_id
	WHERE m.project_id = $1::uuid
	ORDER BY u.display_name, m.user_id`

// ListProjects returns the projects the caller may see in their
// organization — everything for an org admin, otherwise only where they hold
// a membership — newest first (api/openapi.yaml listProjects).
func (s *ProjectStore) ListProjects(ctx context.Context, c Caller) ([]Project, error) {
	if err := prjRequireCaller(c); err != nil {
		return nil, err
	}
	rows, err := s.Pool.Query(ctx, prjProjectSelect+`
	ORDER BY p.created_at DESC, p.id DESC`, c.UserID, c.OrganizationID, c.IsOrgAdmin)
	if err != nil {
		return nil, fmt.Errorf("postgres: list projects: %w", err)
	}
	defer rows.Close()

	out := make([]Project, 0, 8)
	for rows.Next() {
		p, err := prjScanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: read projects: %w", err)
	}
	return out, nil
}

// CreateProject inserts the project, makes the creator its maintainer and
// appends the project.created journal row — in one transaction, so a
// half-created project (or a project with no event) cannot exist. A duplicate
// slug in the organization is ErrConflict.
func (s *ProjectStore) CreateProject(ctx context.Context, c Caller, name, slug, description string) (Project, error) {
	if err := prjRequireCaller(c); err != nil {
		return Project{}, err
	}
	if strings.TrimSpace(name) == "" {
		return Project{}, errors.New("postgres: CreateProject requires a name")
	}
	if slug == "" {
		return Project{}, errors.New("postgres: CreateProject requires a slug")
	}

	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return Project{}, fmt.Errorf("postgres: begin create project: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var p Project
	p.OrganizationID = c.OrganizationID
	p.MyRole = string(authz.RoleMaintainer)
	err = tx.QueryRow(ctx, `
		INSERT INTO projects (organization_id, slug, name, description, created_by)
		VALUES ($1::uuid, $2, $3, $4, $5::uuid)
		RETURNING id, slug, name, description, created_at, version, agent_mail_enabled`,
		c.OrganizationID, slug, name, description, c.UserID).
		Scan(&p.ID, &p.Slug, &p.Name, &p.Description, &p.CreatedAt, &p.Version, &p.AgentMailEnabled)
	if err != nil {
		if prjIsConflict(err) {
			return Project{}, ErrConflict
		}
		return Project{}, fmt.Errorf("postgres: insert project: %w", err)
	}
	p.CreatedAt = p.CreatedAt.UTC()

	if _, err := tx.Exec(ctx, `
		INSERT INTO memberships (project_id, user_id, role)
		VALUES ($1::uuid, $2::uuid, 'maintainer')`, p.ID, c.UserID); err != nil {
		return Project{}, fmt.Errorf("postgres: insert creator membership: %w", err)
	}

	if _, err := AppendEvent(ctx, tx, events.New{
		Type:           events.TypeProjectCreated,
		OrganizationID: c.OrganizationID,
		ProjectID:      p.ID,
		Actor:          events.Human(c.UserID),
		Payload:        map[string]any{"project_id": p.ID, "slug": p.Slug, "name": p.Name},
	}); err != nil {
		return Project{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return Project{}, fmt.Errorf("postgres: commit create project: %w", err)
	}
	return p, nil
}

// GetProject reads one project with the caller's role in it. A project the
// caller cannot see — including one that exists in another organization and
// one the caller simply is not a member of — is ErrProjectNotFound, the same
// answer as a project that does not exist at all.
func (s *ProjectStore) GetProject(ctx context.Context, c Caller, projectID string) (Project, error) {
	if err := prjRequireCaller(c); err != nil {
		return Project{}, err
	}
	return prjGetProject(ctx, s.Pool, c, projectID)
}

// prjGetProject runs the visibility-scoped read on q (pool or open tx).
func prjGetProject(ctx context.Context, q prjQuerier, c Caller, projectID string) (Project, error) {
	if !prjValidUUID(projectID) {
		return Project{}, ErrProjectNotFound
	}
	var p Project
	err := q.QueryRow(ctx, prjProjectSelectOne,
		c.UserID, c.OrganizationID, c.IsOrgAdmin, projectID).
		Scan(&p.ID, &p.OrganizationID, &p.Slug, &p.Name, &p.Description,
			&p.CreatedAt, &p.Version, &p.AgentMailEnabled, &p.MyRole, &p.Color,
			&p.DefaultAgentProfileID, &p.DefaultAgentProfileName,
			&p.OrchestratorProfileID, &p.OrchestratorProfileName)
	if errors.Is(err, pgx.ErrNoRows) {
		return Project{}, ErrProjectNotFound
	}
	if err != nil {
		return Project{}, fmt.Errorf("postgres: get project: %w", err)
	}
	p.CreatedAt = p.CreatedAt.UTC()
	return p, nil
}

// ProjectSettings is one PATCH /api/v1/projects/{projectId} body (ADR-0072 and
// ADR-0086) reduced to what the store moves. Each field carries its own "was it
// named?" answer, because "absent" and "null" must stay different requests:
// absent leaves a setting alone, null clears it. A nil DefaultAgentProfileID
// with DefaultAgentProfileSet true is exactly the JSON null; a nil with the flag
// false is a body that never mentioned the field.
type ProjectSettings struct {
	// AgentMailEnabled is the ADR-0072 switch; nil means the body did not name
	// it (that column is NOT NULL, so it has no "null" to distinguish).
	AgentMailEnabled *bool
	// DefaultAgentProfileSet is the named-marker for the ADR-0086 default.
	DefaultAgentProfileSet bool
	// DefaultAgentProfileID is the new default, or nil to clear it. Only read
	// when DefaultAgentProfileSet is true.
	DefaultAgentProfileID *string
	// OrchestratorProfileSet / OrchestratorProfileID are ADR-0095's project
	// orchestrator profile, same named-marker shape (nil with Set = off).
	OrchestratorProfileSet bool
	OrchestratorProfileID  *string
}

// MovesAnything reports whether the body named at least one setting. The
// handler refuses a body that names nothing rather than answering 200 for a
// request whose author meant to change something.
func (in ProjectSettings) MovesAnything() bool {
	return in.AgentMailEnabled != nil || in.DefaultAgentProfileSet || in.OrchestratorProfileSet
}

// SetProjectSettings moves the project's mutable settings — the ADR-0072
// `agent_mail_enabled` switch and/or the ADR-0086 `default_agent_profile_id` —
// in one write. The properties that make it one write:
//
//   - Optimistic concurrency against `version` (the token every mutation
//     already increments, see prjBumpProject): a stale body is ErrConflict,
//     never a silent overwrite of the fresher answer. Both settings share the
//     one CAS, so a body that names both cannot half-apply and cannot bump the
//     version twice.
//   - Visibility (and thus membership) is proven by prjGetProject inside the
//     same transaction; the role gate is the API handler's requireManage, the
//     same split putMember uses. A default-agent change additionally proves in
//     this transaction that the profile belongs to the project's organization:
//     another organization's profile is ErrInvalidAgentProfile and nothing is
//     written.
//   - The move is journaled as project.default_agent.changed (ADR-0086 § 4) in
//     the same transaction, so a project with a moved default and no journal
//     row cannot exist. A body that only moves the mail switch appends nothing,
//     exactly as it did before ADR-0086 — api/openapi.yaml patchProject keeps
//     saying the mail setting is read where it is enforced.
func (s *ProjectStore) SetProjectSettings(ctx context.Context, c Caller, projectID string, in ProjectSettings, version int) (Project, error) {
	if err := prjRequireCaller(c); err != nil {
		return Project{}, err
	}
	if !in.MovesAnything() {
		return Project{}, errors.New("postgres: SetProjectSettings names no setting")
	}

	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return Project{}, fmt.Errorf("postgres: begin project settings: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	current, err := prjGetProject(ctx, tx, c, projectID)
	if err != nil {
		return Project{}, err
	}

	// Lock order: this write appends (taking the project's journal lock)
	// before it UPDATEs the project row, like every journal writer; the
	// orchestrator answer path takes the journal lock before its share locks
	// (conversations.go), so the two cannot deadlock.

	// The SET list is assembled from the named fields with numbered
	// placeholders: no request text ever reaches the SQL string itself, only
	// "$n" does, and every value rides as a parameter.
	set := "version = version + 1, updated_at = now()"
	args := []any{projectID, version}
	if in.AgentMailEnabled != nil {
		args = append(args, *in.AgentMailEnabled)
		set += ", agent_mail_enabled = $" + strconv.Itoa(len(args))
	}
	if in.DefaultAgentProfileSet {
		newID := ""
		if in.DefaultAgentProfileID != nil {
			newID = *in.DefaultAgentProfileID
			if !prjValidUUID(newID) {
				// A malformed id names no profile of any organization, so it
				// earns the same refusal rather than a ::uuid cast error.
				return Project{}, ErrInvalidAgentProfile
			}
			// The one read that decides the refusal. It keys on the PROJECT's
			// organization, not the caller's: the two agree for every honest
			// caller, and ADR-0086 § 3 names the project's organization as the
			// scope a default must live in.
			var name string
			err := tx.QueryRow(ctx, `
				SELECT name FROM agent_profiles
				WHERE id = $1::uuid AND organization_id = $2::uuid`,
				newID, current.OrganizationID).Scan(&name)
			if errors.Is(err, pgx.ErrNoRows) {
				return Project{}, ErrInvalidAgentProfile
			}
			if err != nil {
				return Project{}, fmt.Errorf("postgres: look up agent profile: %w", err)
			}
			args = append(args, newID)
		} else {
			args = append(args, nil) // JSON null: clear the default
		}
		set += ", default_agent_profile_id = $" + strconv.Itoa(len(args)) + "::uuid"

		if _, err := AppendEvent(ctx, tx, events.New{
			Type:           events.TypeProjectDefaultAgentChanged,
			OrganizationID: current.OrganizationID,
			ProjectID:      projectID,
			Actor:          events.Human(c.UserID),
			Payload: map[string]any{
				"project_id": projectID,
				// Both ids ride as explicit JSON nulls when absent: "the default
				// was cleared" and "this row predates the field" must not read
				// the same, so the values are *string, not string.
				"previous_default_agent_profile_id": current.DefaultAgentProfileID,
				"default_agent_profile_id":          m4RunReadPtr(newID),
				// ADR-0086 § 4 also asks for the actor in the payload. The
				// envelope's actor is the same human; repeating the id here is
				// what lets a payload-only reader answer who moved it.
				"actor_user_id": c.UserID,
			},
		}); err != nil {
			return Project{}, err
		}
	}

	// orchMoved is computed ONCE below, on canonical forms, and is used by both
	// the audit event and the token revocation further down: the two must never
	// disagree about whether the value changed.
	var orchMoved bool
	var orchNewID *string

	if in.OrchestratorProfileSet {
		// ADR-0095: same organization rule as the default profile.
		if in.OrchestratorProfileID != nil {
			// Canonical form first: prjCleanUUID lowercases a valid uuid and
			// returns "" for anything else, so an uppercased id names the same
			// profile the stored value already names and must not read as a
			// move, while a malformed id keeps earning the same refusal.
			id := prjCleanUUID(*in.OrchestratorProfileID)
			if id == "" {
				return Project{}, ErrInvalidAgentProfile
			}
			var ok bool
			if err := tx.QueryRow(ctx, `
				SELECT EXISTS (SELECT 1 FROM agent_profiles WHERE id = $1::uuid AND organization_id = $2::uuid)`,
				id, current.OrganizationID).Scan(&ok); err != nil {
				return Project{}, fmt.Errorf("postgres: look up orchestrator profile: %w", err)
			}
			if !ok {
				return Project{}, ErrInvalidAgentProfile
			}
			orchNewID = &id
			args = append(args, id)
		} else {
			args = append(args, nil)
		}
		set += ", orchestrator_profile_id = $" + strconv.Itoa(len(args)) + "::uuid"

		// ADR-0095 audit: the profile move grants an agent authority, so the
		// move that actually changes the value is journaled as
		// project.orchestrator.changed in this same transaction, exactly the
		// way project.default_agent.changed is above. A body that names the
		// profile the project already has moves nothing and appends nothing.
		// The comparison is on canonical (lowercase) forms, so case alone never
		// reads as a move.
		orchMoved = (orchNewID == nil) != (current.OrchestratorProfileID == nil)
		if !orchMoved && orchNewID != nil {
			orchMoved = *orchNewID != *current.OrchestratorProfileID
		}
		if orchMoved {
			if _, err := AppendEvent(ctx, tx, events.New{
				Type:           events.TypeProjectOrchestratorChanged,
				OrganizationID: current.OrganizationID,
				ProjectID:      projectID,
				Actor:          events.Human(c.UserID),
				Payload: map[string]any{
					"project_id": projectID,
					// Both ids ride as *string, so an absent side is an explicit
					// JSON null: "the orchestrator was cleared" and "this row
					// predates the field" must not read the same.
					"previous_orchestrator_profile_id": current.OrchestratorProfileID,
					"orchestrator_profile_id":          orchNewID,
					// The payload repeats the actor, the way the default-agent
					// row does, so a payload-only reader answers who moved it.
					"actor_user_id": c.UserID,
				},
			}); err != nil {
				return Project{}, err
			}
		}
	}

	tag, err := tx.Exec(ctx,
		fmt.Sprintf("UPDATE projects SET %s WHERE id = $1::uuid AND version = $2", set), args...)
	if err != nil {
		if prjIsConflict(err) {
			// The migration-00036 FK cannot raise this — ON DELETE SET NULL
			// turns a profile deleted mid-flight into a null-out, not an error.
			// The arm is the honest 409 for a constraint added later.
			return Project{}, ErrConflict
		}
		return Project{}, fmt.Errorf("postgres: set project settings: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// The CAS lost: the caller named a version that is not the row's.
		return Project{}, ErrConflict
	}

	// ADR-0095: turning the orchestrator off (or moving it to another
	// profile) ends its live tokens in the same transaction, keyed on the
	// SAME moved computation as the audit event above (the resolver also
	// refuses tokens of a project without an orchestrator profile, so this
	// is belt and braces against a later re-enable inside the tokens' TTL).
	if in.OrchestratorProfileSet && orchMoved {
		if _, err := tx.Exec(ctx, `
			UPDATE orchestrator_tokens SET revoked_at = now()
			WHERE project_id = $1::uuid AND revoked_at IS NULL`, projectID); err != nil {
			return Project{}, fmt.Errorf("postgres: revoke orchestrator tokens: %w", err)
		}
		// A move switches the project's open orchestrators to the new
		// profile (the ADR-0068 switch: the worker retires a live instance
		// launched on another profile before the next turn).
		if orchNewID != nil {
			if _, err := tx.Exec(ctx, `
				UPDATE conversations c
				SET agent_profile_id = ap.id, agent_profile_version = ap.version, updated_at = now()
				FROM agent_profiles ap
				WHERE ap.id = $2::uuid AND c.project_id = $1::uuid
				  AND c.kind = 'orchestrator' AND c.status <> 'archived'
				  AND c.agent_profile_id <> ap.id`, projectID, *orchNewID); err != nil {
				return Project{}, fmt.Errorf("postgres: switch orchestrator profile: %w", err)
			}
		}
	}

	updated, err := prjGetProject(ctx, tx, c, projectID)
	if err != nil {
		return Project{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Project{}, fmt.Errorf("postgres: commit project settings: %w", err)
	}
	return updated, nil
}

// ListRepositories reads a project's repositories ordered by name. Callers
// who cannot see the project get ErrProjectNotFound.
func (s *ProjectStore) ListRepositories(ctx context.Context, c Caller, projectID string) ([]Repository, error) {
	if err := prjRequireCaller(c); err != nil {
		return nil, err
	}
	if _, err := s.GetProject(ctx, c, projectID); err != nil {
		return nil, err
	}
	return prjListRepositories(ctx, s.Pool, projectID)
}

func prjListRepositories(ctx context.Context, q prjQuerier, projectID string) ([]Repository, error) {
	rows, err := q.Query(ctx, prjRepositorySelect, projectID)
	if err != nil {
		return nil, fmt.Errorf("postgres: list repositories: %w", err)
	}
	defer rows.Close()

	out := make([]Repository, 0, 4)
	for rows.Next() {
		var r Repository
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.Name, &r.GitURL, &r.DefaultBranch, &r.CreatedAt,
			&r.CredentialSecretID, &r.EnvironmentOverride, &r.OrchestratorAnswers); err != nil {
			return nil, fmt.Errorf("postgres: scan repository: %w", err)
		}
		r.CreatedAt = r.CreatedAt.UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: read repositories: %w", err)
	}
	return out, nil
}

// AddRepository attaches a git remote to a project and appends the
// repository.added journal row in the same transaction. Only callers who can
// manage the project reach the insert: the read and the write share the
// transaction, so a membership revoked between the handler's check and this
// one cannot sneak a repository in. A duplicate name within the project is
// ErrConflict. credentialSecretID (ADR-0061) is "" for none; a non-empty one
// is validated against the project before the insert (ErrRepositoryCredential
// Invalid otherwise), and the migration-00016 trigger backs the same rule at
// the row.
func (s *ProjectStore) AddRepository(ctx context.Context, c Caller, projectID, name, gitURL, defaultBranch, credentialSecretID string) (Repository, error) {
	if err := prjRequireCaller(c); err != nil {
		return Repository{}, err
	}
	if strings.TrimSpace(name) == "" || strings.TrimSpace(gitURL) == "" {
		return Repository{}, errors.New("postgres: AddRepository requires a name and git_url")
	}
	if defaultBranch == "" {
		defaultBranch = "main"
	}

	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return Repository{}, fmt.Errorf("postgres: begin add repository: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	project, err := prjGetProject(ctx, tx, c, projectID)
	if err != nil {
		return Repository{}, err
	}
	if !authz.CanManage(c.IsOrgAdmin, authz.Role(project.MyRole)) {
		// Same answer as "no such project": a member who cannot manage must
		// learn nothing more than that this call is not available to them.
		// Handlers turn this into 403 before reaching here; the check is
		// defence-in-depth, not the only gate.
		return Repository{}, ErrProjectNotFound
	}
	if credentialSecretID != "" {
		if err := prjValidateCredential(ctx, tx, projectID, credentialSecretID); err != nil {
			return Repository{}, err
		}
	}

	var repo Repository
	err = tx.QueryRow(ctx, `
		INSERT INTO repositories (project_id, name, git_url, default_branch, created_by, credential_secret_id)
		VALUES ($1::uuid, $2, $3, $4, $5::uuid, NULLIF($6, '')::uuid)
		RETURNING id, project_id::text, name, git_url, default_branch, created_at,
		          COALESCE(credential_secret_id::text, ''), environment_override, orchestrator_answers`,
		projectID, name, gitURL, defaultBranch, c.UserID, credentialSecretID).
		Scan(&repo.ID, &repo.ProjectID, &repo.Name, &repo.GitURL, &repo.DefaultBranch, &repo.CreatedAt,
			&repo.CredentialSecretID, &repo.EnvironmentOverride, &repo.OrchestratorAnswers)
	if err != nil {
		if prjIsConflict(err) {
			return Repository{}, ErrConflict
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23514" &&
			strings.Contains(pgErr.Message, "credential") {
			// The migration-00016 trigger refused what the Go check above
			// raced past (a concurrent policy change): the same typed answer,
			// not a 500.
			return Repository{}, fmt.Errorf("%w: %s", ErrRepositoryCredentialInvalid, pgErr.Message)
		}
		return Repository{}, fmt.Errorf("postgres: insert repository: %w", err)
	}
	repo.CreatedAt = repo.CreatedAt.UTC()

	if _, err := AppendEvent(ctx, tx, events.New{
		Type:           events.TypeRepositoryAdded,
		OrganizationID: project.OrganizationID,
		ProjectID:      projectID,
		Actor:          events.Human(c.UserID),
		// The payload carries everything a browser needs to render the addition
		// without refetching, which is what the envelope schema's
		// repository.added example shows (api/schemas/event-envelope.schema.json).
		Payload: map[string]any{
			"repository_id":  repo.ID,
			"name":           repo.Name,
			"git_url":        repo.GitURL,
			"default_branch": repo.DefaultBranch,
		},
	}); err != nil {
		return Repository{}, err
	}

	if err := prjBumpProject(ctx, tx, projectID); err != nil {
		return Repository{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Repository{}, fmt.Errorf("postgres: commit add repository: %w", err)
	}
	return repo, nil
}

// ListMembers reads a project's memberships ordered by display name.
func (s *ProjectStore) ListMembers(ctx context.Context, c Caller, projectID string) ([]Member, error) {
	if err := prjRequireCaller(c); err != nil {
		return nil, err
	}
	if _, err := s.GetProject(ctx, c, projectID); err != nil {
		return nil, err
	}
	return prjListMembers(ctx, s.Pool, projectID)
}

func prjListMembers(ctx context.Context, q prjQuerier, projectID string) ([]Member, error) {
	rows, err := q.Query(ctx, prjMemberSelect, projectID)
	if err != nil {
		return nil, fmt.Errorf("postgres: list members: %w", err)
	}
	defer rows.Close()

	out := make([]Member, 0, 4)
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.UserID, &m.DisplayName, &m.Role); err != nil {
			return nil, fmt.Errorf("postgres: scan member: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: read members: %w", err)
	}
	return out, nil
}

// PutMember upserts (projectID, userID) with role and appends the
// project.member.updated journal row in one transaction. The target must be a
// user in the caller's organization: an unknown user, a user from another
// organization and an unknown project are all ErrProjectNotFound, so the
// endpoint cannot be used to probe the directory. M1 never removes a
// membership.
func (s *ProjectStore) PutMember(ctx context.Context, c Caller, projectID, userID, role string) (Member, error) {
	if err := prjRequireCaller(c); err != nil {
		return Member{}, err
	}
	if !authz.ValidRole(role) {
		return Member{}, fmt.Errorf("postgres: PutMember role %q is not assignable", role)
	}
	if !prjValidUUID(userID) {
		return Member{}, ErrProjectNotFound
	}

	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return Member{}, fmt.Errorf("postgres: begin put member: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	project, err := prjGetProject(ctx, tx, c, projectID)
	if err != nil {
		return Member{}, err
	}
	if !authz.CanManage(c.IsOrgAdmin, authz.Role(project.MyRole)) {
		return Member{}, ErrProjectNotFound
	}

	var member Member
	member.UserID = userID
	member.Role = role
	err = tx.QueryRow(ctx, `
		SELECT display_name FROM users WHERE id = $1::uuid AND organization_id = $2::uuid`,
		userID, c.OrganizationID).Scan(&member.DisplayName)
	if errors.Is(err, pgx.ErrNoRows) {
		return Member{}, ErrProjectNotFound
	}
	if err != nil {
		return Member{}, fmt.Errorf("postgres: look up target user: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO memberships (project_id, user_id, role)
		VALUES ($1::uuid, $2::uuid, $3)
		ON CONFLICT (project_id, user_id) DO UPDATE SET role = EXCLUDED.role`,
		projectID, userID, role); err != nil {
		return Member{}, fmt.Errorf("postgres: upsert membership: %w", err)
	}

	if _, err := AppendEvent(ctx, tx, events.New{
		Type:           events.TypeProjectMemberUpdated,
		OrganizationID: project.OrganizationID,
		ProjectID:      projectID,
		Actor:          events.Human(c.UserID),
		Payload:        map[string]any{"project_id": projectID, "user_id": userID, "role": role},
	}); err != nil {
		return Member{}, err
	}

	if err := prjBumpProject(ctx, tx, projectID); err != nil {
		return Member{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Member{}, fmt.Errorf("postgres: commit put member: %w", err)
	}
	return member, nil
}

// RecordDenied writes an audit_events row with outcome 'denied' for an
// attempt the handler refused. It is deliberately independent of the refused
// transaction — a denial that was rolled back with its request still happened
// — and it never references a project id it cannot parse, so probing with
// garbage still lands as a readable audit row rather than a driver error.
func (s *ProjectStore) RecordDenied(ctx context.Context, c Caller, projectID, action string) error {
	if action == "" {
		action = "access denied"
	}
	detail := fmt.Sprintf(`{"action":%q,"project_id":%q}`, action, projectID)
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO audit_events (organization_id, project_id, actor_kind, actor_id, action, outcome, detail)
		VALUES ($1::uuid, NULLIF($2, '')::uuid, 'human', $3, $4, 'denied', $5::jsonb)`,
		c.OrganizationID, prjCleanUUID(projectID), c.UserID, action, detail)
	if err != nil {
		return fmt.Errorf("postgres: record denial: %w", err)
	}
	return nil
}

// prjBumpProject advances the project's optimistic-concurrency token.
// api/openapi.yaml: "version increments on every project mutation".
func prjBumpProject(ctx context.Context, tx pgx.Tx, projectID string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE projects SET version = version + 1, updated_at = now() WHERE id = $1::uuid`,
		projectID); err != nil {
		return fmt.Errorf("postgres: bump project version: %w", err)
	}
	return nil
}

func prjScanProject(rows interface{ Scan(dest ...any) error }) (Project, error) {
	var p Project
	if err := rows.Scan(&p.ID, &p.OrganizationID, &p.Slug, &p.Name, &p.Description,
		&p.CreatedAt, &p.Version, &p.AgentMailEnabled, &p.MyRole, &p.Color,
		&p.DefaultAgentProfileID, &p.DefaultAgentProfileName,
		&p.OrchestratorProfileID, &p.OrchestratorProfileName); err != nil {
		return Project{}, fmt.Errorf("postgres: scan project: %w", err)
	}
	p.CreatedAt = p.CreatedAt.UTC()
	return p, nil
}

func prjRequireCaller(c Caller) error {
	if c.UserID == "" || c.OrganizationID == "" {
		return errors.New("postgres: caller must be identified")
	}
	return nil
}

// prjIsConflict reports whether err is a unique (or exclusion) constraint
// violation, the only database error this package translates into a 4xx.
func prjIsConflict(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code == "23505" || pg.Code == "23P01"
	}
	return false
}

// prjValidUUID reports whether s is a canonical 8-4-4-4-12 hex uuid. Invalid
// ids are answered like unknown ones (not found) instead of being sent to the
// driver, which would fail with a syntax error and read as a server bug.
func prjValidUUID(s string) bool {
	const hexDigits = "0123456789abcdefABCDEF"
	want := []int{8, 4, 4, 4, 12}
	if len(s) != 36 {
		return false
	}
	i := 0
	for part, n := range want {
		if part > 0 {
			if s[i] != '-' {
				return false
			}
			i++
		}
		if i+n > len(s) {
			return false
		}
		for j := i; j < i+n; j++ {
			if !strings.ContainsRune(hexDigits, rune(s[j])) {
				return false
			}
		}
		i += n
	}
	return i == len(s)
}

// prjCleanUUID returns s lowercased when it is a uuid and "" otherwise, so a
// caller-supplied id can be handed to a ::uuid cast without risking a
// syntax-error failure in the middle of an insert.
func prjCleanUUID(s string) string {
	if !prjValidUUID(s) {
		return ""
	}
	return strings.ToLower(s)
}

// APIProjectStore exposes a *ProjectStore as internal/api's ProjectStore
// interface. The dependency rule (adapters depend on interfaces, never the
// reverse) means package api must not import this package, so the conversion
// lives here: api owns the view types and sentinel errors, this adapter turns
// them into and out of the store's own types. Wiring it into a Server happens
// in cmd/communication.
type APIProjectStore struct {
	S *ProjectStore
}

// The compile-time checks that the adapter really satisfies the interface the
// handlers depend on.
var (
	_ api.ProjectStore = APIProjectStore{}
	_ api.ProjectStore = (*APIProjectStore)(nil)
)

func (a APIProjectStore) pool() (*ProjectStore, error) {
	if a.S == nil || a.S.Pool == nil {
		return nil, errors.New("postgres: APIProjectStore has no pool")
	}
	return a.S, nil
}

// prjAPICaller translates the API caller into the store caller.
func prjAPICaller(c api.Caller) Caller {
	return Caller{UserID: c.UserID, OrganizationID: c.OrganizationID, IsOrgAdmin: c.IsOrgAdmin}
}

// prjAPIErr maps a store error onto the sentinel errors the HTTP layer
// switches on. Unmapped errors pass through and become 500s.
func prjAPIErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrProjectNotFound):
		return fmt.Errorf("%w: %w", api.ErrProjectNotFound, err)
	case errors.Is(err, ErrConflict):
		return fmt.Errorf("%w: %w", api.ErrProjectConflict, err)
	case errors.Is(err, ErrRepositoryCredentialInvalid):
		return fmt.Errorf("%w: %w", api.ErrRepositoryCredentialInvalid, err)
	case errors.Is(err, ErrInvalidAgentProfile):
		return fmt.Errorf("%w: %w", api.ErrAgentProfileInvalid, err)
	case errors.Is(err, ErrRepositoryEnvironmentInvalid):
		return fmt.Errorf("%w: %w", api.ErrRepositoryEnvironmentInvalid, err)
	default:
		return err
	}
}

// ListProjects implements api.ProjectStore.
func (a APIProjectStore) ListProjects(ctx context.Context, c api.Caller) ([]api.ProjectView, error) {
	s, err := a.pool()
	if err != nil {
		return nil, err
	}
	projects, err := s.ListProjects(ctx, prjAPICaller(c))
	if err != nil {
		return nil, prjAPIErr(err)
	}
	out := make([]api.ProjectView, 0, len(projects))
	for _, p := range projects {
		out = append(out, prjAPIProject(p))
	}
	return out, nil
}

// CreateProject implements api.ProjectStore.
func (a APIProjectStore) CreateProject(ctx context.Context, c api.Caller, name, slug, description string) (api.ProjectView, error) {
	s, err := a.pool()
	if err != nil {
		return api.ProjectView{}, err
	}
	p, err := s.CreateProject(ctx, prjAPICaller(c), name, slug, description)
	if err != nil {
		return api.ProjectView{}, prjAPIErr(err)
	}
	return prjAPIProject(p), nil
}

// GetProject implements api.ProjectStore.
func (a APIProjectStore) GetProject(ctx context.Context, c api.Caller, projectID string) (api.ProjectView, error) {
	s, err := a.pool()
	if err != nil {
		return api.ProjectView{}, err
	}
	p, err := s.GetProject(ctx, prjAPICaller(c), projectID)
	if err != nil {
		return api.ProjectView{}, prjAPIErr(err)
	}
	return prjAPIProject(p), nil
}

// SetProjectSettings implements api.ProjectStore (ADR-0072 + ADR-0086).
func (a APIProjectStore) SetProjectSettings(ctx context.Context, c api.Caller, projectID string, patch api.ProjectSettingsPatch, version int) (api.ProjectView, error) {
	s, err := a.pool()
	if err != nil {
		return api.ProjectView{}, err
	}
	p, err := s.SetProjectSettings(ctx, prjAPICaller(c), projectID, ProjectSettings{
		AgentMailEnabled:       patch.AgentMailEnabled,
		DefaultAgentProfileSet: patch.DefaultAgentProfileSet,
		DefaultAgentProfileID:  patch.DefaultAgentProfileID,
		OrchestratorProfileSet: patch.OrchestratorProfileSet,
		OrchestratorProfileID:  patch.OrchestratorProfileID,
	}, version)
	if err != nil {
		return api.ProjectView{}, prjAPIErr(err)
	}
	return prjAPIProject(p), nil
}

// ListRepositories implements api.ProjectStore.
func (a APIProjectStore) ListRepositories(ctx context.Context, c api.Caller, projectID string) ([]api.RepositoryView, error) {
	s, err := a.pool()
	if err != nil {
		return nil, err
	}
	repos, err := s.ListRepositories(ctx, prjAPICaller(c), projectID)
	if err != nil {
		return nil, prjAPIErr(err)
	}
	out := make([]api.RepositoryView, 0, len(repos))
	for _, r := range repos {
		out = append(out, prjAPIRepository(r))
	}
	return out, nil
}

// AddRepository implements api.ProjectStore. credentialSecretID "" means no
// ADR-0061 credential.
func (a APIProjectStore) AddRepository(ctx context.Context, c api.Caller, projectID, name, gitURL, defaultBranch, credentialSecretID string) (api.RepositoryView, error) {
	s, err := a.pool()
	if err != nil {
		return api.RepositoryView{}, err
	}
	r, err := s.AddRepository(ctx, prjAPICaller(c), projectID, name, gitURL, defaultBranch, credentialSecretID)
	if err != nil {
		return api.RepositoryView{}, prjAPIErr(err)
	}
	return prjAPIRepository(r), nil
}

// PatchRepository implements api.ProjectStore: move the repository's mutable
// settings — set (uuid text) or clear ("") the GitHub credential and/or set
// the environment override — in the one write the PATCH route is.
func (a APIProjectStore) PatchRepository(ctx context.Context, c api.Caller, projectID, repositoryID string, in api.RepositoryPatch) (api.RepositoryView, error) {
	s, err := a.pool()
	if err != nil {
		return api.RepositoryView{}, err
	}
	r, err := s.PatchRepository(ctx, prjAPICaller(c), projectID, repositoryID, RepositoryPatch{
		CredentialSecretID:  in.CredentialSecretID,
		EnvironmentOverride: in.EnvironmentOverride,
		OrchestratorAnswers: in.OrchestratorAnswers,
	})
	if err != nil {
		return api.RepositoryView{}, prjAPIErr(err)
	}
	return prjAPIRepository(r), nil
}

// ListMembers implements api.ProjectStore.
func (a APIProjectStore) ListMembers(ctx context.Context, c api.Caller, projectID string) ([]api.MemberView, error) {
	s, err := a.pool()
	if err != nil {
		return nil, err
	}
	members, err := s.ListMembers(ctx, prjAPICaller(c), projectID)
	if err != nil {
		return nil, prjAPIErr(err)
	}
	out := make([]api.MemberView, 0, len(members))
	for _, m := range members {
		out = append(out, prjAPIMember(m))
	}
	return out, nil
}

// PutMember implements api.ProjectStore.
func (a APIProjectStore) PutMember(ctx context.Context, c api.Caller, projectID, userID, role string) (api.MemberView, error) {
	s, err := a.pool()
	if err != nil {
		return api.MemberView{}, err
	}
	m, err := s.PutMember(ctx, prjAPICaller(c), projectID, userID, role)
	if err != nil {
		return api.MemberView{}, prjAPIErr(err)
	}
	return prjAPIMember(m), nil
}

// RecordDenied implements api.ProjectStore.
func (a APIProjectStore) RecordDenied(ctx context.Context, c api.Caller, projectID, action string) error {
	s, err := a.pool()
	if err != nil {
		return err
	}
	return s.RecordDenied(ctx, prjAPICaller(c), projectID, action)
}

func prjAPIProject(p Project) api.ProjectView {
	return api.ProjectView{
		ID:               p.ID,
		Slug:             p.Slug,
		Name:             p.Name,
		Description:      p.Description,
		CreatedAt:        p.CreatedAt,
		Version:          p.Version,
		MyRole:           p.MyRole,
		AgentMailEnabled: p.AgentMailEnabled,
		// ADR-0086: the default is served as it is stored — a null is "nobody
		// chose", and nothing here may invent a pick a maintainer never made.
		DefaultAgentProfileID:   p.DefaultAgentProfileID,
		DefaultAgentProfileName: p.DefaultAgentProfileName,
		OrchestratorProfileID:   p.OrchestratorProfileID,
		OrchestratorProfileName: p.OrchestratorProfileName,
		// NULL is "nobody chose", and the fallback is by project id: every
		// replica, and every re-read after a rename, answers the same chip.
		Color: domain.CatchUpProjectColorOr(p.ID, p.Color),
	}
}

func prjAPIRepository(r Repository) api.RepositoryView {
	view := api.RepositoryView{
		ID:            r.ID,
		ProjectID:     r.ProjectID,
		Name:          r.Name,
		GitURL:        r.GitURL,
		DefaultBranch: r.DefaultBranch,
		CreatedAt:     r.CreatedAt,
		Credential:    "none",
		// ADR-0093: the override is served exactly as stored — the column is
		// NOT NULL with an 'auto' default, so this is always a canonical word
		// and never a null.
		EnvironmentOverride: r.EnvironmentOverride,
		OrchestratorAnswers: r.OrchestratorAnswers,
	}
	if r.CredentialSecretID != "" {
		cred := r.CredentialSecretID
		view.CredentialSecretID = &cred
		view.Credential = "configured"
	}
	return view
}

func prjAPIMember(m Member) api.MemberView {
	return api.MemberView{UserID: m.UserID, DisplayName: m.DisplayName, Role: m.Role}
}
