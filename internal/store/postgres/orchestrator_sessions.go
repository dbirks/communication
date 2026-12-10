package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dbirks/communication/internal/api"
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
