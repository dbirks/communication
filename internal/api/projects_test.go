package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/authz"
	"github.com/dbirks/communication/internal/domain"
)

// --- fake store ---------------------------------------------------------

// prjFakeStore is an in-memory ProjectStore: enough behaviour to exercise the
// handlers' status codes, validation and denial recording without a database.
// The database behaviour itself is covered by
// internal/store/postgres/projects_test.go.
type prjFakeStore struct {
	byID      map[string]ProjectView
	repos     map[string][]RepositoryView
	members   map[string][]MemberView
	nextID    int
	created   []prjCreateCall
	added     []prjAddCall
	patched   []prjPatchCall
	put       []prjPutCall
	settings  []prjSettingsCall
	denied    []prjDenial
	folders   []prjFolderCall // the AddLocalFolder calls the handlers made
	customErr error           // returned by the next call instead of the normal answer
	// folderErr is the store's answer to the NEXT folder bind: a coded
	// *RepositoryFolderProblem, an ErrRepositoryFolderBound, or nil for the
	// success the fake then serves out of its own table.
	folderErr error
	// folderVCS is the local_vcs the fake records for a bound folder, so a test can
	// be shown "git" without the fake stat-ing anything.
	folderVCS string
}

type prjSettingsCall struct {
	projectID string
	enabled   bool // the mail switch the body named (false when it named none)
	version   int
	patch     ProjectSettingsPatch
}

type prjCreateCall struct{ name, slug, description string }
type prjAddCall struct {
	projectID, name, gitURL, defaultBranch, credentialSecretID string
}
type prjPatchCall struct {
	projectID, repositoryID                 string
	credentialSecretID, environmentOverride *string
	orchestratorAnswers                     *string
}
type prjPutCall struct {
	projectID, userID, role string
}
type prjDenial struct {
	projectID, action string
}

func prjNewFakeStore() *prjFakeStore {
	return &prjFakeStore{
		byID:    map[string]ProjectView{},
		repos:   map[string][]RepositoryView{},
		members: map[string][]MemberView{},
		nextID:  1,
	}
}

func (f *prjFakeStore) addProject(p ProjectView) string {
	if p.ID == "" {
		p.ID = fmt.Sprintf("p%d", f.nextID)
	}
	f.nextID++
	if p.Version == 0 {
		p.Version = 1
	}
	f.byID[p.ID] = p
	if _, ok := f.members[p.ID]; !ok {
		f.members[p.ID] = []MemberView{{UserID: "u-1", DisplayName: "David", Role: "maintainer"}}
	}
	return p.ID
}

func (f *prjFakeStore) ListProjects(ctx context.Context, c Caller) ([]ProjectView, error) {
	if f.customErr != nil {
		return nil, f.customErr
	}
	ids := make([]string, 0, len(f.byID))
	for id := range f.byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]ProjectView, 0, len(ids))
	for _, id := range ids {
		p := f.byID[id]
		if authz.CanView(c.IsOrgAdmin, authz.Role(p.MyRole)) {
			out = append(out, prjAsCaller(p, c))
		}
	}
	return out, nil
}

func (f *prjFakeStore) CreateProject(ctx context.Context, c Caller, name, slug, description string) (ProjectView, error) {
	if f.customErr != nil {
		return ProjectView{}, f.customErr
	}
	f.created = append(f.created, prjCreateCall{name, slug, description})
	for _, p := range f.byID {
		if p.Slug == slug {
			return ProjectView{}, ErrProjectConflict
		}
	}
	p := ProjectView{
		ID:          fmt.Sprintf("p%d", f.nextID),
		Slug:        slug,
		Name:        name,
		Description: description,
		CreatedAt:   prjFixedTime,
		Version:     1,
		MyRole:      string(authz.RoleMaintainer),
	}
	// The real store renders a NULL `projects.color` through the deterministic
	// pick (ADR-0078), so the double does too: a created project has no CHOSEN
	// colour, and the wire still never carries an empty one.
	p.Color = domain.CatchUpProjectColorOr(p.ID, p.Color)
	f.nextID++
	f.byID[p.ID] = p
	f.members[p.ID] = []MemberView{{UserID: c.UserID, DisplayName: "David", Role: "maintainer"}}
	return p, nil
}

func (f *prjFakeStore) GetProject(ctx context.Context, c Caller, projectID string) (ProjectView, error) {
	if f.customErr != nil {
		return ProjectView{}, f.customErr
	}
	p, ok := f.byID[projectID]
	if !ok {
		return ProjectView{}, ErrProjectNotFound
	}
	if !authz.CanView(c.IsOrgAdmin, authz.Role(p.MyRole)) {
		return ProjectView{}, ErrProjectNotFound
	}
	return prjAsCaller(p, c), nil
}

// SetProjectSettings mirrors the real store (ADR-0072 + ADR-0086): visibility
// first (the same not-found answer as GetProject), then ONE CAS against version
// that moves whichever fields the body named, then the reference rule that
// refuses a profile outside the project's organization.
func (f *prjFakeStore) SetProjectSettings(ctx context.Context, c Caller, projectID string, patch ProjectSettingsPatch, version int) (ProjectView, error) {
	if f.customErr != nil {
		return ProjectView{}, f.customErr
	}
	p, ok := f.byID[projectID]
	if !ok || !authz.CanView(c.IsOrgAdmin, authz.Role(p.MyRole)) {
		return ProjectView{}, ErrProjectNotFound
	}
	if p.Version != version {
		return ProjectView{}, ErrProjectConflict
	}
	if patch.DefaultAgentProfileSet {
		if id := prjDerefStr(patch.DefaultAgentProfileID); id == prjTBadProfile {
			return ProjectView{}, ErrAgentProfileInvalid
		}
		// The real store joins the name in; the fake knows exactly the two
		// profiles the fixtures name, and null for everything else.
		p.DefaultAgentProfileID = patch.DefaultAgentProfileID
		p.DefaultAgentProfileName = nil
		if name, known := prjTProfileNames[prjDerefStr(patch.DefaultAgentProfileID)]; known {
			nm := name
			p.DefaultAgentProfileName = &nm
		}
	}
	if patch.OrchestratorProfileSet {
		if id := prjDerefStr(patch.OrchestratorProfileID); id == prjTBadProfile {
			return ProjectView{}, ErrAgentProfileInvalid
		}
		p.OrchestratorProfileID = patch.OrchestratorProfileID
	}
	if patch.AgentMailEnabled != nil {
		p.AgentMailEnabled = *patch.AgentMailEnabled
	}
	p.Version++
	f.byID[projectID] = p
	f.settings = append(f.settings, prjSettingsCall{
		projectID: projectID, enabled: patch.AgentMailEnabled != nil && *patch.AgentMailEnabled,
		version: version, patch: patch,
	})
	return p, nil
}

// The fixture's agent profiles: two of this project's organization and one id
// the fake store refuses the way the real one refuses another organization's.
const (
	prjTProfileClaude = "01987a70-1111-7000-8000-000000000001"
	prjTProfileCodex  = "01987a70-1111-7000-8000-000000000002"
	prjTBadProfile    = "01987a70-1111-7000-8000-00000000badc"
)

var prjTProfileNames = map[string]string{
	prjTProfileClaude: "Claude Code",
	prjTProfileCodex:  "Codex",
}

func prjDerefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// prjAsCaller mirrors the store's COALESCE(m.role, 'maintainer'): an org admin
// with no explicit membership is reported as maintainer (Project.my_role in
// api/openapi.yaml).
func prjAsCaller(p ProjectView, c Caller) ProjectView {
	if c.IsOrgAdmin && p.MyRole == "" {
		p.MyRole = string(authz.RoleMaintainer)
	}
	return p
}

func (f *prjFakeStore) ListRepositories(ctx context.Context, c Caller, projectID string) ([]RepositoryView, error) {
	if f.customErr != nil {
		return nil, f.customErr
	}
	if _, err := f.GetProject(ctx, c, projectID); err != nil {
		return nil, err
	}
	return f.repos[projectID], nil
}

