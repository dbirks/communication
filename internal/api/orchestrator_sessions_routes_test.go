package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/events"
)

// Route-level tests for the ADR-0095 session surface: the wait timeout clamp,
// the wait token re-check's 401/503 split, the transcript page cap's
// truncated flag, and the audit rows scope refusals must leave (ADR-0014 §3).

const (
	orchRouteProject = "01987a6c-4d5e-7f1a-9b2c-3d4e5f6a7b80"
	orchRouteConv    = "01987a70-1111-7000-8000-abcdef012345" // the token's own conversation
	orchRouteChat    = "01987a74-5555-7000-8000-abcdef012345" // a target chat
	orchRoutePrompt  = "01987a75-6666-7000-8000-abcdef012345"
	orchRouteToken   = "cot_route_test_token"
	orchOtherProj    = "01987a79-9999-7000-8000-abcdef012345" // a conversation's project elsewhere
)

// orchRouteResolver resolves the harness token. With failAfter > 0 it starts
// answering err after that many successful resolutions — the wait loop
// re-checks its token each poll, so a mid-wait outage is observable.
type orchRouteResolver struct {
	calls     int
	failAfter int
	err       error
}

func (f *orchRouteResolver) ResolveOrchestrator(_ context.Context, token string) (*Principal, OrchestratorScope, error) {
	f.calls++
	if token != orchRouteToken {
		return nil, OrchestratorScope{}, ErrUnauthenticated
	}
	if f.failAfter > 0 && f.calls > f.failAfter {
		return nil, OrchestratorScope{}, f.err
	}
	return &Principal{UserID: "u-owner", OrganizationID: "o-1"},
		OrchestratorScope{ProjectID: orchRouteProject, ConversationID: orchRouteConv}, nil
}

type orchGetResult struct {
	view ConversationView
	err  error
}

// orchRouteStore is the policy fake for the orchestrator routes: it answers
// GetConversation from a scripted queue (the last entry repeats), reports
// conversation kinds, scripts the answer refusal, and records every denial the
// handler audits so tests can assert the ADR-0014 §3 rows.
type orchRouteStore struct {
	ConversationStore
	OrchestratorSessionStore

	mu         sync.Mutex
	getResults []orchGetResult
	getCalls   int
	kinds      map[string]string
	answerErr  error
	listErr    error
	reposErr   error
	startErr   error
	denied     []string // "conversationID action" per RecordDenied call
}

func (f *orchRouteStore) OrchestratorRepositories(_ context.Context, _ Caller, _ string) ([]OrchestratorRepositoryView, error) {
	return nil, f.reposErr
}

func (f *orchRouteStore) CreateConversationAsOrchestrator(_ context.Context, _ Caller, _ OrchestratorScope, _, _, _, _ string) (ConversationView, error) {
	return ConversationView{}, f.startErr
}

func (f *orchRouteStore) ListConversations(_ context.Context, _ Caller, _, _, _, _ string) ([]ConversationSummaryView, error) {
	return nil, f.listErr
}

func orchChatView(active bool) ConversationView {
	v := ConversationView{ID: orchRouteChat, ProjectID: orchRouteProject, Title: "chat",
		Status: "active", AgentProfileName: "codex"}
	if active {
		v.ActiveTurn = &ConversationTurnView{ID: "turn-1", Status: "running"}
	}
	return v
}

func (f *orchRouteStore) GetConversation(_ context.Context, _ Caller, id string) (ConversationView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	if len(f.getResults) > 0 {
		i := f.getCalls - 1
		if i >= len(f.getResults) {
			i = len(f.getResults) - 1
		}
		if f.getResults[i].err != nil {
			return ConversationView{}, f.getResults[i].err
		}
		return f.getResults[i].view, nil
	}
	if id != orchRouteChat {
		return ConversationView{}, ErrConversationNotFound
	}
	return orchChatView(true), nil
}

func (f *orchRouteStore) ConversationKinds(_ context.Context, _ Caller, _ string) (map[string]string, error) {
	return f.kinds, nil
}

func (f *orchRouteStore) DecidePermissionAsOrchestrator(_ context.Context, _ Caller, _ OrchestratorScope,
	_, _, _ string) (PermissionRequestView, error) {
	if f.answerErr != nil {
		return PermissionRequestView{}, f.answerErr
	}
	return PermissionRequestView{ID: orchRoutePrompt, Status: "decided"}, nil
}

