package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dbirks/communication/internal/authz"
	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/environment"
)

// Errors the project handlers understand. A store adapter (see
// internal/store/postgres.APIProjectStore) maps its own errors onto these so
// this package stays free of any driver or database dependency.
var (
	// ErrProjectNotFound is also the answer to "you may not know this project
	// exists": ADR-0014 §3 makes non-members see 404, never 403.
	ErrProjectNotFound = errors.New("api: project not found")
	// ErrProjectConflict is a unique-constraint clash: duplicate project slug
	// in the organization, or duplicate repository name in the project.
	ErrProjectConflict = errors.New("api: unique constraint violation")
	// ErrRepositoryCredentialInvalid is ADR-0061's reference-rule refusal: a
	// credential_secret_id that names no secret, another project's secret, or
	// a secret whose delivery mode is not integration_broker. Handlers answer
	// it with 422 and the typed code `invalid_credential_secret`.
	ErrRepositoryCredentialInvalid = errors.New("api: repository credential secret is not valid for this project")
	// ErrAgentProfileInvalid is ADR-0086's reference-rule refusal: a
	// default_agent_profile_id that names no agent profile of the project's
	// organization (another organization's profile, a deleted one, or an id
	// shaped like nothing). The handler answers it with 400 and the typed code
	// `invalid_agent_profile` — not 404, because "no such profile in YOUR
	// organization" must not confirm that one exists elsewhere.
	ErrAgentProfileInvalid = errors.New("api: agent profile is not valid for this project")
	// ErrRepositoryEnvironmentInvalid is ADR-0093's typed refusal: the
	// PATCH named an environment override outside the closed vocabulary
	// (auto, none or the five kinds). The HTTP layer maps it to 400
	// `invalid_environment_override`.
	ErrRepositoryEnvironmentInvalid = errors.New("api: repository environment override is not valid")
	// ErrRepositoryFolderBound is ADR-0096 § 3's 409: this project already binds
	// that path, under this or another name. Two rows for one folder would mean two
	// bindings, two chips on a chat and two answers to the one question the local
	// command asks on restart, so the second add is refused and the first stands.
	ErrRepositoryFolderBound = errors.New("api: this folder is already bound in this project")
	// ErrRepositoryFolderRefused is every named 422 a local-folder write can meet;
	// the code travels inside *RepositoryFolderProblem when there is one, exactly as
	// api/agent_profiles.go carries a coded profile refusal.
	ErrRepositoryFolderRefused = errors.New("api: local folder request failed validation")
)

// RepositoryFolderProblem is a 422 on the local_folder write path that names its
// ADR-0030 code, so a client switches on `folder_is_home` rather than on a
// sentence — and so the add-folder form can print the server's own reason inline,
// which is the whole point of validating a path server-side instead of guessing
// what the client meant.
type RepositoryFolderProblem struct {
	Code   string
	Detail string
}

func (e *RepositoryFolderProblem) Error() string {
	if e == nil {
		return "api: local folder request failed validation"
	}
	return "api: local folder request failed validation (" + e.Code + "): " + e.Detail
}

// Unwrap lets a handler that only understands the sentinel still map it.
func (e *RepositoryFolderProblem) Unwrap() error { return ErrRepositoryFolderRefused }

// RepositoryNameConflict is the 409 a repository create answers when the NAME is
// taken, and it carries the name the server was about to write. It exists for the
// folder arm: a `kind: local_folder` body may name no label at all, in which case
// the label is the folder's base name as the server sanitizes it — so the generic
// conflict branch, which interpolates the body's own `name`, answered a folder
// collision with `A repository named "" already exists in this project` (ADR-0096 § 3
// review, finding 3). The sentence a caller gets must name the label that collided,
// because that is the label it has to change; and it must point at `name`, because
// that is the field that changes it. Unwraps onto ErrProjectConflict so any
// handler that only knew the conflict branch keeps its 409.
type RepositoryNameConflict struct {
	Name string
	Path string
}

func (e *RepositoryNameConflict) Error() string {
	return fmt.Sprintf("api: a repository named %q already exists in this project (folder %s)", e.Name, e.Path)
}

// Unwrap: the name rule is the conflict the route already answers 409 for.
func (e *RepositoryNameConflict) Unwrap() error { return ErrProjectConflict }

// RepositoryFolderCasing is the 409 for the collision the path index can only see
// case-folded: the project binds a path that is the caller's path with different
// casing (migration 00047 indexes `lower(git_url) COLLATE "C"`, because a path's
// case is data on Linux and not on macOS or Windows). It is a distinct type, and a
// distinct `code`, because "you already bind this folder" and "you asked for a
// different directory than the one bound" are different situations for a client —
// one is nothing to do, the other is a path to fix. The bound path travels so the
// answer can name the directory that IS bound instead of echoing the one that is
// not. Unwraps onto ErrRepositoryFolderBound, so a handler that only knows the
// sentinel keeps its 409 and loses only the extra precision.
type RepositoryFolderCasing struct {
	BoundPath string
	AskedPath string
}

func (e *RepositoryFolderCasing) Error() string {
	return fmt.Sprintf("api: this project already binds %s; %s differs from it in casing", e.BoundPath, e.AskedPath)
}

// Unwrap: still the already-bound answer, in its one more specific form.
func (e *RepositoryFolderCasing) Unwrap() error { return ErrRepositoryFolderBound }

// The two kinds of `repositories.kind` (migration 00044), and the one execution
// policy a folder admits (ADR-0096 § 2). These are the ONE spelling in the
// repository: they are wire enums, this is the package that owns the wire, and
// internal/store/postgres aliases them (it already imports this package for its
// view types, so the dependency direction the AGENTS.md rule allows goes this way).
// Two spellings of one enum is how a refusal starts meaning something different on
// the way out than it did on the way in.
const (
	RepositoryKindGit         = "git"
	RepositoryKindLocalFolder = "local_folder"
	// LocalFolderExecutionPolicy is the one value a folder may be bound with.
	LocalFolderExecutionPolicy = "os_user"
)

// The ADR-0030 codes the local_folder write path answers with. They are declared
// HERE, in the package that owns the wire, because a code is part of the contract
// and not part of a filesystem check: internal/store/postgres reaches them through
// this package (adapters depend on api's types, never the reverse), so no refusal
// can be spelled two ways.
const (
	// RepositoryCodeKindInvalid: the body's fields do not belong to the kind it
	// names — a git body with a path, a folder body with a git_url, a kind outside
	// the closed pair.
	RepositoryCodeKindInvalid = "invalid_repository_kind"
	// LocalFolderCodeRefused is ADR-0096 § 2.4's posture on a team deployment: the
	// kind itself is refused, not degraded, exactly as `os_user` is. The task names
	// this code, and the store answers the same one for a write that reached it from
	// a non-local deployment.
	LocalFolderCodeRefused = "local_folder_refused"
	// LocalFolderCodePolicyRequired: a folder body named no execution policy, or
	// named one that does not exist. L-D2 § 2's opt-in is explicit, so there is no
	// default for it to fall back to.
	LocalFolderCodePolicyRequired = "execution_policy_required"
	// The filesystem refusals, one per rule CheckLocalFolder applies, in the order a
	// person reads them: name it absolutely, name it cleanly, it must exist, it must
	// be a real directory and not a link, it must not be `/` or a home or the
	// installation's own tree, and it must be readable.
	LocalFolderCodeNotAbsolute  = "folder_not_absolute"
	LocalFolderCodeNotClean     = "folder_not_clean"
	LocalFolderCodeNotFound     = "folder_not_found"
	LocalFolderCodeNotDirectory = "folder_not_a_directory"
	LocalFolderCodeIsLink       = "folder_is_a_link"
	LocalFolderCodeIsRoot       = "folder_is_root"
	LocalFolderCodeIsHome       = "folder_is_home"
	LocalFolderCodeInDataDir    = "folder_in_data_dir"
	LocalFolderCodeNotReadable  = "folder_not_readable"
	// LocalFolderCodeNameUnusable: the folder's base name cannot become a repository
	// name (nothing filename-safe survived), or an explicit name broke the rule.
	LocalFolderCodeNameUnusable = "folder_name_unusable"
	// LocalFolderCodeBoundCasing is the 409 for the collision the path index can only
	// match case-folded (migration 00047): the project already binds this path with
	// another casing, which on a case-sensitive filesystem is a DIFFERENT directory.
	// It is a code rather than a plainer 409 because the caller's next action is
	// different — an already-bound folder needs nothing, a casing collision names a
	// path to correct (ADR-0096 § 3 review, finding 4).
	LocalFolderCodeBoundCasing = "folder_bound_other_casing"
)

