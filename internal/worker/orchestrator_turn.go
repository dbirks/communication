package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/dbirks/communication/internal/orchestrator"
)

// ADR-0095: an orchestrator conversation's agent drives the project's other
// chats through the session tools (the `communication sessions` CLI and, for
// launchers that take one, an HTTP MCP server). The worker gives the live
// session what those tools need and nothing more:
//
//   - a bearer token minted for the conversation's owner, scoped to this
//     project and this orchestrator conversation, written to
//     $HOME/.communication/orchestrator-token (0400) — never an env var;
//   - COMMUNICATION_ORCHESTRATOR_URL (serve's address as the worker sees it)
//     in the launch env, and that host in the sandbox's egress allowlist;
//   - read-only clones of the project's repositories (the sandbox needs a
//     workspace, and reading the code it coordinates is useful);
//   - the tool brief, prepended to every prompt.
//
// The token lives as long as the live session (an MCP header is fixed at
// session/new) and is revoked when the session closes; archiving the
// conversation revokes it in the store too.

// OrchestratorTokens mints and revokes orchestrator tokens (implemented over
// postgres.OrchestratorTokenStore by the worker wiring).
type OrchestratorTokens interface {
	// MintOrchestratorToken returns the token and its id; the id is what
	// RevokeOrchestratorToken ends, so closing one session never cancels a
	// token another worker minted for the conversation's next session.
	// profileID is the profile the session launches (the claim's); no token
	// is minted unless it is still the project's orchestrator profile.
	MintOrchestratorToken(ctx context.Context, projectID, conversationID, userID, profileID string, ttl time.Duration) (token, tokenID string, err error)
	RevokeOrchestratorToken(ctx context.Context, tokenID string) error
	// OrchestratorTokenValid reports whether a token still resolves (not
	// revoked, not expired, the project's orchestrator still on). A live
	// session whose token died is relaunched with a fresh one.
	OrchestratorTokenValid(ctx context.Context, token string) (bool, error)
}

// OrchestratorConfig is the worker's orchestrator wiring. A zero value turns
// orchestrator sessions off: such a turn fails with a sentence naming the
// missing configuration.
type OrchestratorConfig struct {
	// URL is serve's base URL as the agent's sandbox reaches it
	// (COMMUNICATION_ORCHESTRATOR_URL on the worker).
	URL string
	// TokenTTL bounds one live session's token; 0 is DefaultOrchestratorTokenTTL.
	TokenTTL time.Duration
	Tokens   OrchestratorTokens
	// MCP gives launchers that advertise mcpCapabilities.http an MCP server
	// over the same routes.
	MCP bool
}

// DefaultOrchestratorTokenTTL bounds a live orchestrator session's token.
const DefaultOrchestratorTokenTTL = 12 * time.Hour

// OrchestratorMCPPath is serve's MCP endpoint for the session tools.
const OrchestratorMCPPath = "/api/v1/orchestrator/mcp"

// WithOrchestrator wires ADR-0095 orchestrator sessions.
func WithOrchestrator(cfg OrchestratorConfig) TurnOption {
	return func(l *TurnLoop) { l.orch = cfg }
}

func (c Claim) isOrchestrator() bool { return c.Kind == "orchestrator" }

// orchestratorReady refuses an orchestrator turn on a worker that cannot
// serve one, before any workspace is prepared.
func (l *TurnLoop) orchestratorReady(c Claim) error {
	if !c.isOrchestrator() {
		return nil
	}
	if strings.TrimSpace(l.orch.URL) == "" || l.orch.Tokens == nil {
		return errors.New("worker: this worker is not configured for project orchestrator sessions (set COMMUNICATION_ORCHESTRATOR_URL to serve's address as agent sandboxes reach it)")
	}
	return nil
}

// orchestratorUnitExtras is the env entry and egress host the orchestrator's
// unit adds to its launch.
func (l *TurnLoop) orchestratorUnitExtras(c Claim) (env []string, egress []string, err error) {
	if !c.isOrchestrator() {
		return nil, nil, nil
	}
	files, err := orchestratorURLParts(l.orch.URL)
	if err != nil {
		return nil, nil, err
	}
	return []string{"COMMUNICATION_ORCHESTRATOR_URL=" + files.url}, []string{files.host}, nil
}

