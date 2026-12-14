package postgres

// ADR-0096 § 3 (L-D3) at the two reads the conversation path is built on. L2-B4a put
// `kind = 'local_folder'` rows into `repositories` (migration 00044) and refused every
// arm that met one; L2-B4b runs a folder in place, so the two reads now owe the worker
// different things:
//
//   * ProjectRepos answers with the project's `git` rows only. A folder row handed to
//     workspace preparation would be mirror-cloned from a `file:///` URL — the copy
//     § 3.1 exists to forbid — and a folder row dropped without a word would be the
//     transcript running against part of the project (§ 3.5, and ADR-0067's subject).
//     The second wrong answer is closed one level up: ClaimTurn carries the project's
//     folder COUNT with the lease, and the turn loop refuses a whole-project turn in a
//     project that binds folders. This read's contract is therefore "the git rows, and
//     no lie about the rest", and the tests below are of exactly that.
//   * ClaimTurn carries the bound folder's real path and recorded version control, read
//     in the same statement as everything else the claim asserts. The loop's workspace
//     arm is decided from those fields alone; a second read would let a row that moved
//     after the lease change where a promised-to-be-in-place turn ran.
//
// Seeded with raw SQL, the way turns_local_test.go seeds its claim fixture: the point
// is what these two SELECTs do, so nothing in the setup may route through the store
// code under test.

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// folderRepoFixture seeds a project, a user, one ordinary git repository and — in
// `keep` — one bound local folder beside the pair its CHECK demands (a folder row
// carries its recorded policy opt-in and its local VCS answer, which is the whole
// reason a migration is not allowed to delete one).
func folderRepoFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, keep bool,
) (projectID string, ids []string) {
	t.Helper()
	token := migFixtureToken(t)
	var orgID, userID string
	if err := pool.QueryRow(ctx, "SELECT id FROM organizations WHERE slug = 'default'").Scan(&orgID); err != nil {
		t.Fatalf("seed org lookup: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (organization_id, display_name)
		VALUES ($1, 'l2b3-folder-user-' || $2) RETURNING id`, orgID, token).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO projects (organization_id, slug, name, created_by)
		VALUES ($1, 'l2b3-folder-' || $2, 'L2-B3 folder claim read', $3) RETURNING id`,
		orgID, token, userID).Scan(&projectID); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	insert := func(name, gitURL, kind, localVCS, policy string) string {
		var id string
		var err error
		if kind == "local_folder" {
			err = pool.QueryRow(ctx, `
				INSERT INTO repositories (project_id, name, git_url, default_branch, created_by, kind, local_vcs, execution_policy)
				VALUES ($1, $2, $3, 'main', $4::uuid, 'local_folder', $5, $6) RETURNING id`,
				projectID, name, gitURL, userID, localVCS, policy).Scan(&id)
		} else {
			err = pool.QueryRow(ctx, `
				INSERT INTO repositories (project_id, name, git_url, default_branch, created_by, kind)
				VALUES ($1, $2, $3, 'main', $4::uuid, 'git') RETURNING id`,
				projectID, name, gitURL, userID).Scan(&id)
		}
		if err != nil {
			t.Fatalf("insert repository %s: %v", name, err)
		}
		return id
	}
	ids = append(ids, insert("git-repo", "https://example.invalid/folder-proof.git", "git", "", ""))
	if keep {
		// The path is a real-shaped absolute directory; nothing touches it, because
		// the read under test must refuse before any clone is attempted.
		ids = append(ids, insert("bound-folder", "file:///home/ada/dev/notes",
			"local_folder", "git", "os_user"))
	}
	t.Cleanup(func() {
		bg := context.Background()
		if _, err := pool.Exec(bg, "DELETE FROM repositories WHERE project_id = $1", projectID); err != nil {
			t.Errorf("cleanup repositories: %v", err)
		}
		if _, err := pool.Exec(bg, "DELETE FROM projects WHERE id = $1", projectID); err != nil {
			t.Errorf("cleanup project: %v", err)
		}
		if _, err := pool.Exec(bg, "DELETE FROM users WHERE id = $1", userID); err != nil {
			t.Errorf("cleanup user: %v", err)
		}
	})
	return projectID, ids
}

// TestProjectReposAnswersWithGitRowsOnly is the skip made observable: one folder row
// beside the git row, and the read returns the git row alone — no error, because a
// folder is a repository this project has and the turn may still bind to it and run in
// place. The honesty that replaces the refusal is ClaimTurn's count, tested below: a
// folder cannot be *lost* from a project's scope because the claim says how many the
// project has, and the loop refuses the arm that would have to pretend otherwise.
func TestProjectReposAnswersWithGitRowsOnly(t *testing.T) {
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)
	projectID, ids := folderRepoFixture(t, ctx, pool, true)

	st := &TurnStore{Pool: pool}
	repos, err := st.ProjectRepos(ctx, projectID)
	if err != nil {
		t.Fatalf("a project that binds a folder is not a failure: %v", err)
	}
	if len(repos) != 1 {
		t.Fatalf("repos = %d, want the fixture's one git row over a bound folder: %+v", len(repos), repos)
	}
	if repos[0].ID != ids[0] || repos[0].Name != "git-repo" {
		t.Errorf("repos[0] = %+v, want the seeded git row %s/git-repo", repos[0], ids[0])
	}
	for _, r := range repos {
		// The row's own shape is the check: a folder is stored as a `file:///` URL,
		// and a git row handed to preparation with that in its URL would be cloned
		// from the operator's disk (ADR-0096 § 3.1).
		if strings.HasPrefix(r.GitURL, "file://") {
			t.Errorf("a folder row reached the git list: %+v — workspace preparation would clone it", r)
		}
	}
}