// ValidRepositoryName reports whether s is a single filename-safe path component
// usable as a repository name — the rule openapi.yaml pins for Repository.name and
// RepositoryCreate.name, restated as a predicate so the store, which derives a
// folder's default name from the filesystem and must not invent a name the wire
// would refuse, can ask the same question the handler asks.
func ValidRepositoryName(s string) bool { return prjRepoNamePattern.MatchString(s) }

// Caller is the authenticated principal reduced to what project
// authorization needs. Handlers build it from the session Principal, never
// from a header or a path value (communication-spec/06-collaboration-identity
// md: "Project-scoped identity claims cannot be trusted just because an ID is
// present in a URL").
type Caller struct {
	UserID         string
	OrganizationID string
	IsOrgAdmin     bool
}

// ProjectView is the Project schema of api/openapi.yaml. Organization
// membership is implied by authorization and is deliberately not exposed.
type ProjectView struct {
	ID          string    `json:"id"`
	Slug        string    `json:"slug"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	Version     int       `json:"version"`
	MyRole      string    `json:"my_role"`
	// AgentMailEnabled is the ADR-0072 project setting (default false): chats
	// in this project may ask the agent of another repo in the project.
	AgentMailEnabled bool `json:"agent_mail_enabled"`
	// Color is the project's chip colour (ADR-0078): one of the eight palette
	// hues, never empty. `projects.color` is NULL until a maintainer picks, and
	// a NULL is served as the deterministic pick BY PROJECT ID
	// (domain.CatchUpProjectColorOr) — so the field is not a pointer and cannot
	// shuffle between replicas or after a rename.
	Color string `json:"color"`
	// DefaultAgentProfileID is ADR-0086's project default, null for "no
	// default": the UI then falls back to the person's last choice and to the
	// first profile. It is a pointer precisely because null is the answer a
	// client branches on, and "" would read as a corrupt id.
	DefaultAgentProfileID *string `json:"default_agent_profile_id"`
	// DefaultAgentProfileName is that profile's display name, joined at read
	// time and read-only: a PATCH names the id, never the name. Null with no
	// default, and never a name the id does not point at.
	DefaultAgentProfileName *string `json:"default_agent_profile_name"`
	// OrchestratorProfileID is ADR-0095's project orchestrator agent profile,
	// null for "no orchestrator". OrchestratorProfileName is its display name,
	// joined at read time and read-only.
	OrchestratorProfileID   *string `json:"orchestrator_profile_id"`
	OrchestratorProfileName *string `json:"orchestrator_profile_name"`
}

// RepositoryView is the Repository schema of api/openapi.yaml. Credential is
// derived ("none" | "configured") from the presence of CredentialSecretID —
// the ADR-0061 response never carries the value, and nothing here could: the
// store surface has no read path that returns one.
type RepositoryView struct {
	ID                 string    `json:"id"`
	ProjectID          string    `json:"project_id"`
	Name               string    `json:"name"`
	GitURL             string    `json:"git_url"`
	DefaultBranch      string    `json:"default_branch"`
	CreatedAt          time.Time `json:"created_at"`
	CredentialSecretID *string   `json:"credential_secret_id"`
	Credential         string    `json:"credential"`
	// EnvironmentOverride is ADR-0093's repository environment override as
	// stored: "auto" (detection), "none" (never prepare) or one kind — always
	// a canonical word (the column is NOT NULL DEFAULT 'auto'), never a null.
	EnvironmentOverride string `json:"environment_override"`
	// OrchestratorAnswers is ADR-0095's per-repository answer level: off
	// (default), routine or all — how far the project orchestrator may answer
	// permission prompts of sessions in this repository.
	OrchestratorAnswers string `json:"orchestrator_answers"`
	// Kind is ADR-0096 § 3's closed vocabulary: "git" for a remote (every row that
	// existed before migration 00044, and every row a team deployment writes) and
	// "local_folder" for a folder of the machine this server runs on, bound in
	// place. It is served on every repository because the two kinds differ in what
	// a client may offer next — a folder has no remote to fetch, no branch to name
	// and no clone to make — and a client reads a missing member as "git", the
	// default the field's own schema states.
	Kind string `json:"kind"`
	// Path is the folder's real, absolute path for a local_folder row, and the JSON
	// null for a git remote, whose git_url names a remote and not a directory on
	// this machine. It travels because a client must not re-derive a filesystem path
	// by stripping a scheme off a URL column — the derivation belongs to the store
	// that wrote the column, which is the one that knows the form is `file:///abs`.
	Path *string `json:"path"`
	// LocalVCS is "git" when the bound folder holds a `.git` and "none" when it was
	// recorded as a plain directory: the answer the UI renders as "no checkpoint,
	// no rollback" (ADR-0096 § 3.4). Null on every non-folder row, where the
	// question does not arise.
	LocalVCS *string `json:"local_vcs"`
	// ExecutionPolicy is ADR-0096 § 2's recorded per-folder opt-in, and the only
	// value it carries is "os_user" ("Runs as your OS user"). Null on a git remote:
	// a remote inherits its agent profile's policy, and inventing a folder policy
	// for one would be a claim nobody made.
	ExecutionPolicy *string `json:"execution_policy"`
}

// MemberView is the Member schema of api/openapi.yaml.
type MemberView struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
}