func (f *prjFakeStore) AddRepository(ctx context.Context, c Caller, projectID, name, gitURL, defaultBranch, credentialSecretID string) (RepositoryView, error) {
	if f.customErr != nil {
		return RepositoryView{}, f.customErr
	}
	p, err := f.GetProject(ctx, c, projectID)
	if err != nil {
		return RepositoryView{}, err
	}
	if !authz.CanManage(c.IsOrgAdmin, authz.Role(p.MyRole)) {
		return RepositoryView{}, ErrProjectNotFound
	}
	// The fake repeats the contract's one refusal the handlers must map:
	// a credential the store deems invalid for the project.
	if credentialSecretID == prjTBadCredential {
		return RepositoryView{}, ErrRepositoryCredentialInvalid
	}
	f.added = append(f.added, prjAddCall{projectID, name, gitURL, defaultBranch, credentialSecretID})
	for _, r := range f.repos[projectID] {
		if r.Name == name {
			return RepositoryView{}, ErrProjectConflict
		}
	}
	r := RepositoryView{
		ID:            fmt.Sprintf("r%d", f.nextID),
		ProjectID:     projectID,
		Name:          name,
		GitURL:        gitURL,
		DefaultBranch: defaultBranch,
		CreatedAt:     prjFixedTime,
		// The store's column is NOT NULL DEFAULT 'auto' (migration 00037);
		// the fake answers the same way: a fresh repository reads auto, never "".
		EnvironmentOverride: "auto",
		// And repositories.kind defaults to 'git' (migration 00044), which is what a
		// row this method wrote always is: AddRepository is the remote path, and the
		// folder kind has its own store method and its own fake arm above.
		Kind: "git",
	}
	prjApplyCredential(&r, credentialSecretID)
	f.nextID++
	f.repos[projectID] = append(f.repos[projectID], r)
	return r, nil
}

// prjTBadCredential is the fixture's "the store refused this credential".
const prjTBadCredential = "00000000-0000-7000-8000-00000000badc"

func prjApplyCredential(r *RepositoryView, credentialSecretID string) {
	r.CredentialSecretID = nil
	r.Credential = "none"
	if credentialSecretID != "" {
		cred := credentialSecretID
		r.CredentialSecretID = &cred
		r.Credential = "configured"
	}
}

// prjFolderCall is one AddLocalFolder the handlers made, in the shape the test
// asserts on: the path as the body named it, the name as the body named it (empty
// means "the store derives it"), the policy, and the two deployment facts the route
// is responsible for supplying rather than the request.
type prjFolderCall struct {
	projectID, path, name, executionPolicy string
	local                                  bool
	dataDir                                string
}

// AddLocalFolder is the local_folder arm of the fake (ADR-0096 § 3). It behaves
// like the store on the three things the handlers must map: the caller may not
// manage the project (invisible, 404), the project already binds this path (409),
// and the path itself is refused (the coded 422, which the test hands in as
// folderErr). What it does NOT do is run the filesystem rule — that is the store's
// CheckLocalFolder, and internal/store/postgres tests it against real directories;
// a fake that reimplemented the refusal list would be a test of the fake.
func (f *prjFakeStore) AddLocalFolder(ctx context.Context, c Caller, projectID string, in LocalFolderInput) (RepositoryView, error) {
	if f.folderErr != nil {
		return RepositoryView{}, f.folderErr
	}
	p, err := f.GetProject(ctx, c, projectID)
	if err != nil {
		return RepositoryView{}, err
	}
	if !authz.CanManage(c.IsOrgAdmin, authz.Role(p.MyRole)) {
		return RepositoryView{}, ErrProjectNotFound
	}
	f.folders = append(f.folders, prjFolderCall{projectID, in.Path, in.Name, in.ExecutionPolicy, in.Local, in.DataDir})
	name := in.Name
	if name == "" {
		name = filepath.Base(strings.TrimSuffix(in.Path, "/"))
	}
	for _, r := range f.repos[projectID] {
		if r.Kind == "local_folder" && r.Path != nil && *r.Path == in.Path {
			return RepositoryView{}, ErrRepositoryFolderBound
		}
		if r.Name == name {
			// The typed conflict rather than the bare sentinel: the NAME rule is the
			// branch this models, and the 409 the route owes the caller names the label
			// that collided — which a double returning ErrProjectConflict could not do,
			// because the sentinel carries nothing. The real store derives that name from
			// the folder when the body named none (postgres.LocalFolderNameConflict).
			return RepositoryView{}, &RepositoryNameConflict{Name: name, Path: in.Path}
		}
	}
	path, vcs, policy := in.Path, f.folderVCS, in.ExecutionPolicy
	if vcs == "" {
		vcs = "none"
	}
	r := RepositoryView{
		ID:        fmt.Sprintf("r%d", f.nextID),
		ProjectID: projectID,
		Name:      name,
		GitURL:    "file://" + in.Path,
		// The empty string, not "main": a bound folder has no branch to record
		// (ADR-0096 § 3.1). A double that modelled the old invention would let every
		// folder response in this file assert a claim the store no longer makes.
		DefaultBranch: "",
		CreatedAt:     prjFixedTime,
		// A fresh repository reads auto, never "", under the same column default a
		// git row gets (migration 00037).
		EnvironmentOverride: "auto",
		Kind:                "local_folder",
		Path:                &path,
		LocalVCS:            &vcs,
		ExecutionPolicy:     &policy,
	}
	f.nextID++
	f.repos[projectID] = append(f.repos[projectID], r)
	return r, nil
}

func (f *prjFakeStore) PatchRepository(ctx context.Context, c Caller, projectID, repositoryID string, in RepositoryPatch) (RepositoryView, error) {
	if f.customErr != nil {
		return RepositoryView{}, f.customErr
	}
	p, err := f.GetProject(ctx, c, projectID)
	if err != nil {
		return RepositoryView{}, err
	}
	if !authz.CanManage(c.IsOrgAdmin, authz.Role(p.MyRole)) {
		return RepositoryView{}, ErrProjectNotFound
	}
	if in.CredentialSecretID != nil && *in.CredentialSecretID == prjTBadCredential {
		return RepositoryView{}, ErrRepositoryCredentialInvalid
	}
	f.patched = append(f.patched, prjPatchCall{projectID, repositoryID, in.CredentialSecretID, in.EnvironmentOverride, in.OrchestratorAnswers})
	for i, r := range f.repos[projectID] {
		if r.ID != repositoryID {
			continue
		}
		if in.CredentialSecretID != nil {
			prjApplyCredential(&r, *in.CredentialSecretID)
		}
		if in.EnvironmentOverride != nil {
			r.EnvironmentOverride = *in.EnvironmentOverride
		}
		if in.OrchestratorAnswers != nil {
			r.OrchestratorAnswers = *in.OrchestratorAnswers
		}
		f.repos[projectID][i] = r
		return r, nil
	}
	return RepositoryView{}, ErrProjectNotFound
}

func (f *prjFakeStore) ListMembers(ctx context.Context, c Caller, projectID string) ([]MemberView, error) {
	if f.customErr != nil {
		return nil, f.customErr
	}
	if _, err := f.GetProject(ctx, c, projectID); err != nil {
		return nil, err
	}
	return f.members[projectID], nil
}

func (f *prjFakeStore) PutMember(ctx context.Context, c Caller, projectID, userID, role string) (MemberView, error) {
	if f.customErr != nil {
		return MemberView{}, f.customErr
	}
	p, err := f.GetProject(ctx, c, projectID)
	if err != nil {
		return MemberView{}, err
	}
	if !authz.CanManage(c.IsOrgAdmin, authz.Role(p.MyRole)) {
		return MemberView{}, ErrProjectNotFound
	}
	f.put = append(f.put, prjPutCall{projectID, userID, role})
	member := MemberView{UserID: userID, DisplayName: "User " + userID, Role: role}
	next := f.members[projectID]
	replaced := false
	for i := range next {
		if next[i].UserID == userID {
			next[i].Role = role
			replaced = true
		}
	}
	if !replaced {
		next = append(next, member)
	}
	f.members[projectID] = next
	// The fake mirrors the real store: adding a member makes the project
	// visible to them.
	f.byID[projectID] = p
	return member, nil
}

