package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakeOrchResolver struct {
	token string
	err   error
}

func (f fakeOrchResolver) ResolveOrchestrator(_ context.Context, token string) (*Principal, OrchestratorScope, error) {
	if f.err != nil {
		return nil, OrchestratorScope{}, f.err
	}
	if token != f.token {
		return nil, OrchestratorScope{}, ErrUnauthenticated
	}
	return &Principal{UserID: "u-owner", OrganizationID: "o-1", DisplayName: "Owner",
			CSRFToken: "should-be-cleared", IsOrgAdmin: true},
		OrchestratorScope{ProjectID: "p-1", ConversationID: "c-orch"}, nil
}

// TestOrchestratorBearerOnlyOnOrchestratorRoutes pins ADR-0095 § 4: the token
// authenticates orchestrator routes and nothing else; a browser session never
// authenticates an orchestrator route; the principal is narrowed (no org
// admin, no CSRF token) and the scope reaches the handler.
func TestOrchestratorBearerOnlyOnOrchestratorRoutes(t *testing.T) {
	const good = "cot_good"
	// The browser authenticator accepts only the session cookie, as the real one does.
	browser := AuthenticatorFunc(func(r *http.Request) (*Principal, error) {
		if c, err := r.Cookie("session"); err == nil && c.Value == "ok" {
			return &Principal{UserID: "u-owner", OrganizationID: "o-1", CSRFToken: "csrf"}, nil
		}
		return nil, ErrUnauthenticated
	})
	s := New(Config{ReplicaName: "replica-a", Version: "dev", PublicURL: "http://localhost:8080",
		Logger: discardLogger()}, fakeReadiness{expected: 3}, browser, nil)
	s.SetOrchestratorResolver(fakeOrchResolver{token: good})

	var seen struct {
		p  *Principal
		sc OrchestratorScope
	}
	s.HandleOrchestrator("GET /api/v1/orchestrator/whoami", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.p, _ = PrincipalFrom(r.Context())
		seen.sc, _ = OrchestratorScopeFrom(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	s.HandleAuthed("GET /api/v1/browser-only", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	do := func(path string, mutate func(*http.Request)) int {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if mutate != nil {
			mutate(req)
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec.Code
	}
	bearer := func(tok string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
	}
	cookie := func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "session", Value: "ok"}) }

	if got := do("/api/v1/orchestrator/whoami", bearer(good)); got != http.StatusNoContent {
		t.Fatalf("orchestrator route with a valid token = %d, want 204", got)
	}
	if seen.p == nil || seen.p.UserID != "u-owner" || seen.p.IsOrgAdmin || seen.p.CSRFToken != "" {
		t.Errorf("principal = %+v, want u-owner narrowed (no org admin, no CSRF token)", seen.p)
	}
	if seen.sc != (OrchestratorScope{ProjectID: "p-1", ConversationID: "c-orch"}) {
		t.Errorf("scope = %+v, want p-1/c-orch", seen.sc)
	}

	for name, tc := range map[string]struct {
		path   string
		mutate func(*http.Request)
		want   int
	}{
		"orchestrator route, no credential":     {"/api/v1/orchestrator/whoami", nil, http.StatusUnauthorized},
		"orchestrator route, wrong token":       {"/api/v1/orchestrator/whoami", bearer("cot_bad"), http.StatusUnauthorized},
		"orchestrator route, browser session":   {"/api/v1/orchestrator/whoami", cookie, http.StatusUnauthorized},
		"browser route, valid orchestrator tok": {"/api/v1/browser-only", bearer(good), http.StatusUnauthorized},
		"browser route, browser session":        {"/api/v1/browser-only", cookie, http.StatusNoContent},
	} {
		if got := do(tc.path, tc.mutate); got != tc.want {
			t.Errorf("%s: status %d, want %d", name, got, tc.want)
		}
	}

	// A resolver that cannot decide is 503, not 401.
	s.SetOrchestratorResolver(fakeOrchResolver{err: errors.New("db down")})
	if got := do("/api/v1/orchestrator/whoami", bearer(good)); got != http.StatusServiceUnavailable {
		t.Errorf("resolver error = %d, want 503", got)
	}
	// No resolver installed: 401.
	s.SetOrchestratorResolver(nil)
	if got := do("/api/v1/orchestrator/whoami", bearer(good)); got != http.StatusUnauthorized {
		t.Errorf("no resolver = %d, want 401", got)
	}
}

// TestHandleOrchestratorRefusesOtherPrefixes: registering an orchestrator
// route outside /api/v1/orchestrator/ panics at startup, so the token can
// never be wired to a browser path by mistake.
func TestHandleOrchestratorRefusesOtherPrefixes(t *testing.T) {
	s := New(Config{ReplicaName: "replica-a", Version: "dev", PublicURL: "http://localhost:8080",
		Logger: discardLogger()}, fakeReadiness{expected: 3}, nil, nil)
	defer func() {
		if recover() == nil {
			t.Error("HandleOrchestrator accepted /api/v1/projects; want a panic")
		}
	}()
	s.HandleOrchestrator("GET /api/v1/projects", http.NotFoundHandler())
}
