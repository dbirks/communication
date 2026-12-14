package api

// ADR-0096 § 3 (L-D3), the API half: what POST /api/v1/projects/{id}/repos answers
// for a `kind: local_folder` body, on the two deployments that can receive one.
//
// The route owns exactly three things, and every test below is one of them:
//
//  1. The DEPLOYMENT posture. A team replica refuses the kind with 422
//     `local_folder_refused` and an audit row, the same posture agent_profiles.go
//     takes on `os_user` — the refusal is what makes § 2.4 true, so it is asserted
//     through the mounted route rather than around it. It lands before anything
//     touches the filesystem, which a test proves by naming a path that does not
//     exist and insisting the answer is the posture, not the path.
//  2. The BODY pair rule: which fields belong to which kind.
//  3. The MAPPING from a store refusal to a wire answer — the store's own code,
//     verbatim, at 422; the duplicate path at 409.
//
// What is deliberately NOT tested here is the folder rule itself (does the path
// exist, is it a directory, is it somebody's home): that is
// postgres.CheckLocalFolder, tested in internal/store/postgres against real
// directories. A route test that reimplemented the refusal list would be a second
// copy of the rule rather than a test of the first one. What this file does assert
// is that every code the store can answer reaches the client as itself — a route
// that flattened them would pass such a test and fail this one.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// lfServer mounts the real project routes over a fake store, on a replica that is
// (local=true) or is not (local=false) the ADR-0096 local profile. Only
// Config.LocalProfile differs from prjServer: the guard under test reads the same
// field the serve stack writes, so a test that faked the guard any other way would
// be testing a copy of it.
func lfServer(t *testing.T, store ProjectStore, local bool) *Server {
	t.Helper()
	s := New(Config{
		ReplicaName: "replica-a", Version: "dev", PublicURL: "http://localhost:8080",
		LocalProfile: local,
		Logger:       discardLogger(),
	}, fakeReadiness{expected: 1}, prjAs("u-1", false), nil)
	RegisterProjects(s, store)
	return s
}

// lfProject is a project the caller maintains.
func lfProject(t *testing.T, store *prjFakeStore) string {
	t.Helper()
	_ = t
	return store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "maintainer"})
}

// lfBody is a folder-create body: the minimum one the contract accepts, with the
// caller's overrides layered on top (a nil value removes the member).
func lfBody(overrides map[string]any) string {
	body := map[string]any{
		"kind":             "local_folder",
		"path":             "/srv/code/app",
		"execution_policy": "os_user",
	}
	for k, v := range overrides {
		if v == nil {
			delete(body, k)
			continue
		}
		body[k] = v
	}
	raw, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func lfPost(t *testing.T, srv *Server, projectID, body string) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, srv, prjPost(http.MethodPost, "/api/v1/projects/"+projectID+"/repos", body))
}

// lfProblem is a refusal with the member the typed-code contract is about: Problem
// itself stops at detail, and every code-asserting test in this package decodes it
// off the wire the same way.
type lfProblem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail"`
	Code   string `json:"code"`
}

func lfDecode(t *testing.T, rec *httptest.ResponseRecorder) lfProblem {
	t.Helper()
	var p lfProblem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode problem %q: %v", rec.Body, err)
	}
	return p
}

func lfDeref(s *string) string {
	if s == nil {
		return "<null>"
	}
	return *s
}

