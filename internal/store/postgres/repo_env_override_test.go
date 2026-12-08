package postgres

// ADR-0093 point 1 store tests: the repository's environment override — the
// 'auto' default on rows that never had one, the one-write PATCH that moves
// it beside the ADR-0061 credential, the journal row that names the old and
// the new value, and the closed-vocabulary refusal. Real PostgreSQL
// throughout, like the credential tests beside it.

import (
	"errors"
	"testing"

	"github.com/dbirks/communication/internal/events"
)

// envOverridePatch is the override-only form of the repository patch: one
// named field, the credential not named (nil).
func envOverridePatch(v string) RepositoryPatch {
	return RepositoryPatch{EnvironmentOverride: &v}
}

// prjOverrideEvents is the project's repository.environment_override.changed
// rows, in journal order (the same read TestProjectDefaultAgentSetClearAnd
// Journal uses, filtered to this type).
func prjOverrideEvents(t *testing.T, store *ProjectStore, projectID string) []events.Envelope {
	t.Helper()
	waitJournalReadable(t, store.Pool, "e.project_id = $1::uuid AND e.type = $2",
		projectID, events.TypeRepositoryEnvironmentOverrideChanged)
	page, err := store.EventsAfter(journalCtx(t), projectID, 0, 0)
	if err != nil {
		t.Fatalf("EventsAfter: %v", err)
	}
	out := make([]events.Envelope, 0, len(page))
	for _, e := range page {
		if e.Type == events.TypeRepositoryEnvironmentOverrideChanged {
			out = append(out, e)
		}
	}
	return out
}

func TestRepositoryEnvironmentOverrideSetClearAndJournal(t *testing.T) {
	store, orgID := prjFixture(t)
	ctx := testCtx(t)
	a, _, _, _ := prjUsers(t, store, orgID)
	p := prjCreateProject(t, store, a, orgID, "Widgets", "widgets-env-override")
	caller := Caller{UserID: a, OrganizationID: orgID}

	repo, err := store.AddRepository(ctx, caller, p.ID, "backend", "https://github.com/example/backend.git", "main", "")
	if err != nil {
		t.Fatalf("AddRepository: %v", err)
	}
	// The add bumped the project's token once; the patch below must bump it
	// exactly once more.
	before, err := store.GetProject(ctx, caller, p.ID)
	if err != nil {
		t.Fatalf("GetProject before the patch: %v", err)
	}
	// The migration-00037 default: a row that never had an override reads
	// 'auto' — detection, the behavior it already had.
	if repo.EnvironmentOverride != "auto" {
		t.Fatalf("new repository override = %q, want auto", repo.EnvironmentOverride)
	}
	repos, err := store.ListRepositories(ctx, caller, p.ID)
	if err != nil {
		t.Fatalf("ListRepositories: %v", err)
	}
	if len(repos) != 1 || repos[0].EnvironmentOverride != "auto" {
		t.Fatalf("list read = %+v, want one repository at auto", repos)
	}

	// The override alone: a set/read round trip, the credential untouched,
	// one project version bump, one journal row with from and to.
	got, err := store.PatchRepository(ctx, caller, p.ID, repo.ID, envOverridePatch("mise"))
	if err != nil {
		t.Fatalf("PatchRepository mise: %v", err)
	}
	if got.EnvironmentOverride != "mise" {
		t.Errorf("override = %q, want mise", got.EnvironmentOverride)
	}
	if got.CredentialSecretID != "" {
		t.Errorf("credential = %q, want untouched (none)", got.CredentialSecretID)
	}
	p2, err := store.GetProject(ctx, caller, p.ID)
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	if p2.Version != before.Version+1 {
		t.Errorf("project version = %d, want %d (one bump for one write)", p2.Version, before.Version+1)
	}
	rows := prjOverrideEvents(t, store, p.ID)
	if len(rows) != 1 {
		t.Fatalf("override journal rows = %d, want 1", len(rows))
	}
	if rows[0].Actor.Kind != "human" || rows[0].Actor.ID != a {
		t.Errorf("event actor = %+v, want the maintainer as a human", rows[0].Actor)
	}
	payload := prjPayloadMap(t, rows[0].Payload)
	if payload["project_id"] != p.ID || payload["repository_id"] != repo.ID {
		t.Errorf("payload ids = %v, want %s / %s", payload, p.ID, repo.ID)
	}
	if payload["from"] != "auto" || payload["to"] != "mise" {
		t.Errorf("payload from/to = %v/%v, want auto/mise", payload["from"], payload["to"])
	}

	// The second move journals what it used to be, not the migration default.
	got, err = store.PatchRepository(ctx, caller, p.ID, repo.ID, envOverridePatch("none"))
	if err != nil {
		t.Fatalf("PatchRepository none: %v", err)
	}
	if got.EnvironmentOverride != "none" {
		t.Errorf("override = %q, want none", got.EnvironmentOverride)
	}
	rows = prjOverrideEvents(t, store, p.ID)
	if len(rows) != 2 {
		t.Fatalf("override journal rows = %d, want 2", len(rows))
	}
	payload = prjPayloadMap(t, rows[1].Payload)
	if payload["from"] != "mise" || payload["to"] != "none" {
		t.Errorf("second row from/to = %v/%v, want mise/none", payload["from"], payload["to"])
	}

	// A patch naming nothing is a refusal, not an empty write.
	if _, err := store.PatchRepository(ctx, caller, p.ID, repo.ID, RepositoryPatch{}); err == nil {
		t.Error("patch naming no setting: err = nil, want a refusal")
	}

	// A word outside the vocabulary is the typed refusal, and the row keeps
	// the last accepted value.
	if _, err := store.PatchRepository(ctx, caller, p.ID, repo.ID, envOverridePatch("asdf")); !errors.Is(err, ErrRepositoryEnvironmentInvalid) {
		t.Errorf("invalid override: err = %v, want ErrRepositoryEnvironmentInvalid", err)
	}
	back, err := store.ListRepositories(ctx, caller, p.ID)
	if err != nil {
		t.Fatalf("ListRepositories after the refusal: %v", err)
	}
	if len(back) != 1 || back[0].EnvironmentOverride != "none" {
		t.Errorf("override after the refused write = %+v, want none", back)
	}
}
