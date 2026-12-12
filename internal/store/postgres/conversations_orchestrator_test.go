package postgres

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestDecidePermissionAsOrchestrator pins ADR-0095 §§ 3 and 6 at the store:
// the repository's answer level decides in the same transaction as the
// answer; an orchestrator never answers in another project or for an
// orchestrator session; and an answer it gives records both the person it
// acted for and the orchestrator conversation.
func TestDecidePermissionAsOrchestrator(t *testing.T) {
	f := cnvSetup(t)
	ctx := f.ctx()

	var repoID string
	f.queryRow(t, `
		INSERT INTO repositories (project_id, name, git_url, default_branch, created_by)
		VALUES ($1::uuid, 'orch-repo', 'https://example.invalid/orch.git', 'main', $2::uuid)
		RETURNING id::text`, f.project, f.alice).into(t, &repoID)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = f.pool.Exec(bg, `UPDATE conversations SET repository_id = NULL WHERE repository_id = $1`, repoID)
		_, _ = f.pool.Exec(bg, `DELETE FROM repositories WHERE id = $1`, repoID)
	})

	orch := f.cnvCreate(t, f.alice, "Orchestrator", "")
	f.exec(t, `UPDATE conversations SET kind = 'orchestrator' WHERE id = $1::uuid`, orch.ID)
	f.exec(t, `UPDATE projects SET orchestrator_profile_id = $2::uuid WHERE id = $1::uuid`, f.project, orch.AgentProfileID)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `UPDATE projects SET orchestrator_profile_id = NULL WHERE id = $1::uuid`, f.project)
	})
	decider := OrchestratorDecider{ProjectID: f.project, ConversationID: orch.ID}

	// ask raises one prompt with the given kind and command on a fresh chat in
	// orch-repo, and returns the chat and the request.
	n := 0
	ask := func(kind, title string) (string, string) {
		n++
		chat := f.cnvCreate(t, f.alice, "worker", "go")
		f.exec(t, `UPDATE conversations SET repository_id = $2::uuid WHERE id = $1::uuid`, chat.ID, repoID)
		turn := f.mustActiveTurn(t, chat.ID)
		f.cnvClaim(t, turn, f.worker, time.Hour)
		req := f.cnvAskPermission(t, f.orgID, f.project, chat.ID, turn, "acp-orch-"+string(rune('a'+n)), time.Hour)
		f.exec(t, `UPDATE permission_requests SET tool_kind = $2, tool_title = $3 WHERE id = $1::uuid`, req, kind, title)
		return chat.ID, req
	}
	setLevel := func(level string) {
		f.exec(t, `UPDATE repositories SET orchestrator_answers = $2 WHERE id = $1::uuid`, repoID, level)
	}

	// off (the default): refused, prompt stays pending.
	chat, req := ask("execute", "go test ./...")
	if _, err := f.store.DecidePermissionAsOrchestrator(ctx, f.caller(f.alice), decider, chat, req, "allow_once"); !errors.Is(err, ErrOrchestratorAnswerRefused) {
		t.Fatalf("answer level off: err = %v, want ErrOrchestratorAnswerRefused", err)
	}
	var status string
	f.queryRow(t, `SELECT status FROM permission_requests WHERE id = $1::uuid`, req).into(t, &status)
	if status != "pending" {
		t.Errorf("refused prompt status = %q, want pending", status)
	}

	// routine: a test run is answered and attributed; a push is refused.
	setLevel("routine")
	p, err := f.store.DecidePermissionAsOrchestrator(ctx, f.caller(f.alice), decider, chat, req, "allow_once")
	if err != nil {
		t.Fatalf("routine go test: %v", err)
	}
	if p.DecidedByKind != "orchestrator" || p.DecidedBy != f.alice {
		t.Errorf("decision = kind %q by %q, want orchestrator by alice", p.DecidedByKind, p.DecidedBy)
	}
	var kind, by, byConv string
	f.queryRow(t, `SELECT decided_by_kind, decided_by::text, decided_by_conversation_id::text
		FROM permission_requests WHERE id = $1::uuid`, req).into(t, &kind, &by, &byConv)
	if kind != "orchestrator" || by != f.alice || byConv != orch.ID {
		t.Errorf("row = %s/%s/%s, want orchestrator/alice/%s", kind, by, byConv, orch.ID)
	}
	var payloadKind, payloadConv string
	f.queryRow(t, `SELECT payload->>'decided_by_kind', payload->>'decided_by_conversation_id'
		FROM domain_events WHERE type = 'conversation.permission.decided'
		  AND payload->>'permission_request_id' = $1`, req).into(t, &payloadKind, &payloadConv)
	if payloadKind != "orchestrator" || payloadConv != orch.ID {
		t.Errorf("event payload = %q/%q, want orchestrator/%s", payloadKind, payloadConv, orch.ID)
	}

	chat2, req2 := ask("execute", "git push -u origin HEAD")
	if _, err := f.store.DecidePermissionAsOrchestrator(ctx, f.caller(f.alice), decider, chat2, req2, "allow_once"); !errors.Is(err, ErrOrchestratorAnswerRefused) {
		t.Errorf("routine git push: err = %v, want ErrOrchestratorAnswerRefused", err)
	}

	// An "always" option is refused at every level: it would persist a rule
	// in the agent's configuration and end prompting for later commands.
	setLevel("all")
	chatA, reqA := ask("execute", "go test ./...")
	f.exec(t, `UPDATE permission_requests SET options = options || '[{"option_id":"allow-with-updates","label":"Yes, and don''t ask again","kind":"allow_always"}]'::jsonb WHERE id = $1::uuid`, reqA)
	if _, err := f.store.DecidePermissionAsOrchestrator(ctx, f.caller(f.alice), decider, chatA, reqA, "allow-with-updates"); !errors.Is(err, ErrOrchestratorAnswerRefused) {
		t.Errorf("allow_always: err = %v, want ErrOrchestratorAnswerRefused", err)
	}
	if _, err := f.store.DecidePermissionAsOrchestrator(ctx, f.caller(f.alice), decider, chatA, reqA, "reject_once"); err != nil {
		t.Errorf("reject_once: %v", err)
	}

	// Another member cannot drive alice's orchestrator (it acts with her
	// token): posting and taking control are forbidden.
	if _, err := f.store.PostMessage(ctx, f.caller(f.bob), orch.ID, "do something"); !errors.Is(err, ErrConversationForbidden) {
		t.Errorf("bob posts to alice's orchestrator: err = %v, want ErrConversationForbidden", err)
	}
	if _, err := f.store.TakeControl(ctx, f.caller(f.bob), orch.ID, orch.Control.Version); !errors.Is(err, ErrConversationForbidden) {
		t.Errorf("bob takes control of alice's orchestrator: err = %v, want ErrConversationForbidden", err)
	}

	// all: the push is answered.
	setLevel("all")
	if _, err := f.store.DecidePermissionAsOrchestrator(ctx, f.caller(f.alice), decider, chat2, req2, "allow_once"); err != nil {
		t.Errorf("all git push: %v", err)
	}

	// Another project's orchestrator: the chat does not exist for it.
	chat3, req3 := ask("read", "Read README.md")
	other := OrchestratorDecider{ProjectID: "01a00000-0000-7000-8000-000000000000", ConversationID: orch.ID}
	if _, err := f.store.DecidePermissionAsOrchestrator(ctx, f.caller(f.alice), other, chat3, req3, "allow_once"); !errors.Is(err, ErrConversationNotFound) {
		t.Errorf("other project's orchestrator: err = %v, want ErrConversationNotFound", err)
	}

	// With the orchestrator turned off, its answer is refused even where the
	// level would allow it.
	setLevel("routine")
	chatOff, reqOff := ask("execute", "go test ./...")
	f.exec(t, `UPDATE projects SET orchestrator_profile_id = NULL WHERE id = $1::uuid`, f.project)
	if _, err := f.store.DecidePermissionAsOrchestrator(ctx, f.caller(f.alice), decider, chatOff, reqOff, "allow_once"); !errors.Is(err, ErrOrchestratorAnswerRefused) {
		t.Errorf("orchestrator off: err = %v, want ErrOrchestratorAnswerRefused", err)
	}

	// A person's own answer still records kind user and no conversation.
	pu, err := f.store.DecidePermission(ctx, f.caller(f.alice), chat3, req3, "allow_once")
	if err != nil {
		t.Fatalf("person's answer: %v", err)
	}
	if pu.DecidedByKind != "user" {
		t.Errorf("person's answer kind = %q, want user", pu.DecidedByKind)
	}
}