// TestClaimReadCarriesTheBoundFolderWithPathAndVCS is ADR-0096 § 3's claim contract:
// the turn that runs in place is told where, by the same read that gave it the lease.
// The path arrives as a directory and not as the row's `file:///` URL, because the
// worker's arm needs a cwd, and the version-control answer arrives because § 3.4's
// "no checkpoint, no rollback" line must be the row's word rather than a probe of the
// directory.
func TestClaimReadCarriesTheBoundFolderWithPathAndVCS(t *testing.T) {
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)
	projectID, userID, osUserProf, _, _ := localClaimFixture(t, ctx, pool)
	st := &TurnStore{Pool: pool}
	local := localClaimWorker(t, ctx, pool, "folder-claim", true)

	// The pair ADR-0096 § 3 admits: a folder row (with the `os_user` policy column its
	// CHECK demands) and a conversation bound to it, running an `os_user` profile.
	var folderID, folderID2 string
	if err := pool.QueryRow(ctx, `
		INSERT INTO repositories (project_id, name, git_url, default_branch, created_by,
		                          kind, local_vcs, execution_policy)
		VALUES ($1, 'l2b4b-app', 'file:///home/ada/dev/app', '', $2::uuid,
		        'local_folder', 'git', 'os_user') RETURNING id`, projectID, userID).
		Scan(&folderID); err != nil {
		t.Fatalf("seed folder repository: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO repositories (project_id, name, git_url, default_branch, created_by,
		                          kind, local_vcs, execution_policy)
		VALUES ($1, 'l2b4b-plain', 'file:///home/ada/notes', '', $2::uuid,
		        'local_folder', 'none', 'os_user') RETURNING id`, projectID, userID).
		Scan(&folderID2); err != nil {
		t.Fatalf("seed the second folder repository: %v", err)
	}
	// Registered after the fixture's own cleanup so it runs first (t.Cleanup is LIFO):
	// a conversation's binding references the row, so the repositories cannot go before
	// the chats that name them, and the project cannot go before either.
	t.Cleanup(func() {
		bg := context.Background()
		for _, q := range []string{
			"DELETE FROM conversation_turns WHERE conversation_id IN (SELECT id FROM conversations WHERE project_id = $1)",
			"DELETE FROM conversations WHERE project_id = $1",
		} {
			if _, err := pool.Exec(bg, q, projectID); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
			}
		}
		if _, err := pool.Exec(bg, "DELETE FROM repositories WHERE project_id = $1", projectID); err != nil {
			t.Errorf("cleanup repositories: %v", err)
		}
	})

	for _, tc := range []struct{ name, repoID, path, vcs string }{
		{"a git folder", folderID, "/home/ada/dev/app", "git"},
		{"a plain folder", folderID2, "/home/ada/notes", "none"},
	} {
		var conv string
		if err := pool.QueryRow(ctx, `
			INSERT INTO conversations (project_id, agent_profile_id, title, created_by, repository_id)
			VALUES ($1, $2, 'l2b4b claim ' || $3, $4::uuid, $5::uuid) RETURNING id`,
			projectID, osUserProf, tc.name, userID, tc.repoID).Scan(&conv); err != nil {
			t.Fatalf("%s: bind a chat to the folder: %v", tc.name, err)
		}
		var turn string
		if err := pool.QueryRow(ctx, `
			INSERT INTO conversation_turns (conversation_id, prompt, submitted_by)
			VALUES ($1, 'run in place', $2) RETURNING id`, conv, userID).Scan(&turn); err != nil {
			t.Fatalf("%s: queue the turn: %v", tc.name, err)
		}
		c, ok, err := st.ClaimTurn(ctx, local)
		if err != nil || !ok {
			t.Fatalf("%s: ClaimTurn: ok=%v err=%v", tc.name, ok, err)
		}
		if c.TurnID != turn {
			t.Fatalf("%s: claimed %s, want %s", tc.name, c.TurnID, turn)
		}
		if c.LocalFolderPath != tc.path {
			t.Errorf("%s: LocalFolderPath = %q, want the row's path %q (no file:// URL: the worker's contract is a directory)",
				tc.name, c.LocalFolderPath, tc.path)
		}
		if c.LocalVCS != tc.vcs {
			t.Errorf("%s: LocalVCS = %q, want %q", tc.name, c.LocalVCS, tc.vcs)
		}
		// The project's folder count rides the same read, which is what lets a
		// whole-project turn refuse instead of preparing half a scope.
		if c.ProjectFolderCount != 2 {
			t.Errorf("%s: ProjectFolderCount = %d, want 2", tc.name, c.ProjectFolderCount)
		}
		if c.RepositoryID != tc.repoID {
			t.Errorf("%s: RepositoryID = %q, want %q", tc.name, c.RepositoryID, tc.repoID)
		}
		if c.PermissionMode != "os_user" || !c.WorkerLocal {
			t.Errorf("%s: the claim lost the pair the folder arm needs: mode %q local %v",
				tc.name, c.PermissionMode, c.WorkerLocal)
		}
	}
}

// TestClaimReadLeavesAGitTurnWithoutFolderFacts is the same read's cost: a chat bound
// to a git repository in a project that also holds folders gets no path to run in, and
// the ordinary arm is unchanged. The count still travels, because that is the fact that
// keeps an UNBOUND turn honest in the same project.
func TestClaimReadLeavesAGitTurnWithoutFolderFacts(t *testing.T) {
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)
	projectID, userID, _, gitProf, _ := localClaimFixture(t, ctx, pool)
	st := &TurnStore{Pool: pool}
	shared := localClaimWorker(t, ctx, pool, "folder-git", false)
	if _, err := pool.Exec(ctx, `
		INSERT INTO repositories (project_id, name, git_url, default_branch, created_by,
		                          kind, local_vcs, execution_policy)
		VALUES ($1, 'l2b4b-also', 'file:///home/ada/other', '', $2::uuid,
		        'local_folder', 'none', 'os_user')`, projectID, userID); err != nil {
		t.Fatalf("seed a folder row in the git turn's project: %v", err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(),
			"DELETE FROM repositories WHERE project_id = $1", projectID); err != nil {
			t.Errorf("cleanup repositories: %v", err)
		}
	})

	turn := localClaimQueuedTurn(t, ctx, pool, projectID, userID, gitProf, "an unbound chat")
	c, ok, err := st.ClaimTurn(ctx, shared)
	if err != nil || !ok {
		t.Fatalf("ClaimTurn: ok=%v err=%v", ok, err)
	}
	if c.TurnID != turn {
		t.Fatalf("claimed %s, want %s", c.TurnID, turn)
	}
	if c.LocalFolderPath != "" || c.LocalVCS != "" {
		t.Errorf("a chat bound to nothing arrived with folder facts: path=%q vcs=%q",
			c.LocalFolderPath, c.LocalVCS)
	}
	if c.ProjectFolderCount != 1 {
		t.Errorf("ProjectFolderCount = %d, want the project's one folder row: an unbound turn "+
			"in this project must refuse, and the count is how the loop knows to", c.ProjectFolderCount)
	}
	if c.WorkerLocal {
		t.Error("a shared worker claimed the turn as local: the detail read re-read the fact it refused on")
	}
}

// TestProjectReposStillReadsAGitOnlyProject is the refusal's cost, and the reason it
// is a refusal rather than a filter: every team project, and every local project with
// no folder bound, reads exactly as it did before this check existed — same rows, same
// order, same fields, with `kind` consumed by the guard rather than added to the
// worker's own Repo shape (the worker has one repository kind to prepare, and reading
// a second kind would make it a promise rather than a refusal).
func TestProjectReposStillReadsAGitOnlyProject(t *testing.T) {
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)
	projectID, ids := folderRepoFixture(t, ctx, pool, false)

	st := &TurnStore{Pool: pool}
	repos, err := st.ProjectRepos(ctx, projectID)
	if err != nil {
		t.Fatalf("ProjectRepos (git only): %v", err)
	}
	if len(repos) != 1 {
		t.Fatalf("repos = %d, want the fixture's one git repository", len(repos))
	}
	if repos[0].ID != ids[0] || repos[0].Name != "git-repo" {
		t.Errorf("repos[0] = %+v, want the seeded git row %s/git-repo", repos[0], ids[0])
	}
	if repos[0].GitURL == "" || repos[0].DefaultBranch != "main" {
		t.Errorf("the read lost its ordinary fields: %+v", repos[0])
	}
}

// TestClaimTurnRefusesAFolderRowWhosePathCannotBeRead is L2-B4b finding 9: the claim is
// the arm's whole authority about where a turn runs, and the decoding from the row's
// `file://` URL to a path is lossy in exactly one direction — a `local_folder` row whose
// `git_url` is not a `file://` URL decodes to "no folder", which is the shape of an
// ordinary git chat. The turn would then be prepared as a workspace of the project's git
// repositories, and the chat whose binding is a directory would be answered beside a
// checkout of everything except it. No CHECK in the schema pins the URL's shape (00044
// pins the policy pair and 00047 pins uniqueness over the path, which is a different
// question), so the row is reachable by a restore or a hand-edit, and the claim refuses
// it rather than guessing.
func TestClaimTurnRefusesAFolderRowWhosePathCannotBeRead(t *testing.T) {
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)
	projectID, userID, osUserProf, _, _ := localClaimFixture(t, ctx, pool)
	local := localClaimWorker(t, ctx, pool, "folder-unreadable", true)
	st := &TurnStore{Pool: pool}

	var folderID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO repositories (project_id, name, git_url, default_branch, created_by,
		                          kind, local_vcs, execution_policy)
		VALUES ($1, 'l2b4b-no-prefix', '/home/ada/dev/app', '', $2::uuid,
		        'local_folder', 'git', 'os_user') RETURNING id`, projectID, userID).
		Scan(&folderID); err != nil {
		t.Fatalf("seed a folder row whose git_url is a bare path: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		if _, err := pool.Exec(bg, `UPDATE conversations SET repository_id = NULL WHERE repository_id = $1::uuid`, folderID); err != nil {
			t.Errorf("unbind conversations from the folder row: %v", err)
		}
		if _, err := pool.Exec(bg, `DELETE FROM repositories WHERE id = $1`, folderID); err != nil {
			t.Errorf("cleanup the folder row: %v", err)
		}
	})

	var conv string
	if err := pool.QueryRow(ctx, `
		INSERT INTO conversations (project_id, agent_profile_id, title, created_by, repository_id)
		VALUES ($1, $2, 'l2b4b unreadable folder', $3::uuid, $4::uuid) RETURNING id`,
		projectID, osUserProf, userID, folderID).Scan(&conv); err != nil {
		t.Fatalf("bind a chat to the row: %v", err)
	}
	var turn string
	if err := pool.QueryRow(ctx, `
		INSERT INTO conversation_turns (conversation_id, prompt, submitted_by)
		VALUES ($1, 'run in place', $2) RETURNING id`, conv, userID).Scan(&turn); err != nil {
		t.Fatalf("queue the turn: %v", err)
	}

	_, ok, err := st.ClaimTurn(ctx, local)
	if err == nil {
		t.Fatal("a folder row with an undecodable path was claimed as a turn at all")
	}
	if ok {
		t.Error("ClaimTurn reported a successful claim alongside its error")
	}
	if !strings.Contains(err.Error(), "local folder") || !strings.Contains(err.Error(), folderID) {
		t.Errorf("the error does not name the row or what is wrong with it: %v", err)
	}
	// What the refusal must NOT do is deliver the claim. The lease the claim statement
	// took is left to expire — the same shape every detail-read failure this function can
	// answer with has, and the reconciler marks it `interrupted` and never a success
	// (internal/store/postgres/reconciler.go, proved by
	// TestReconcilerNeverInventsASuccessfulTurn). Repairing the row is the operator's
	// arm; running the turn somewhere else is nobody's.
	var status, workerID string
	if err := pool.QueryRow(ctx, `SELECT status, COALESCE(worker_id::text, '') FROM conversation_turns WHERE id = $1`, turn).
		Scan(&status, &workerID); err != nil {
		t.Fatalf("read the turn back: %v", err)
	}
	if status == "completed" || status == "running" {
		t.Errorf("turn after the refused claim: status=%s, want a turn that never ran", status)
	}
	if status != "leased" {
		t.Fatalf("turn status = %s, want the lease the claim statement took before its detail read failed", status)
	}
	// A second claim answers nothing: the row is leased, and trnClaimSQL hands out
	// `queued` turns only. That is the difference between this refusal and a turn that
	// was quietly answered somewhere else — the lease expires, the reconciler marks the
	// turn interrupted, and the operator's prompt is still the prompt they wrote.
	if c, ok, err := st.ClaimTurn(ctx, local); err != nil || ok || c.TurnID != "" {
		t.Errorf("second claim: ok=%v id=%q err=%v, want nothing left to claim", ok, c.TurnID, err)
	}
}
