package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dbirks/communication/internal/api"
	"github.com/dbirks/communication/internal/authz"
	"github.com/jackc/pgx/v5"
)

// APIOrchestratorSessionStore is the api.OrchestratorSessionStore over the
// conversation store (ADR-0095). Every read is limited to projects the caller
// belongs to (or any project for an organization admin, which an orchestrator
// principal never is).
type APIOrchestratorSessionStore struct {
	S *CnvStore
}

var _ api.OrchestratorSessionStore = APIOrchestratorSessionStore{}

const orchMemberProject = `
	SELECT EXISTS (
		SELECT 1 FROM projects p
		WHERE p.id = $1::uuid AND p.organization_id = $2::uuid
		  AND ($4::bool OR EXISTS (SELECT 1 FROM memberships m WHERE m.project_id = p.id AND m.user_id = $3::uuid)))`

func (a APIOrchestratorSessionStore) member(ctx context.Context, c api.Caller, projectID string) error {
	var ok bool
	if err := a.S.Pool.QueryRow(ctx, orchMemberProject, projectID, c.OrganizationID, c.UserID, c.IsOrgAdmin).Scan(&ok); err != nil {
		return fmt.Errorf("postgres: orchestrator project check: %w", err)
	}
	if !ok {
		return api.ErrConversationNotFound
	}
	return nil
}