// ProjectStore is everything the project handlers need from the datastore.
// Every method is expected to enforce the caller's visibility itself — the
// handler cannot be the only gate, because the same store is used by later
// transports — and to return ErrProjectNotFound or ErrProjectConflict for the
// cases named in their doc comments.
type ProjectStore interface {
	ListProjects(ctx context.Context, c Caller) ([]ProjectView, error)
	CreateProject(ctx context.Context, c Caller, name, slug, description string) (ProjectView, error)
	GetProject(ctx context.Context, c Caller, projectID string) (ProjectView, error)
	ListRepositories(ctx context.Context, c Caller, projectID string) ([]RepositoryView, error)
	// AddRepository attaches a remote; credentialSecretID (ADR-0061) is "" for
	// none and must be a same-project (or same-org) integration_broker secret,
	// else ErrRepositoryCredentialInvalid.
	AddRepository(ctx context.Context, c Caller, projectID, name, gitURL, defaultBranch, credentialSecretID string) (RepositoryView, error)
	// AddLocalFolder binds a folder of the machine this replica runs on in place
	// (ADR-0096 § 3): no clone, no mirror, no worktree, and no git command ever run
	// against it. The store re-checks the path and the pair, refuses the kind on a
	// deployment that is not `communication local` (in.Local), and answers
	// ErrRepositoryFolderBound when the project already binds that real path.
	AddLocalFolder(ctx context.Context, c Caller, projectID string, in LocalFolderInput) (RepositoryView, error)
	// PatchRepository moves the repository's mutable settings — the
	// ADR-0061 GitHub credential and/or the ADR-0093 environment override —
	// in one write: a nil field is "the body did not name it", a non-nil
	// CredentialSecretID of "" clears it, a non-nil EnvironmentOverride
	// carries the canonical override word. ErrRepositoryCredentialInvalid for
	// a reference the project may not make, ErrRepositoryEnvironmentInvalid
	// for an override outside the closed vocabulary.
	PatchRepository(ctx context.Context, c Caller, projectID, repositoryID string, patch RepositoryPatch) (RepositoryView, error)
	ListMembers(ctx context.Context, c Caller, projectID string) ([]MemberView, error)
	PutMember(ctx context.Context, c Caller, projectID, userID, role string) (MemberView, error)
	// SetProjectSettings moves the project's mutable settings (the ADR-0072
	// agent-mail switch and/or the ADR-0086 default agent profile) in one
	// CAS against version; a stale version is ErrProjectConflict and an
	// agent profile outside the project's organization is
	// ErrAgentProfileInvalid. Maintainer-only at the handler (requireManage).
	SetProjectSettings(ctx context.Context, c Caller, projectID string, patch ProjectSettingsPatch, version int) (ProjectView, error)
	RecordDenied(ctx context.Context, c Caller, projectID, action string) error
}

// Validation limits (the M1 design contract; the tighter of it and
// api/openapi.yaml). Anything the store would reject is rejected here as 422
// so the client learns which field was wrong instead of colliding with a
// database constraint.
const (
	prjMaxNameLen        = 200
	prjMaxDescriptionLen = 2000
	prjMaxSlugLen        = 40
	prjMaxDefaultBranch  = 200
)

var (
	// A slug is lowercase alphanumeric, optionally hyphen-separated, and never
	// begins or ends with a hyphen: that is the derived form of a project name
	// and the only accepted explicit one (ProjectCreate.slug, openapi.yaml —
	// a trailing hyphen here would make a response violate Project.slug).
	prjSlugPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
	// A repository name is a single filename-safe path component: the name
	// becomes repos/<name> inside a run workspace
	// (communication-spec/05-workspaces-security-secrets.md), so it may not
	// contain a separator, and "." and ".." are rejected as traversal by the
	// rule quoted there even though the charset alone would allow them.
	prjRepoNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	// Accepted git remotes, verbatim from RepositoryCreate.git_url in
	// api/openapi.yaml: https/ssh URLs, an absolute file:// path, or an scp-style
	// git@host:path. The file:// arm is additionally gated by
	// Config.AllowFileGitURLs (audit F6): a file:// clone reads an arbitrary
	// worker-readable path, so it is off unless the operator says otherwise.
	prjGitURLPattern = regexp.MustCompile(`^((https|ssh)://[^/\s]+/.+|file:///[^\s]+|git@[^:/\s]+:.+)$`)
)

// EnvAllowFileGitURLs is the server setting behind Config.AllowFileGitURLs
// (audit F6). It is also the worker's own setting of the same name — one
// variable, two independently-defaulted readers, so a lab that sets it once
// in compose turns both halves on.
const EnvAllowFileGitURLs = "COMMUNICATION_ALLOW_FILE_GIT_URLS"

// AllowFileGitURLsFromEnv reads EnvAllowFileGitURLs for the serve/worker
// command wiring. Unset or empty means false (file:// refused); an
// unparseable value is a startup refusal, not a silent fallback — the
// operator who typed it meant to change the setting (the
// COMMUNICATION_COOKIE_SECURE convention).
func AllowFileGitURLsFromEnv(getenv func(string) string) (bool, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv(EnvAllowFileGitURLs))
	if raw == "" {
		return false, nil
	}
	allow, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s %q is not a boolean (true/false)", EnvAllowFileGitURLs, raw)
	}
	return allow, nil
}

// prjGitURLIsFile reports whether an already-pattern-valid git URL uses the
// file:// transport (the pattern only admits the absolute file:/// form).
func prjGitURLIsFile(gitURL string) bool {
	return strings.HasPrefix(gitURL, "file://")
}

// RegisterProjects mounts the project, repository and member routes of
// api/openapi.yaml on s. All of them require a session; the mutations
// additionally require X-CSRF-Token, which HandleAuthed installs from the
// pattern's method.
func RegisterProjects(s *Server, store ProjectStore) {
	h := &prjHandlers{store: store, srv: s}
	s.HandleAuthed("GET /api/v1/projects", http.HandlerFunc(h.listProjects))
	s.HandleAuthed("POST /api/v1/projects", http.HandlerFunc(h.createProject))
	s.HandleAuthed("GET /api/v1/projects/{projectId}", http.HandlerFunc(h.getProject))
	s.HandleAuthed("PATCH /api/v1/projects/{projectId}", http.HandlerFunc(h.patchProject))
	s.HandleAuthed("GET /api/v1/projects/{projectId}/repos", http.HandlerFunc(h.listRepositories))
	s.HandleAuthed("POST /api/v1/projects/{projectId}/repos", http.HandlerFunc(h.addRepository))
	s.HandleAuthed("PATCH /api/v1/projects/{projectId}/repos/{repositoryId}", http.HandlerFunc(h.patchRepository))
	s.HandleAuthed("GET /api/v1/projects/{projectId}/members", http.HandlerFunc(h.listMembers))
	s.HandleAuthed("PUT /api/v1/projects/{projectId}/members/{userId}", http.HandlerFunc(h.putMember))
}

type prjHandlers struct {
	store ProjectStore
	srv   *Server
}

// --- request bodies -----------------------------------------------------

type prjProjectCreateBody struct {
	Name        string `json:"name"`
	Slug        string `json:"slug,omitempty"`
	Description string `json:"description,omitempty"`
}

// prjRepositoryCreateBody is the RepositoryCreate request body, and it carries two
// kinds. Which fields are legal is a function of `kind`, not of the schema's
// required list: a git remote (kind absent — every body written before ADR-0096
// § 3 — or "git") names a name and a git_url; a bound folder names a path, the
// execution policy chosen beside it, and optionally the display name to record it
// under. validate refuses every body whose fields do not belong to the kind it
// names, before the route reads a project or a filesystem.
type prjRepositoryCreateBody struct {
	Name          string  `json:"name"`
	GitURL        string  `json:"git_url"`
	DefaultBranch string  `json:"default_branch,omitempty"`
	Kind          *string `json:"kind,omitempty"`
	Path          *string `json:"path,omitempty"`
	// ExecutionPolicy is ADR-0096 § 2.2's per-folder opt-in: required with kind
	// local_folder, refused on any other body.
	ExecutionPolicy *string `json:"execution_policy,omitempty"`
	// CredentialSecretID (ADR-0061): absent/null means no credential; a uuid
	// must name a same-project (or same-org) integration_broker secret.
	CredentialSecretID *string `json:"credential_secret_id,omitempty"`
}

// kind returns the body's resolved kind: git when the member is absent.
func (b prjRepositoryCreateBody) kind() string {
	if b.Kind == nil {
		return RepositoryKindGit
	}
	return strings.TrimSpace(*b.Kind)
}