func (f *prjFakeStore) RecordDenied(ctx context.Context, c Caller, projectID, action string) error {
	f.denied = append(f.denied, prjDenial{projectID, action})
	return nil
}

// --- test helpers -------------------------------------------------------

var prjFixedTime = func() time.Time {
	t, err := time.Parse(time.RFC3339, "2026-10-14T18:00:00Z")
	if err != nil {
		panic(err)
	}
	return t.UTC()
}()

func prjServer(t *testing.T, store ProjectStore, auth Authenticator) *Server {
	t.Helper()
	s := New(Config{ReplicaName: "replica-a", Version: "dev", PublicURL: "http://localhost:8080",
		Logger: discardLogger()}, fakeReadiness{expected: 1}, auth, nil)
	RegisterProjects(s, store)
	return s
}

// prjAs returns an authenticator for a principal with the given identity.
func prjAs(userID string, orgAdmin bool) Authenticator {
	return principalAuth(&Principal{
		UserID:         userID,
		OrganizationID: "o-1",
		DisplayName:    userID,
		CSRFToken:      prjCSRF,
		IsOrgAdmin:     orgAdmin,
	}, nil)
}

const prjCSRF = "csrf-token-value"

// prjPost builds a same-origin browser-style mutation: JSON body, the
// session's CSRF token and an Origin matching the server's public URL.
func prjPost(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, "http://localhost:8080"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(HeaderCSRFToken, prjCSRF)
	r.Header.Set("Origin", "http://localhost:8080")
	return r
}

// prjFields returns the JSON object's member names, sorted.
func prjFields(t *testing.T, raw []byte) []string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode JSON object %q: %v", raw, err)
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func prjWantFields(t *testing.T, raw []byte, want ...string) {
	t.Helper()
	got := prjFields(t, raw)
	wantSorted := append([]string(nil), want...)
	sort.Strings(wantSorted)
	if strings.Join(got, ",") != strings.Join(wantSorted, ",") {
		t.Errorf("JSON members = %v, want %v (body %s)", got, wantSorted, raw)
	}
}

func prjEqual(t *testing.T, got, want any, what string) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

// --- tests --------------------------------------------------------------

func TestCreateProjectReturns201WithContractShape(t *testing.T) {
	store := prjNewFakeStore()
	srv := prjServer(t, store, prjAs("u-1", false))

	rec := do(t, srv, prjPost(http.MethodPost, "/api/v1/projects",
		`{"name":"Widgets","description":"Widget incubator"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body)
	}
	prjWantFields(t, rec.Body.Bytes(),
		"id", "slug", "name", "description", "created_at", "version", "my_role", "agent_mail_enabled",
		"color", "default_agent_profile_id", "default_agent_profile_name", "orchestrator_profile_id", "orchestrator_profile_name")
	body := decodeBody(t, rec)
	prjEqual(t, body["agent_mail_enabled"], false, "agent mail is off by default (ADR-0072)")
	prjEqual(t, body["default_agent_profile_id"], "<nil>",
		"a new project has no default agent profile, served as JSON null (ADR-0086)")
	prjEqual(t, body["agent_mail_enabled"], false, "agent mail is off by default (ADR-0072)")
	prjEqual(t, body["color"], domain.CatchUpProjectColor(body["id"].(string)),
		"a project with no chosen colour is served the deterministic pick, never null")
	prjEqual(t, body["slug"], "widgets", "derived slug")
	prjEqual(t, body["name"], "Widgets", "name")
	prjEqual(t, body["description"], "Widget incubator", "description")
	prjEqual(t, body["version"], float64(1), "version")
	prjEqual(t, body["my_role"], "maintainer", "my_role")
	prjEqual(t, body["created_at"], "2026-10-14T18:00:00Z", "created_at is RFC 3339")
	if got := rec.Header().Get(HeaderReplica); got != "replica-a" {
		t.Errorf("%s = %q, want replica-a", HeaderReplica, got)
	}
	if len(store.created) != 1 || store.created[0].slug != "widgets" {
		t.Errorf("store saw %+v, want one create with slug widgets", store.created)
	}
}

func TestCreateProjectExplicitSlug(t *testing.T) {
	store := prjNewFakeStore()
	srv := prjServer(t, store, prjAs("u-1", false))
	rec := do(t, srv, prjPost(http.MethodPost, "/api/v1/projects",
		`{"name":"Widgets","slug":"widget-lab"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body)
	}
	prjEqual(t, decodeBody(t, rec)["slug"], "widget-lab", "slug")
}

func TestCreateProjectValidation(t *testing.T) {
	for _, tt := range []struct {
		name, body, detailPart string
	}{
		{"missing name", `{"slug":"x"}`, "name is required"},
		{"blank name", `{"name":"   "}`, "name is required"},
		{"name too long", `{"name":"` + strings.Repeat("a", 201) + `"}`, "at most 200 characters"},
		{"description too long", `{"name":"W","description":"` + strings.Repeat("d", 2001) + `"}`, "at most 2000 characters"},
		{"uppercase slug", `{"name":"W","slug":"Widgets"}`, "slug must match"},
		{"slug with space", `{"name":"W","slug":"bad slug"}`, "slug must match"},
		{"slug too long", `{"name":"W","slug":"` + strings.Repeat("a", 41) + `"}`, "slug must match"},
		{"slug leading hyphen", `{"name":"W","slug":"-widgets"}`, "slug must match"},
		{"slug trailing hyphen", `{"name":"W","slug":"widgets-"}`, "slug must match"},
		{"nothing sluggable", `{"name":"???"}`, "derive a slug"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := prjNewFakeStore()
			srv := prjServer(t, store, prjAs("u-1", false))
			rec := do(t, srv, prjPost(http.MethodPost, "/api/v1/projects", tt.body))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422 (body %s)", rec.Code, rec.Body)
			}
			p := decodeProblem(t, rec)
			if !strings.Contains(p.Detail, tt.detailPart) {
				t.Errorf("detail = %q, want it to mention %q", p.Detail, tt.detailPart)
			}
			if len(store.created) != 0 {
				t.Errorf("store was written despite validation failure: %+v", store.created)
			}
		})
	}
}

