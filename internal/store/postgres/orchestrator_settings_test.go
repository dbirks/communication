package postgres

import (
	"errors"
	"testing"

	"github.com/dbirks/communication/internal/events"
)

// prjTypedEvents reads the journal rows of one event type for one project
// oldest first, past the journal's readable horizon — the same read
// prjDefaultEvents does for project.default_agent.changed, generalized to the
// ADR-0095 audit types.
func prjTypedEvents(t *testing.T, store *ProjectStore, projectID, typ string) []events.Envelope {
	t.Helper()
	waitJournalReadable(t, store.Pool, "e.project_id = $1::uuid AND e.type = $2",
		projectID, typ)
	page, err := store.EventsAfter(journalCtx(t), projectID, 0, 0)
	if err != nil {
		t.Fatalf("EventsAfter: %v", err)
	}
	out := make([]events.Envelope, 0, len(page))
	for _, e := range page {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

// TestOrchestratorSettingsWrites covers ADR-0095's two settings on real
// Postgres: the project orchestrator profile (set, read back with its name,
// cleared, another organization's profile refused) and the repository answer
// level (default off, set, refused outside the vocabulary). It also pins the
// ADR-0095 audit rows: project.orchestrator.changed and
// repository.orchestrator_answers.changed are appended exactly once per move
// that actually changes the value, with the old and the new value in the
// payload, and a body that names the value the row already has appends none.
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

	// The move is journaled exactly once, human-acted, naming the previous
	// (absent → JSON null) and the new profile plus the actor.
	orchEvents := prjTypedEvents(t, store, p.ID, events.TypeProjectOrchestratorChanged)
	if len(orchEvents) != 1 {
		t.Fatalf("orchestrator journal rows after set = %d, want 1", len(orchEvents))
	}
	row := orchEvents[0]
	if row.Actor.Kind != "human" || row.Actor.ID != a {
		t.Errorf("event actor = %+v, want the maintainer as a human", row.Actor)
	}
	payload := prjPayloadMap(t, row.Payload)
	if payload["project_id"] != p.ID {
		t.Errorf("payload project_id = %v, want %s", payload["project_id"], p.ID)
	}
	if payload["orchestrator_profile_id"] != profileID {
		t.Errorf("payload new id = %v, want %s", payload["orchestrator_profile_id"], profileID)
	}
	if prev, ok := payload["previous_orchestrator_profile_id"]; !ok || prev != nil {
		t.Errorf("payload previous id = %v (present=%v), want an explicit JSON null", prev, ok)
	}
	if payload["actor_user_id"] != a {
		t.Errorf("payload actor_user_id = %v, want %s", payload["actor_user_id"], a)
	}

	// Naming the profile the project already has moves nothing and appends
	// nothing — the audit row exists for grants, not for no-ops.
	same, err := store.SetProjectSettings(ctx, caller, p.ID, ProjectSettings{OrchestratorProfileSet: true, OrchestratorProfileID: &profileID}, got.Version)
	if err != nil {
		t.Fatalf("re-set same orchestrator: %v", err)
	}
	if again := prjTypedEvents(t, store, p.ID, events.TypeProjectOrchestratorChanged); len(again) != 1 {
		t.Fatalf("orchestrator journal rows after an unchanged move = %d, want still 1", len(again))
	}

	if _, err := store.SetProjectSettings(ctx, caller, p.ID, ProjectSettings{OrchestratorProfileSet: true, OrchestratorProfileID: &foreignProfile}, same.Version); !errors.Is(err, ErrInvalidAgentProfile) {
		t.Fatalf("foreign profile: err=%v, want ErrInvalidAgentProfile", err)
	}
	cleared, err := store.SetProjectSettings(ctx, caller, p.ID, ProjectSettings{OrchestratorProfileSet: true}, same.Version)
	if err != nil || cleared.OrchestratorProfileID != nil || cleared.OrchestratorProfileName != nil {
		t.Fatalf("clear: err=%v id=%v", err, cleared.OrchestratorProfileID)
	}

	// The clear is the second journal row: previous names the profile that
	// was, the new value is an explicit JSON null.
	orchEvents = prjTypedEvents(t, store, p.ID, events.TypeProjectOrchestratorChanged)
	if len(orchEvents) != 2 {
		t.Fatalf("orchestrator journal rows after clear = %d, want 2", len(orchEvents))
	}
	payload = prjPayloadMap(t, orchEvents[1].Payload)
	if prev := prjStringOr(payload["previous_orchestrator_profile_id"]); prev != profileID {
		t.Errorf("payload previous id = %v, want %s", prev, profileID)
	}
	if next, ok := payload["orchestrator_profile_id"]; !ok || next != nil {
		t.Errorf("payload new id = %v (present=%v), want an explicit JSON null", next, ok)
	}
	if payload["actor_user_id"] != a {
		t.Errorf("payload actor_user_id = %v, want %s", payload["actor_user_id"], a)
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

	// The level move is journaled once, naming repository, old and new level
	// and the actor.
	ansEvents := prjTypedEvents(t, store, p.ID, events.TypeRepositoryOrchestratorAnswersChanged)
	if len(ansEvents) != 1 {
		t.Fatalf("answer-level journal rows after patch = %d, want 1", len(ansEvents))
	}
	if ansEvents[0].Actor.Kind != "human" || ansEvents[0].Actor.ID != a {
		t.Errorf("event actor = %+v, want the maintainer as a human", ansEvents[0].Actor)
	}
	payload = prjPayloadMap(t, ansEvents[0].Payload)
	if payload["project_id"] != p.ID {
		t.Errorf("payload project_id = %v, want %s", payload["project_id"], p.ID)
	}
	if payload["repository_id"] != repo.ID {
		t.Errorf("payload repository_id = %v, want %s", payload["repository_id"], repo.ID)
	}
	if payload["repository_name"] != "backend" {
		t.Errorf("payload repository_name = %v, want backend", payload["repository_name"])
	}
	if payload["previous"] != "off" {
		t.Errorf("payload previous = %v, want off", payload["previous"])
	}
	if payload["orchestrator_answers"] != "routine" {
		t.Errorf("payload orchestrator_answers = %v, want routine", payload["orchestrator_answers"])
	}
	if payload["actor_user_id"] != a {
		t.Errorf("payload actor_user_id = %v, want %s", payload["actor_user_id"], a)
	}

	list, err := store.ListRepositories(ctx, caller, p.ID)
	if err != nil || len(list) != 1 || list[0].OrchestratorAnswers != "routine" {
		t.Fatalf("list after patch: err=%v %+v", err, list)
	}

	// Naming the level the repository already has appends no second row.
	again, err := store.PatchRepository(ctx, caller, p.ID, repo.ID, RepositoryPatch{OrchestratorAnswers: &routine})
	if err != nil || again.OrchestratorAnswers != "routine" {
		t.Fatalf("re-patch same level: err=%v repo=%+v", err, again)
	}
	if againEvents := prjTypedEvents(t, store, p.ID, events.TypeRepositoryOrchestratorAnswersChanged); len(againEvents) != 1 {
		t.Fatalf("answer-level journal rows after an unchanged patch = %d, want still 1", len(againEvents))
	}

	// routine → all is the second row: previous names routine, the new level
	// is all.
	all := "all"
	if _, err := store.PatchRepository(ctx, caller, p.ID, repo.ID, RepositoryPatch{OrchestratorAnswers: &all}); err != nil {
		t.Fatalf("patch all: %v", err)
	}
	ansEvents = prjTypedEvents(t, store, p.ID, events.TypeRepositoryOrchestratorAnswersChanged)
	if len(ansEvents) != 2 {
		t.Fatalf("answer-level journal rows after all = %d, want 2", len(ansEvents))
	}
	payload = prjPayloadMap(t, ansEvents[1].Payload)
	if payload["previous"] != "routine" {
		t.Errorf("payload previous = %v, want routine", payload["previous"])
	}
	if payload["orchestrator_answers"] != "all" {
		t.Errorf("payload orchestrator_answers = %v, want all", payload["orchestrator_answers"])
	}

	bad := "sometimes"
	if _, err := store.PatchRepository(ctx, caller, p.ID, repo.ID, RepositoryPatch{OrchestratorAnswers: &bad}); !errors.Is(err, ErrRepositoryOrchestratorAnswersInvalid) {
		t.Fatalf("bad level: err=%v", err)
	}
}