func (f *orchRouteStore) RecordDenied(_ context.Context, _ Caller, conversationID, action string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.denied = append(f.denied, conversationID+" "+action)
	return nil
}

func (f *orchRouteStore) RecordProjectDenied(_ context.Context, _ Caller, projectID, action string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.denied = append(f.denied, projectID+" "+action)
	return nil
}

func (f *orchRouteStore) deniedRows() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.denied...)
}

// newOrchRoutes wires the session handlers directly (the handlers struct is
// the documented seam for shortening pollEvery) on a real server with the
// orchestrator middleware in front.
func newOrchRoutes(t *testing.T, res *orchRouteResolver, store *orchRouteStore, j OrchestratorJournal) *Server {
	t.Helper()
	return newOrchRoutesWith(t, res, store, j, discardLogger())
}

func newOrchRoutesWith(t *testing.T, res *orchRouteResolver, store *orchRouteStore, j OrchestratorJournal, log *slog.Logger) *Server {
	t.Helper()
	s := New(Config{ReplicaName: "replica-a", Version: "dev", PublicURL: "http://localhost:8080",
		Logger: log}, fakeReadiness{expected: 3}, nil, nil)
	s.SetOrchestratorResolver(res)
	h := &orchHandlers{
		srv: s, cnv: &cnvHandlers{store: store, srv: s}, store: store, journal: j,
		orch: store, pollEvery: 5 * time.Millisecond,
	}
	s.HandleOrchestrator("GET /api/v1/orchestrator/project", http.HandlerFunc(h.project))
	s.HandleOrchestrator("GET /api/v1/orchestrator/sessions", http.HandlerFunc(h.list))
	s.HandleOrchestrator("POST /api/v1/orchestrator/sessions", http.HandlerFunc(h.start))
	s.HandleOrchestrator("GET /api/v1/orchestrator/sessions/{id}", http.HandlerFunc(h.get))
	s.HandleOrchestrator("GET /api/v1/orchestrator/sessions/{id}/transcript", http.HandlerFunc(h.transcript))
	s.HandleOrchestrator("POST /api/v1/orchestrator/sessions/{id}/messages", http.HandlerFunc(h.send))
	s.HandleOrchestrator("GET /api/v1/orchestrator/sessions/{id}/wait", http.HandlerFunc(h.wait))
	s.HandleOrchestrator("POST /api/v1/orchestrator/sessions/{id}/prompts/{requestId}", http.HandlerFunc(h.answer))
	return s
}

func orchRouteReq(t *testing.T, method, path, body string) *http.Request {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("Authorization", "Bearer "+orchRouteToken)
	return r
}

