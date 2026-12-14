package postgres

// ADR-0096 § 3 (L-D3) at the boundary the conversation path cannot see past: the
// claim's repositories read. L2-B4a put `kind = 'local_folder'` rows into
// `repositories` (migration 00044), and this read is what hands a project's
// repositories to the worker's workspace prepare — which does mirror clone, linked
// worktree and run ref, the ADR-0091 contract a `git_url` is written to satisfy. A
// folder row's `git_url` is a `file:///` path to a directory with someone's
// uncommitted work in it, and § 3.1 makes binding it in place a local-only
// exception to exactly that contract.
//
// So the read refuses, and the refusal is the whole point of this file: an
// unclaimed turn is honest about not running, and a turn that fails with a sentence
// naming the milestone is honest too. What would NOT be honest is either of the two
// ways to avoid the error — dropping the row from the list (a chat prepared against
// half the project it is scoped to), or letting it through (a clone of a folder the
// product promised never to clone, and then a capture path that commits into the
// user's checkout, which § 3.3 forbids in as many words).
//
// Seeded with raw SQL, the way turns_local_test.go seeds its claim fixture: the
// point is what this one SELECT does, so nothing in the setup may route through the
// store code under test.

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

// TestProjectReposRefusesABoundFolderIsAFailureNotASilentSkip: one folder row in the
// project, and the whole read refuses. The error names the repository, the milestone
// that changes the answer, and the ADR section that says why — a worker log line that
// says "no repositories" would send the next hour of debugging to the wrong file.
func TestProjectReposRefusesABoundFolderIsAFailureNotASilentSkip(t *testing.T) {
	ctx := testCtx(t)
	pool, err := Open(ctx, mustMigrate(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)
	projectID, ids := folderRepoFixture(t, ctx, pool, true)
	_ = ids

	st := &TurnStore{Pool: pool}
	repos, err := st.ProjectRepos(ctx, projectID)
	if err == nil {
		t.Fatalf("the claim's repos read handed back %d repositories over a bound folder: %+v", len(repos), repos)
	}
	for _, want := range []string{"bound-folder", "local folder", "L2-B4b", "ADR-0096"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
	if repos != nil {
		t.Error("a refused read returned repositories anyway: a caller must not be able to use a partial list")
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
