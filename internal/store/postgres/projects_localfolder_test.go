package postgres

// ADR-0096 § 3 (L-D3), the store half. Two layers meet here, and the file keeps
// them in the two places they belong:
//
//   * CheckLocalFolder runs against REAL directories (t.TempDir, real symlinks, a
//     real unreadable mode), because every one of its arms is a fact about a
//     filesystem. A mocked green test never substitutes for that (AGENTS.md), and a
//     fake cannot answer "is this a symlink or the directory itself" — which is the
//     single most important arm in the list, because binding a link would let a
//     folder that reads like ~/code/app be /elsewhere entirely.
//   * BindLocalFolder / AddLocalFolder run against a real PostgreSQL (the shared
//     lab instance in its own database), because the two properties that make the
//     folder contract true are database semantics: the pair CHECK of migration
//     00044 (a folder row with no recorded policy cannot exist), and migration
//     00047's unique partial index (one binding per real path per project, which is
//     what the CLI's idempotent restart and the API's 409 both rest on). The
//     guard-and-insert pair in Go is one half of that race; the index is the other,
//     and only the database can be asked about it.
//
// What is asserted about the writes is not just that they land: a folder binding
// must append its repository.added row in the same transaction (the journal rule
// every other write in this file follows) and must NEVER run a git command. The
// second is checked the only way it can be from here — the store has no git runner
// to watch, so the assertion is on the recorded facts a git write would have
// invented (a default_branch the folder does not have, a workspace row, a
// checkout) and on the folder's own tree being untouched afterwards.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"

	"github.com/dbirks/communication/internal/api"
)

// lfCheck is CheckLocalFolder with the data-dir guard set to dir, which is what the
// local command passes.
func lfCheck(t *testing.T, path, dataDir string) (CheckedFolder, error) {
	t.Helper()
	return CheckLocalFolder(path, dataDir)
}

// mustLFCheck is the accepted case, with the three recorded facts returned.
func mustLFCheck(t *testing.T, path, dataDir string) CheckedFolder {
	t.Helper()
	checked, err := lfCheck(t, path, dataDir)
	if err != nil {
		t.Fatalf("CheckLocalFolder(%s): %v", path, err)
	}
	return checked
}

func refusalCode(t *testing.T, err error) string {
	t.Helper()
	var refusal *LocalFolderRefusal
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v, want a *LocalFolderRefusal", err)
	}
	return refusal.Code
}