func TestCreateProjectDuplicateSlugIs409(t *testing.T) {
	store := prjNewFakeStore()
	store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})
	srv := prjServer(t, store, prjAs("u-1", false))

	rec := do(t, srv, prjPost(http.MethodPost, "/api/v1/projects", `{"name":"Widgets"}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body %s)", rec.Code, rec.Body)
	}
	p := decodeProblem(t, rec)
	prjEqual(t, p.Status, http.StatusConflict, "problem status")
	if !strings.Contains(p.Detail, "slug") {
		t.Errorf("detail = %q, want it to name the slug", p.Detail)
	}
}

func TestMutationsRequireCSRFToken(t *testing.T) {
	for _, tt := range []struct{ name, csrf, origin string }{
		{"missing token", "", "http://localhost:8080"},
		{"wrong token", "not-the-token", "http://localhost:8080"},
		{"foreign origin", prjCSRF, "https://evil.example"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := prjNewFakeStore()
			srv := prjServer(t, store, prjAs("u-1", false))
			r := prjPost(http.MethodPost, "/api/v1/projects", `{"name":"Widgets"}`)
			if tt.csrf == "" {
				r.Header.Del(HeaderCSRFToken)
			} else {
				r.Header.Set(HeaderCSRFToken, tt.csrf)
			}
			r.Header.Set("Origin", tt.origin)
			rec := do(t, srv, r)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (body %s)", rec.Code, rec.Body)
			}
			decodeProblem(t, rec)
			if len(store.created) != 0 {
				t.Errorf("store written despite CSRF rejection: %+v", store.created)
			}
		})
	}
}

func TestUnauthenticatedRequestsAre401(t *testing.T) {
	srv := prjServer(t, prjNewFakeStore(), principalAuth(nil, ErrUnauthenticated))
	rec := do(t, srv, request(http.MethodGet, "http://localhost:8080/api/v1/projects", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	decodeProblem(t, rec)
}

func TestListProjectsAlwaysReturnsAnItemsArray(t *testing.T) {
	srv := prjServer(t, prjNewFakeStore(), prjAs("u-1", false))
	rec := do(t, srv, request(http.MethodGet, "http://localhost:8080/api/v1/projects", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	prjEqual(t, strings.TrimSpace(rec.Body.String()), `{"items":[]}`, "empty list is an array, not null")
}

// TestProjectColorRidesTheWire is the ADR-0078 chip contract on the Project
// schema: `color` is a member of every project the API serves, and a colour a
// maintainer chose is served verbatim rather than re-picked. (The "never empty
// when the column is NULL" half is the store's rule —
// postgres.prjAPIProject applies domain.CatchUpProjectColorOr, and
// internal/domain/catchup_test.go pins the pick itself.)
func TestProjectColorRidesTheWire(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets",
		MyRole: "maintainer", Color: "#1f8077"})
	store.addProject(ProjectView{Slug: "quiet", Name: "Quiet", MyRole: "maintainer"})
	srv := prjServer(t, store, prjAs("u-1", false))

	rec := do(t, srv, request(http.MethodGet, "http://localhost:8080/api/v1/projects", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(list.Items))
	}
	bySlug := map[string]any{}
	for _, item := range list.Items {
		if _, ok := item["color"]; !ok {
			t.Fatalf("project %v carries no colour member at all", item["slug"])
		}
		bySlug[item["slug"].(string)] = item["color"]
	}
	if bySlug["widgets"] != "#1f8077" {
		t.Errorf("chosen colour = %v, want #1f8077", bySlug["widgets"])
	}
	// `quiet` is the fake's "nobody chose": this layer does not invent a colour
	// (that is postgres.prjAPIProject's fallback over the stored column), it only
	// refuses to drop the member.
	prjEqual(t, bySlug["quiet"], "", "an unset colour is this layer's empty string, never a missing member")
	rec = do(t, srv, request(http.MethodGet, "http://localhost:8080/api/v1/projects/"+id, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET project: status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	prjEqual(t, decodeBody(t, rec)["color"], "#1f8077", "one project's colour")
	prjWantFields(t, rec.Body.Bytes(),
		"id", "slug", "name", "description", "created_at", "version", "my_role",
		"agent_mail_enabled", "color", "default_agent_profile_id", "default_agent_profile_name", "orchestrator_profile_id", "orchestrator_profile_name")
}

func TestGetProjectNonMemberIs404AndAudits(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "secret", Name: "Secret", MyRole: ""})
	srv := prjServer(t, store, prjAs("u-9", false))

	rec := do(t, srv, request(http.MethodGet, "http://localhost:8080/api/v1/projects/"+id, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body %s)", rec.Code, rec.Body)
	}
	decodeProblem(t, rec)
	prjEqual(t, store.denied, []prjDenial{{projectID: id, action: "project.get"}}, "audit denial")
}

func TestGetProjectUnknownIs404AndAudits(t *testing.T) {
	store := prjNewFakeStore()
	srv := prjServer(t, store, prjAs("u-1", false))
	rec := do(t, srv, request(http.MethodGet, "http://localhost:8080/api/v1/projects/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if len(store.denied) != 1 || store.denied[0].action != "project.get" {
		t.Errorf("denials = %+v, want one project.get", store.denied)
	}
}

func TestOrgAdminSeesProjectWithoutMembership(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "secret", Name: "Secret", MyRole: ""})
	srv := prjServer(t, store, prjAs("u-admin", true))

	rec := do(t, srv, request(http.MethodGet, "http://localhost:8080/api/v1/projects/"+id, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	prjEqual(t, decodeBody(t, rec)["my_role"], "maintainer", "admin my_role")
}

func TestReadsReturnContractShapes(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "contributor"})
	store.repos[id] = []RepositoryView{{
		ID: "r1", ProjectID: id, Name: "communication", GitURL: "https://github.com/example/communication.git",
		DefaultBranch: "main", CreatedAt: prjFixedTime, Credential: "none", EnvironmentOverride: "auto",
		Kind: "git",
	}}
	store.members[id] = []MemberView{{UserID: "u-1", DisplayName: "David", Role: "contributor"}}
	srv := prjServer(t, store, prjAs("u-1", false))

	for _, tt := range []struct {
		path string
		item []string
	}{
		{"/api/v1/projects/" + id + "/repos", []string{"id", "project_id", "name", "git_url", "default_branch", "created_at", "credential", "credential_secret_id", "environment_override", "orchestrator_answers", "kind", "path", "local_vcs", "execution_policy"}},
		{"/api/v1/projects/" + id + "/members", []string{"user_id", "display_name", "role"}},
	} {
		rec := do(t, srv, request(http.MethodGet, "http://localhost:8080"+tt.path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200 (body %s)", tt.path, rec.Code, rec.Body)
		}
		prjWantFields(t, rec.Body.Bytes(), "items")
		var list struct {
			Items []map[string]json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
		if len(list.Items) != 1 {
			t.Fatalf("items = %d, want 1", len(list.Items))
		}
		got := make([]string, 0, len(list.Items[0]))
		for k := range list.Items[0] {
			got = append(got, k)
		}
		sort.Strings(got)
		want := append([]string(nil), tt.item...)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("item members = %v, want %v", got, want)
		}
	}
}

func TestViewerCannotAddRepositoryButCanRead(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "viewer"})
	srv := prjServer(t, store, prjAs("u-1", false))

	rec := do(t, srv, prjPost(http.MethodPost, "/api/v1/projects/"+id+"/repos",
		`{"name":"communication","git_url":"https://github.com/example/communication.git"}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %s)", rec.Code, rec.Body)
	}
	decodeProblem(t, rec)
	if len(store.added) != 0 {
		t.Errorf("store.added = %+v, want nothing", store.added)
	}
	prjEqual(t, store.denied, []prjDenial{{projectID: id, action: "repository.add"}}, "audit denial")

	// Reading is still allowed for a viewer.
	rec = do(t, srv, request(http.MethodGet, "http://localhost:8080/api/v1/projects/"+id+"/repos", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET repos as viewer: status = %d, want 200", rec.Code)
	}
}

func TestMaintainerCanAddAndChangeMembers(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})
	srv := prjServer(t, store, prjAs("u-1", false))

	rec := do(t, srv, prjPost(http.MethodPost, "/api/v1/projects/"+id+"/repos",
		`{"name":"communication","git_url":"git@github.com:example/communication.git"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body)
	}
	// ADR-0096 § 3 grew the Repository read by four members, all served on every row
	// (kind always, the folder's three as explicit nulls on a remote).
	prjWantFields(t, rec.Body.Bytes(),
		"id", "project_id", "name", "git_url", "default_branch", "created_at", "credential", "credential_secret_id", "environment_override", "orchestrator_answers",
		"kind", "path", "local_vcs", "execution_policy")
	body := decodeBody(t, rec)
	prjEqual(t, body["project_id"], id, "project_id")
	prjEqual(t, body["default_branch"], "main", "default_branch defaults to main")
	prjEqual(t, store.added, []prjAddCall{{
		projectID: id, name: "communication", gitURL: "git@github.com:example/communication.git", defaultBranch: "main",
	}}, "store call")

	rec = do(t, srv, prjPost(http.MethodPut, "/api/v1/projects/"+id+"/members/u-2", `{"role":"contributor"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT member: status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	prjWantFields(t, rec.Body.Bytes(), "user_id", "display_name", "role")
	prjEqual(t, decodeBody(t, rec)["role"], "contributor", "role")
}

func TestAddRepositoryValidationAndConflicts(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})
	store.repos[id] = []RepositoryView{{ID: "r1", ProjectID: id, Name: "communication", DefaultBranch: "main", Kind: "git"}}
	srv := prjServer(t, store, prjAs("u-1", false))

	for _, tt := range []struct {
		name, body, detailPart string
		status                 int
	}{
		{"bad name", `{"name":"bad name","git_url":"https://git/x.git"}`, "repository name must match", http.StatusUnprocessableEntity},
		{"empty name", `{"name":"","git_url":"https://git/x.git"}`, "repository name must match", http.StatusUnprocessableEntity},
		{"dot name", `{"name":"..","git_url":"https://git/x.git"}`, "must not be . or ..", http.StatusUnprocessableEntity},
		{"http scheme", `{"name":"x","git_url":"http://github.com/example/repo.git"}`, "git_url must be https://, ssh://, git@host:path or file://", http.StatusUnprocessableEntity},
		{"bare host", `{"name":"x","git_url":"https://github.com"}`, "git_url must be https://, ssh://, git@host:path or file://", http.StatusUnprocessableEntity},
		{"duplicate name", `{"name":"communication","git_url":"https://github.com/example/communication.git"}`, "already exists", http.StatusConflict},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := do(t, srv, prjPost(http.MethodPost, "/api/v1/projects/"+id+"/repos", tt.body))
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tt.status, rec.Body)
			}
			p := decodeProblem(t, rec)
			if !strings.Contains(p.Detail, tt.detailPart) {
				t.Errorf("detail = %q, want it to mention %q", p.Detail, tt.detailPart)
			}
		})
	}
}