// validate is the body's kind-pair rule. The refusals carry the code the route
// answers with, so a client can tell "you mixed two kinds" from "that folder is
// not bindable" — the first is a mistake about the request, the second about the
// machine.
func (b prjRepositoryCreateBody) validate() *prjProblemText {
	switch b.kind() {
	case RepositoryKindGit:
	case RepositoryKindLocalFolder:
	default:
		return &prjProblemText{code: RepositoryCodeKindInvalid, title: "Invalid Repository Kind",
			detail: "kind must be git or local_folder."}
	}
	if b.kind() == RepositoryKindGit {
		if b.Path != nil {
			return &prjProblemText{code: RepositoryCodeKindInvalid, title: "Invalid Repository Kind",
				detail: "path names a directory on this machine and so belongs to a kind: local_folder body; a git remote is named by git_url."}
		}
		if b.ExecutionPolicy != nil {
			return &prjProblemText{code: RepositoryCodeKindInvalid, title: "Invalid Repository Kind",
				detail: "execution_policy is a folder's own opt-in (ADR-0096 § 2.2); a git repository inherits its agent profile's policy, so the field belongs to a kind: local_folder body."}
		}
		// What a git body must name is the existing rule below this function's
		// caller — the name pattern and the git_url pattern, with their own pinned
		// sentences. validate's job is the KIND rule and nothing else, so a body that
		// mixes the two kinds is refused here and a body that is merely incomplete is
		// refused where it always was.
		return nil
	}
	// A folder body. git_url, default_branch and credential_secret_id are a remote's
	// fields, and a folder has no remote to clone, no branch to check out (its
	// checkout state is the person's own working copy, which is L-D3's whole point)
	// and nothing to authenticate against — so naming them is a mistake about what
	// the row IS, and it is refused rather than quietly dropped.
	if strings.TrimSpace(b.GitURL) != "" || strings.TrimSpace(b.DefaultBranch) != "" || b.CredentialSecretID != nil {
		return &prjProblemText{code: RepositoryCodeKindInvalid, title: "Invalid Repository Kind",
			detail: "git_url, default_branch and credential_secret_id are a git remote's fields; a kind: local_folder body names path and execution_policy (and optionally name) instead."}
	}
	if b.Path == nil || strings.TrimSpace(*b.Path) == "" {
		return &prjProblemText{code: RepositoryCodeKindInvalid, title: "Invalid Repository Kind",
			detail: "a kind: local_folder body must name the folder's absolute path."}
	}
	if b.ExecutionPolicy == nil {
		return &prjProblemText{code: LocalFolderCodePolicyRequired, title: "Execution Policy Required",
			detail: "A folder is chatted in only after its execution policy was chosen beside it (ADR-0096 § 2.2), so the field is required here and has no default."}
	}
	if *b.ExecutionPolicy != LocalFolderExecutionPolicy {
		return &prjProblemText{code: LocalFolderCodePolicyRequired, title: "Execution Policy Required",
			detail: "execution_policy must be \"" + LocalFolderExecutionPolicy + "\": that is the one policy this deployment can record honestly, and the profile's own pair CHECK refuses any other value."}
	}
	return nil
}

// prjRepositoryPatchBody keeps both fields as raw JSON so "absent" and
// "null" answer differently (the ADR's rule: a null CLEARS the credential),
// and "absent" stays distinct from every value: a decoded *string would make
// absent and null one request, and a plain json.RawMessage distinguishes all
// three — absent leaves the bytes nil, null arrives as the four bytes
// "null".
type prjRepositoryPatchBody struct {
	CredentialSecretID  json.RawMessage `json:"credential_secret_id"`
	EnvironmentOverride json.RawMessage `json:"environment_override"`
	OrchestratorAnswers json.RawMessage `json:"orchestrator_answers"`
}

// RepositoryPatch is the validated body of the repository route, in the
// shape the store needs: nil is "the body did not name this field", a
// non-nil CredentialSecretID of "" is the explicit clear (JSON null), and a
// non-nil EnvironmentOverride carries the canonical override word (auto,
// none or one of the five kinds — environment.ParseOverride's answer).
type RepositoryPatch struct {
	CredentialSecretID  *string
	EnvironmentOverride *string
	// OrchestratorAnswers is ADR-0095's answer level (off | routine | all).
	OrchestratorAnswers *string
}

// LocalFolderInput is the validated body of a local-folder binding, in the shape
// the store writes it: the path as the caller named it (the store checks it
// again), the display name to record ("" takes the folder's base name), the policy
// the body carried, and the two facts about the deployment that no request body
// may supply.
type LocalFolderInput struct {
	// Path is the folder to bind. The store runs the whole rule over it again —
	// absolute, cleaned, no `..`, a real directory rather than a link to one, not
	// `/`, not the user's home, not inside the installation's data dir, readable —
	// because a write path that trusts its caller's validation is one handler away
	// from a bug, and because the same rule has a second caller (`communication
	// local`, which never goes through this route).
	Path string
	// Name is the project-unique display name; "" takes the folder's base name.
	Name string
	// ExecutionPolicy is ADR-0096 § 2.2's opt-in. It has one value and the store
	// refuses the write without it: a folder is chatted in only after its policy was
	// chosen beside it, so a default here would be the claim the ADR forbids.
	ExecutionPolicy string
	// Local is ADR-0096 § 2.4's deployment fact, carried as an argument for the same
	// reason agent_profiles_write.go carries it — it is a fact about the deployment,
	// never about the request, and its only writer in production is the serve stack
	// `communication local` started. False refuses the write before a single
	// statement runs, at the store as well as at the route.
	Local bool
	// DataDir is this installation's own directory, refused as a folder and as an
	// ancestor of one because it holds the database, the keyring and the artifacts.
	// The route fills it from LocalDataDir below; an empty value refuses nothing on
	// that arm, which is why the command that resolved the layout hands it over
	// rather than leaving the API to guess at somebody else's tree.
	DataDir string
}

// LocalDataDir is the folder guard for this replica: the local installation's own
// data directory, which a bound folder may never be nor live inside (ADR-0096
// § 1.3 refuses to adopt a foreign tree as a data dir, and § 3 refuses to bind one
// in the other direction — the tree that holds the cluster, the keyring and the
// artifact store is not a workspace).
//
// It is a path, not a mode: whether this replica IS the local profile stays
// api.Config.LocalProfile, a Go value with exactly one writer (§ 4.3). The honest
// source of the path is the layout the local command itself resolved and handed to
// the stack it started, one row of localEnv's table: the workspace root and the
// artifact root are direct children of the data dir by construction (§ 1.10), so
// their parent is the data dir. A dedicated COMMUNICATION_LOCAL_DATA_DIR would be a
// second spelling of a directory this deployment already names, and the only
// failure it buys is the two disagreeing — so the derivation stays confined to the
// callers that already gate on local mode, and an unresolvable value refuses
// nothing here rather than inventing a home.
func LocalDataDir(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	for _, key := range []string{"COMMUNICATION_WORKSPACE_ROOT", "COMMUNICATION_ARTIFACT_ROOT"} {
		v := strings.TrimSpace(getenv(key))
		if v == "" || !filepath.IsAbs(v) {
			// A relative root is not the data dir of anything, and guessing at one
			// would make a security guard depend on the process's working directory.
			continue
		}
		return filepath.Dir(filepath.Clean(v))
	}
	return ""
}

type prjMemberPutBody struct {
	Role string `json:"role"`
}