// mkdirAll is a folder to bind, created under a fresh scratch root so the two
// refusals that compare against configuration (home, data dir) can be pointed at it.
func mkdirAll(t *testing.T, parts ...string) string {
	t.Helper()
	path := filepath.Join(parts...)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	return path
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestCheckLocalFolderAcceptsAndRecords(t *testing.T) {
	root := t.TempDir()
	// The installation's own tree is a sibling, not the scratch root the folders
	// live in: passing root as the data dir would refuse every case below for the
	// wrong reason, which is the mistake this line exists to keep anyone from making
	// twice.
	dataDir := mkdirAll(t, root, "communication-data")

	plain := mkdirAll(t, root, "notes")
	writeFile(t, filepath.Join(plain, "README.md"), "hello\n")
	gitRepo := mkdirAll(t, root, "app")
	if err := os.Mkdir(filepath.Join(gitRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A worktree or a submodule has .git as a FILE, and the answer must be the same
	// one: this folder has version control, so the checkpoint story is git's.
	worktree := mkdirAll(t, root, "wt")
	writeFile(t, filepath.Join(worktree, ".git"), "gitdir: /somewhere/else\n")

	cases := []struct {
		name string
		path string
		vcs  string
	}{
		{"a plain directory", plain, "none"},
		{"a git working copy", gitRepo, "git"},
		{"a git worktree (.git is a file)", worktree, "git"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checked := mustLFCheck(t, tc.path, dataDir)
			if checked.Path != tc.path {
				t.Errorf("Path = %q, want the directory itself: %q", checked.Path, tc.path)
			}
			if checked.VCS != tc.vcs {
				t.Errorf("VCS = %q, want %q", checked.VCS, tc.vcs)
			}
			if want := filepath.Base(tc.path); checked.Name != want {
				t.Errorf("Name = %q, want the folder's base name %q", checked.Name, want)
			}
			// L-D3: the path is stored in the column that already admits it, in the
			// one form the schema pins, and nothing is copied anywhere.
			if got := checked.GitURL(); got != "file://"+tc.path {
				t.Errorf("GitURL = %q, want file://%s", got, tc.path)
			}
		})
	}

	// A nested plain folder is still bindable, and the name is the leaf's.
	nested := mkdirAll(t, root, "deep", "er", "still-here")
	if got := mustLFCheck(t, nested, dataDir).Name; got != "still-here" {
		t.Errorf("Name = %q, want still-here", got)
	}
	// The base name is a *label*, and a folder called `my repo` is a real folder:
	// the path that says the same thing out loud is in the same answer, so the
	// default name survives the space rather than refusing the bind.
	spaced := mkdirAll(t, root, "my repo")
	checked := mustLFCheck(t, spaced, dataDir)
	if checked.Name != "my-repo" {
		t.Errorf("Name = %q, want my-repo: a space becomes the one character a repository name may hold", checked.Name)
	}
	if checked.Path != spaced {
		t.Errorf("Path = %q, want the untouched real path %q", checked.Path, spaced)
	}
	// And the derived name is one the wire will accept, which is the only reason the
	// sanitizing exists.
	if !api.ValidRepositoryName(checked.Name) {
		t.Errorf("derived name %q is not a valid Repository name", checked.Name)
	}
}

// TestCheckLocalFolderRefusesEveryArm walks the refusal list with real
// directories, one arm each, and asserts the CODE rather than a substring: the code
// is what the add-folder form switches on, and what the contract in
// api/openapi.yaml enumerates.
func TestCheckLocalFolderRefusesEveryArm(t *testing.T) {
	root := t.TempDir()
	home := mkdirAll(t, root, "home")
	dataDir := mkdirAll(t, root, "data")
	inside := mkdirAll(t, dataDir, "workspaces")
	linkTarget := mkdirAll(t, root, "target")
	file := filepath.Join(root, "a-file")
	writeFile(t, file, "x")

	if err := os.Symlink(linkTarget, filepath.Join(root, "link")); err != nil {
		t.Skipf("this filesystem cannot create a symlink: %v", err)
	}
	if err := os.Symlink(filepath.Join(root, "nowhere"), filepath.Join(root, "dead-link")); err != nil {
		t.Skipf("this filesystem cannot create a symlink: %v", err)
	}
	noPeek := mkdirAll(t, root, "no-peek")
	if err := os.Chmod(noPeek, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(noPeek, 0o755) })

	for _, tc := range []struct {
		name    string
		path    string
		dataDir string
		code    string
	}{
		{"empty", "", root, api.LocalFolderCodeNotAbsolute},
		{"whitespace", "   ", root, api.LocalFolderCodeNotAbsolute},
		{"relative", "notes", root, api.LocalFolderCodeNotAbsolute},
		{"unclean trailing slash", inside + "/", "", api.LocalFolderCodeNotClean},
		{"unclean double separator", strings.Replace(inside, "/", "//", 1), "", api.LocalFolderCodeNotClean},
		{"dotdot walks out", root + "/../" + filepath.Base(root), "", api.LocalFolderCodeNotClean},
		{"missing", filepath.Join(root, "not-here"), "", api.LocalFolderCodeNotFound},
		{"a file", file, "", api.LocalFolderCodeNotDirectory},
		{"a symlink to a directory", filepath.Join(root, "link"), "", api.LocalFolderCodeIsLink},
		// A broken link is refused as the link it is, not as the missing target it points
		// at: Lstat answers about the entry, and a rule that reported "no such folder" for
		// something that exists would send the user looking in the wrong place.
		{"a broken symlink is refused as a link", filepath.Join(root, "dead-link"), "", api.LocalFolderCodeIsLink},
		{"the filesystem root", string(filepath.Separator), root, api.LocalFolderCodeIsRoot},
		{"the user's home itself", home, "", api.LocalFolderCodeIsHome},
		{"inside the data dir", inside, dataDir, api.LocalFolderCodeInDataDir},
		{"the data dir itself", dataDir, dataDir, api.LocalFolderCodeInDataDir},
		{"unreadable", noPeek, "", api.LocalFolderCodeNotReadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The home arm resolves the REAL home through os.UserHomeDir, so the case
			// that exercises it points HOME at the fixture.
			t.Setenv("HOME", home)
			_, err := lfCheck(t, tc.path, tc.dataDir)
			if err == nil {
				t.Fatalf("CheckLocalFolder(%q) accepted a %s", tc.path, tc.name)
			}
			if got := refusalCode(t, err); got != tc.code {
				t.Errorf("code = %q, want %q (err %v)", got, tc.code, err)
			}
			if !errors.Is(err, ErrLocalFolderRefused) {
				t.Errorf("err = %v, want it to answer to the sentinel every folder refusal carries", err)
			}
		})
	}

	// The data-dir arm refuses nothing when the caller has no layout to name — the
	// team deployment's state — and still refuses the three arms that need no
	// configuration.
	t.Run("no data dir configured still refuses root and home", func(t *testing.T) {
		t.Setenv("HOME", home)
		if _, err := lfCheck(t, string(filepath.Separator), ""); refusalCode(t, err) != api.LocalFolderCodeIsRoot {
			t.Error("an unset data dir must not weaken the root refusal")
		}
		mkdirAll(t, home, "code")
		if _, err := lfCheck(t, home, ""); refusalCode(t, err) != api.LocalFolderCodeIsHome {
			t.Error("an unset data dir must not weaken the home refusal")
		}
		if got := mustLFCheck(t, filepath.Join(home, "code"), ""); got.Path == "" {
			t.Error("an unset data dir refused a plain folder outside any tree")
		}
	})
}