func TestPutMemberRejectsUnknownRole(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})
	srv := prjServer(t, store, prjAs("u-1", false))

	rec := do(t, srv, prjPost(http.MethodPut, "/api/v1/projects/"+id+"/members/u-2", `{"role":"owner"}`))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", rec.Code, rec.Body)
	}
	decodeProblem(t, rec)
	if len(store.put) != 0 {
		t.Errorf("store.put = %+v, want nothing", store.put)
	}

	rec = do(t, srv, prjPost(http.MethodPut, "/api/v1/projects/does-not-exist/members/u-2", `{"role":"viewer"}`))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body %s)", rec.Code, rec.Body)
	}
}

func TestStoreInternalErrorIs500WithoutLeaking(t *testing.T) {
	store := prjNewFakeStore()
	store.customErr = errStoreDown
	srv := prjServer(t, store, prjAs("u-1", false))

	rec := do(t, srv, request(http.MethodGet, "http://localhost:8080/api/v1/projects", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body %s)", rec.Code, rec.Body)
	}
	p := decodeProblem(t, rec)
	if strings.Contains(p.Detail, "pool") || strings.Contains(rec.Body.String(), "connection timeout") {
		t.Errorf("internal detail leaked to the client: %q", p.Detail)
	}
}

func TestDeriveSlug(t *testing.T) {
	for _, tt := range []struct{ name, want string }{
		{"Widgets", "widgets"},
		{"Widget  Lab!", "widget-lab"},
		{"  Trimmed Now  ", "trimmed-now"},
		{"Ünicode Name", "nicode-name"},
		{"a/b@c", "a-b-c"},
		{"2026 Roadmap", "2026-roadmap"},
		{"!!!", ""},
		{strings.Repeat("a", 50), strings.Repeat("a", 40)},
		{"run " + strings.Repeat("x", 45), "run-" + strings.Repeat("x", 36)},
	} {
		if got := prjDeriveSlug(tt.name); got != tt.want {
			t.Errorf("prjDeriveSlug(%q) = %q, want %q", tt.name, got, tt.want)
		}
		if tt.want != "" && !prjSlugPattern.MatchString(tt.want) {
			t.Errorf("derived slug %q does not satisfy the slug pattern", tt.want)
		}
	}
}

func TestProjectRoutesAreNotFoundForOtherMethods(t *testing.T) {
	srv := prjServer(t, prjNewFakeStore(), prjAs("u-1", false))
	rec := do(t, srv, prjPost(http.MethodDelete, "/api/v1/projects/p1", ``))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body %s)", rec.Code, rec.Body)
	}
	decodeProblem(t, rec)
}

// --- ADR-0061: the repository's GitHub credential -------------------------

// prjTBrokerCredential is the fixture's integration_broker secret id;
// prjTBadCredential (defined with the fake store) is the id the store refuses.
const prjTBrokerCredential = "01987a6c-0000-7000-8000-00000000b0b1"

