package postgres

import (
	"errors"
	"testing"
)

// TestOrchestratorSettingsWrites covers ADR-0095's two settings on real
// Postgres: the project orchestrator profile (set, read back with its name,
// cleared, another organization's profile refused) and the repository answer
// level (default off, set, refused outside the vocabulary).
func TestOrchestratorSettingsWrites(t *testing.T) {
	store, orgID := prjFixture(t)
	ctx := testCtx(t)
	a, _, otherOrg, _ := prjUsers(t, store, orgID)
	p := prjCreateProject(t, store, a, orgID, "Orch", "orch-settings")
	caller := Caller{UserID: a, OrganizationID: orgID}

	var profileID, foreignProfile string
	if err := store.Pool.QueryRow(ctx, `
		INSERT INTO agent_profiles (organization_id, name, launcher_id)
		VALUES ($1::uuid, 'Orch Pi', 'pi') RETURNING id::text`, orgID).Scan(&profileID); err != nil {
		t.Fatalf("insert profile: %v", err)
	}
	if err := store.Pool.QueryRow(ctx, `
		INSERT INTO agent_profiles (organization_id, name, launcher_id)
		VALUES ($1::uuid, 'Foreign Pi', 'pi') RETURNING id::text`, otherOrg).Scan(&foreignProfile); err != nil {
		t.Fatalf("insert foreign profile: %v", err)
	}

	got, err := store.SetProjectSettings(ctx, caller, p.ID, ProjectSettings{OrchestratorProfileSet: true, OrchestratorProfileID: &profileID}, p.Version)
	if err != nil {
		t.Fatalf("set orchestrator: %v", err)
	}
	if got.OrchestratorProfileID == nil || *got.OrchestratorProfileID != profileID || got.OrchestratorProfileName == nil || *got.OrchestratorProfileName != "Orch Pi" {
		t.Fatalf("after set: id=%v name=%v", got.OrchestratorProfileID, got.OrchestratorProfileName)
	}
	if got.DefaultAgentProfileID != nil {
		t.Fatalf("the default profile moved too: %v", *got.DefaultAgentProfileID)
	}
	if _, err := store.SetProjectSettings(ctx, caller, p.ID, ProjectSettings{OrchestratorProfileSet: true, OrchestratorProfileID: &foreignProfile}, got.Version); !errors.Is(err, ErrInvalidAgentProfile) {
		t.Fatalf("foreign profile: err=%v, want ErrInvalidAgentProfile", err)
	}
	cleared, err := store.SetProjectSettings(ctx, caller, p.ID, ProjectSettings{OrchestratorProfileSet: true}, got.Version)
	if err != nil || cleared.OrchestratorProfileID != nil || cleared.OrchestratorProfileName != nil {
		t.Fatalf("clear: err=%v id=%v", err, cleared.OrchestratorProfileID)
	}

	repo, err := store.AddRepository(ctx, caller, p.ID, "backend", "https://github.com/example/backend.git", "main", "")
	if err != nil {
		t.Fatalf("AddRepository: %v", err)
	}
	if repo.OrchestratorAnswers != "off" {
		t.Fatalf("new repository answers = %q, want off", repo.OrchestratorAnswers)
	}
	routine := "routine"
	patched, err := store.PatchRepository(ctx, caller, p.ID, repo.ID, RepositoryPatch{OrchestratorAnswers: &routine})
	if err != nil || patched.OrchestratorAnswers != "routine" || patched.EnvironmentOverride != "auto" {
		t.Fatalf("patch routine: err=%v repo=%+v", err, patched)
	}
	list, err := store.ListRepositories(ctx, caller, p.ID)
	if err != nil || len(list) != 1 || list[0].OrchestratorAnswers != "routine" {
		t.Fatalf("list after patch: err=%v %+v", err, list)
	}
	bad := "sometimes"
	if _, err := store.PatchRepository(ctx, caller, p.ID, repo.ID, RepositoryPatch{OrchestratorAnswers: &bad}); !errors.Is(err, ErrRepositoryOrchestratorAnswersInvalid) {
		t.Fatalf("bad level: err=%v", err)
	}
}