// TestCheckLocalFolderResolvesLinksOutOfTheWayParents is the asymmetry the arm list
// encodes: the folder ITSELF may not be a link, but a directory reached through a
// linked parent is bindable, and what gets recorded is the resolved path — so a
// guard that refuses the data dir cannot be walked around by naming a symlink into
// it.
func TestCheckLocalFolderResolvesLinksOutOfTheWayParents(t *testing.T) {
	root := t.TempDir()
	real := mkdirAll(t, root, "real-parent", "app")
	if err := os.Symlink(filepath.Join(root, "real-parent"), filepath.Join(root, "via-link")); err != nil {
		t.Skipf("this filesystem cannot create a symlink: %v", err)
	}

	outer := mkdirAll(t, root, "communication-data")
	checked := mustLFCheck(t, filepath.Join(root, "via-link", "app"), outer)
	if checked.Path != real {
		t.Errorf("Path = %q, want the resolved real path %q", checked.Path, real)
	}

	// And the resolution is what the data-dir arm then tests, not the string typed.
	dataDir := mkdirAll(t, root, "data")
	insideData := mkdirAll(t, dataDir, "workspaces", "app")
	if err := os.Symlink(dataDir, filepath.Join(root, "data-link")); err != nil {
		t.Skipf("this filesystem cannot create a symlink: %v", err)
	}
	_, err := lfCheck(t, filepath.Join(root, "data-link", "workspaces", "app"), dataDir)
	if refusalCode(t, err) != api.LocalFolderCodeInDataDir {
		t.Errorf("err = %v, want the data-dir refusal through a symlinked parent", err)
	}
	if _, err := lfCheck(t, insideData, dataDir); err == nil {
		t.Error("the direct path inside the data dir was accepted")
	}
}

// lfStore is the store fixture for a folder written against a real database: the
// project, the caller who maintains it, and the two folders to bind.
type lfStoreFixture struct {
	store   *ProjectStore
	caller  Caller
	project string
	// other is a second project in the same organization, to prove the path rule is
	// per project and not machine-global.
	other     string
	folder    string
	gitFolder string
}