// ProjectSettingsPatch is the validated body of the settings route, in the
// shape the store needs: every field carries its own "the body named it" answer
// so "absent" (leave it alone) and "null" (clear it) stay different requests.
// What the struct cannot carry is `version`, which travels as its own argument
// because it is not a setting.
type ProjectSettingsPatch struct {
	// AgentMailEnabled is the ADR-0072 switch; nil = the body did not name it.
	AgentMailEnabled *bool
	// DefaultAgentProfileSet is true when the body named default_agent_profile_id.
	DefaultAgentProfileSet bool
	// DefaultAgentProfileID is the new default, nil to clear it. Only read when
	// DefaultAgentProfileSet is true.
	DefaultAgentProfileID *string
	// OrchestratorProfileSet is true when the body named
	// orchestrator_profile_id (ADR-0095); OrchestratorProfileID is the new
	// profile, nil to turn the orchestrator off.
	OrchestratorProfileSet bool
	OrchestratorProfileID  *string
}

// prjSettingsPatchBody keeps both settings optional (ADR-0086 § 3: an old client
// that PATCHes only agent_mail_enabled keeps working) and keeps the new one as
// raw JSON for the same reason prjRepositoryPatchBody does — a decoded *string
// would make "absent" and "null" one request, and null is the only way to clear
// a default. `version` stays required.
type prjSettingsPatchBody struct {
	AgentMailEnabled      *bool           `json:"agent_mail_enabled"`
	DefaultAgentProfileID json.RawMessage `json:"default_agent_profile_id"`
	OrchestratorProfileID json.RawMessage `json:"orchestrator_profile_id"`
	Version               int             `json:"version"`
}

// prjList is the {items:[...]} envelope every collection route returns, so a
// client can always iterate body.items even when it is empty.
type prjList[T any] struct {
	Items T `json:"items"`
}

// --- handlers -----------------------------------------------------------

func (h *prjHandlers) listProjects(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	projects, err := h.store.ListProjects(r.Context(), c)
	if err != nil {
		h.fail(w, r, c, "", "project.list", prjNoConflict, err)
		return
	}
	if projects == nil {
		projects = []ProjectView{}
	}
	WriteJSON(w, http.StatusOK, prjList[[]ProjectView]{Items: projects})
}

func (h *prjHandlers) createProject(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	var body prjProjectCreateBody
	if err := DecodeJSON(r, &body); err != nil {
		h.badRequest(w, r, err)
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		prjInvalid(w, "name is required.")
		return
	}
	if utf8.RuneCountInString(name) > prjMaxNameLen {
		prjInvalid(w, fmt.Sprintf("name must be at most %d characters.", prjMaxNameLen))
		return
	}
	if utf8.RuneCountInString(body.Description) > prjMaxDescriptionLen {
		prjInvalid(w, fmt.Sprintf("description must be at most %d characters.", prjMaxDescriptionLen))
		return
	}
	slug := strings.TrimSpace(body.Slug)
	if slug == "" {
		if slug = prjDeriveSlug(name); slug == "" {
			prjInvalid(w, "could not derive a slug from name; supply one explicitly.")
			return
		}
	} else if !prjSlugPattern.MatchString(slug) {
		prjInvalid(w, "slug must match "+prjSlugPattern.String()+" (at most 40 characters, no leading or trailing hyphen).")
		return
	}

	project, err := h.store.CreateProject(r.Context(), c, name, slug, body.Description)
	if err != nil {
		h.fail(w, r, c, "", "project.create",
			"A project with that slug already exists in your organization.", err)
		return
	}
	WriteJSON(w, http.StatusCreated, project)
}

func (h *prjHandlers) getProject(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	projectID := r.PathValue("projectId")
	project, err := h.store.GetProject(r.Context(), c, projectID)
	if err != nil {
		h.fail(w, r, c, projectID, "project.get", prjNoConflict, err)
		return
	}
	WriteJSON(w, http.StatusOK, project)
}

// prjSettingsConflict is the 409 detail for a CAS loss on the settings patch.
const prjSettingsConflict = "The project changed beneath you; refetch it and retry with the current version."

// patchProject moves the project's mutable settings: the ADR-0072 agent-mail
// switch and, beside it, the ADR-0086 default agent profile. Each field is
// optional, so a client that names only the mail switch keeps working; a body
// that names NEITHER is refused instead of answering 200 for a request that
// changed nothing. Maintainer-only — the same gate for both settings — and
// optimistic against `version`, which one write bumps once however many fields
// it moved.
func (h *prjHandlers) patchProject(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	projectID := r.PathValue("projectId")
	if !h.requireManage(w, r, c, projectID, "project.settings.update") {
		return
	}
	var body prjSettingsPatchBody
	if err := DecodeJSON(r, &body); err != nil {
		h.badRequest(w, r, err)
		return
	}
	patch, problem := body.toPatch()
	if problem != nil {
		// A plain 400: the body was fine JSON and named nothing this route moves,
		// which is a mistake of the request as a whole rather than of one field's
		// value (that is what 422 says).
		ghiProblem(w, http.StatusBadRequest, problem.code, problem.title, problem.detail)
		return
	}
	if body.Version < 1 {
		prjInvalid(w, "version must be at least 1.")
		return
	}
	project, err := h.store.SetProjectSettings(r.Context(), c, projectID, patch, body.Version)
	if err != nil {
		if errors.Is(err, ErrAgentProfileInvalid) {
			if patch.OrchestratorProfileSet && !patch.DefaultAgentProfileSet {
				prjAgentProfileProblem(w, "orchestrator_profile_id must name an agent profile of this project's organization, or null to turn the orchestrator off.")
				return
			}
			prjAgentProfileProblem(w, "default_agent_profile_id must name an agent profile of this project's organization, or null to clear the default.")
			return
		}
		h.fail(w, r, c, projectID, "project.settings.update", prjSettingsConflict, err)
		return
	}
	WriteJSON(w, http.StatusOK, project)
}

// prjProblemText is a 400 this route answers with: a code, a title and one
// sentence for a human.
type prjProblemText struct{ code, title, detail string }

// toPatch turns the decoded body into the store's patch, refusing the two
// shapes that must never reach a write: a body that names no setting at all,
// and a default_agent_profile_id that is neither null nor a string (a number,
// an object, an array) — the store's reference check cannot speak those.
func (b prjSettingsPatchBody) toPatch() (ProjectSettingsPatch, *prjProblemText) {
	patch := ProjectSettingsPatch{AgentMailEnabled: b.AgentMailEnabled}
	if b.AgentMailEnabled == nil && b.DefaultAgentProfileID == nil && b.OrchestratorProfileID == nil {
		return patch, &prjProblemText{
			code:  "invalid_request",
			title: "Invalid Request",
			detail: "Name at least one setting to change: agent_mail_enabled, " +
				"default_agent_profile_id (null clears the default) or " +
				"orchestrator_profile_id (null turns the orchestrator off).",
		}
	}
	if b.OrchestratorProfileID != nil {
		patch.OrchestratorProfileSet = true
		if string(bytes.TrimSpace(b.OrchestratorProfileID)) != "null" {
			var id string
			if err := json.Unmarshal(b.OrchestratorProfileID, &id); err != nil {
				return patch, &prjProblemText{
					code:   "invalid_agent_profile",
					title:  "Invalid Agent Profile",
					detail: "orchestrator_profile_id must be an agent profile id or null.",
				}
			}
			patch.OrchestratorProfileID = &id
		}
	}
	if b.DefaultAgentProfileID == nil {
		return patch, nil
	}
	patch.DefaultAgentProfileSet = true
	if string(bytes.TrimSpace(b.DefaultAgentProfileID)) == "null" {
		return patch, nil // the explicit clear
	}
	var id string
	if err := json.Unmarshal(b.DefaultAgentProfileID, &id); err != nil {
		return patch, &prjProblemText{
			code:   "invalid_agent_profile",
			title:  "Invalid Agent Profile",
			detail: "default_agent_profile_id must be an agent profile id or null.",
		}
	}
	patch.DefaultAgentProfileID = &id
	return patch, nil
}