// TestAddLocalFolderAcceptedOnLocalProfile is the positive path, and its point is
// the two facts the route must hand down that a git create never carries: the
// deployment is local, and this is where the installation's own tree is. A body
// cannot supply either — a request that could would be a client choosing its own
// security posture — so the assertions are on what the store was ASKED.
func TestAddLocalFolderAcceptedOnLocalProfile(t *testing.T) {
	t.Setenv("COMMUNICATION_WORKSPACE_ROOT", "/var/lib/communication/workspaces")
	store := prjNewFakeStore()
	store.folderVCS = "git"
	id := lfProject(t, store)
	srv := lfServer(t, store, true)

	rec := lfPost(t, srv, id, lfBody(nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body)
	}

	if len(store.folders) != 1 {
		t.Fatalf("store.folders = %+v, want exactly one bind call", store.folders)
	}
	call := store.folders[0]
	if call.path != "/srv/code/app" || call.executionPolicy != "os_user" {
		t.Errorf("store saw path=%q policy=%q, want the body's own /srv/code/app + os_user",
			call.path, call.executionPolicy)
	}
	if !call.local {
		t.Error("the bind reached the store without the local fact: guard 1 would then be the store's alone")
	}
	if call.dataDir != "/var/lib/communication" {
		t.Errorf("DataDir = %q, want the data dir the layout was started with (/var/lib/communication)", call.dataDir)
	}
	if call.name != "" {
		t.Errorf("Name = %q, want the empty string: an unnamed folder records under its own base name", call.name)
	}

	// The response is a Repository, kind-labelled, with the path and the pair on it:
	// the repository row renders the tag from `kind` and the path from `path`, and a
	// client must not re-derive either from git_url's storage form.
	prjWantFields(t, rec.Body.Bytes(),
		"id", "project_id", "name", "git_url", "default_branch", "created_at",
		"credential", "credential_secret_id", "environment_override", "orchestrator_answers",
		"kind", "path", "local_vcs", "execution_policy")
	var view struct {
		Kind            string  `json:"kind"`
		Path            *string `json:"path"`
		LocalVCS        *string `json:"local_vcs"`
		ExecutionPolicy *string `json:"execution_policy"`
		GitURL          string  `json:"git_url"`
		Name            string  `json:"name"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode the created repository: %v", err)
	}
	if view.Kind != "local_folder" {
		t.Errorf("kind = %q, want local_folder on the row a folder create just made", view.Kind)
	}
	if view.Path == nil || *view.Path != "/srv/code/app" {
		t.Errorf("path = %s, want the folder's path served as its own member", lfDeref(view.Path))
	}
	if view.LocalVCS == nil || *view.LocalVCS != "git" {
		t.Errorf("local_vcs = %s, want the answer the store recorded (git, from the .git it found)", lfDeref(view.LocalVCS))
	}
	if view.ExecutionPolicy == nil || *view.ExecutionPolicy != "os_user" {
		t.Errorf("execution_policy = %s, want the opt-in recorded beside the folder", lfDeref(view.ExecutionPolicy))
	}
	if view.Name != "app" {
		t.Errorf("name = %q, want the folder's base name, which is what an unnamed bind records", view.Name)
	}
	if !strings.HasPrefix(view.GitURL, "file:///") {
		t.Errorf("git_url = %q, want the path in the file:/// form repositories.git_url holds it in", view.GitURL)
	}
}

// TestAddLocalFolderRefusedOnTeamDeployment is ADR-0096 § 2.4 at the route: the
// code, the audit row, and no write. The posture lands before the path is examined,
// so the named folder does not have to exist — and the fact that the answer is
// about the deployment rather than about /nonexistent is the whole reason to order
// it that way: a team replica must never stat a path a request named.
func TestAddLocalFolderRefusedOnTeamDeployment(t *testing.T) {
	store := prjNewFakeStore()
	id := lfProject(t, store)
	srv := lfServer(t, store, false)

	rec := lfPost(t, srv, id, lfBody(map[string]any{"path": "/nonexistent/but/irrelevant"}))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", rec.Code, rec.Body)
	}
	p := lfDecode(t, rec)
	if p.Code != LocalFolderCodeRefused {
		t.Errorf("code = %q, want the typed %s the contract names", p.Code, LocalFolderCodeRefused)
	}
	if !strings.Contains(p.Detail, "communication local") {
		t.Errorf("detail = %q, want the refusal to name the deployment it would take", p.Detail)
	}
	if len(store.folders) != 0 {
		t.Errorf("store.folders = %+v, want no write at all on a team replica", store.folders)
	}
	if len(store.denied) == 0 || store.denied[0] != (prjDenial{projectID: id, action: "repository.add"}) {
		t.Errorf("audit rows = %+v, want a denied repository.add (ADR-0014 §3: a refused write leaves a row)", store.denied)
	}
}

// TestAddLocalFolderRoleIsAnsweredBeforeThePath keeps the ordering honest in the
// other direction: a caller who cannot manage the project gets the project answer
// (403), not a folder answer. The route does not tell a stranger which paths exist
// on the server, and it does not spend a 422 explaining a rule they were never
// eligible to test.
func TestAddLocalFolderRoleIsAnsweredBeforeThePath(t *testing.T) {
	store := prjNewFakeStore()
	id := store.addProject(ProjectView{Slug: "widgets", Name: "Widgets", MyRole: "viewer"})
	srv := lfServer(t, store, true)

	rec := lfPost(t, srv, id, lfBody(map[string]any{"path": "/etc"}))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %s)", rec.Code, rec.Body)
	}
	if len(store.folders) != 0 {
		t.Errorf("store.folders = %+v, want the write refused with the caller's role", store.folders)
	}
}

// TestAddLocalFolderMapsEveryStoreRefusalCode is the contract between the store's
// filesystem rule and the wire's `code`. Each arm travels as the code the store
// named: a route that paraphrased or flattened them would give the add-folder form
// one string to switch on and lose the reason ADR-0096 insists on printing.
func TestAddLocalFolderMapsEveryStoreRefusalCode(t *testing.T) {
	for _, code := range []string{
		LocalFolderCodeNotAbsolute, LocalFolderCodeNotClean, LocalFolderCodeNotFound,
		LocalFolderCodeNotDirectory, LocalFolderCodeIsLink, LocalFolderCodeIsRoot,
		LocalFolderCodeIsHome, LocalFolderCodeInDataDir, LocalFolderCodeNotReadable,
		LocalFolderCodeNameUnusable, LocalFolderCodePolicyRequired,
	} {
		t.Run(code, func(t *testing.T) {
			store := prjNewFakeStore()
			id := lfProject(t, store)
			store.folderErr = &RepositoryFolderProblem{Code: code, Detail: "the store's own sentence"}
			srv := lfServer(t, store, true)

			rec := lfPost(t, srv, id, lfBody(nil))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422 (body %s)", rec.Code, rec.Body)
			}
			p := lfDecode(t, rec)
			if p.Code != code {
				t.Errorf("code = %q, want the store's %q to arrive unchanged", p.Code, code)
			}
			if p.Detail != "the store's own sentence" {
				t.Errorf("detail = %q, want the server's words, inline, for the form to print", p.Detail)
			}
			if !strings.Contains(p.Type, "/errors/"+code) {
				t.Errorf("type = %q, want the ADR-0030 URI ending in the code", p.Type)
			}
		})
	}
}

// TestAddLocalFolderDuplicatePathIsConflict: the 409 the folder contract states,
// mapped from its own sentinel rather than through the generic conflict branch —
// whose sentence is about a taken NAME and would be false here.
func TestAddLocalFolderDuplicatePathIsConflict(t *testing.T) {
	store := prjNewFakeStore()
	id := lfProject(t, store)
	store.folderErr = ErrRepositoryFolderBound
	srv := lfServer(t, store, true)

	rec := lfPost(t, srv, id, lfBody(nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body %s)", rec.Code, rec.Body)
	}
	if p := lfDecode(t, rec); !strings.Contains(p.Detail, "already binds") {
		t.Errorf("detail = %q, want the sentence to name the folder rule, not a name collision", p.Detail)
	}
}

// TestAddLocalFolderBodyPairRuleRefused is the kind-pair rule: a folder body is
// about a path and a policy, and every remote field on it is a disagreement about
// what the row IS. Refused, never ignored — an ignored git_url is a request half
// applied, and the client would have no way to find out.
func TestAddLocalFolderBodyPairRuleRefused(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
		code string
	}{
		{"git_url with a folder", map[string]any{"git_url": "https://host/x.git"}, RepositoryCodeKindInvalid},
		{"default_branch with a folder", map[string]any{"default_branch": "trunk"}, RepositoryCodeKindInvalid},
		{"credential with a folder", map[string]any{"credential_secret_id": "01987a61-2345-7000-8000-abcdef012345"}, RepositoryCodeKindInvalid},
		{"no path", map[string]any{"path": nil}, RepositoryCodeKindInvalid},
		{"blank path", map[string]any{"path": "   "}, RepositoryCodeKindInvalid},
		{"no policy", map[string]any{"execution_policy": nil}, LocalFolderCodePolicyRequired},
		{"a policy that does not exist", map[string]any{"execution_policy": "autonomous_within_sandbox"}, LocalFolderCodePolicyRequired},
		{"a kind outside the pair", map[string]any{"kind": "mercurial"}, RepositoryCodeKindInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := prjNewFakeStore()
			id := lfProject(t, store)
			// The pair rule is resolved on the body alone, so it holds on both
			// deployments; the local arm is the one that could otherwise reach a
			// write, which is the one the last assertion watches.
			srv := lfServer(t, store, true)

			rec := lfPost(t, srv, id, lfBody(tc.body))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422 (body %s)", rec.Code, rec.Body)
			}
			if p := lfDecode(t, rec); p.Code != tc.code {
				t.Errorf("code = %q, want %q", p.Code, tc.code)
			}
			if len(store.folders) != 0 {
				t.Errorf("store.folders = %+v, want nothing written for a body the pair rule refused", store.folders)
			}
		})
	}
}

// TestGitRepositoryCreateUnchangedByTheFolderKind is the regression half of this
// file: the arm that was here first keeps its messages, its defaults and its gates,
// including the audit F6 file:// gate that ADR-0096 § 3 did not move. A folder kind
// riding in on the same route must not have cost a git body anything.
func TestGitRepositoryCreateUnchangedByTheFolderKind(t *testing.T) {
	store := prjNewFakeStore()
	id := lfProject(t, store)
	srv := lfServer(t, store, false)

	rec := lfPost(t, srv, id, `{"name":"backend","git_url":"https://github.com/example/backend.git"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", rec.Code, rec.Body)
	}
	if len(store.added) != 1 || store.added[0].name != "backend" {
		t.Errorf("store.added = %+v, want the one git add the body named", store.added)
	}
	if len(store.folders) != 0 {
		t.Errorf("store.folders = %+v, want no folder write for a git body", store.folders)
	}
	var view struct {
		Kind            string  `json:"kind"`
		Path            *string `json:"path"`
		LocalVCS        *string `json:"local_vcs"`
		ExecutionPolicy *string `json:"execution_policy"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	// The fake answers kind=git the way migration 00044's column default does, and
	// the folder fields are nulls rather than empty strings: a git row must never
	// read as a folder whose policy went unchosen.
	if view.Kind != "git" {
		t.Errorf("kind = %q, want git served on every row", view.Kind)
	}
	if view.Path != nil || view.LocalVCS != nil || view.ExecutionPolicy != nil {
		t.Errorf("folder members = %s/%s/%s, want all three null on a git repository",
			lfDeref(view.Path), lfDeref(view.LocalVCS), lfDeref(view.ExecutionPolicy))
	}

	rec = lfPost(t, srv, id, `{"name":"local","git_url":"file:///srv/elsewhere"}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("file:// on a server that did not opt in: status = %d, want 422 (body %s)", rec.Code, rec.Body)
	}
	if p := lfDecode(t, rec); !strings.Contains(p.Detail, EnvAllowFileGitURLs) {
		t.Errorf("detail = %q, want audit F6's own sentence naming the setting", p.Detail)
	}
}

// TestAddLocalFolderFakeModelsTheConstraintTheRoutePromises: the double is not the
// store, so the one thing worth pinning about it is that it refuses a second bind
// of one path the way the store's unique partial index (migration 00047) does —
// otherwise every 409 test in this file would be testing a fiction.
func TestAddLocalFolderFakeModelsTheConstraintTheRoutePromises(t *testing.T) {
	store := prjNewFakeStore()
	id := lfProject(t, store)
	srv := lfServer(t, store, true)

	if rec := lfPost(t, srv, id, lfBody(nil)); rec.Code != http.StatusCreated {
		t.Fatalf("first bind: status = %d, want 201 (body %s)", rec.Code, rec.Body)
	}
	rec := lfPost(t, srv, id, lfBody(map[string]any{"name": "second-label"}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("second bind of the same path under another name: status = %d, want 409 (body %s)", rec.Code, rec.Body)
	}
	if p := lfDecode(t, rec); strings.Contains(p.Detail, "second-label") {
		t.Errorf("detail = %q, want the path rule's sentence, not a name collision's", p.Detail)
	}
}

// TestLocalDataDirIsDerivedFromTheLayoutTheCommandChose guards the one inference the
// folder route makes: the data dir is the parent of the roots the deployment names,
// only those two variables, and only absolute ones. A wrong answer here is a folder
// binding accepted inside the tree that holds the keyring.
func TestLocalDataDirIsDerivedFromTheLayoutTheCommandChose(t *testing.T) {
	for _, tc := range []struct {
		name  string
		env   map[string]string
		found string
	}{
		{"workspace root", map[string]string{"COMMUNICATION_WORKSPACE_ROOT": "/data/communication/workspaces"}, "/data/communication"},
		{"workspace root, trailing slash", map[string]string{"COMMUNICATION_WORKSPACE_ROOT": "/data/communication/workspaces/"}, "/data/communication"},
		{"artifact root alone", map[string]string{"COMMUNICATION_ARTIFACT_ROOT": "/srv/comm/artifacts"}, "/srv/comm"},
		{"workspace wins over artifact", map[string]string{
			"COMMUNICATION_WORKSPACE_ROOT": "/a/workspaces", "COMMUNICATION_ARTIFACT_ROOT": "/b/artifacts"}, "/a"},
		{"relative is not a data dir", map[string]string{"COMMUNICATION_WORKSPACE_ROOT": "workspaces"}, ""},
		{"nothing set", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(key string) string { return tc.env[key] }
			if got := LocalDataDir(getenv); got != tc.found {
				t.Errorf("LocalDataDir = %q, want %q", got, tc.found)
			}
		})
	}
	// The process-environment default is the branch the route actually calls.
	t.Setenv("COMMUNICATION_WORKSPACE_ROOT", filepath.Join(t.TempDir(), "workspaces"))
	if got := LocalDataDir(nil); got == "" {
		t.Error("LocalDataDir(nil) read nothing from the environment the server was started with")
	}
}

// TestLocalFolderSentinelStillAnswersACodedRefusal: a store that hands back the bare
// sentinel (an adapter with no code to give) must still produce a 422 with a code,
// not a 500. A refusal whose reason got lost on the way up is a refusal a person
// cannot act on, and the fallback code is the one the ADR says.
func TestLocalFolderSentinelStillAnswersACodedRefusal(t *testing.T) {
	store := prjNewFakeStore()
	id := lfProject(t, store)
	store.folderErr = ErrRepositoryFolderRefused
	srv := lfServer(t, store, true)

	rec := lfPost(t, srv, id, lfBody(nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", rec.Code, rec.Body)
	}
	p := lfDecode(t, rec)
	if p.Code == "" {
		t.Error("the answer carried no code, so the form has nothing to switch on")
	}
}

// TestAddLocalFolderNameConflictNamesTheLabel is finding 3 at the route. A folder
// body may name no label at all, so the conflict branch that interpolated the body's
// own `name` answered a collision with `A repository named "" already exists in this
// project` — a sentence with a hole where the actionable fact belongs. The route now
// reads the name off the typed conflict the store raises, and points at the field
// that would have avoided it.
func TestAddLocalFolderNameConflictNamesTheLabel(t *testing.T) {
	store := prjNewFakeStore()
	id := lfProject(t, store)
	// The project already has a repository called `app`, and the folder's base name is
	// `app`, so the collision is real and the request named nothing. The fake plays
	// the store's answer directly: the route's job is the sentence, and the store's
	// own test drives the constraint.
	store.folderErr = &RepositoryNameConflict{Name: "app", Path: "/srv/code/app"}
	srv := lfServer(t, store, true)

	rec := lfPost(t, srv, id, lfBody(map[string]any{"path": "/srv/code/app"}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body %s)", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	if strings.Contains(body, `named ""`) {
		t.Errorf("body = %s, want the colliding label named rather than an empty one", body)
	}
	if !strings.Contains(body, `\"app\"`) {
		t.Errorf("body = %s, want it to name the label that collided", body)
	}
	// The fix is a field the caller controls, so the answer says which one.
	if !strings.Contains(body, "name") {
		t.Errorf("body = %s, want it to point at the `name` field", body)
	}
}

// TestAddLocalFolderCasingNamesTheBoundPath is finding 4 at the route: the collision
// the path index can only see case-folded is a distinct code, and its detail names
// the directory that IS bound. Echoing the caller's own path back is how the operator
// was left with two spellings and no fact about which one the row carries.
func TestAddLocalFolderCasingNamesTheBoundPath(t *testing.T) {
	store := prjNewFakeStore()
	id := lfProject(t, store)
	store.folderErr = &RepositoryFolderCasing{BoundPath: "/srv/code/APP", AskedPath: "/srv/code/app"}
	srv := lfServer(t, store, true)

	rec := lfPost(t, srv, id, lfBody(map[string]any{"path": "/srv/code/app"}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body %s)", rec.Code, rec.Body)
	}
	p := lfDecode(t, rec)
	if p.Code != LocalFolderCodeBoundCasing {
		t.Errorf("code = %q, want %q", p.Code, LocalFolderCodeBoundCasing)
	}
	if !strings.Contains(p.Detail, "/srv/code/APP") {
		t.Errorf("detail = %q, want the path the row actually carries", p.Detail)
	}
	// And the sentinel arm still holds: a client that only knew `already bound` keeps
	// its 409, because the casing type unwraps onto the error it switches on.
	store.folderErr = ErrRepositoryFolderBound
	rec = lfPost(t, srv, id, lfBody(map[string]any{"path": "/srv/code/app"}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("bare sentinel: status = %d, want 409 (body %s)", rec.Code, rec.Body)
	}
}