func lfFixture(t *testing.T) lfStoreFixture {
	t.Helper()
	ctx := testCtx(t)
	store, orgID := prjFixture(t)
	user := prjUser(t, store.Pool, orgID, "alfred")
	caller := Caller{UserID: user, OrganizationID: orgID, IsOrgAdmin: true}

	first, err := store.CreateProject(ctx, caller, "Folder One", "folder-one", "")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	second, err := store.CreateProject(ctx, caller, "Folder Two", "folder-two", "")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	scratch := t.TempDir()
	folder := mkdirAll(t, scratch, "app")
	writeFile(t, filepath.Join(folder, "main.go"), "package main\n")
	gitFolder := mkdirAll(t, scratch, "library")
	if err := os.Mkdir(filepath.Join(gitFolder, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	return lfStoreFixture{store: store, caller: caller, project: first.ID, other: second.ID,
		folder: folder, gitFolder: gitFolder}
}

func lfInput(f lfStoreFixture, path string) LocalFolderInput {
	return LocalFolderInput{
		Path: path, ExecutionPolicy: LocalFolderExecutionPolicy,
		Local: true, DataDir: filepath.Join("nonexistent-outer", "data"),
	}
}

func TestBindLocalFolderWritesReadsAndReusesRoundTrip(t *testing.T) {
	ctx := testCtx(t)
	f := lfFixture(t)

	repo, created, err := f.store.BindLocalFolder(ctx, f.caller, f.project, lfInput(f, f.folder))
	if err != nil {
		t.Fatalf("BindLocalFolder: %v", err)
	}
	if !created {
		t.Error("created = false on a first bind, so the caller cannot tell a new binding from a restart")
	}
	if repo.Kind != RepositoryKindLocalFolder {
		t.Errorf("Kind = %q, want %q", repo.Kind, RepositoryKindLocalFolder)
	}
	if repo.Path != f.folder {
		t.Errorf("Path = %q, want the real path back: %q", repo.Path, f.folder)
	}
	if repo.GitURL != "file://"+f.folder {
		t.Errorf("GitURL = %q, want the file:// form 00044 records a path in", repo.GitURL)
	}
	if repo.LocalVCS != "none" {
		t.Errorf("LocalVCS = %q, want none: the fixture folder has no .git", repo.LocalVCS)
	}
	if repo.ExecutionPolicy != LocalFolderExecutionPolicy {
		t.Errorf("ExecutionPolicy = %q, want the opt-in recorded beside the row", repo.ExecutionPolicy)
	}
	if repo.Name != "app" {
		t.Errorf("Name = %q, want the folder's base name", repo.Name)
	}
	if repo.DefaultBranch != "" {
		t.Errorf("DefaultBranch = %q, want the empty string: a folder has no branch to record "+
			"(ADR-0096 § 3.1, and the column's 'main' default belongs to a git remote)", repo.DefaultBranch)
	}
	if repo.CredentialSecretID != "" {
		t.Error("a folder row carried a credential, which is a remote's field")
	}

	// Read it back through the list read every caller uses: kind, path and the pair
	// must survive the SELECT, not just the INSERT.
	repos, err := f.store.ListRepositories(ctx, f.caller, f.project)
	if err != nil {
		t.Fatalf("ListRepositories: %v", err)
	}
	if len(repos) != 1 {
		t.Fatalf("repos = %d, want the one folder bound so far", len(repos))
	}
	got := repos[0]
	if got.Kind != RepositoryKindLocalFolder || got.Path != f.folder || got.LocalVCS != "none" ||
		got.ExecutionPolicy != LocalFolderExecutionPolicy {
		t.Errorf("read back (kind=%q path=%q vcs=%q policy=%q), want (local_folder,%q,none,os_user)",
			got.Kind, got.Path, got.LocalVCS, got.ExecutionPolicy, f.folder)
	}

	// And the journal row landed with the write, naming the path rather than the URL.
	var payload string
	err = f.store.Pool.QueryRow(ctx, `
		SELECT payload::text FROM domain_events
		WHERE project_id = $1::uuid AND type = 'repository.added'`, f.project).Scan(&payload)
	if err != nil {
		t.Fatalf("the bind appended no repository.added row: %v", err)
	}
	for _, want := range []string{`"kind": "local_folder"`, `"local_vcs": "none"`, `"path": ` + jsonQuote(f.folder)} {
		if !strings.Contains(payload, want) {
			t.Errorf("payload %q lacks %s", payload, want)
		}
	}
	if strings.Contains(payload, `"git_url"`) {
		t.Errorf("payload %q carries git_url: a folder's event names its path", payload)
	}

	// A git repository in the same project is unchanged by any of this: kind from the
	// column default, and no folder fields invented for it.
	if _, err := f.store.AddRepository(ctx, f.caller, f.project, "remote", "https://host/x.git", "main", ""); err != nil {
		t.Fatalf("AddRepository: %v", err)
	}
	repos, err = f.store.ListRepositories(ctx, f.caller, f.project)
	if err != nil {
		t.Fatalf("ListRepositories: %v", err)
	}
	var gitRow Repository
	for _, r := range repos {
		if r.Name == "remote" {
			gitRow = r
		}
	}
	if gitRow.Kind != RepositoryKindGit {
		t.Errorf("git row Kind = %q, want the column default git", gitRow.Kind)
	}
	if gitRow.Path != "" || gitRow.LocalVCS != "" || gitRow.ExecutionPolicy != "" {
		t.Errorf("git row carries folder fields path=%q vcs=%q policy=%q, want all empty (null on the wire)",
			gitRow.Path, gitRow.LocalVCS, gitRow.ExecutionPolicy)
	}
}

func TestBindLocalFolderIsIdempotentAndAddLocalFolderIsNot(t *testing.T) {
	ctx := testCtx(t)
	f := lfFixture(t)

	first, created, err := f.store.BindLocalFolder(ctx, f.caller, f.project, lfInput(f, f.folder))
	if err != nil || !created {
		t.Fatalf("first bind: %v created=%v", err, created)
	}

	// Restart. Same command, same argument, same data dir: the row that exists IS the
	// answer, and it comes back with the name it carries rather than a new one.
	again, created, err := f.store.BindLocalFolder(ctx, f.caller, f.project, lfInput(f, f.folder))
	if err != nil {
		t.Fatalf("BindLocalFolder on restart: %v", err)
	}
	if created {
		t.Error("created = true on a restart: the bind wrote a second row for one folder")
	}
	if again.ID != first.ID || again.Name != first.Name {
		t.Errorf("restart returned %s/%q, want the first binding %s/%q", again.ID, again.Name, first.ID, first.Name)
	}

	var rows int
	if err := f.store.Pool.QueryRow(ctx,
		`SELECT count(*) FROM repositories WHERE project_id = $1::uuid AND kind = 'local_folder'`,
		f.project).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Errorf("folder rows = %d, want exactly one after two binds of one path", rows)
	}
	// Only the first bind journaled anything: a restart that appended an event each
	// time would make the feed say the folder was added twice.
	var events int
	if err := f.store.Pool.QueryRow(ctx,
		`SELECT count(*) FROM domain_events WHERE project_id = $1::uuid AND type = 'repository.added'`,
		f.project).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Errorf("repository.added rows = %d, want one per binding and none per restart", events)
	}

	// AddLocalFolder is the API's arm: the same situation is a 409.
	if _, err := f.store.AddLocalFolder(ctx, f.caller, f.project, lfInput(f, f.folder)); !errors.Is(err, ErrLocalFolderBound) {
		t.Errorf("AddLocalFolder over an existing binding = %v, want ErrLocalFolderBound", err)
	}
	// And the 409 is reached by NAME too, the constraint that predates this ADR: two
	// different folders whose base names collide are still one name in one project.
	// A different directory, the same base name: the path rule is satisfied and the
	// name rule is not, which is the older constraint of the two and must still
	// answer ErrConflict rather than the folder one.
	sibling := mkdirAll(t, filepath.Dir(f.folder), "nested", "app")
	// …and the conflict now says WHICH NAME (finding 3). The old answer was the bare
	// ErrConflict, whose existing label is empty for this rule, and the route turned
	// that into `A repository named "" already exists in this project.` The API can
	// only name what the store knew, so the store has to carry it: the derived label
	// when the request named nothing, the requested one when it did.
	_, err = f.store.AddLocalFolder(ctx, f.caller, f.project, lfInput(f, sibling))
	if errors.Is(err, ErrLocalFolderBound) {
		t.Errorf("AddLocalFolder with a colliding name = %v, want the NAME conflict and not the path one", err)
	}
	if !errors.Is(err, ErrConflict) {
		t.Errorf("AddLocalFolder with a colliding name = %v, want errors.Is(ErrConflict) to still hold", err)
	}
	var nameConflict *LocalFolderNameConflict
	if !errors.As(err, &nameConflict) {
		t.Fatalf("AddLocalFolder with a colliding name = %v (%[1]T), want *LocalFolderNameConflict", err)
	}
	if nameConflict.Name != filepath.Base(sibling) {
		t.Errorf("conflict Name = %q, want the label the row would have carried: %q",
			nameConflict.Name, filepath.Base(sibling))
	}
	if nameConflict.Path != sibling {
		t.Errorf("conflict Path = %q, want the folder whose bind was refused: %q", nameConflict.Path, sibling)
	}
	// A request that supplied its own label is refused for THAT label, since it is the
	// one the operator would rename and re-send.
	explicit := lfInput(f, sibling)
	explicit.Name = filepath.Base(f.folder) // the label the first bind took
	if _, err := f.store.AddLocalFolder(ctx, f.caller, f.project, explicit); !errors.As(err, &nameConflict) ||
		nameConflict.Name != filepath.Base(f.folder) {
		t.Errorf("colliding explicit name = %v, want a name conflict on %q", err, filepath.Base(f.folder))
	}

	// And the same rule read from the other arm: BindLocalFolder is the command-line
	// path, and the name it derived is the name it must report.
	if _, _, err := f.store.BindLocalFolder(ctx, f.caller, f.project,
		lfInput(f, mkdirAll(t, filepath.Dir(f.folder), "other", "app"))); !errors.As(err, &nameConflict) {
		t.Errorf("BindLocalFolder with a colliding name = %v, want *LocalFolderNameConflict", err)
	}
}