func (h *prjHandlers) listRepositories(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	projectID := r.PathValue("projectId")
	repos, err := h.store.ListRepositories(r.Context(), c, projectID)
	if err != nil {
		h.fail(w, r, c, projectID, "repository.list", prjNoConflict, err)
		return
	}
	if repos == nil {
		repos = []RepositoryView{}
	}
	WriteJSON(w, http.StatusOK, prjList[[]RepositoryView]{Items: repos})
}

func (h *prjHandlers) addRepository(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	projectID := r.PathValue("projectId")
	var body prjRepositoryCreateBody
	if err := DecodeJSON(r, &body); err != nil {
		h.badRequest(w, r, err)
		return
	}
	// The kind decides everything that follows, and it is resolved before the
	// visibility check for the reason the block below states: an invalid body is the
	// client's mistake and says nothing about whether the project exists. A
	// kind: local_folder body that is well-formed takes the folder branch, which is
	// where ADR-0096 § 2.4's posture lives — a team replica refuses the KIND before
	// it looks at any path, so a request can never make this process stat a directory
	// it has no business touching.
	if problem := body.validate(); problem != nil {
		ghiProblem(w, http.StatusUnprocessableEntity, problem.code, problem.title, problem.detail)
		return
	}
	if body.kind() == RepositoryKindLocalFolder {
		h.addLocalFolder(w, r, c, projectID, body)
		return
	}
	if !prjRepoNamePattern.MatchString(body.Name) {
		prjInvalid(w, "repository name must match "+prjRepoNamePattern.String()+".")
		return
	}
	if body.Name == "." || body.Name == ".." {
		prjInvalid(w, "repository name must not be . or ..")
		return
	}
	if !prjGitURLPattern.MatchString(body.GitURL) {
		prjInvalid(w, "git_url must be https://, ssh://, git@host:path or file://.")
		return
	}
	if prjGitURLIsFile(body.GitURL) && !h.srv.cfg.AllowFileGitURLs {
		// Audit F6: a file:// clone lets any project maintainer make the
		// worker read an arbitrary worker-readable path. The shape stays in
		// the contract (existing rows are not migrated), but writing one is
		// a server-wide opt-in. PATCH cannot change git_url, so this gate
		// covers every way a file:// URL enters.
		prjInvalid(w, "file:// repository URLs are disabled on this server; set "+EnvAllowFileGitURLs+"=true for local development")
		return
	}
	branch := strings.TrimSpace(body.DefaultBranch)
	if branch == "" {
		branch = "main"
	}
	if utf8.RuneCountInString(branch) > prjMaxDefaultBranch {
		prjInvalid(w, fmt.Sprintf("default_branch must be at most %d characters.", prjMaxDefaultBranch))
		return
	}

	if !h.requireManage(w, r, c, projectID, "repository.add") {
		return
	}
	credentialSecretID := ""
	if body.CredentialSecretID != nil {
		credentialSecretID = strings.TrimSpace(*body.CredentialSecretID)
		if credentialSecretID != "" && !validUUIDString(credentialSecretID) {
			prjCredentialProblem(w, "credential_secret_id must be a uuid naming an integration_broker secret of this project.")
			return
		}
	}
	repo, err := h.store.AddRepository(r.Context(), c, projectID, body.Name, body.GitURL, branch, credentialSecretID)
	if err != nil {
		if errors.Is(err, ErrRepositoryCredentialInvalid) {
			prjCredentialProblem(w, "credential_secret_id must name an integration_broker secret of this project or its organization.")
			return
		}
		h.fail(w, r, c, projectID, "repository.add",
			fmt.Sprintf("A repository named %q already exists in this project.", body.Name), err)
		return
	}
	WriteJSON(w, http.StatusCreated, repo)
}

// addLocalFolder is the kind: local_folder arm of the create route (ADR-0096
// § 3). Three things happen in this order and the order is the security property:
// the deployment is asked whether it may record a folder at all; only then is the
// caller's project right checked; and only then does the store touch the
// filesystem. A team replica therefore never stats a path a request named.
//
// The refusals come back from the store with their own codes, because the rules
// are the store's (it holds the pair CHECK and the second caller, `communication
// local`, runs the same function): the route's job is to turn a coded refusal into
// the 422 the client switches on, and the duplicate-path refusal into the 409 the
// contract promises.
func (h *prjHandlers) addLocalFolder(w http.ResponseWriter, r *http.Request, c Caller, projectID string, body prjRepositoryCreateBody) {
	// Not being able to manage the project is 404/403 here exactly as it is on the
	// git arm: the deployment posture is not a reason to tell a stranger that the
	// project exists (ADR-0014 §3), and it is not a reason to answer 422 to a
	// request the caller was never allowed to make.
	if !h.requireManage(w, r, c, projectID, "repository.add") {
		return
	}
	local := h.srv.localMode()
	if !local {
		// ADR-0096 § 2.4, the same posture as the profile route's `os_user` guard: the
		// kind is refused, never degraded into a git remote at a file:// URL (which
		// would be a clone, which is exactly what L-D3 forbids), and the audit row
		// lands BEFORE the document, because this is the only place the refusal is
		// decided and a coded 422 nobody can find in the audit is a hole.
		h.denied(w, r, c, projectID, "repository.add",
			"local_folder is refused on a deployment that is not communication local")
		prjFolderProblem(w, LocalFolderCodeRefused, "Local Folder Refused",
			"A local folder is only available in communication local (ADR-0096 § 2.4): the row records a run with your own account's filesystem reach, and a team deployment has one runner per job, not one operator per machine.")
		return
	}
	repo, err := h.store.AddLocalFolder(r.Context(), c, projectID, LocalFolderInput{
		Path:            strings.TrimSpace(*body.Path),
		Name:            strings.TrimSpace(body.Name),
		ExecutionPolicy: *body.ExecutionPolicy,
		// The deployment facts, from the replica and never from the body: § 2.4's
		// local profile (the fact the refusal above just resolved), and § 1.3's data
		// dir, read back off the layout this process was started with. Handing the
		// store the same fact rather than `true` is deliberate: the store re-runs the
		// check on its own argument, and a route that asserted locality it had not
		// asked about is how guard 1 becomes a comment.
		Local:   local,
		DataDir: LocalDataDir(nil),
	})
	if err != nil {
		var problem *RepositoryFolderProblem
		switch {
		case errors.As(err, &problem):
			prjFolderProblem(w, problem.Code, prjFolderProblemTitle(problem.Code), problem.Detail)
		case errors.Is(err, ErrRepositoryFolderRefused):
			// A refusal that arrived without a code (an adapter with nothing to give)
			// still answers 422 with one, because the fallback is the posture the ADR
			// states: this is not a folder server. A lost reason must never become a
			// 500, which is the answer a client cannot act on.
			prjFolderProblem(w, LocalFolderCodeRefused, prjFolderProblemTitle(LocalFolderCodeRefused),
				"The server refused this folder for a reason it did not name; check that this is a communication local installation and that the path is one it may bind.")
		case errors.As(err, new(*RepositoryFolderCasing)):
			// The same 409 family with its own code and its own subject: the project
			// binds a path that folds to the one sent but is not it. The caller named a
			// directory; the answer names the directory that stands.
			var casing *RepositoryFolderCasing
			_ = errors.As(err, &casing)
			ghiProblem(w, http.StatusConflict, LocalFolderCodeBoundCasing, "Folder Path Differs In Casing",
				fmt.Sprintf("This project already binds %s. The path you sent, %s, is that path with different casing, and the folder is bound once per project under the path the row carries.",
					casing.BoundPath, casing.AskedPath))
		case errors.As(err, new(*RepositoryNameConflict)):
			// The NAME rule colliding with a folder's derived label. The request did
			// not name the label the collision is about — the server derived it from the
			// folder — so the answer says the derived name, and points at the one field
			// that can be different: `name`.
			var taken *RepositoryNameConflict
			_ = errors.As(err, &taken)
			WriteProblem(w, http.StatusConflict, "Conflict",
				fmt.Sprintf("A repository named %q already exists in this project, so this folder was not bound. Send \"name\" to record %s under a different label.",
					taken.Name, taken.Path))
		case errors.Is(err, ErrRepositoryFolderBound):
			// 409, and the sentence names the rule rather than the constraint: two rows
			// for one folder would be two bindings of it, and the person who added it
			// first is the one whose row stands. This arm sits BELOW the two typed ones
			// because both of them unwrap onto this sentinel — a switch that tested the
			// general answer first would answer a casing collision, and a name collision,
			// with the sentence for a plain reuse and throw away the fact the caller
			// needs.
			WriteProblem(w, http.StatusConflict, "Conflict",
				"This project already binds that folder. A folder is bound once per project; rename the existing repository row if the label is what you meant to change.")
		default:
			h.fail(w, r, c, projectID, "repository.add", prjNoConflict, err)
			return
		}
		return
	}
	WriteJSON(w, http.StatusCreated, repo)
}