// TestAddRepositoryCredentialShape pins the ADR-0061 response contract: a
// create with a credential carries credential_secret_id and the derived
// credential "configured"; one without carries an explicit null and "none".
// No field could carry the value even if something tried.
func TestAddRepositoryCredentialShape(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})
	srv := prjServer(t, store, prjAs("u-1", false))

	rec := do(t, srv, prjPost(http.MethodPost, "/api/v1/projects/"+id+"/repos",
		`{"name":"backend","git_url":"https://github.com/example/backend.git","credential_secret_id":"`+prjTBrokerCredential+`"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body)
	}
	prjWantFields(t, rec.Body.Bytes(),
		"id", "project_id", "name", "git_url", "default_branch", "created_at",
		"credential_secret_id", "credential", "environment_override", "orchestrator_answers",
		"kind", "path", "local_vcs", "execution_policy")
	body := decodeBody(t, rec)
	prjEqual(t, body["credential_secret_id"], prjTBrokerCredential, "credential_secret_id")
	prjEqual(t, body["credential"], "configured", "credential")
	prjEqual(t, store.added, []prjAddCall{{
		projectID: id, name: "backend", gitURL: "https://github.com/example/backend.git",
		defaultBranch: "main", credentialSecretID: prjTBrokerCredential,
	}}, "store call")

	rec = do(t, srv, prjPost(http.MethodPost, "/api/v1/projects/"+id+"/repos",
		`{"name":"frontend","git_url":"https://github.com/example/frontend.git"}`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if v, ok := body["credential_secret_id"]; !ok || v != nil {
		t.Errorf("wire credential_secret_id = %v (present=%v), want explicit null", v, ok)
	}
	prjEqual(t, body["credential"], "none", "credential without a secret")
}

// TestAddRepositoryCredentialRefused pins the typed 422 `invalid_credential_secret`:
// a malformed id is refused by the handler, a secret the store deems invalid
// (another project's, or an env-mode one) is refused with the same code, and
// neither write reaches the store.
func TestAddRepositoryCredentialRefused(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})
	srv := prjServer(t, store, prjAs("u-1", false))

	for _, tt := range []struct{ name, cred string }{
		{"malformed id", "not-a-uuid"},
		{"store-refused secret", prjTBadCredential},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := len(store.added)
			rec := do(t, srv, prjPost(http.MethodPost, "/api/v1/projects/"+id+"/repos",
				`{"name":"cred-repo","git_url":"https://github.com/example/cred.git","credential_secret_id":"`+tt.cred+`"}`))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422 (body %s)", rec.Code, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), "invalid_credential_secret") {
				t.Errorf("body has no invalid_credential_secret code: %s", rec.Body)
			}
			if len(store.added) != before {
				t.Errorf("store was called with a refused credential: %+v", store.added)
			}
		})
	}
}

// TestPatchRepositoryCredentialSetsAndClears is the ADR's null-clears rule:
// a patch with a uuid configures, a patch with null clears, a patch naming no
// field refuses with the 400 "names no setting", a malformed credential
// value refuses, an unknown repository is the same 404 every repository route
// gives, and a read-only role cannot patch at all.
func TestPatchRepositoryCredentialSetsAndClears(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})
	// The route names the repository by uuid (pathUUID rules), so the fixture
	// row carries one too.
	const repoID = "01987a6f-7a8b-7c9d-a0e1-f2b3c4d5e6f1"
	store.repos[id] = []RepositoryView{{
		ID: repoID, ProjectID: id, Name: "communication",
		GitURL: "https://github.com/example/communication.git", DefaultBranch: "main",
		CreatedAt: prjFixedTime, Credential: "none", EnvironmentOverride: "auto",
	}}
	srv := prjServer(t, store, prjAs("u-1", false))
	base := "/api/v1/projects/" + id + "/repos/" + repoID

	rec := do(t, srv, prjPost(http.MethodPatch, base,
		`{"credential_secret_id":"`+prjTBrokerCredential+`"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("set: status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	prjEqual(t, body["credential"], "configured", "set credential")
	prjEqual(t, body["credential_secret_id"], prjTBrokerCredential, "set credential_secret_id")

	rec = do(t, srv, prjPost(http.MethodPatch, base, `{"credential_secret_id":null}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("clear: status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	if v, ok := body["credential_secret_id"]; !ok || v != nil {
		t.Errorf("cleared credential_secret_id = %v (present=%v), want explicit null", v, ok)
	}
	prjEqual(t, body["credential"], "none", "cleared credential")
	if len(store.patched) != 2 ||
		store.patched[0].credentialSecretID == nil || *store.patched[0].credentialSecretID != prjTBrokerCredential ||
		store.patched[1].credentialSecretID == nil || *store.patched[1].credentialSecretID != "" {
		t.Errorf("store patch calls = %+v, want set then clear", store.patched)
	}

	for _, tt := range []struct {
		name, body string
		want       int
		code       string
	}{
		{"missing field", `{}`, 400, "invalid_request"},
		{"malformed id", `{"credential_secret_id":"nope"}`, 422, "invalid_credential_secret"},
		{"store-refused id", `{"credential_secret_id":"` + prjTBadCredential + `"}`, 422, "invalid_credential_secret"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := do(t, srv, prjPost(http.MethodPatch, base, tt.body))
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tt.want, rec.Body)
			}
			if tt.code != "" && !strings.Contains(rec.Body.String(), tt.code) {
				t.Errorf("body has no %s code: %s", tt.code, rec.Body)
			}
		})
	}

	rec = do(t, srv, prjPost(http.MethodPatch,
		"/api/v1/projects/"+id+"/repos/01987a6f-7a8b-7c9d-a0e1-f2b3c4d5e6ff",
		`{"credential_secret_id":null}`))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown repository: status = %d, want 404 (body %s)", rec.Code, rec.Body)
	}

	// A viewer (read-only role) cannot patch: the same 403 the other
	// mutations give, and the store sees nothing.
	store2 := prjNewFakeStore()
	id2 := store2.addProject(ProjectView{Slug: "other", Name: "Other", MyRole: "viewer"})
	store2.repos[id2] = []RepositoryView{{ID: "01987a6f-7a8b-7c9d-a0e1-f2b3c4d5e6f1", ProjectID: id2, Name: "communication", Credential: "none"}}
	srv2 := prjServer(t, store2, prjAs("u-view", false))
	rec = do(t, srv2, prjPost(http.MethodPatch,
		"/api/v1/projects/"+id2+"/repos/01987a6f-7a8b-7c9d-a0e1-f2b3c4d5e6f1",
		`{"credential_secret_id":null}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer patch: status = %d, want 403 (body %s)", rec.Code, rec.Body)
	}
	if len(store2.patched) != 0 {
		t.Errorf("store.patched = %+v, want nothing", store2.patched)
	}
}

// TestPatchRepositoryEnvironmentOverride is the ADR-0093 half of the route:
// a patch may name the override alone, the credential alone (covered above),
// or both in one write; a body naming neither is the 400 "names no setting";
// a value outside the closed vocabulary is 400 `invalid_environment_override`
// before the store sees anything; a valid word is stored in its canonical
// form and rides the response; and a read-only role cannot move it.
func TestPatchRepositoryEnvironmentOverride(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})
	const repoID = "01987a6f-7a8b-7c9d-a0e1-f2b3c4d5e6f1"
	store.repos[id] = []RepositoryView{{
		ID: repoID, ProjectID: id, Name: "communication",
		GitURL: "https://github.com/example/communication.git", DefaultBranch: "main",
		CreatedAt: prjFixedTime, Credential: "none", EnvironmentOverride: "auto",
	}}
	srv := prjServer(t, store, prjAs("u-1", false))
	base := "/api/v1/projects/" + id + "/repos/" + repoID

	// The override alone: the credential is not named, so the store sees a
	// nil credential field and the response's credential state is untouched.
	rec := do(t, srv, prjPost(http.MethodPatch, base, `{"environment_override":"mise"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("override alone: status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	prjEqual(t, body["environment_override"], "mise", "environment_override")
	prjEqual(t, body["credential"], "none", "credential untouched")
	if len(store.patched) != 1 || store.patched[0].credentialSecretID != nil ||
		store.patched[0].environmentOverride == nil || *store.patched[0].environmentOverride != "mise" {
		t.Fatalf("store patch calls = %+v, want the override alone", store.patched)
	}

	// Both fields in one write: the store sees both, and the response carries
	// both new states.
	rec = do(t, srv, prjPost(http.MethodPatch, base,
		`{"credential_secret_id":"`+prjTBrokerCredential+`","environment_override":"none"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("both fields: status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	prjEqual(t, body["credential"], "configured", "credential set")
	prjEqual(t, body["environment_override"], "none", "override set")
	if len(store.patched) != 2 ||
		store.patched[1].credentialSecretID == nil || *store.patched[1].credentialSecretID != prjTBrokerCredential ||
		store.patched[1].environmentOverride == nil || *store.patched[1].environmentOverride != "none" {
		t.Fatalf("store patch calls = %+v, want both fields in the one call", store.patched)
	}

	// A valid word with surrounding whitespace is stored in canonical form.
	rec = do(t, srv, prjPost(http.MethodPatch, base, `{"environment_override":"  tool-versions "}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("whitespace word: status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	prjEqual(t, body["environment_override"], "tool-versions", "canonical form")

	// Naming neither field is the request-wide 400, and the store sees it
	// never.
	before := len(store.patched)
	for _, tt := range []struct {
		name, body string
		code       string
	}{
		{"empty body", `{}`, "invalid_request"},
		{"unknown override word", `{"environment_override":"asdf"}`, "invalid_environment_override"},
		{"null override", `{"environment_override":null}`, "invalid_environment_override"},
		{"number override", `{"environment_override":1}`, "invalid_environment_override"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := do(t, srv, prjPost(http.MethodPatch, base, tt.body))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", rec.Code, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), tt.code) {
				t.Errorf("body has no %s code: %s", tt.code, rec.Body)
			}
		})
	}
	if len(store.patched) != before {
		t.Errorf("store.patched grew on refused bodies: %+v", store.patched[before:])
	}

	// A viewer (read-only role) cannot move the override either.
	store2 := prjNewFakeStore()
	id2 := store2.addProject(ProjectView{Slug: "other", Name: "Other", MyRole: "viewer"})
	store2.repos[id2] = []RepositoryView{{ID: repoID, ProjectID: id2, Name: "communication", Credential: "none", EnvironmentOverride: "auto"}}
	srv2 := prjServer(t, store2, prjAs("u-view", false))
	rec = do(t, srv2, prjPost(http.MethodPatch,
		"/api/v1/projects/"+id2+"/repos/"+repoID,
		`{"environment_override":"mise"}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer patch: status = %d, want 403 (body %s)", rec.Code, rec.Body)
	}
	if len(store2.patched) != 0 {
		t.Errorf("store.patched = %+v, want nothing", store2.patched)
	}
}

// TestPatchProjectAgentMail is the ADR-0072 settings route: a maintainer
// moves the switch with the current version, a stale version is a 409 that
// changes nothing, a body with no version is a 422, a body naming no setting at
// all is a 400 (ADR-0086 made the one field optional, so "named nothing" is now
// the request-wide mistake it always was rather than a missing required field),
// and a read-only role never moves it at all.
func TestPatchProjectAgentMail(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})

	srv := prjServer(t, store, prjAs("u-1", false))
	rec := do(t, srv, prjPost(http.MethodPatch, "/api/v1/projects/"+id,
		`{"agent_mail_enabled":true,"version":1}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle on: status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	prjEqual(t, body["agent_mail_enabled"], true, "agent mail on")
	prjEqual(t, body["version"], float64(2), "version bumped by the write")
	if len(store.settings) != 1 || !store.settings[0].enabled || store.settings[0].version != 1 {
		t.Fatalf("store calls = %+v, want one enabled=true version=1", store.settings)
	}

	rec = do(t, srv, prjPost(http.MethodPatch, "/api/v1/projects/"+id,
		`{"agent_mail_enabled":false,"version":1}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale version: status = %d, want 409 (body %s)", rec.Code, rec.Body)
	}
	if len(store.settings) != 1 {
		t.Errorf("store calls after a 409 = %+v, want the CAS loser to never reach the write", store.settings)
	}

	for _, tt := range []struct {
		name, body string
		want       int
	}{
		// ADR-0086 § 3: agent_mail_enabled is no longer required of a body, so a
		// body that names neither setting is refused as a bad request, not as a
		// validation failure of one field.
		{"missing every setting", `{"version":2}`, http.StatusBadRequest},
		{"missing version", `{"agent_mail_enabled":true}`, http.StatusUnprocessableEntity},
		{"zero version", `{"agent_mail_enabled":true,"version":0}`, http.StatusUnprocessableEntity},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := do(t, srv, prjPost(http.MethodPatch, "/api/v1/projects/"+id, tt.body))
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tt.want, rec.Body)
			}
			if len(store.settings) != 1 {
				t.Errorf("store calls = %+v, want the refused body to never reach the write", store.settings)
			}
		})
	}

	for _, tt := range []struct {
		name, role string
		want       int
	}{
		{"contributor", "contributor", http.StatusForbidden},
		{"viewer", "viewer", http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := prjNewFakeStore()
			pid := s.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: tt.role})
			s2 := prjServer(t, s, prjAs("u-1", false))
			rec := do(t, s2, prjPost(http.MethodPatch, "/api/v1/projects/"+pid,
				`{"agent_mail_enabled":true,"version":1}`))
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tt.want, rec.Body)
			}
			if len(s.settings) != 0 {
				t.Errorf("store calls = %+v, want none from a refused role", s.settings)
			}
		})
	}
}