// TestBindLocalFolderOtherCasingReportsTheBoundPath is finding 4. The path rule is
// case-folded, so `~/App` can be a reuse of the row bound as `~/app`; when the bind
// refused, the answer carried the ARGUMENT's spelling, so `Add it anyway` was the
// only thing on screen to act on. The reuse read now returns the row, and the row's
// path is what both the CLI line and the API message report.
func TestBindLocalFolderOtherCasingReportsTheBoundPath(t *testing.T) {
	ctx := testCtx(t)
	f := lfFixture(t)

	// Two scratch roots differing only in case cannot be built on a case-insensitive
	// filesystem, and this database test is not about the filesystem: the row is
	// written with the folded path directly, which is the state the read sees.
	if _, _, err := f.store.BindLocalFolder(ctx, f.caller, f.project, lfInput(f, f.folder)); err != nil {
		t.Fatalf("bind: %v", err)
	}
	other := filepath.Join(filepath.Dir(f.folder), strings.ToUpper(filepath.Base(f.folder)))
	if _, err := f.store.Pool.Exec(ctx, `
		UPDATE repositories SET git_url = $2 WHERE project_id = $1::uuid AND kind = 'local_folder'`,
		f.project, "file://"+other); err != nil {
		t.Fatalf("repoint the row: %v", err)
	}

	// The store's own answer: the row that already binds this path, with the path the
	// row carries — never the path that was asked for.
	_, created, err := f.store.BindLocalFolder(ctx, f.caller, f.project, lfInput(f, f.folder))
	var casing *LocalFolderBoundCasing
	if !errors.As(err, &casing) {
		t.Fatalf("bind at a folder the project already binds another way = %v, want *LocalFolderBoundCasing", err)
	}
	if created {
		t.Error("a refused bind reported that it wrote the row")
	}
	if casing.BoundPath != other {
		t.Errorf("BoundPath = %q, want the path the row carries: %q", casing.BoundPath, other)
	}
	if casing.AskedPath != f.folder {
		t.Errorf("AskedPath = %q, want the path that was asked for: %q", casing.AskedPath, f.folder)
	}

	// The API arm is the same read: ErrLocalFolderBound, and the bound path on the
	// error rather than the requested one, which is what makes `Add it anyway` a
	// sentence with a subject.
	if _, err := f.store.AddLocalFolder(ctx, f.caller, f.project, lfInput(f, f.folder)); !errors.As(err, &casing) {
		t.Errorf("AddLocalFolder at that folder = %v, want *LocalFolderBoundCasing", err)
	} else if casing.BoundPath != other {
		t.Errorf("AddLocalFolder BoundPath = %q, want the stored path: %q", casing.BoundPath, other)
	}
}

// TestPatchRepositoryReturnsTheFolderShape is finding 2. PatchRepository's RETURNING
// list was written against the pre-ADR-0096 columns and never widened, so every
// successful patch of a bound folder answered `kind: ""` with no path — and a client
// that filters on kind (the chat scope picker does) would hide a row the operator can
// see everywhere else. The route now answers the same projection every other
// repository read answers. The patch here changes the ADR-0093 environment override:
// what is asserted is not the override but that the UNPATCHED folder members survived
// the round trip, which is exactly what the short RETURNING list threw away.
func TestPatchRepositoryReturnsTheFolderShape(t *testing.T) {
	ctx := testCtx(t)
	f := lfFixture(t)

	first, _, err := f.store.BindLocalFolder(ctx, f.caller, f.project, lfInput(f, f.folder))
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	off := "none"
	patched, err := f.store.PatchRepository(ctx, f.caller, f.project, first.ID,
		RepositoryPatch{EnvironmentOverride: &off})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if patched.EnvironmentOverride != off {
		t.Errorf("EnvironmentOverride = %q, want the patch that was applied: %q", patched.EnvironmentOverride, off)
	}
	if patched.Kind != RepositoryKindLocalFolder {
		t.Errorf("Kind = %q, want local_folder: the PATCH read returned the pre-00044 columns and blanked it",
			patched.Kind)
	}
	// The view's `path` is the directory, not the storage form: git_url keeps the
	// file:// prefix and prjScanRepository takes it off, so no caller re-derives a
	// filesystem path off a column whose shape is a detail.
	if patched.Path != f.folder {
		t.Errorf("Path = %q, want the bound folder the row carries: %q", patched.Path, f.folder)
	}
	if patched.ExecutionPolicy != LocalFolderExecutionPolicy {
		t.Errorf("ExecutionPolicy = %q, want the folder's own policy back", patched.ExecutionPolicy)
	}
	// A folder has no branch, and a patch must not invent one: the column holds the
	// empty string the bind recorded (ADR-0096 § 3.1, finding 11).
	if patched.DefaultBranch != "" {
		t.Errorf("DefaultBranch = %q, want the empty string a folder row carries", patched.DefaultBranch)
	}
	// And the read agrees with the row: still one binding of one path.
	rows, err := f.store.ListRepositories(ctx, f.caller, f.project)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Kind != RepositoryKindLocalFolder {
		t.Errorf("ListRepositories = %+v, want the patched folder", rows)
	}
}