// prjFolderProblem is the 422 with the folder's own code (ADR-0030's convention,
// the one prjCredentialProblem plays for ADR-0061): the `type` URI ends in the code
// and `code` repeats it, so clients switch on `code` and nobody parses a sentence.
func prjFolderProblem(w http.ResponseWriter, code, title, detail string) {
	ghiProblem(w, http.StatusUnprocessableEntity, code, title, detail)
}

// prjFolderProblemTitle is the problem document's title for a code. The detail
// carries the sentence a person reads; the title names the family, so a client that
// shows only the title still says something true.
func prjFolderProblemTitle(code string) string {
	switch code {
	case LocalFolderCodeRefused:
		return "Local Folder Refused"
	case LocalFolderCodePolicyRequired:
		return "Execution Policy Required"
	case LocalFolderCodeNotAbsolute, LocalFolderCodeNotClean:
		return "Invalid Folder Path"
	case LocalFolderCodeNotFound, LocalFolderCodeNotDirectory, LocalFolderCodeIsLink,
		LocalFolderCodeIsRoot, LocalFolderCodeIsHome, LocalFolderCodeInDataDir,
		LocalFolderCodeNotReadable:
		return "Folder Not Bindable"
	default:
		return "Invalid Local Folder"
	}
}

// patchRepository is the repository PATCH route: ADR-0061's GitHub
// credential and ADR-0093's environment override, in one write. Each field
// is optional, so a client that patches only the credential keeps working;
// a body that names NEITHER is refused (400, like the project settings
// route's "names no setting") instead of answering 200 for a request that
// changed nothing. `credential_secret_id` is a uuid to set it, null to clear
// it; `environment_override` is one of auto, none or the five kinds —
// anything else is 400 `invalid_environment_override`. Maintainer only,
// same gate as add.
func (h *prjHandlers) patchRepository(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	projectID := r.PathValue("projectId")
	repositoryID := r.PathValue("repositoryId")
	if !validUUIDString(repositoryID) {
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such repository in this project.")
		return
	}
	var body prjRepositoryPatchBody
	if err := DecodeJSON(r, &body); err != nil {
		h.badRequest(w, r, err)
		return
	}

	patch := RepositoryPatch{}
	credentialNamed := len(body.CredentialSecretID) > 0
	overrideNamed := len(body.EnvironmentOverride) > 0
	answersNamed := len(body.OrchestratorAnswers) > 0
	if !credentialNamed && !overrideNamed && !answersNamed {
		// A plain 400: the body was fine JSON and named nothing this route
		// moves — the request as a whole is the mistake, not one field's
		// value (that is what 422 says). Same answer the project settings
		// route gives its "names no setting" body.
		ghiProblem(w, http.StatusBadRequest, "invalid_request", "Invalid Request",
			"Name at least one field to change: credential_secret_id (a uuid or null), "+
				"environment_override (auto, none or a kind) or orchestrator_answers (off, routine or all).")
		return
	}
	if credentialNamed {
		raw := strings.TrimSpace(string(body.CredentialSecretID))
		if raw == "null" {
			clear := ""
			patch.CredentialSecretID = &clear
		} else {
			var s string
			if err := json.Unmarshal([]byte(raw), &s); err != nil || !validUUIDString(s) {
				prjCredentialProblem(w, "credential_secret_id must be a uuid naming an integration_broker secret of this project, or null to clear it.")
				return
			}
			patch.CredentialSecretID = &s
		}
	}
	if overrideNamed {
		raw := strings.TrimSpace(string(body.EnvironmentOverride))
		// null is not an override: the column is NOT NULL with no "clear"
		// state, so there is nothing null could mean. (Unmarshaling "null" into
		// a string would succeed and read as "" — auto — and invent a clear
		// the ADR never promised.)
		if raw == "null" {
			prjEnvOverrideProblem(w, "environment_override must be one of auto, none, mise, tool-versions, devbox, devenv or flake.")
			return
		}
		var s string
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			prjEnvOverrideProblem(w, "environment_override must be one of auto, none, mise, tool-versions, devbox, devenv or flake.")
			return
		}
		canonical, err := environment.ParseOverride(s)
		if err != nil {
			prjEnvOverrideProblem(w, "environment_override must be one of auto, none, mise, tool-versions, devbox, devenv or flake.")
			return
		}
		patch.EnvironmentOverride = &canonical
	}
	if answersNamed {
		var s string
		var level domain.OrchestratorAnswers
		ok := json.Unmarshal(body.OrchestratorAnswers, &s) == nil
		if ok {
			level, ok = domain.ParseOrchestratorAnswers(s)
		}
		if !ok {
			ghiProblem(w, http.StatusUnprocessableEntity, "invalid_orchestrator_answers", "Invalid Orchestrator Answers",
				"orchestrator_answers must be one of off, routine or all.")
			return
		}
		v := string(level)
		patch.OrchestratorAnswers = &v
	}
	if !h.requireManage(w, r, c, projectID, "repository.update") {
		return
	}
	repo, err := h.store.PatchRepository(r.Context(), c, projectID, repositoryID, patch)
	if err != nil {
		switch {
		case errors.Is(err, ErrRepositoryCredentialInvalid):
			prjCredentialProblem(w, "credential_secret_id must name an integration_broker secret of this project or its organization.")
		case errors.Is(err, ErrRepositoryEnvironmentInvalid):
			prjEnvOverrideProblem(w, "environment_override must be one of auto, none, mise, tool-versions, devbox, devenv or flake.")
		case errors.Is(err, ErrProjectNotFound):
			h.denied(w, r, c, projectID, "repository.update", "no such repository in this project")
			WriteProblem(w, http.StatusNotFound, "Not Found", "No such repository in this project.")
		default:
			h.fail(w, r, c, projectID, "repository.update", prjNoConflict, err)
		}
		return
	}
	WriteJSON(w, http.StatusOK, repo)
}