// TestOrchWaitTimeoutClampBeforeMultiply: the ?timeout clamp happens BEFORE
// the Duration math, so a 9223372037-style overflow attempt yields the cap,
// never a wrapped-negative (instantly expired) deadline.
func TestOrchWaitTimeoutClampBeforeMultiply(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"", orchDefaultWait, true},
		{"30", 30 * time.Second, true},
		{"600", 600 * time.Second, true},
		{"601", orchMaxWait, true},
		{"9223372037", orchMaxWait, true},          // overflows int64 nanoseconds if multiplied first
		{"9223372036854775807", orchMaxWait, true}, // math.MaxInt64
		{"1", 1 * time.Second, true},
		{"0", 0, false},  // openapi says minimum: 1; the CLI's wait --timeout 0 relies on the 422
		{"-5", 0, false}, // negative is invalid, not the default
		{"abc", 0, false},
		{"1.5", 0, false},
	} {
		got, ok := orchWaitTimeout(tc.in)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("orchWaitTimeout(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// TestOrchWaitNonPositiveTimeoutIs422: ?timeout=0 or negative answers 422
// (api/openapi.yaml minimum: 1; the CLI's `wait --timeout 0` relies on it) —
// never a silently defaulted wait.
func TestOrchWaitNonPositiveTimeoutIs422(t *testing.T) {
	for _, q := range []string{"0", "-1", "-300"} {
		t.Run("timeout="+q, func(t *testing.T) {
			// An idle chat: without the fix the handler would default the timeout
			// and answer 200 turn_ended instead of 422.
			idle := orchChatView(false)
			store := &orchRouteStore{getResults: []orchGetResult{{view: idle}}}
			s := newOrchRoutes(t, &orchRouteResolver{}, store, &orchFakeJournal{})
			req := orchRouteReq(t, http.MethodGet, "/api/v1/orchestrator/sessions/"+orchRouteChat+"/wait?timeout="+q, "")
			rec := do(t, s, req)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422: %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "timeout") {
				t.Errorf("detail does not name timeout: %s", rec.Body.String())
			}
		})
	}
}

// TestOrchWaitHugeTimeoutWaitsToCapPath: a running session with
// ?timeout=9223372037 must NOT answer an instant "timeout" (the overflow bug);
// it keeps waiting and answers when the turn ends.
func TestOrchWaitHugeTimeoutWaitsToCapPath(t *testing.T) {
	store := &orchRouteStore{getResults: []orchGetResult{
		{view: orchChatView(true)},  // running: target read + first poll
		{view: orchChatView(false)}, // idle from the second read on
	}}
	s := newOrchRoutes(t, &orchRouteResolver{}, store, &orchFakeJournal{})

	req := orchRouteReq(t, http.MethodGet, "/api/v1/orchestrator/sessions/"+orchRouteChat+"/wait?timeout=9223372037", "")
	rec := do(t, s, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Reason  string          `json:"reason"`
		Session orchSessionView `json:"session"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Reason != "turn_ended" {
		t.Errorf("reason = %q, want turn_ended (an overflowed timeout must not end the wait instantly)", out.Reason)
	}
	if out.Session.State != "idle" {
		t.Errorf("session state = %q, want idle", out.Session.State)
	}
	if store.getCalls < 2 {
		t.Errorf("GetConversation calls = %d, want >= 2 (the wait must poll, not give up)", store.getCalls)
	}
}

// TestOrchWaitTokenRecheckSplit: the per-poll token re-check answers 401 only
// for the store's invalid-token error; any other resolver error is 503, like
// the middleware — never a 401 blaming the caller's token.
func TestOrchWaitTokenRecheckSplit(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"resolver outage", errStoreDown, http.StatusServiceUnavailable},
		{"revoked token", ErrUnauthenticated, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The middleware's resolution (call 1) succeeds; the wait loop's
			// re-check (call 2) hits the scripted error.
			res := &orchRouteResolver{failAfter: 1, err: tc.err}
			s := newOrchRoutes(t, res, &orchRouteStore{}, &orchFakeJournal{})
			req := orchRouteReq(t, http.MethodGet, "/api/v1/orchestrator/sessions/"+orchRouteChat+"/wait", "")
			rec := do(t, s, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
			problem := decodeProblem(t, rec)
			if tc.want == http.StatusUnauthorized && !strings.Contains(problem.Detail, "not valid") {
				t.Errorf("401 detail = %q, want the invalid-token sentence", problem.Detail)
			}
		})
	}
}

// TestOrchReadTranscriptPageCapTruncated: when the 20-page cap is spent with
// events still left, the read must say truncated: true; a read that ends
// exactly at the cap with nothing left must not.
func TestOrchReadTranscriptPageCapTruncated(t *testing.T) {
	// Tool-call events render to no transcript line, so the 64 KiB line budget
	// never trips and only the page cap can end the read.
	mk := func(n int) []events.Envelope {
		envs := make([]events.Envelope, 0, n)
		for i := 1; i <= n; i++ {
			envs = append(envs, events.Envelope{GlobalSeq: int64(i), Type: events.TypeConversationToolCall,
				Payload: map[string]any{"tool_call_id": "tc"}})
		}
		return envs
	}
	cap := 20 * orchTranscriptPage

	out, err := orchReadTranscript(context.Background(), Caller{}, &orchFakeJournal{envs: mk(cap + 1)}, "c1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Truncated {
		t.Error("read stopped at the 20-page cap with one event left but truncated is false")
	}
	if out.After != int64(cap) {
		t.Errorf("After = %d, want %d (the cursor stops at the last delivered event)", out.After, cap)
	}

	out2, err := orchReadTranscript(context.Background(), Caller{}, &orchFakeJournal{envs: mk(cap)}, "c1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if out2.Truncated {
		t.Error("read ending exactly at the cap with nothing left must not claim truncated")
	}
	if out2.After != int64(cap) {
		t.Errorf("After = %d, want %d", out2.After, cap)
	}
}

// TestOrchTargetRefusalsAreAudited: every 404 arm of target() is a scope
// refusal on the bearer surface and must leave the same audit_events
// outcome='denied' row the browser routes write (ADR-0014 §3) — attributed to
// the TOKEN'S OWN project (never the requested id's project), under the route's
// own action name, and with a byte-identical 404 body across every arm.
func TestOrchTargetRefusalsAreAudited(t *testing.T) {
	var firstBody string
	for _, tc := range []struct {
		name  string
		id    string
		store *orchRouteStore
	}{
		{"the token's own conversation", orchRouteConv, &orchRouteStore{}},
		{"a conversation the store does not have", orchRouteChat,
			&orchRouteStore{getResults: []orchGetResult{{err: ErrConversationNotFound}}}},
		{"another orchestrator", orchRouteChat,
			&orchRouteStore{kinds: map[string]string{orchRouteChat: "orchestrator"}}},
		{"a conversation in another project", orchRouteChat,
			&orchRouteStore{getResults: []orchGetResult{{view: ConversationView{
				ID: orchRouteChat, ProjectID: orchOtherProj, Title: "elsewhere", Status: "active"}}}}},
		{"a malformed id", "not-a-uuid", &orchRouteStore{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newOrchRoutes(t, &orchRouteResolver{}, tc.store, &orchFakeJournal{})
			req := orchRouteReq(t, http.MethodGet, "/api/v1/orchestrator/sessions/"+tc.id, "")
			rec := do(t, s, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404: %s", rec.Code, rec.Body.String())
			}
			if firstBody == "" {
				firstBody = rec.Body.String()
			} else if rec.Body.String() != firstBody {
				t.Errorf("404 body differs across arms: %q vs %q", rec.Body.String(), firstBody)
			}
			// The denial is attributed to the orchestrator's own project under the
			// route's action — never to the requested id (which may belong to
			// another project) and never under the generic "orchestrator.session".
			rows := tc.store.deniedRows()
			want := orchRouteProject + " orchestrator.sessions.get"
			if len(rows) != 1 || rows[0] != want {
				t.Errorf("denied audit rows = %v, want exactly [%s]", rows, want)
			}
		})
	}
}

// TestOrchTargetRefusalDetailNamesOnlyValidIds: the audit detail carries the
// requested id only when it is a valid UUID; a malformed id says "malformed
// id" instead of smuggling junk into the trail.
func TestOrchTargetRefusalDetailNamesOnlyValidIds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		id      string
		store   *orchRouteStore
		wantIn  string
		wantNot string
	}{
		{"valid id", orchRouteChat, &orchRouteStore{getResults: []orchGetResult{{err: ErrConversationNotFound}}},
			"no such session " + orchRouteChat, "malformed id"},
		{"malformed id", "not-a-uuid", &orchRouteStore{},
			"malformed id", orchRouteChat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			s := newOrchRoutesWith(t, &orchRouteResolver{}, tc.store, &orchFakeJournal{},
				slog.New(slog.NewTextHandler(&buf, nil)))
			req := orchRouteReq(t, http.MethodGet, "/api/v1/orchestrator/sessions/"+tc.id, "")
			rec := do(t, s, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404: %s", rec.Code, rec.Body.String())
			}
			logs := buf.String()
			if !strings.Contains(logs, tc.wantIn) {
				t.Errorf("audit log missing %q:\n%s", tc.wantIn, logs)
			}
			if tc.wantNot != "" && strings.Contains(logs, tc.wantNot) {
				t.Errorf("audit log unexpectedly contains %q:\n%s", tc.wantNot, logs)
			}
		})
	}
}

// TestOrchTargetRefusalsNameTheRouteAction: each session route audits its own
// target() refusal under its own action (the name its fail() calls use), not a
// single generic one.
func TestOrchTargetRefusalsNameTheRouteAction(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		suffix string
		body   string
		action string
	}{
		{"get", http.MethodGet, "", "", "orchestrator.sessions.get"},
		{"transcript", http.MethodGet, "/transcript", "", "orchestrator.sessions.transcript"},
		{"wait", http.MethodGet, "/wait", "", "orchestrator.sessions.wait"},
		{"send", http.MethodPost, "/messages", `{"text":"hi"}`, "orchestrator.sessions.send"},
		{"answer", http.MethodPost, "/prompts/" + orchRoutePrompt, `{"option_id":"opt-1"}`, "orchestrator.sessions.answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &orchRouteStore{}
			s := newOrchRoutes(t, &orchRouteResolver{}, store, &orchFakeJournal{})
			req := orchRouteReq(t, tc.method, "/api/v1/orchestrator/sessions/not-a-uuid"+tc.suffix, tc.body)
			rec := do(t, s, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404: %s", rec.Code, rec.Body.String())
			}
			rows := store.deniedRows()
			want := orchRouteProject + " " + tc.action
			if len(rows) != 1 || rows[0] != want {
				t.Errorf("denied audit rows = %v, want exactly [%s]", rows, want)
			}
		})
	}
}

// orchErrProbeJournal serves full pages of tool-call events (which render to no
// transcript line, so only the page cap can end the read) and then fails the
// page-cap probe with an error.
type orchErrProbeJournal struct{ pages int }

func (f *orchErrProbeJournal) ConversationEventsAfter(_ context.Context, _ Caller, _ string, _ int64, limit int) ([]events.Envelope, error) {
	if limit < orchTranscriptPage {
		return nil, errors.New("journal unavailable")
	}
	f.pages++
	envs := make([]events.Envelope, 0, orchTranscriptPage)
	for i := 1; i <= orchTranscriptPage; i++ {
		envs = append(envs, events.Envelope{GlobalSeq: int64((f.pages-1)*orchTranscriptPage + i),
			Type: events.TypeConversationToolCall, Payload: map[string]any{"tool_call_id": "tc"}})
	}
	return envs, nil
}

// TestOrchReadTranscriptProbeErrorFailsClosed: a probe error while checking for
// more events must set truncated: true — never report a complete read that may
// be missing events.
func TestOrchReadTranscriptProbeErrorFailsClosed(t *testing.T) {
	out, err := orchReadTranscript(context.Background(), Caller{}, &orchErrProbeJournal{}, "c1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Truncated {
		t.Error("probe error at the page cap left truncated false; a failed-closed read must say truncated")
	}
	if out.After != int64(20*orchTranscriptPage) {
		t.Errorf("After = %d, want %d", out.After, 20*orchTranscriptPage)
	}
}

// TestOrchAnswerRefusalIsAudited: the 403 answer refusal writes the denied
// audit row before the 403 goes out, like the browser permission routes.
func TestOrchAnswerRefusalIsAudited(t *testing.T) {
	store := &orchRouteStore{answerErr: fmt.Errorf("%w: the repository's orchestrator_answers is off", ErrOrchestratorAnswerRefused)}
	s := newOrchRoutes(t, &orchRouteResolver{}, store, &orchFakeJournal{})
	req := orchRouteReq(t, http.MethodPost,
		"/api/v1/orchestrator/sessions/"+orchRouteChat+"/prompts/"+orchRoutePrompt, `{"option_id":"opt-1"}`)
	rec := do(t, s, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	rows := store.deniedRows()
	if len(rows) != 1 || rows[0] != orchRouteChat+" orchestrator.sessions.answer" {
		t.Errorf("denied audit rows = %v, want exactly [%s orchestrator.sessions.answer]", rows, orchRouteChat)
	}
}

// TestOrchAnswerMalformedPromptIdIsAudited: a malformed prompt id is a
// bearer-surface denial too, audited against the token's own project.
func TestOrchAnswerMalformedPromptIdIsAudited(t *testing.T) {
	store := &orchRouteStore{}
	s := newOrchRoutes(t, &orchRouteResolver{}, store, &orchFakeJournal{})
	req := orchRouteReq(t, http.MethodPost,
		"/api/v1/orchestrator/sessions/"+orchRouteChat+"/prompts/not-a-uuid", `{"option_id":"opt-1"}`)
	rec := do(t, s, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", rec.Code, rec.Body.String())
	}
	rows := store.deniedRows()
	if len(rows) != 1 || rows[0] != orchRouteProject+" orchestrator.sessions.answer" {
		t.Errorf("denied audit rows = %v, want exactly [%s orchestrator.sessions.answer]", rows, orchRouteProject)
	}
}

// TestOrchListForbiddenIsAudited: a project-scoped bearer route refused by the
// store (a demoted owner) leaves a denied audit row against the token's own
// project, not just a log line.
func TestOrchListForbiddenIsAudited(t *testing.T) {
	store := &orchRouteStore{listErr: ErrConversationForbidden}
	s := newOrchRoutes(t, &orchRouteResolver{}, store, &orchFakeJournal{})
	rec := do(t, s, orchRouteReq(t, http.MethodGet, "/api/v1/orchestrator/sessions", ""))
	if rec.Code < 400 {
		t.Fatalf("status = %d, want a refusal: %s", rec.Code, rec.Body.String())
	}
	rows := store.deniedRows()
	if len(rows) != 1 || rows[0] != orchRouteProject+" orchestrator.sessions.list" {
		t.Errorf("denied audit rows = %v, want exactly [%s orchestrator.sessions.list]", rows, orchRouteProject)
	}
}

// orchGoneProbeJournal is orchErrProbeJournal whose probe finds the caller's
// access gone.
type orchGoneProbeJournal struct{ orchErrProbeJournal }

func (f *orchGoneProbeJournal) ConversationEventsAfter(ctx context.Context, c Caller, id string, after int64, limit int) ([]events.Envelope, error) {
	if limit < orchTranscriptPage {
		return nil, ErrConversationNotFound
	}
	return f.orchErrProbeJournal.ConversationEventsAfter(ctx, c, id, after, limit)
}

// TestOrchReadTranscriptProbeAccessGoneRefuses: when the page-cap probe finds
// the caller's access gone, the read refuses like a page read, never a 200.
func TestOrchReadTranscriptProbeAccessGoneRefuses(t *testing.T) {
	if _, err := orchReadTranscript(context.Background(), Caller{}, &orchGoneProbeJournal{}, "c1", 0); !errors.Is(err, ErrConversationNotFound) {
		t.Fatalf("err = %v, want ErrConversationNotFound", err)
	}
}

// TestOrchProjectScopedRefusalsAreAudited: project and start refusals by the
// store (a demoted owner) leave a denied audit row against the token's own
// project, like list.
func TestOrchProjectScopedRefusalsAreAudited(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, body, action string
		store                            *orchRouteStore
	}{
		{"project", http.MethodGet, "/api/v1/orchestrator/project", "", "orchestrator.project",
			&orchRouteStore{reposErr: ErrConversationForbidden}},
		{"start", http.MethodPost, "/api/v1/orchestrator/sessions", `{"repository":"r","agent":"a","prompt":"p"}`,
			"orchestrator.sessions.start", &orchRouteStore{startErr: ErrConversationForbidden}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newOrchRoutes(t, &orchRouteResolver{}, tc.store, &orchFakeJournal{})
			rec := do(t, s, orchRouteReq(t, tc.method, tc.path, tc.body))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403: %s", rec.Code, rec.Body.String())
			}
			rows := tc.store.deniedRows()
			if len(rows) != 1 || rows[0] != orchRouteProject+" "+tc.action {
				t.Errorf("denied audit rows = %v, want exactly [%s %s]", rows, orchRouteProject, tc.action)
			}
		})
	}
}

// TestOrchUnknownRepositoryIsInputNotDenial: an unknown repository name in a
// list filter is input: 404 and no denial row. (A start request's unknown
// repository is the store's validation error, a 422, which writes none.)
func TestOrchUnknownRepositoryIsInputNotDenial(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, body string
		store                    *orchRouteStore
	}{
		{"list", http.MethodGet, "/api/v1/orchestrator/sessions?repo=no-such-repo", "",
			&orchRouteStore{listErr: ErrConversationRepositoryNotFound}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newOrchRoutes(t, &orchRouteResolver{}, tc.store, &orchFakeJournal{})
			rec := do(t, s, orchRouteReq(t, tc.method, tc.path, tc.body))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404: %s", rec.Code, rec.Body.String())
			}
			if rows := tc.store.deniedRows(); len(rows) != 0 {
				t.Errorf("denied audit rows = %v, want none for an unknown repository name", rows)
			}
		})
	}
}