// TestAddRepositoryReturnsTheFolderShape is the other half of finding 2. A
// `kind: local_folder` body reaching the generic add route is refused at the API, so
// the column list it shares with the folder bind is only load-bearing for git rows —
// which is still worth pinning, because the same constant now feeds both, and a list
// that drifted back to the pre-00044 columns would blank the git row's kind too.
func TestAddRepositoryReturnsTheFolderShape(t *testing.T) {
	ctx := testCtx(t)
	f := lfFixture(t)

	added, err := f.store.AddRepository(ctx, f.caller, f.project, "git-remote",
		"https://github.com/example/communication.git", "main", "")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if added.Kind != RepositoryKindGit {
		t.Errorf("Kind = %q, want git on a row the add route wrote", added.Kind)
	}
	if added.Path != "" {
		t.Errorf("Path = %q, want the empty string: only a folder row carries one", added.Path)
	}
}

func TestBindLocalFolderRefusesWhatTheFolderContractRefuses(t *testing.T) {
	ctx := testCtx(t)
	f := lfFixture(t)

	// A folder write is refused outright when the caller is not the local profile —
	// the store's own half of guard 1 (ADR-0096 § 2.4). Nothing may be written, and
	// the path may not even be looked at: a team replica must not touch it.
	notLocal := lfInput(f, f.folder)
	notLocal.Local = false
	if _, _, err := f.store.BindLocalFolder(ctx, f.caller, f.project, notLocal); refusalCode(t, err) != api.LocalFolderCodeRefused {
		t.Errorf("a non-local bind = %v, want the typed refusal", err)
	}

	// No policy, or a policy that is not the one value, is the opt-in refused: L-D2
	// § 2 is explicit that a folder cannot be chatted in unchosen, so there is no
	// default this function could invent.
	noPolicy := lfInput(f, f.folder)
	noPolicy.ExecutionPolicy = ""
	if _, _, err := f.store.BindLocalFolder(ctx, f.caller, f.project, noPolicy); refusalCode(t, err) != api.LocalFolderCodePolicyRequired {
		t.Errorf("a bind with no policy = %v, want execution_policy_required", err)
	}
	wrongPolicy := lfInput(f, f.folder)
	wrongPolicy.ExecutionPolicy = "autonomous_within_sandbox"
	if _, _, err := f.store.BindLocalFolder(ctx, f.caller, f.project, wrongPolicy); refusalCode(t, err) != api.LocalFolderCodePolicyRequired {
		t.Errorf("a bind with a borrowed policy = %v, want execution_policy_required — the folder column admits one value", err)
	}

	// An explicit name the wire would refuse is refused here rather than recorded
	// and answered as a 500 by the response encoder.
	badName := lfInput(f, f.folder)
	badName.Name = "two words"
	if _, _, err := f.store.BindLocalFolder(ctx, f.caller, f.project, badName); refusalCode(t, err) != api.LocalFolderCodeNameUnusable {
		t.Errorf("a bind with a bad explicit name = %v, want folder_name_unusable", err)
	}

	// A caller who may not manage the project is invisible, exactly as every other
	// write in this file answers.
	contributor := Caller{UserID: prjUser(t, f.store.Pool, f.caller.OrganizationID, "carla"),
		OrganizationID: f.caller.OrganizationID}
	if _, _, err := f.store.BindLocalFolder(ctx, contributor, f.project, lfInput(f, f.gitFolder)); !errors.Is(err, ErrProjectNotFound) {
		t.Errorf("bind as a stranger = %v, want ErrProjectNotFound", err)
	}
	// A nonexistent path is refused before the transaction begins.
	if _, _, err := f.store.BindLocalFolder(ctx, f.caller, f.project, lfInput(f, filepath.Join(filepath.Dir(f.folder), "gone"))); refusalCode(t, err) != api.LocalFolderCodeNotFound {
		t.Errorf("bind of a missing folder = %v, want folder_not_found", err)
	}

	// The pair CHECK is the database's own refusal, not the Go code's: a folder row
	// with no policy is something this schema will not hold, written however legal
	// the surrounding statements look.
	_, err := f.store.Pool.Exec(ctx, `
		INSERT INTO repositories (project_id, name, git_url, created_by, kind)
		VALUES ($1::uuid, 'pair-violation', 'file:///srv/below', $2::uuid, 'local_folder')`,
		f.project, f.caller.UserID)
	if code, constraint := localPgConstraint(t, err); code != "23514" || constraint != "repositories_local_folder_pair" {
		t.Errorf("folder row without the pair: code=%s constraint=%s, want 23514 on repositories_local_folder_pair",
			code, constraint)
	}

	var rows int
	if err := f.store.Pool.QueryRow(ctx,
		`SELECT count(*) FROM repositories WHERE project_id = $1::uuid`, f.project).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("repositories rows = %d, want every refusal above to have written nothing", rows)
	}
}