// prjEnvOverrideProblem is ADR-0093's 400 with the `invalid_environment_
// override` code — the same typed-problem convention as prjAgentProfileProblem:
// one code clients switch on.
func prjEnvOverrideProblem(w http.ResponseWriter, detail string) {
	ghiProblem(w, http.StatusBadRequest, "invalid_environment_override",
		"Invalid Environment Override", detail)
}

// prjCredentialProblem is the 422 with the `invalid_credential_secret` code
// (the ADR-0030 convention the github issue route established: the `type`
// URI ends in the code and `code` repeats it, so clients switch on `code`).
func prjCredentialProblem(w http.ResponseWriter, detail string) {
	ghiProblem(w, http.StatusUnprocessableEntity, "invalid_credential_secret",
		"Invalid Credential Secret", detail)
}

// prjAgentProfileProblem is ADR-0086's 400 with the `invalid_agent_profile`
// code — the same typed-problem convention: one code clients switch on.
func prjAgentProfileProblem(w http.ResponseWriter, detail string) {
	ghiProblem(w, http.StatusBadRequest, "invalid_agent_profile",
		"Invalid Agent Profile", detail)
}

func (h *prjHandlers) listMembers(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	projectID := r.PathValue("projectId")
	members, err := h.store.ListMembers(r.Context(), c, projectID)
	if err != nil {
		h.fail(w, r, c, projectID, "member.list", prjNoConflict, err)
		return
	}
	if members == nil {
		members = []MemberView{}
	}
	WriteJSON(w, http.StatusOK, prjList[[]MemberView]{Items: members})
}

func (h *prjHandlers) putMember(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	projectID := r.PathValue("projectId")
	userID := r.PathValue("userId")

	var body prjMemberPutBody
	if err := DecodeJSON(r, &body); err != nil {
		h.badRequest(w, r, err)
		return
	}
	if !authz.ValidRole(body.Role) {
		prjInvalid(w, "role must be maintainer, contributor or viewer.")
		return
	}
	if !h.requireManage(w, r, c, projectID, "member.put") {
		return
	}
	member, err := h.store.PutMember(r.Context(), c, projectID, userID, body.Role)
	if err != nil {
		h.fail(w, r, c, projectID, "member.put", prjNoConflict, err)
		return
	}
	WriteJSON(w, http.StatusOK, member)
}

// --- shared plumbing ----------------------------------------------------

// caller extracts the store Caller from the authenticated principal.
// RequireAuth has already rejected anonymous requests, so a missing
// principal here means a middleware bug and answers 500 rather than leaking a
// zero-valued caller into an authorization decision.
func (h *prjHandlers) caller(w http.ResponseWriter, r *http.Request) (Caller, bool) {
	p, ok := PrincipalFrom(r.Context())
	if !ok {
		h.serverError(w, r, "", "no action", errors.New("api: no principal in context"))
		return Caller{}, false
	}
	return Caller{UserID: p.UserID, OrganizationID: p.OrganizationID, IsOrgAdmin: p.IsOrgAdmin}, true
}

// requireManage answers a mutation against a project the caller may not
// manage. Not being able to see the project at all is a 404 (no existence
// leak); seeing it but not managing it is a 403. Both write an audit row.
func (h *prjHandlers) requireManage(w http.ResponseWriter, r *http.Request, c Caller, projectID, action string) bool {
	project, err := h.store.GetProject(r.Context(), c, projectID)
	if err != nil {
		h.fail(w, r, c, projectID, action, prjNoConflict, err)
		return false
	}
	role := authz.Role(project.MyRole)
	if authz.CanManage(c.IsOrgAdmin, role) {
		return true
	}
	h.denied(w, r, c, projectID, action, "the project is not visible to you")
	if !authz.CanView(c.IsOrgAdmin, role) {
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such project.")
		return false
	}
	WriteProblem(w, http.StatusForbidden, "Forbidden",
		"Your project role is read-only; a maintainer is required.")
	return false
}

// fail maps a store error onto the HTTP contract: 404 for unknown or
// inaccessible projects (plus an audit row), 409 for a unique clash — whose
// user-facing explanation only the calling route knows — and 500 for
// anything else.
func (h *prjHandlers) fail(w http.ResponseWriter, r *http.Request, c Caller, projectID, action, conflictDetail string, err error) {
	switch {
	case errors.Is(err, ErrProjectConflict):
		WriteProblem(w, http.StatusConflict, "Conflict", conflictDetail)
	case errors.Is(err, ErrProjectNotFound):
		h.denied(w, r, c, projectID, action, "no such project, or it is not visible to you")
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such project.")
	default:
		h.serverError(w, r, projectID, action, err)
	}
}

// prjNoConflict is the conflict detail for routes that cannot produce a
// conflict; a conflict there is reported as a plain 409.
const prjNoConflict = "The request conflicts with existing state."

// denied records a refused attempt. A failure to record it is logged but must
// not change the answer the client gets — the request is denied either way.
func (h *prjHandlers) denied(w http.ResponseWriter, r *http.Request, c Caller, projectID, action, reason string) {
	if err := h.store.RecordDenied(r.Context(), c, projectID, action); err != nil {
		h.log(r).ErrorContext(r.Context(), "could not write audit denial",
			slog.String("action", action),
			slog.String("project_id", projectID),
			slog.String("request_id", RequestIDFrom(r)),
			slog.Any("error", err))
		return
	}
	h.log(r).WarnContext(r.Context(), "access denied",
		slog.String("action", action),
		slog.String("user_id", c.UserID),
		slog.String("project_id", projectID),
		slog.String("reason", reason),
		slog.String("request_id", RequestIDFrom(r)))
}

func (h *prjHandlers) serverError(w http.ResponseWriter, r *http.Request, projectID, action string, err error) {
	h.log(r).ErrorContext(r.Context(), "project store failure",
		slog.String("action", action),
		slog.String("project_id", projectID),
		slog.String("request_id", RequestIDFrom(r)),
		slog.Any("error", err))
	// The store error may name tables and connection details; the client gets
	// the request id to quote instead.
	WriteProblem(w, http.StatusInternalServerError, "Internal Server Error",
		"The server could not complete the request. Use the request id when reporting it.")
}

func (h *prjHandlers) badRequest(w http.ResponseWriter, r *http.Request, err error) {
	status, title := http.StatusBadRequest, "Invalid Request Body"
	switch {
	case errors.Is(err, ErrBodyTooLarge):
		status, title = http.StatusRequestEntityTooLarge, "Request Body Too Large"
	case errors.Is(err, ErrBodyEmpty):
		status, title = http.StatusBadRequest, "Request Body Required"
	}
	WriteProblem(w, status, title, "The request body must be a JSON object matching this endpoint's schema.")
	h.log(r).WarnContext(r.Context(), "rejected request body",
		slog.String("path", r.URL.Path),
		slog.String("request_id", RequestIDFrom(r)),
		slog.Any("error", err))
}

func (h *prjHandlers) log(r *http.Request) *slog.Logger {
	if h.srv != nil {
		return h.srv.logger
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// prjInvalid writes the 422 problem+json every validation failure shares.
func prjInvalid(w http.ResponseWriter, detail string) {
	WriteProblem(w, http.StatusUnprocessableEntity, "Validation Failed", detail)
}

// prjDeriveSlug turns a project name into a URL-safe slug: lowercased, runs of
// non-alphanumeric characters collapsed to a single '-', trimmed, at most 40
// characters (api/openapi.yaml createProject). An empty result means the name
// contained nothing sluggable.
func prjDeriveSlug(name string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case !prevDash:
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > prjMaxSlugLen {
		slug = strings.Trim(slug[:prjMaxSlugLen], "-")
	}
	return slug
}