// --- ADR-0086: the project's default agent profile ----------------------

// TestPatchProjectDefaultAgent is the ADR-0086 half of the settings route: a
// maintainer sets the project's default agent profile by id and gets the joined
// name back, JSON null clears it, one body may move both settings in one write
// (one version bump, one store call), and an id the store refuses as another
// organization's profile is 400 invalid_agent_profile.
func TestPatchProjectDefaultAgent(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})
	srv := prjServer(t, store, prjAs("u-1", false))

	rec := do(t, srv, prjPost(http.MethodPatch, "/api/v1/projects/"+id,
		`{"default_agent_profile_id":"`+prjTProfileClaude+`","version":1}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("set default: status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	prjEqual(t, body["default_agent_profile_id"], prjTProfileClaude, "the default the maintainer named")
	prjEqual(t, body["default_agent_profile_name"], "Claude Code", "the joined name (read-only)")
	prjEqual(t, body["version"], float64(2), "one version bump")
	prjEqual(t, body["agent_mail_enabled"], false, "the setting the body did not name stayed off")
	if len(store.settings) != 1 || !store.settings[0].patch.DefaultAgentProfileSet ||
		store.settings[0].patch.AgentMailEnabled != nil {
		t.Fatalf("store calls = %+v, want one call that named only the default", store.settings)
	}

	rec = do(t, srv, prjPost(http.MethodPatch, "/api/v1/projects/"+id,
		`{"default_agent_profile_id":null,"version":2}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("clear default: status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	prjEqual(t, body["default_agent_profile_id"], "<nil>", "null cleared the default")
	prjEqual(t, body["default_agent_profile_name"], "<nil>", "and with it the name")

	// One body, both settings, one write.
	rec = do(t, srv, prjPost(http.MethodPatch, "/api/v1/projects/"+id,
		`{"agent_mail_enabled":true,"default_agent_profile_id":"`+prjTProfileCodex+`","version":3}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("both settings: status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	body = decodeBody(t, rec)
	prjEqual(t, body["agent_mail_enabled"], true, "mail moved in the same write")
	prjEqual(t, body["default_agent_profile_id"], prjTProfileCodex, "default moved in the same write")
	prjEqual(t, body["version"], float64(4), "the version moved once for a body that moved two settings")
	if len(store.settings) != 3 {
		t.Fatalf("store calls = %+v, want three (one per accepted body)", store.settings)
	}

	// Another organization's profile: 400 with the typed code, and no write.
	rec = do(t, srv, prjPost(http.MethodPatch, "/api/v1/projects/"+id,
		`{"default_agent_profile_id":"`+prjTBadProfile+`","version":4}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("refused profile: status = %d, want 400 (body %s)", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "invalid_agent_profile") {
		t.Errorf("body carries no invalid_agent_profile code: %s", rec.Body)
	}
	if len(store.settings) != 3 {
		t.Errorf("store calls = %+v, want the refused profile to never reach the write", store.settings)
	}

	// A JSON value that is neither null nor a string cannot name a profile.
	rec = do(t, srv, prjPost(http.MethodPatch, "/api/v1/projects/"+id,
		`{"default_agent_profile_id":7,"version":4}`))
	if rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "invalid_agent_profile") {
		t.Errorf("non-string profile id: status = %d, want 400 invalid_agent_profile (body %s)",
			rec.Code, rec.Body)
	}

	// A stale version is still the 409 that changes nothing.
	rec = do(t, srv, prjPost(http.MethodPatch, "/api/v1/projects/"+id,
		`{"default_agent_profile_id":"`+prjTProfileClaude+`","version":1}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale version: status = %d, want 409 (body %s)", rec.Code, rec.Body)
	}

	// A body that names nothing is refused rather than a 200 that moved nothing.
	for _, bare := range []string{`{}`, `{"version":4}`} {
		rec = do(t, srv, prjPost(http.MethodPatch, "/api/v1/projects/"+id, bare))
		if rec.Code != http.StatusBadRequest ||
			!strings.Contains(rec.Body.String(), "invalid_request") {
			t.Errorf("body %s: status = %d, want 400 invalid_request (body %s)", bare, rec.Code, rec.Body)
		}
	}
	if len(store.settings) != 3 {
		t.Errorf("store calls after the refusals = %+v, want still three", store.settings)
	}
}

// TestPatchProjectDefaultAgentRoles pins the one gate for both settings: a
// maintainer may move the default, the read-only roles may not (403, nothing
// reaches the store), and an organization admin may.
func TestPatchProjectDefaultAgentRoles(t *testing.T) {
	for _, tt := range []struct {
		name     string
		role     string
		orgAdmin bool
		want     int
	}{
		{"maintainer", "maintainer", false, http.StatusOK},
		{"contributor", "contributor", false, http.StatusForbidden},
		{"viewer", "viewer", false, http.StatusForbidden},
		{"org admin with no membership", "", true, http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := prjNewFakeStore()
			id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: tt.role})
			srv := prjServer(t, store, prjAs("u-1", tt.orgAdmin))
			rec := do(t, srv, prjPost(http.MethodPatch, "/api/v1/projects/"+id,
				`{"default_agent_profile_id":"`+prjTProfileClaude+`","version":1}`))
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tt.want, rec.Body)
			}
			wantCalls := 0
			if tt.want == http.StatusOK {
				wantCalls = 1
			}
			if len(store.settings) != wantCalls {
				t.Errorf("store calls = %+v, want a write only when the role may write", store.settings)
			}
		})
	}
}

// --- audit F6: file:// git URLs are a server-wide opt-in -----------------

// prjServerAllowFileGit builds the same server as prjServer but with
// Config.AllowFileGitURLs set explicitly (the COMMUNICATION_ALLOW_FILE_GIT_URLS
// arm of the contract).
func prjServerAllowFileGit(t *testing.T, store ProjectStore, auth Authenticator, allow bool) *Server {
	t.Helper()
	s := New(Config{ReplicaName: "replica-a", Version: "dev", PublicURL: "http://localhost:8080",
		Logger: discardLogger(), AllowFileGitURLs: allow}, fakeReadiness{expected: 1}, auth, nil)
	RegisterProjects(s, store)
	return s
}

func TestAddRepositoryFileGitURLGatedBySetting(t *testing.T) {
	const fileBody = `{"name":"fixture","git_url":"file:///srv/fixtures/app.git"}`
	for _, tt := range []struct {
		name   string
		allow  bool
		status int
		detail string
		saves  bool
	}{
		{"disabled by default", false, http.StatusUnprocessableEntity,
			"file:// repository URLs are disabled on this server; set COMMUNICATION_ALLOW_FILE_GIT_URLS=true for local development", false},
		{"enabled explicitly", true, http.StatusCreated, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := prjNewFakeStore()
			id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})
			srv := prjServerAllowFileGit(t, store, prjAs("u-1", false), tt.allow)
			rec := do(t, srv, prjPost(http.MethodPost, "/api/v1/projects/"+id+"/repos", fileBody))
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tt.status, rec.Body)
			}
			if tt.detail != "" {
				p := decodeProblem(t, rec)
				if p.Detail != tt.detail {
					t.Errorf("detail = %q, want %q", p.Detail, tt.detail)
				}
			}
			if got := len(store.added) > 0; got != tt.saves {
				t.Errorf("store.added = %+v, want saved=%v", store.added, tt.saves)
			}
		})
	}
}

func TestAddRepositoryNonFileURLsUnaffectedByGate(t *testing.T) {
	for _, body := range []string{
		`{"name":"a","git_url":"https://github.com/example/communication.git"}`,
		`{"name":"b","git_url":"ssh://git@github.com/example/communication.git"}`,
		`{"name":"c","git_url":"git@github.com:example/communication.git"}`,
	} {
		store := prjNewFakeStore()
		id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})
		srv := prjServerAllowFileGit(t, store, prjAs("u-1", false), false)
		rec := do(t, srv, prjPost(http.MethodPost, "/api/v1/projects/"+id+"/repos", body))
		if rec.Code != http.StatusCreated {
			t.Errorf("%s: status = %d, want 201 (body %s)", body, rec.Code, rec.Body)
		}
	}
	if store := prjNewFakeStore(); true {
		id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})
		srv := prjServerAllowFileGit(t, store, prjAs("u-1", false), false)
		rec := do(t, srv, prjPost(http.MethodPost, "/api/v1/projects/"+id+"/repos",
			`{"name":"x","git_url":"file://localhost/srv/app.git"}`))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 for a non-absolute file URL (body %s)", rec.Code, rec.Body)
		}
		p := decodeProblem(t, rec)
		if !strings.Contains(p.Detail, "git_url must be") {
			t.Errorf("detail = %q, want the pattern refusal, not the gate", p.Detail)
		}
	}
}

func TestAllowFileGitURLsFromEnv(t *testing.T) {
	for _, tt := range []struct {
		name, raw string
		want      bool
		wantErr   bool
	}{
		{"unset", "", false, false},
		{"blank", "  ", false, false},
		{"true", "true", true, false},
		{"TRUE padded", " TRUE ", true, false},
		{"false", "false", false, false},
		{"one", "1", true, false},
		{"garbage", "yes-please", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := AllowFileGitURLsFromEnv(func(string) string { return tt.raw })
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("allow = %v, want %v", got, tt.want)
			}
			if tt.wantErr && !strings.Contains(err.Error(), EnvAllowFileGitURLs) {
				t.Errorf("err = %q, want it to name %s", err, EnvAllowFileGitURLs)
			}
		})
	}
	if _, err := AllowFileGitURLsFromEnv(nil); err != nil {
		t.Errorf("nil getenv must fall back to the process env, got %v", err)
	}
}

// --- ADR-0095: orchestrator settings -------------------------------------

func TestPatchRepositoryOrchestratorAnswers(t *testing.T) {
	for _, tt := range []struct {
		name   string
		role   string
		admin  bool
		body   string
		status int
		want   string
	}{
		{"maintainer routine", "maintainer", false, `{"orchestrator_answers":"routine"}`, http.StatusOK, "routine"},
		{"maintainer all", "maintainer", false, `{"orchestrator_answers":"all"}`, http.StatusOK, "all"},
		{"maintainer off", "maintainer", false, `{"orchestrator_answers":"off"}`, http.StatusOK, "off"},
		{"org admin", "", true, `{"orchestrator_answers":"routine"}`, http.StatusOK, "routine"},
		{"unknown word", "maintainer", false, `{"orchestrator_answers":"sometimes"}`, http.StatusUnprocessableEntity, ""},
		{"null", "maintainer", false, `{"orchestrator_answers":null}`, http.StatusUnprocessableEntity, ""},
		{"number", "maintainer", false, `{"orchestrator_answers":1}`, http.StatusUnprocessableEntity, ""},
		{"contributor", "contributor", false, `{"orchestrator_answers":"all"}`, http.StatusForbidden, ""},
		{"viewer", "viewer", false, `{"orchestrator_answers":"all"}`, http.StatusForbidden, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := prjNewFakeStore()
			id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: tt.role})
			const repoID = "01987a6f-7a8b-7c9d-a0e1-f2b3c4d5e6f1"
			store.repos[id] = []RepositoryView{{ID: repoID, ProjectID: id, Name: "communication",
				Credential: "none", EnvironmentOverride: "auto", OrchestratorAnswers: "off"}}
			srv := prjServer(t, store, prjAs("u-1", tt.admin))
			rec := do(t, srv, prjPost(http.MethodPatch, "/api/v1/projects/"+id+"/repos/"+repoID, tt.body))
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tt.status, rec.Body)
			}
			if tt.status != http.StatusOK {
				if len(store.patched) != 0 {
					t.Fatalf("store patched on a refused request: %+v", store.patched)
				}
				return
			}
			body := decodeBody(t, rec)
			prjEqual(t, body["orchestrator_answers"], tt.want, "orchestrator_answers")
			if len(store.patched) != 1 || store.patched[0].orchestratorAnswers == nil ||
				*store.patched[0].orchestratorAnswers != tt.want || store.patched[0].environmentOverride != nil {
				t.Fatalf("store patch calls = %+v, want the answer level alone", store.patched)
			}
		})
	}
}

func TestPatchProjectOrchestratorProfile(t *testing.T) {
	for _, tt := range []struct {
		name   string
		role   string
		admin  bool
		body   string
		status int
	}{
		{"maintainer sets", "maintainer", false, `{"orchestrator_profile_id":"` + prjTProfileClaude + `","version":1}`, http.StatusOK},
		{"maintainer clears", "maintainer", false, `{"orchestrator_profile_id":null,"version":1}`, http.StatusOK},
		{"org admin", "", true, `{"orchestrator_profile_id":"` + prjTProfileClaude + `","version":1}`, http.StatusOK},
		{"contributor", "contributor", false, `{"orchestrator_profile_id":"` + prjTProfileClaude + `","version":1}`, http.StatusForbidden},
		{"viewer", "viewer", false, `{"orchestrator_profile_id":null,"version":1}`, http.StatusForbidden},
		{"not a string", "maintainer", false, `{"orchestrator_profile_id":7,"version":1}`, http.StatusBadRequest},
		{"other org profile", "maintainer", false, `{"orchestrator_profile_id":"` + prjTBadProfile + `","version":1}`, http.StatusBadRequest},
		{"stale version", "maintainer", false, `{"orchestrator_profile_id":null,"version":9}`, http.StatusConflict},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := prjNewFakeStore()
			id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: tt.role})
			srv := prjServer(t, store, prjAs("u-1", tt.admin))
			rec := do(t, srv, prjPost(http.MethodPatch, "/api/v1/projects/"+id, tt.body))
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tt.status, rec.Body)
			}
			if tt.status == http.StatusOK {
				body := decodeBody(t, rec)
				if strings.Contains(tt.body, "null") {
					if body["orchestrator_profile_id"] != nil {
						t.Fatalf("orchestrator_profile_id = %v, want null", body["orchestrator_profile_id"])
					}
				} else {
					prjEqual(t, body["orchestrator_profile_id"], prjTProfileClaude, "orchestrator_profile_id")
				}
			}
		})
	}
}