// TestBindLocalFolderLeavesTheFolderAlone is ADR-0096 § 3.3 in one test. The product
// may READ a bound folder — reading is what records its state — and may never write
// to it, which includes the clone, mirror, worktree and exclusion machinery that
// every git repository row on this platform goes through. The assertion is on the
// tree itself: after a bind, the only things inside are the things that went in.
func TestBindLocalFolderLeavesTheFolderAlone(t *testing.T) {
	ctx := testCtx(t)
	f := lfFixture(t)
	if err := os.Mkdir(filepath.Join(f.gitFolder, ".git"), 0o755); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.folder, "keep.txt"), "unchanged\n")

	want := treeListing(t, filepath.Dir(f.folder))
	if _, _, err := f.store.BindLocalFolder(ctx, f.caller, f.project, lfInput(f, f.folder)); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if _, _, err := f.store.BindLocalFolder(ctx, f.caller, f.project, lfInput(f, f.gitFolder)); err != nil {
		t.Fatalf("bind of the git folder: %v", err)
	}

	got := treeListing(t, filepath.Dir(f.folder))
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the bind changed the tree:\n before %v\n after  %v", want, got)
	}

	// And no workspace rows exist for a bound folder: an in-place folder asserts
	// none of the mirror, admin dir or run-ref shape 00004's workspace_repos demands,
	// and a row there would mean something prepared a checkout.
	var workspaces int
	if err := f.store.Pool.QueryRow(ctx, `SELECT count(*) FROM workspaces`).Scan(&workspaces); err != nil {
		t.Fatal(err)
	}
	if workspaces != 0 {
		t.Errorf("workspaces rows = %d, want zero: a bound folder is prepared as nothing", workspaces)
	}
}

// treeListing is every path under root, sorted, with the file contents' lengths out
// of it — a listing that changed is a write, and the lengths would show a touched
// file the listing missed.
func treeListing(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if d.IsDir() {
			out = append(out, rel+"/")
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return statErr
		}
		out = append(out, rel+"#"+strconv.Itoa(int(info.Size())))
		return nil
	})
	if err != nil {
		t.Fatalf("list %s: %v", root, err)
	}
	return out
}

