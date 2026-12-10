package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
)

// OrchestratorRoutePrefix is the only path prefix an orchestrator token
// authenticates (ADR-0095 § 4). Browser routes keep reading only the session
// cookie, so a token presented anywhere else simply finds no session.
const OrchestratorRoutePrefix = "/api/v1/orchestrator/"

// OrchestratorScope is what an orchestrator token binds: the one project the
// orchestrator may act in, its own conversation (never a valid target), and the
// person whose narrowed authority it acts with (the Principal's UserID).
type OrchestratorScope struct {
	ProjectID      string
	ConversationID string
}

// OrchestratorResolver resolves a bearer token to the person it acts for and
// its scope. Invalid, expired or revoked tokens answer ErrUnauthenticated;
// any other error means the resolver could not decide (503).
type OrchestratorResolver interface {
	ResolveOrchestrator(ctx context.Context, token string) (*Principal, OrchestratorScope, error)
}

type orchestratorScopeKey struct{}

// WithOrchestratorScope returns a context carrying sc.
func WithOrchestratorScope(ctx context.Context, sc OrchestratorScope) context.Context {
	return context.WithValue(ctx, orchestratorScopeKey{}, sc)
}

// OrchestratorScopeFrom returns the scope RequireOrchestrator stored. A scope
// without a project or conversation is treated as absent.
func OrchestratorScopeFrom(ctx context.Context) (OrchestratorScope, bool) {
	sc, ok := ctx.Value(orchestratorScopeKey{}).(OrchestratorScope)
	if !ok || sc.ProjectID == "" || sc.ConversationID == "" {
		return OrchestratorScope{}, false
	}
	return sc, true
}

// SetOrchestratorResolver installs the token resolver. Without one, every
// orchestrator route answers 401.
func (s *Server) SetOrchestratorResolver(r OrchestratorResolver) { s.orchestrator = r }

// HandleOrchestrator registers an orchestrator route: bearer-token
// authenticated, no CSRF (a bearer header is not ambient authority the way a
// cookie is), and only under OrchestratorRoutePrefix — registering anything
// else is a programming error and panics at startup.
func (s *Server) HandleOrchestrator(pattern string, h http.Handler) {
	path := pattern
	if i := strings.IndexByte(pattern, ' '); i >= 0 {
		path = strings.TrimSpace(pattern[i+1:])
	}
	if !strings.HasPrefix(path, OrchestratorRoutePrefix) {
		panic("api: orchestrator route outside " + OrchestratorRoutePrefix + ": " + pattern)
	}
	s.Handle(pattern, RequireOrchestrator(func() OrchestratorResolver { return s.orchestrator })(h))
}

// RequireOrchestrator authenticates `Authorization: Bearer <token>` through the
// resolver and stores both the Principal and the scope in the context. A
// request carrying a session cookie but no bearer token is refused: the
// orchestrator surface never runs on a browser session.
func RequireOrchestrator(resolver func() OrchestratorResolver) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			res := resolver()
			token, ok := bearerToken(r)
			if res == nil || !ok {
				WriteProblem(w, http.StatusUnauthorized, "Unauthenticated",
					"An orchestrator token is required (Authorization: Bearer).")
				return
			}
			p, sc, err := res.ResolveOrchestrator(r.Context(), token)
			switch {
			case errors.Is(err, ErrUnauthenticated) || (err == nil && (p == nil || p.UserID == "")):
				WriteProblem(w, http.StatusUnauthorized, "Unauthenticated",
					"The orchestrator token is not valid.")
				return
			case err != nil:
				WriteProblem(w, http.StatusServiceUnavailable, "Authentication Unavailable",
					"The server could not verify the orchestrator token. Try again shortly.")
				return
			}
			if sc.ProjectID == "" || sc.ConversationID == "" {
				WriteProblem(w, http.StatusUnauthorized, "Unauthenticated",
					"The orchestrator token is not valid.")
				return
			}
			// Narrowed authority (ADR-0095 § 3): never organization-wide, and no
			// CSRF token — nothing here can drive a browser route.
			narrowed := *p
			narrowed.IsOrgAdmin = false
			narrowed.CSRFToken = ""
			ctx := WithOrchestratorScope(WithPrincipal(r.Context(), &narrowed), sc)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func bearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return "", false
	}
	t := strings.TrimSpace(h[len(prefix):])
	return t, t != ""
}
