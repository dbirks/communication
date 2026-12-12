package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/api"
)

// TestOrchestratorSessionRoutes drives ADR-0095's session tools end to end on
// real Postgres: an orchestrator token for alice's orchestrator lists the
// project's chats (never itself), starts a chat in a repository with a named
// agent, reads its transcript with a cursor, sends it a message, and answers
// its prompts only as far as the repository's answer level allows.
func TestOrchestratorSessionRoutes(t *testing.T) {
	f := cnvSetup(t)
	ctx := f.ctx()

	var repoID string
	f.queryRow(t, `
		INSERT INTO repositories (project_id, name, git_url, default_branch, created_by)
		VALUES ($1::uuid, 'orch-routes', 'https://example.invalid/orch-routes.git', 'main', $2::uuid)
		RETURNING id::text`, f.project, f.alice).into(t, &repoID)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = f.pool.Exec(bg, `UPDATE conversations SET repository_id = NULL WHERE repository_id = $1`, repoID)
		_, _ = f.pool.Exec(bg, `DELETE FROM repositories WHERE id = $1`, repoID)
	})

	orch := f.cnvCreate(t, f.alice, "Orchestrator", "")
	f.exec(t, `UPDATE conversations SET kind = 'orchestrator' WHERE id = $1::uuid`, orch.ID)
	// ADR-0095: tokens resolve only while the project has an orchestrator.
	f.exec(t, `UPDATE projects SET orchestrator_profile_id = $2::uuid WHERE id = $1::uuid`, f.project, orch.AgentProfileID)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `UPDATE projects SET orchestrator_profile_id = NULL WHERE id = $1::uuid`, f.project)
	})
	existing := f.cnvCreate(t, f.alice, "A chat alice started", "hello")

	tokens := &OrchestratorTokenStore{Pool: f.pool}
	token, _, err := tokens.MintOrchestratorToken(ctx, f.project, orch.ID, f.alice, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	srv := api.New(api.Config{ReplicaName: "r", Version: "dev", PublicURL: "http://localhost:8080"}, nil, nil, nil)
	srv.SetOrchestratorResolver(APIOrchestratorResolver{Tokens: tokens})
	cnv := APIConversationStore{S: f.store}
	api.RegisterOrchestratorSessions(srv, cnv, cnv,
		APIConversationStream{S: f.store, Journal: f.events},
		APIOrchestratorSessionStore{S: f.store})

	call := func(method, path string, body any) (int, map[string]any) {
		t.Helper()
		var rd *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		} else {
			rd = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// project: the repository and its answer level, the agents.
	code, proj := call("GET", "/api/v1/orchestrator/project", nil)
	if code != 200 || !strings.Contains(mustJSON(proj), `"orch-routes"`) || !strings.Contains(mustJSON(proj), `"Claude Code"`) {
		t.Fatalf("project = %d %s", code, mustJSON(proj))
	}

	// list: alice's chat, never the orchestrator itself.
	code, list := call("GET", "/api/v1/orchestrator/sessions", nil)
	if code != 200 {
		t.Fatalf("list = %d %v", code, list)
	}
	ids := mustJSON(list)
	if !strings.Contains(ids, existing.ID) || strings.Contains(ids, orch.ID) {
		t.Errorf("list = %s; want %s and not the orchestrator %s", ids, existing.ID, orch.ID)
	}

	// The orchestrator is never a target.
	if code, _ := call("GET", "/api/v1/orchestrator/sessions/"+orch.ID, nil); code != 404 {
		t.Errorf("get own orchestrator = %d, want 404", code)
	}

	// start: a chat in the repository with a named agent.
	code, started := call("POST", "/api/v1/orchestrator/sessions",
		map[string]string{"repository": "orch-routes", "agent": "claude code", "prompt": "run go test ./..."})
	if code != 201 {
		t.Fatalf("start = %d %v", code, started)
	}
	worker, _ := started["id"].(string)
	if code, _ := call("POST", "/api/v1/orchestrator/sessions",
		map[string]string{"repository": "orch-routes", "agent": "no-such-agent", "prompt": "x"}); code != 422 {
		t.Errorf("start with an unknown agent = %d, want 422", code)
	}
	if code, _ := call("POST", "/api/v1/orchestrator/sessions",
		map[string]string{"repository": "no-such-repo", "agent": "claude code", "prompt": "x"}); code != 422 {
		t.Errorf("start in an unknown repository = %d, want 422", code)
	}
	for _, repo := range []string{"no-such-repo", "bad%00name", ".."} {
		if code, _ := call("GET", "/api/v1/orchestrator/sessions?repo="+repo, nil); code != 404 {
			t.Errorf("list ?repo=%s = %d, want 404", repo, code)
		}
	}
	long := strings.Repeat("x", 65537)
	if code, _ := call("POST", "/api/v1/orchestrator/sessions",
		map[string]string{"repository": "orch-routes", "agent": "claude code", "prompt": long}); code != 422 {
		t.Errorf("start with an over-long prompt = %d, want 422", code)
	}
	if code, _ := call("POST", "/api/v1/orchestrator/sessions/"+worker+"/messages",
		map[string]string{"text": long}); code != 422 {
		t.Errorf("send with an over-long text = %d, want 422", code)
	}

	// transcript with a cursor: the prompt is there; reading again from the
	// cursor returns nothing new.
	code, tr := call("GET", "/api/v1/orchestrator/sessions/"+worker+"/transcript", nil)
	if code != 200 || !strings.Contains(mustJSON(tr), "run go test") {
		t.Fatalf("transcript = %d %s", code, mustJSON(tr))
	}
	after := int64(tr["after"].(float64))
	_, tr2 := call("GET", "/api/v1/orchestrator/sessions/"+worker+"/transcript?after="+itoa(int(after)), nil)
	if lines, _ := tr2["lines"].([]any); len(lines) != 0 {
		t.Errorf("transcript after the cursor = %v, want nothing new", lines)
	}

	// send: a session mid-turn is busy (409: wait, then send); an idle one
	// takes the message.
	if code, _ := call("POST", "/api/v1/orchestrator/sessions/"+worker+"/messages", map[string]string{"text": "then run pnpm test"}); code != 409 {
		t.Errorf("send to a busy session = %d, want 409", code)
	}
	idle := f.cnvCreate(t, f.alice, "idle chat", "")
	if code, out := call("POST", "/api/v1/orchestrator/sessions/"+idle.ID+"/messages", map[string]string{"text": "run pnpm test"}); code != 202 {
		t.Errorf("send to an idle session = %d %v, want 202", code, out)
	}

	// answer: a prompt on the worker, refused while the level is off,
	// answered once it is routine.
	turn := f.mustActiveTurn(t, worker)
	f.cnvClaim(t, turn, f.worker, time.Hour)
	req := f.cnvAskPermission(t, f.orgID, f.project, worker, turn, "acp-route-1", time.Hour)
	f.exec(t, `UPDATE permission_requests SET tool_kind = 'execute', tool_title = 'go test ./...' WHERE id = $1::uuid`, req)

	code, refused := call("POST", "/api/v1/orchestrator/sessions/"+worker+"/prompts/"+req, map[string]string{"option_id": "allow_once"})
	if code != 403 || !strings.Contains(mustJSON(refused), "answer level off") {
		t.Errorf("answer with level off = %d %s, want 403 naming the level", code, mustJSON(refused))
	}
	f.exec(t, `UPDATE repositories SET orchestrator_answers = 'routine' WHERE id = $1::uuid`, repoID)
	code, answered := call("POST", "/api/v1/orchestrator/sessions/"+worker+"/prompts/"+req, map[string]string{"option_id": "allow_once"})
	if code != 200 || answered["decided_by_kind"] != "orchestrator" {
		t.Errorf("answer with level routine = %d %s, want 200 decided_by_kind orchestrator", code, mustJSON(answered))
	}
	_, tr3 := call("GET", "/api/v1/orchestrator/sessions/"+worker+"/transcript?after="+itoa(int(after)), nil)
	if !strings.Contains(mustJSON(tr3), "by the orchestrator") {
		t.Errorf("transcript after answering = %s, want the orchestrator's answer", mustJSON(tr3))
	}

	// wait: the turn is still running, so a 1-second wait times out.
	code, waited := call("GET", "/api/v1/orchestrator/sessions/"+worker+"/wait?timeout=1", nil)
	if code != 200 || waited["reason"] != "timeout" {
		t.Errorf("wait = %d %v, want timeout", code, waited["reason"])
	}

	// A revoked token stops working.
	if _, err := tokens.RevokeOrchestratorTokens(ctx, orch.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if code, _ := call("GET", "/api/v1/orchestrator/sessions", nil); code != 401 {
		t.Errorf("list with a revoked token = %d, want 401", code)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

var _ = http.MethodGet

// TestOpenOrchestratorAndAttribution: the browser route opens (creates once,
// then returns) the caller's orchestrator, 409 orchestrator_off without a
// profile; a chat the orchestrator starts or messages records the turn as
// submitted_via 'orchestrator' naming the orchestrator conversation, and the
// message.user event says so too.
func TestOpenOrchestratorAndAttribution(t *testing.T) {
	f := cnvSetup(t)
	ctx := f.ctx()
	caller := api.Caller{UserID: f.alice, OrganizationID: f.orgID}
	orchStore := APIOrchestratorSessionStore{S: f.store}

	if _, _, err := orchStore.OpenOrchestrator(ctx, caller, f.project); !errors.Is(err, api.ErrOrchestratorOff) {
		t.Fatalf("open without a profile: err=%v, want ErrOrchestratorOff", err)
	}
	profileID := f.cnvCreate(t, f.alice, "seed", "").AgentProfileID
	f.exec(t, `UPDATE projects SET orchestrator_profile_id = $2::uuid WHERE id = $1::uuid`, f.project, profileID)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `UPDATE projects SET orchestrator_profile_id = NULL WHERE id = $1::uuid`, f.project)
	})

	first, created, err := orchStore.OpenOrchestrator(ctx, caller, f.project)
	if err != nil || !created || first.Kind != "orchestrator" {
		t.Fatalf("first open: created=%v kind=%q err=%v", created, first.Kind, err)
	}
	again, created, err := orchStore.OpenOrchestrator(ctx, caller, f.project)
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("second open: id=%s created=%v err=%v, want %s existing", again.ID, created, err, first.ID)
	}

	sc := api.OrchestratorScope{ProjectID: f.project, ConversationID: first.ID}
	started, err := orchStore.CreateConversationAsOrchestrator(ctx, caller, sc, profileID, "worker chat", "run go test ./...", "")
	if err != nil || started.Kind != "chat" {
		t.Fatalf("start: kind=%q err=%v", started.Kind, err)
	}
	var via, viaConv string
	f.queryRow(t, `SELECT submitted_via, COALESCE(submitted_by_conversation_id::text,'') FROM conversation_turns WHERE conversation_id = $1::uuid`, started.ID).into(t, &via, &viaConv)
	if via != "orchestrator" || viaConv != first.ID {
		t.Fatalf("started turn via=%q conv=%q, want orchestrator/%s", via, viaConv, first.ID)
	}
	var payload string
	f.queryRow(t, `SELECT payload::text FROM domain_events WHERE conversation_id = $1::uuid AND type = 'conversation.message.user'`, started.ID).into(t, &payload)
	if !strings.Contains(payload, `"submitted_via": "orchestrator"`) && !strings.Contains(payload, `"submitted_via":"orchestrator"`) {
		t.Fatalf("message.user payload = %s, want submitted_via orchestrator", payload)
	}

	// Messaging another orchestrator, or itself, is not found.
	if _, err := orchStore.PostMessageAsOrchestrator(ctx, caller, sc, first.ID, "hi"); !errors.Is(err, api.ErrConversationNotFound) {
		t.Fatalf("message to itself: err=%v, want not found", err)
	}
	idle := f.cnvCreate(t, f.alice, "idle chat", "")
	turn, err := orchStore.PostMessageAsOrchestrator(ctx, caller, sc, idle.ID, "run pnpm test")
	if err != nil || turn.SubmittedVia != "orchestrator" || turn.SubmittedByConversationID == nil || *turn.SubmittedByConversationID != first.ID {
		t.Fatalf("message: err=%v turn=%+v", err, turn)
	}
	// A plain human message is unchanged.
	plain := f.cnvCreate(t, f.alice, "plain chat", "hello")
	f.queryRow(t, `SELECT submitted_via, COALESCE(submitted_by_conversation_id::text,'') FROM conversation_turns WHERE conversation_id = $1::uuid`, plain.ID).into(t, &via, &viaConv)
	if via != "human" || viaConv != "" {
		t.Fatalf("plain turn via=%q conv=%q", via, viaConv)
	}
}