func jsonQuote(s string) string {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// TestBindLocalFolderWithoutPoolIsAnInfrastructureFailure keeps the adapter's own
// refusal honest: a missing connection is a wiring bug, and it must not arrive as a
// folder policy refusal — a client that was told "not allowed here" would go looking
// for a policy it never named.
func TestBindLocalFolderWithoutPoolIsAnInfrastructureFailure(t *testing.T) {
	err := func() error {
		defer func() {
			// The adapter panics on a nil pool the way every other method on it does
			// (it answers the caller's bug, not the caller's request); either an error
			// or a panic is acceptable here, and what is not acceptable is a
			// LocalFolderRefusal.
			_ = recover()
		}()
		_, err := (APIProjectStore{}).AddLocalFolder(context.Background(), api.Caller{}, "project",
			api.LocalFolderInput{Path: "/srv/app", ExecutionPolicy: "os_user", Local: true})
		return err
	}()
	var refusal *LocalFolderRefusal
	if errors.As(err, &refusal) {
		t.Errorf("a missing pool answered as a folder refusal (%s)", refusal.Code)
	}
}

// TestMigration00047LocalFolderPathRoundTrip is the folder-path index's own
// rollback: Up builds it and the database refuses a second folder row over one
// path; Down returns the schema to 00044's state, where the pair CHECK stands, the
// path rule is the store's guard alone, and the two writes that the index stopped
// both land. The last arm is the honest statement of what dropping an access path
// costs — the guard is still what protects a user from two bindings, and the index
// is what protects the guard from a race (ADR-0096 § 3's contract is the 409, and
// 409 survives the downgrade; only its atomicity does not).
//
// It also proves the guard's refusal sentence: a migration that arrived to stop a
// prototype's duplicate rows must tell the operator which project and which path,
// not die inside CREATE UNIQUE INDEX with a database complaint. That is what
// 00047's DO block is for, and this test is the only thing that runs it.
func TestMigration00047LocalFolderPathRoundTrip(t *testing.T) {
	ctx := testCtx(t)
	url := mustMigrate(t)
	db, err := openSQLDB(ctx, url)
	if err != nil {
		t.Fatalf("openSQLDB: %v", err)
	}
	fixture := lfFixture(t)
	proj, user := fixture.project, fixture.caller.UserID
	// Whatever the assertions decide, the schema ends migrated: a shared lab
	// database left at 46 would fail every other run in this package.
	t.Cleanup(func() {
		if err := Migrate(context.Background(), url); err != nil {
			t.Errorf("re-apply migrations: %v", err)
		}
		db.Close()
	})
	// …and the rows this test plants go FIRST. Cleanup is LIFO, so THIS registration
	// comes after the one above: the test takes the schema down to 46 with two
	// duplicate folder rows in it, and every assertion between there and the DELETE is
	// a t.Fatalf away of leaving the shared CI database at 46 holding duplicates — a
	// state on which 00047's own guard makes the re-migrate refuse forever, for this
	// run and for every worker's after it (finding 6). The rows go before the schema is
	// put back, whatever failed; the project is the fixture's own and every row of
	// this test's is named 00047-*.
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(),
			`DELETE FROM repositories WHERE project_id = $1::uuid AND name LIKE '00047-%'`,
			proj); err != nil {
			t.Errorf("clear this test's rows: %v", err)
		}
	})
	seed := func(name, url string) error {
		_, err := db.ExecContext(ctx, `
			INSERT INTO repositories (project_id, name, git_url, created_by, kind, local_vcs, execution_policy)
			VALUES ($1::uuid, $2, $3, $4::uuid, 'local_folder', 'none', 'os_user')`, proj, name, url, user)
		return err
	}
	indexed := func() bool {
		var n int
		if err := db.QueryRowContext(ctx, `
			SELECT count(*) FROM pg_indexes
			WHERE tablename = 'repositories' AND indexname = 'repositories_local_folder_path_key'`).Scan(&n); err != nil {
			t.Fatalf("look the index up: %v", err)
		}
		return n > 0
	}
	if !indexed() {
		t.Fatal("00047's index is not present at head, so this test would assert nothing")
	}

	if err := seed("00047-first", "file:///srv/00047-shared"); err != nil {
		t.Fatalf("seed the first folder row: %v", err)
	}
	code, constraint := localPgConstraint(t, seed("00047-second", "file:///srv/00047-shared"))
	if code != "23505" || constraint != "repositories_local_folder_path_key" {
		t.Errorf("duplicate folder path at head: code=%s constraint=%s, want 23505 on the new index", code, constraint)
	}

	// A git row over the same URL is refused by nothing: the partial arm is the
	// difference between this constraint and an M1 breaking change.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO repositories (project_id, name, git_url, created_by)
		VALUES ($1::uuid, '00047-git-same-url', 'file:///srv/00047-shared', $2::uuid)`, proj, user); err != nil {
		t.Errorf("a git row sharing a folder's URL was refused: %v — the index must stay partial to kind='local_folder'", err)
	}

	// The guard that makes 00047 Up refuse on a dirty database, run for real: two
	// folder rows over one path, inserted while the index is not there to stop them.
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("goose dialect: %v", err)
	}
	goose.SetBaseFS(migrationFS)
	if err := goose.DownToContext(ctx, db, migrationsDir, 46); err != nil {
		t.Fatalf("goose down to 46: %v", err)
	}
	if indexed() {
		t.Error("the index survived the Down step, which is supposed to be a reversal")
	}
	if _, err := db.ExecContext(ctx, `
		DELETE FROM repositories WHERE project_id = $1::uuid AND name IN ('00047-second','00047-git-same-url')`, proj); err != nil {
		t.Fatalf("clear the rows the index stopped: %v", err)
	}
	if err := seed("00047-second", "file:///srv/00047-shared"); err != nil {
		t.Errorf("with the index dropped the store's guard should be the only rule, and the raw insert failed: %v", err)
	}

	// 00047's Up now refuses to build over those rows, and says so in its own words:
	// the project, the folded path, the count, and the repository IDs — the ids are
	// the point of finding 5, because the operator's next statement is a DELETE and
	// `WHERE id = …` is the only sentence that can be written from them.
	err = goose.UpContext(ctx, db, migrationsDir)
	if err == nil {
		t.Fatal("00047 Up succeeded over duplicate folder rows; its guard is the point of it")
	}
	msg := err.Error()
	for _, want := range []string{"refuses the folder-path index", "00047-shared",
		"repository ids"} {
		if !strings.Contains(msg, want) {
			t.Errorf("Up failed with %q, want it to name %q", msg, want)
		}
	}
	// The ids it names are real rows of this database, and deleting exactly those is
	// the fix the sentence claims. Reading them back rather than pattern-matching a
	// uuid-shaped substring is what keeps the assertion honest if the aggregate ever
	// changes shape.
	var seededIDs []string
	idRows, err := db.QueryContext(ctx, `
		SELECT id::text FROM repositories
		WHERE project_id = $1::uuid AND kind = 'local_folder' AND name LIKE '00047-%'
		  AND git_url = 'file:///srv/00047-shared'
		ORDER BY id`, proj)
	if err != nil {
		t.Fatalf("read the duplicate rows' ids: %v", err)
	}
	for idRows.Next() {
		var one string
		if err := idRows.Scan(&one); err != nil {
			idRows.Close()
			t.Fatal(err)
		}
		seededIDs = append(seededIDs, one)
	}
	idRows.Close()
	if len(seededIDs) != 2 {
		t.Fatalf("%d duplicate rows to talk about, want the two this test planted", len(seededIDs))
	}
	for _, id := range seededIDs {
		if !strings.Contains(msg, id) {
			t.Errorf("the guard's sentence does not name repository id %s: %q", id, msg)
		}
	}

	// Clear the duplicate and the same Up is a normal migration.
	if _, err := db.ExecContext(ctx,
		`DELETE FROM repositories WHERE project_id = $1::uuid AND name = '00047-second'`, proj); err != nil {
		t.Fatalf("delete the duplicate binding: %v", err)
	}
	if err := goose.UpContext(ctx, db, migrationsDir); err != nil {
		t.Fatalf("re-apply 00047 over clean data: %v", err)
	}
	if !indexed() {
		t.Error("the index did not come back with the re-applied migration")
	}
	if code, constraint := localPgConstraint(t, seed("00047-third", "file:///srv/00047-shared")); code != "23505" ||
		constraint != "repositories_local_folder_path_key" {
		t.Errorf("after the round trip the constraint answers code=%s constraint=%s, want the index again",
			code, constraint)
	}
}