// ConversationKinds implements api.OrchestratorSessionStore.
func (a APIOrchestratorSessionStore) ConversationKinds(ctx context.Context, c api.Caller, projectID string) (map[string]string, error) {
	if err := a.member(ctx, c, projectID); err != nil {
		return nil, err
	}
	rows, err := a.S.Pool.Query(ctx, `SELECT id::text, kind FROM conversations WHERE project_id = $1::uuid`, projectID)
	if err != nil {
		return nil, fmt.Errorf("postgres: conversation kinds: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, kind string
		if err := rows.Scan(&id, &kind); err != nil {
			return nil, err
		}
		out[id] = kind
	}
	return out, rows.Err()
}

// OrchestratorRepositories implements api.OrchestratorSessionStore.
func (a APIOrchestratorSessionStore) OrchestratorRepositories(ctx context.Context, c api.Caller, projectID string) ([]api.OrchestratorRepositoryView, error) {
	if err := a.member(ctx, c, projectID); err != nil {
		return nil, err
	}
	rows, err := a.S.Pool.Query(ctx, `
		SELECT name, orchestrator_answers FROM repositories WHERE project_id = $1::uuid ORDER BY name`, projectID)
	if err != nil {
		return nil, fmt.Errorf("postgres: orchestrator repositories: %w", err)
	}
	defer rows.Close()
	out := []api.OrchestratorRepositoryView{}
	for rows.Next() {
		var v api.OrchestratorRepositoryView
		if err := rows.Scan(&v.Name, &v.Answers); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// DecidePermissionAsOrchestrator implements api.OrchestratorSessionStore.
func (a APIOrchestratorSessionStore) DecidePermissionAsOrchestrator(ctx context.Context, c api.Caller, sc api.OrchestratorScope, conversationID, requestID, optionID string) (api.PermissionRequestView, error) {
	p, err := a.S.DecidePermissionAsOrchestrator(ctx, prjAPICaller(c),
		OrchestratorDecider{ProjectID: sc.ProjectID, ConversationID: sc.ConversationID},
		conversationID, requestID, optionID)
	if errors.Is(err, ErrOrchestratorAnswerRefused) {
		return api.PermissionRequestView{}, fmt.Errorf("%w%s", api.ErrOrchestratorAnswerRefused,
			strings.TrimPrefix(err.Error(), ErrOrchestratorAnswerRefused.Error()))
	}
	if err != nil {
		return api.PermissionRequestView{}, cnvAPIErr(err)
	}
	return cnvAPIPermission(p), nil
}

// ErrOrchestratorOff: the project has no orchestrator profile (ADR-0095).
var ErrOrchestratorOff = errors.New("postgres: this project has no orchestrator")

// OpenOrchestrator returns c's orchestrator conversation in projectID,
// creating it on first use (created reports which). One per project and
// person while not archived (migration 00038's partial unique index); a
// concurrent first open that loses the index race re-reads the winner.
// The project must name an orchestrator profile (ErrOrchestratorOff), and
// the caller must be able to write conversations there.
func (s *CnvStore) OpenOrchestrator(ctx context.Context, c Caller, projectID string) (CnvConversation, bool, error) {
	if err := prjRequireCaller(c); err != nil {
		return CnvConversation{}, false, err
	}
	project, err := prjGetProject(ctx, s.Pool, c, projectID)
	if err != nil {
		if errors.Is(err, ErrProjectNotFound) {
			return CnvConversation{}, false, ErrConversationNotFound
		}
		return CnvConversation{}, false, err
	}
	if !cnvMayWrite(c.IsOrgAdmin, authz.Role(project.MyRole)) {
		return CnvConversation{}, false, ErrConversationForbidden
	}
	if project.OrchestratorProfileID == nil {
		return CnvConversation{}, false, ErrOrchestratorOff
	}
	existing := func() (CnvConversation, bool, error) {
		var id string
		err := s.Pool.QueryRow(ctx, `
			SELECT id::text FROM conversations
			WHERE project_id = $1::uuid AND created_by = $2::uuid
			  AND kind = 'orchestrator' AND status <> 'archived'`, projectID, c.UserID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return CnvConversation{}, false, nil
		}
		if err != nil {
			return CnvConversation{}, false, fmt.Errorf("postgres: find orchestrator: %w", err)
		}
		cv, err := cnvGetConversation(ctx, s.Pool, c, id)
		return cv, err == nil, err
	}
	if cv, found, err := existing(); err != nil || found {
		return cv, false, err
	}
	cv, err := s.createConversation(ctx, c, projectID, *project.OrchestratorProfileID,
		"Project orchestrator", "", "", cnvCreateOpts{Kind: "orchestrator"})
	if err != nil && prjIsConflict(err) {
		cv, _, err = existing()
		return cv, false, err
	}
	if err != nil && strings.Contains(err.Error(), "conversations_one_orchestrator") {
		cv, _, err = existing()
		return cv, false, err
	}
	return cv, err == nil, err
}

// PostMessageAsOrchestrator implements api.OrchestratorSessionStore.
func (a APIOrchestratorSessionStore) PostMessageAsOrchestrator(ctx context.Context, c api.Caller, sc api.OrchestratorScope, conversationID, text string) (api.ConversationTurnView, error) {
	t, err := a.S.PostMessageAsOrchestrator(ctx, prjAPICaller(c),
		OrchestratorDecider{ProjectID: sc.ProjectID, ConversationID: sc.ConversationID}, conversationID, text)
	if err != nil {
		return api.ConversationTurnView{}, cnvAPIErr(err)
	}
	return cnvAPITurn(t, true), nil
}

// CreateConversationAsOrchestrator implements api.OrchestratorSessionStore.
func (a APIOrchestratorSessionStore) CreateConversationAsOrchestrator(ctx context.Context, c api.Caller, sc api.OrchestratorScope, profileID, title, prompt, repository string) (api.ConversationView, error) {
	cv, err := a.S.CreateConversationAsOrchestrator(ctx, prjAPICaller(c),
		OrchestratorDecider{ProjectID: sc.ProjectID, ConversationID: sc.ConversationID}, profileID, title, prompt, repository)
	if err != nil {
		return api.ConversationView{}, cnvAPIErr(err)
	}
	return cnvAPIConversation(cv), nil
}

// OpenOrchestrator implements api.OrchestratorSessionStore.
func (a APIOrchestratorSessionStore) OpenOrchestrator(ctx context.Context, c api.Caller, projectID string) (api.ConversationView, bool, error) {
	cv, created, err := a.S.OpenOrchestrator(ctx, prjAPICaller(c), projectID)
	if errors.Is(err, ErrOrchestratorOff) {
		return api.ConversationView{}, false, api.ErrOrchestratorOff
	}
	if err != nil {
		return api.ConversationView{}, false, cnvAPIErr(err)
	}
	return cnvAPIConversation(cv), created, nil
}