// TestOrchestratorProfileMoveSwitchesOpenOrchestrators: moving the project's
// orchestrator to another profile switches its open orchestrator
// conversations (so the worker relaunches them on the new profile) and
// revokes their tokens; turning it off then makes minting refuse.
func TestOrchestratorProfileMoveSwitchesOpenOrchestrators(t *testing.T) {
	f := cnvSetup(t)
	ctx := f.ctx()
	caller := api.Caller{UserID: f.alice, OrganizationID: f.orgID}
	orchStore := APIOrchestratorSessionStore{S: f.store}
	first := f.cnvCreate(t, f.alice, "seed", "").AgentProfileID
	var second string
	if err := f.pool.QueryRow(ctx, `
		INSERT INTO agent_profiles (organization_id, name, launcher_id)
		VALUES ($1::uuid, 'Second orchestrator', 'pi') RETURNING id::text`, f.orgID).Scan(&second); err != nil {
		t.Fatalf("insert profile: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `UPDATE projects SET orchestrator_profile_id = NULL WHERE id = $1::uuid`, f.project)
	})
	f.exec(t, `UPDATE projects SET orchestrator_profile_id = $2::uuid WHERE id = $1::uuid`, f.project, first)
	orch, _, err := orchStore.OpenOrchestrator(ctx, caller, f.project)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	tokens := &OrchestratorTokenStore{Pool: f.pool}
	tok, _, err := tokens.MintOrchestratorToken(ctx, f.project, orch.ID, f.alice, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	pc := Caller{UserID: f.alice, OrganizationID: f.orgID, IsOrgAdmin: true}
	p, err := f.events.GetProject(ctx, pc, f.project)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	p, err = f.events.SetProjectSettings(ctx, pc, f.project, ProjectSettings{OrchestratorProfileSet: true, OrchestratorProfileID: &second}, p.Version)
	if err != nil {
		t.Fatalf("move: %v", err)
	}
	var now string
	if err := f.pool.QueryRow(ctx, `SELECT agent_profile_id::text FROM conversations WHERE id = $1::uuid`, orch.ID).Scan(&now); err != nil || now != second {
		t.Fatalf("orchestrator profile after move = %q (%v), want %s", now, err, second)
	}
	if _, err := tokens.ResolveOrchestratorToken(ctx, tok); !errors.Is(err, ErrOrchestratorTokenInvalid) {
		t.Fatalf("token after move: err=%v, want invalid", err)
	}
	// A turn stamped with the old profile gets no token for it.
	if _, _, err := tokens.MintOrchestratorTokenOnProfile(ctx, f.project, orch.ID, f.alice, first, time.Hour); err == nil {
		t.Fatal("minted a token for a session launching the old profile")
	}
	if _, _, err := tokens.MintOrchestratorTokenOnProfile(ctx, f.project, orch.ID, f.alice, second, time.Hour); err != nil {
		t.Fatalf("mint on the new profile: %v", err)
	}

	if _, err := f.events.SetProjectSettings(ctx, pc, f.project, ProjectSettings{OrchestratorProfileSet: true}, p.Version); err != nil {
		t.Fatalf("turn off: %v", err)
	}
	if _, _, err := tokens.MintOrchestratorToken(ctx, f.project, orch.ID, f.alice, time.Hour); err == nil {
		t.Fatal("minting with the orchestrator off succeeded")
	}

	// Its creator cannot swap the orchestrator's agent or scope: the project
	// settings choose them. A conversation whose profile is not the project's
	// orchestrator profile gets no token.
	f.exec(t, `UPDATE projects SET orchestrator_profile_id = $2::uuid WHERE id = $1::uuid`, f.project, second)
	cc := Caller{UserID: f.alice, OrganizationID: f.orgID}
	if _, err := f.store.SwitchAgent(ctx, cc, orch.ID, first); !errors.Is(err, ErrConversationForbidden) {
		t.Fatalf("switch orchestrator agent: err=%v, want ErrConversationForbidden", err)
	}
	f.exec(t, `UPDATE conversations SET agent_profile_id = $2::uuid WHERE id = $1::uuid`, orch.ID, first)
	if _, _, err := tokens.MintOrchestratorToken(ctx, f.project, orch.ID, f.alice, time.Hour); err == nil {
		t.Fatal("minted a token for an orchestrator on another profile")
	}
}