type orchURL struct{ url, host string }

// orchestratorURLParts validates serve's URL (http or https, a host, no
// userinfo, query or fragment) and returns it without a trailing slash plus
// its bare hostname for the egress allowlist.
func orchestratorURLParts(raw string) (orchURL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || u.Hostname() == "" {
		return orchURL{}, errors.New("worker: COMMUNICATION_ORCHESTRATOR_URL must be an http(s) URL with a host and no credentials, query or fragment")
	}
	// The sandbox allowlist takes bare hostnames (nono.NormalizeEgressHosts
	// refuses a port); the hostname tunnel covers whichever port the URL names.
	host := strings.ToLower(u.Hostname())
	return orchURL{url: strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/"), host: host}, nil
}

// startOrchestratorSession mints the live session's token and writes it into
// the agent's HOME. The returned files are removed and the token revoked by
// stopOrchestratorSession.
func (l *TurnLoop) startOrchestratorSession(ctx context.Context, c Claim, home string) (OrchestratorTurnFiles, string, error) {
	ttl := l.orch.TokenTTL
	if ttl <= 0 {
		ttl = DefaultOrchestratorTokenTTL
	}
	owner := c.OwnerID
	if owner == "" {
		owner = c.SubmittedBy
	}
	token, tokenID, err := l.orch.Tokens.MintOrchestratorToken(ctx, c.ProjectID, c.ConversationID, owner, c.AgentProfileID, ttl)
	if err != nil {
		return OrchestratorTurnFiles{}, "", fmt.Errorf("worker: mint the orchestrator token: %w", err)
	}
	files, err := WriteOrchestratorTurnFiles(home, l.orch.URL, token)
	if err != nil {
		_ = l.orch.Tokens.RevokeOrchestratorToken(context.WithoutCancel(ctx), tokenID)
		return OrchestratorTurnFiles{}, "", err
	}
	files.TokenID = tokenID
	return files, token, nil
}

// stopOrchestratorSession revokes this session's token and removes the token
// file. Errors are logged, never fatal: the token also expires.
func (l *TurnLoop) stopOrchestratorSession(ctx context.Context, conversationID string, files OrchestratorTurnFiles) {
	if l.orch.Tokens != nil && files.TokenID != "" {
		if err := l.orch.Tokens.RevokeOrchestratorToken(context.WithoutCancel(ctx), files.TokenID); err != nil {
			l.log.Warn("orchestrator token revoke failed", slog.String("conversation_id", conversationID), slog.String("error", err.Error()))
		}
	}
	if files.TokenPath != "" {
		if err := RemoveOrchestratorTurnFiles(files); err != nil {
			l.log.Warn("orchestrator token file removal failed", slog.String("conversation_id", conversationID), slog.String("error", err.Error()))
		}
	}
}

// orchestratorPrompt prepends the tool brief to an orchestrator turn's prompt.
func orchestratorPrompt(c Claim, prompt string) string {
	if !c.isOrchestrator() {
		return prompt
	}
	owner := c.OwnerName
	if owner == "" {
		owner = "the project member who opened this orchestrator"
	}
	project := c.ProjectName
	if project == "" {
		project = "this project"
	}
	return orchestrator.Brief(project, owner) + "\n\n---\n\n" + prompt
}

// orchTokenAlive reports whether a live session may keep its orchestrator
// token. Non-orchestrator sessions and a check that cannot decide (store
// error) keep the session: a transient error must not kill a working agent.
func (l *TurnLoop) orchTokenAlive(ctx context.Context, s *liveSession) bool {
	if s.orchToken == "" || l.orch.Tokens == nil {
		return true
	}
	ok, err := l.orch.Tokens.OrchestratorTokenValid(ctx, s.orchToken)
	return ok || err != nil
}
