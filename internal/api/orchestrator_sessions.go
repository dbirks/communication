package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dbirks/communication/internal/events"
)

// ErrOrchestratorAnswerRefused is the store refusing an orchestrator answer
// (answer level, or an orchestrator target). The wrapped text is the reason.
var ErrOrchestratorAnswerRefused = errors.New("api: orchestrator may not answer this prompt")

// ErrOrchestratorOff: the project names no orchestrator profile.
var ErrOrchestratorOff = errors.New("api: this project has no orchestrator")

// OrchestratorRepositoryView is one project repository as the orchestrator
// sees it: its name (what `start` takes) and how far it may answer prompts.
type OrchestratorRepositoryView struct {
	Name    string `json:"name"`
	Answers string `json:"orchestrator_answers"`
}

// OrchestratorSessionStore is the store surface only the orchestrator routes
// need on top of ConversationStore (ADR-0095).
type OrchestratorSessionStore interface {
	// ConversationKinds maps every conversation id of the project to its kind
	// (chat | orchestrator).
	ConversationKinds(ctx context.Context, c Caller, projectID string) (map[string]string, error)
	// OrchestratorRepositories lists the project's repositories with their
	// answer levels.
	OrchestratorRepositories(ctx context.Context, c Caller, projectID string) ([]OrchestratorRepositoryView, error)
	// DecidePermissionAsOrchestrator answers a prompt for c, refused with
	// ErrOrchestratorAnswerRefused unless the target's repository allows it.
	DecidePermissionAsOrchestrator(ctx context.Context, c Caller, sc OrchestratorScope, conversationID, requestID, optionID string) (PermissionRequestView, error)
	// PostMessageAsOrchestrator and CreateConversationAsOrchestrator are the
	// browser routes' writes, recorded as sent by the orchestrator.
	PostMessageAsOrchestrator(ctx context.Context, c Caller, sc OrchestratorScope, conversationID, text string) (ConversationTurnView, error)
	CreateConversationAsOrchestrator(ctx context.Context, c Caller, sc OrchestratorScope, profileID, title, prompt, repository string) (ConversationView, error)
	// OpenOrchestrator returns (creating on first use) c's orchestrator in
	// the project; ErrOrchestratorOff when the project has none.
	OpenOrchestrator(ctx context.Context, c Caller, projectID string) (ConversationView, bool, error)
}

// OrchestratorJournal is the caller-checked journal read (the SSE stream's).
type OrchestratorJournal interface {
	ConversationEventsAfter(ctx context.Context, c Caller, conversationID string, afterSeq int64, limit int) ([]events.Envelope, error)
}

type orchHandlers struct {
	srv     *Server
	cnv     *cnvHandlers
	store   ConversationStore
	journal OrchestratorJournal
	orch    OrchestratorSessionStore
	// pollEvery is how often wait re-reads the session; tests shorten it.
	pollEvery time.Duration
}

// Bounds for one orchestrator call.
const (
	orchMaxWait          = 10 * time.Minute
	orchDefaultWait      = 5 * time.Minute
	orchTranscriptPage   = 500
	orchMaxTranscriptLen = 64 << 10
)

// RegisterOrchestratorSessions installs the ADR-0095 session tools under
// /api/v1/orchestrator/. Every route acts AS the token's owner, inside the
// token's project, through the same store calls as the browser routes.
func RegisterOrchestratorSessions(s *Server, store ConversationStore, profiles ProfileStore, journal OrchestratorJournal, orch OrchestratorSessionStore) {
	h := &orchHandlers{
		srv:       s,
		cnv:       &cnvHandlers{store: store, profiles: profiles, srv: s},
		store:     store,
		journal:   journal,
		orch:      orch,
		pollEvery: 2 * time.Second,
	}
	s.HandleOrchestrator("GET /api/v1/orchestrator/project", http.HandlerFunc(h.project))
	s.HandleOrchestrator("GET /api/v1/orchestrator/sessions", http.HandlerFunc(h.list))
	s.HandleOrchestrator("POST /api/v1/orchestrator/sessions", http.HandlerFunc(h.start))
	s.HandleOrchestrator("GET /api/v1/orchestrator/sessions/{id}", http.HandlerFunc(h.get))
	s.HandleOrchestrator("GET /api/v1/orchestrator/sessions/{id}/transcript", http.HandlerFunc(h.transcript))
	s.HandleOrchestrator("POST /api/v1/orchestrator/sessions/{id}/messages", http.HandlerFunc(h.send))
	s.HandleOrchestrator("GET /api/v1/orchestrator/sessions/{id}/wait", http.HandlerFunc(h.wait))
	s.HandleOrchestrator("POST /api/v1/orchestrator/sessions/{id}/prompts/{requestId}", http.HandlerFunc(h.answer))
	// The browser's door to the orchestrator (session cookie + CSRF).
	s.HandleAuthed("POST /api/v1/projects/{projectId}/orchestrator", http.HandlerFunc(h.open))
}

func (h *orchHandlers) open(w http.ResponseWriter, r *http.Request) {
	c, ok := h.cnv.caller(w, r)
	if !ok {
		return
	}
	projectID := r.PathValue("projectId")
	if !validUUID(projectID) {
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such project.")
		return
	}
	view, created, err := h.orch.OpenOrchestrator(r.Context(), c, projectID)
	if errors.Is(err, ErrOrchestratorOff) {
		ghiProblem(w, http.StatusConflict, "orchestrator_off", "Orchestrator Off",
			"This project has no orchestrator. A maintainer can choose its agent in the project settings.")
		return
	}
	if err != nil {
		h.cnv.fail(w, r, c, cnvAtProject("orchestrator.open", projectID), err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	WriteJSON(w, status, view)
}

func (h *orchHandlers) scope(w http.ResponseWriter, r *http.Request) (Caller, OrchestratorScope, bool) {
	c, ok := h.cnv.caller(w, r)
	if !ok {
		return Caller{}, OrchestratorScope{}, false
	}
	sc, ok := OrchestratorScopeFrom(r.Context())
	if !ok {
		WriteProblem(w, http.StatusUnauthorized, "Unauthenticated", "The orchestrator token is not valid.")
		return Caller{}, OrchestratorScope{}, false
	}
	return c, sc, true
}

// tokenStillValid re-resolves the request's bearer token. Without a resolver
// (tests that stub the middleware) it trusts the original check. The results
// say whether the token is still valid and, separately, whether the resolver
// could not decide at all: only an invalid-token answer is 401, an outage is
// 503 — the same split the middleware makes, never a fake "your token is bad".
func (h *orchHandlers) tokenStillValid(r *http.Request) (valid, unavailable bool) {
	if h.srv == nil || h.srv.orchestrator == nil {
		return true, false
	}
	token, ok := bearerToken(r)
	if !ok {
		return false, false
	}
	p, sc, err := h.srv.orchestrator.ResolveOrchestrator(r.Context(), token)
	switch {
	case errors.Is(err, ErrUnauthenticated):
		return false, false
	case err != nil:
		return false, true
	case p == nil || p.UserID == "" || sc.ConversationID == "":
		return false, false
	}
	return true, false
}

// target resolves a session id the orchestrator may act on: a chat of its own
// project. Its own conversation, another orchestrator, or anything outside the
// project answers 404 — never a hint that the id exists. action names the
// calling route's action — the same name its fail() calls audit under — so the
// denial row says which route was refused.
func (h *orchHandlers) target(w http.ResponseWriter, r *http.Request, c Caller, sc OrchestratorScope, action string) (ConversationView, bool) {
	id := r.PathValue("id")
	notFound := func() (ConversationView, bool) {
		// Every 404 arm here is a scope refusal on the bearer surface: it writes
		// the same audit_events outcome='denied' row the browser routes write
		// (ADR-0014 § 3) through the shared helper, then answers 404. The row is
		// attributed to the TOKEN'S OWN project and organization (the
		// orchestrator scope) — never to the requested id's project — so probing
		// another project's conversation cannot write a denial into that
		// project's audit trail. The requested id goes into the detail only when
		// it is a valid UUID; a malformed id says "malformed id". The 404 body is
		// byte-identical across every arm.
		detail := "malformed id"
		if validUUID(id) {
			detail = fmt.Sprintf("no such session %s in this project, or the orchestrator may not target it", id)
		}
		h.cnv.denied(w, r, c, cnvAtProject(action, sc.ProjectID), detail)
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such session in this project.")
		return ConversationView{}, false
	}
	if !validUUID(id) || id == sc.ConversationID {
		return notFound()
	}
	view, err := h.store.GetConversation(r.Context(), c, id)
	if err != nil {
		if errors.Is(err, ErrConversationNotFound) || errors.Is(err, ErrConversationForbidden) {
			return notFound()
		}
		h.cnv.fail(w, r, c, cnvAtConversation(action, id), err)
		return ConversationView{}, false
	}
	if view.ProjectID != sc.ProjectID {
		return notFound()
	}
	kinds, err := h.orch.ConversationKinds(r.Context(), c, sc.ProjectID)
	if err != nil {
		h.cnv.fail(w, r, c, cnvAtConversation(action, id), err)
		return ConversationView{}, false
	}
	if kinds[id] == "orchestrator" {
		return notFound()
	}
	return view, true
}

// --- project ----------------------------------------------------------------

type orchProjectView struct {
	ProjectID    string                       `json:"project_id"`
	Repositories []OrchestratorRepositoryView `json:"repositories"`
	Agents       []orchAgentView              `json:"agents"`
}

type orchAgentView struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Launcher string `json:"launcher"`
}

func (h *orchHandlers) project(w http.ResponseWriter, r *http.Request) {
	c, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	repos, err := h.orch.OrchestratorRepositories(r.Context(), c, sc.ProjectID)
	if err != nil {
		h.cnv.fail(w, r, c, cnvAtProject("orchestrator.project", sc.ProjectID), err)
		return
	}
	out := orchProjectView{ProjectID: sc.ProjectID, Repositories: repos, Agents: []orchAgentView{}}
	if h.cnv.profiles != nil {
		ps, err := h.cnv.profiles.ListAgentProfiles(r.Context(), c)
		if err != nil {
			h.cnv.fail(w, r, c, cnvAtProject("orchestrator.project", sc.ProjectID), err)
			return
		}
		for _, p := range ps {
			out.Agents = append(out.Agents, orchAgentView{ID: p.ID, Name: p.Name, Launcher: p.LauncherID})
		}
	}
	WriteJSON(w, http.StatusOK, out)
}

// --- list -------------------------------------------------------------------

type orchSessionRow struct {
	ID             string    `json:"id"`
	Title          string    `json:"title"`
	Repository     string    `json:"repository,omitempty"`
	AgentProfileID string    `json:"agent_profile_id"`
	State          string    `json:"state"`
	PendingPrompt  bool      `json:"pending_prompt"`
	StartedBy      string    `json:"started_by,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// orchState is the one-word state the orchestrator reasons about.
func orchState(hasActiveTurn, pendingPrompt bool, status string) string {
	switch {
	case pendingPrompt:
		return "waiting"
	case hasActiveTurn:
		return "running"
	case status == "archived":
		return "archived"
	default:
		return "idle"
	}
}

func (h *orchHandlers) list(w http.ResponseWriter, r *http.Request) {
	c, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	// The browser list's shape check (ADR-0067): junk (a NUL, a path) never
	// reaches the lookup. Answered 404 like any name the project lacks.
	if repo != "" && (repo == "." || repo == ".." || !prjRepoNamePattern.MatchString(repo)) {
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such repository in this project.")
		return
	}
	rows, err := h.store.ListConversations(r.Context(), c, sc.ProjectID, "", "", repo)
	if err != nil {
		h.orchFail(w, r, c, cnvAtProject("orchestrator.sessions.list", sc.ProjectID), err)
		return
	}
	kinds, err := h.orch.ConversationKinds(r.Context(), c, sc.ProjectID)
	if err != nil {
		h.orchFail(w, r, c, cnvAtProject("orchestrator.sessions.list", sc.ProjectID), err)
		return
	}
	out := []orchSessionRow{}
	for _, row := range rows {
		if kinds[row.ID] == "orchestrator" || row.ID == sc.ConversationID {
			continue
		}
		s := orchSessionRow{
			ID: row.ID, Title: row.Title, AgentProfileID: row.AgentProfileID,
			State:         orchState(row.HasActiveTurn, row.PendingPermission, row.Status),
			PendingPrompt: row.PendingPermission, UpdatedAt: row.UpdatedAt,
		}
		if row.RepositoryName != nil {
			s.Repository = *row.RepositoryName
		}
		if row.CreatedByDisplay != nil {
			s.StartedBy = *row.CreatedByDisplay
		}
		if state != "" && s.State != state {
			continue
		}
		out = append(out, s)
	}
	WriteJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

// --- start ------------------------------------------------------------------

type orchStartBody struct {
	Repository string `json:"repository"`
	Agent      string `json:"agent"`
	Prompt     string `json:"prompt"`
	Title      string `json:"title"`
}

func (h *orchHandlers) start(w http.ResponseWriter, r *http.Request) {
	c, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	var body orchStartBody
	if err := DecodeJSON(r, &body); err != nil {
		cnvInvalid(w, "The body must be JSON with repository, agent, prompt and an optional title.")
		return
	}
	body.Prompt = strings.TrimSpace(body.Prompt)
	if body.Prompt == "" {
		cnvInvalid(w, "prompt is required.")
		return
	}
	// The same caps as the browser routes: the store relies on the handler
	// to refuse longer text (an over-long value would be a 500 there).
	if utf8.RuneCountInString(body.Prompt) > cnvMaxPromptLen {
		cnvInvalid(w, fmt.Sprintf("prompt must be at most %d characters.", cnvMaxPromptLen))
		return
	}
	if orchCarriesToken(body.Prompt) || orchCarriesToken(body.Title) {
		cnvInvalid(w, orchTokenRefusal)
		return
	}
	if utf8.RuneCountInString(strings.TrimSpace(body.Title)) > cnvMaxTitleLen {
		cnvInvalid(w, fmt.Sprintf("title must be at most %d characters.", cnvMaxTitleLen))
		return
	}
	profileID, err := h.resolveAgent(r.Context(), c, body.Agent)
	if err != nil {
		cnvInvalid(w, err.Error())
		return
	}
	title := strings.TrimSpace(body.Title)
	if title == "" {
		title = orchTitleFrom(body.Prompt)
	}
	view, err := h.orch.CreateConversationAsOrchestrator(r.Context(), c, sc, profileID, title, body.Prompt, strings.TrimSpace(body.Repository))
	if err != nil {
		h.orchFail(w, r, c, cnvAtProject("orchestrator.sessions.start", sc.ProjectID), err)
		return
	}
	WriteJSON(w, http.StatusCreated, map[string]any{"id": view.ID, "title": view.Title, "agent": view.AgentProfileName})
}

// orchFail is cnv.fail for the project-scoped session routes, except that an
// unknown repository name is input, not a refused access: 404 with no denial
// row (ADR-0095 note 13). The list filter returns that error; a start with an
// unknown repository fails the store's validation first (422, no row).
func (h *orchHandlers) orchFail(w http.ResponseWriter, r *http.Request, c Caller, target cnvTarget, err error) {
	if errors.Is(err, ErrConversationRepositoryNotFound) {
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such repository in this project.")
		return
	}
	h.cnv.fail(w, r, c, target, err)
}

// resolveAgent takes a profile id or a case-insensitive profile name.
func (h *orchHandlers) resolveAgent(ctx context.Context, c Caller, agent string) (string, error) {
	agent = strings.TrimSpace(agent)
	if agent == "" {
		return "", errors.New("agent is required: a profile name or id (GET /api/v1/orchestrator/project lists them).")
	}
	if h.cnv.profiles == nil {
		return agent, nil
	}
	ps, err := h.cnv.profiles.ListAgentProfiles(ctx, c)
	if err != nil {
		return "", err
	}
	var names []string
	for _, p := range ps {
		if p.ID == agent || strings.EqualFold(p.Name, agent) {
			return p.ID, nil
		}
		names = append(names, p.Name)
	}
	return "", fmt.Errorf("no agent profile %q; choose one of: %s", agent, strings.Join(names, ", "))
}

func orchTitleFrom(prompt string) string {
	line := strings.TrimSpace(strings.SplitN(prompt, "\n", 2)[0])
	if r := []rune(line); len(r) > 60 {
		line = string(r[:59]) + "…"
	}
	return line
}

// --- get / send -------------------------------------------------------------

type orchSessionView struct {
	ID             string                  `json:"id"`
	Title          string                  `json:"title"`
	Repository     string                  `json:"repository,omitempty"`
	Agent          string                  `json:"agent"`
	State          string                  `json:"state"`
	PendingPrompts []PermissionRequestView `json:"pending_prompts"`
}

func orchView(v ConversationView) orchSessionView {
	out := orchSessionView{
		ID: v.ID, Title: v.Title, Agent: v.AgentProfileName,
		State:          orchState(v.ActiveTurn != nil, len(v.PendingPermissions) > 0, v.Status),
		PendingPrompts: v.PendingPermissions,
	}
	if out.PendingPrompts == nil {
		out.PendingPrompts = []PermissionRequestView{}
	}
	if v.RepositoryName != nil {
		out.Repository = *v.RepositoryName
	}
	return out
}

func (h *orchHandlers) get(w http.ResponseWriter, r *http.Request) {
	c, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	view, ok := h.target(w, r, c, sc, "orchestrator.sessions.get")
	if !ok {
		return
	}
	WriteJSON(w, http.StatusOK, orchView(view))
}

type orchSendBody struct {
	Text string `json:"text"`
}

func (h *orchHandlers) send(w http.ResponseWriter, r *http.Request) {
	c, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	view, ok := h.target(w, r, c, sc, "orchestrator.sessions.send")
	if !ok {
		return
	}
	var body orchSendBody
	if err := DecodeJSON(r, &body); err != nil || strings.TrimSpace(body.Text) == "" {
		cnvInvalid(w, "text is required.")
		return
	}
	if utf8.RuneCountInString(body.Text) > cnvMaxPromptLen {
		cnvInvalid(w, fmt.Sprintf("text must be at most %d characters.", cnvMaxPromptLen))
		return
	}
	if orchCarriesToken(body.Text) {
		cnvInvalid(w, orchTokenRefusal)
		return
	}
	turn, err := h.orch.PostMessageAsOrchestrator(r.Context(), c, sc, view.ID, body.Text)
	if err != nil {
		h.cnv.fail(w, r, c, cnvAtConversation("orchestrator.sessions.send", view.ID), err)
		return
	}
	WriteJSON(w, http.StatusAccepted, map[string]any{"turn_id": turn.ID, "status": turn.Status})
}

// --- wait -------------------------------------------------------------------

func (h *orchHandlers) wait(w http.ResponseWriter, r *http.Request) {
	c, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	view, ok := h.target(w, r, c, sc, "orchestrator.sessions.wait")
	if !ok {
		return
	}
	timeout, ok := orchWaitTimeout(r.URL.Query().Get("timeout"))
	if !ok {
		cnvInvalid(w, "timeout is a whole number of seconds, at least 1.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	for {
		st := orchView(view)
		switch st.State {
		case "waiting":
			WriteJSON(w, http.StatusOK, map[string]any{"reason": "prompt_pending", "session": st})
			return
		case "idle", "archived":
			WriteJSON(w, http.StatusOK, map[string]any{"reason": "turn_ended", "session": st})
			return
		}
		select {
		case <-ctx.Done():
			WriteJSON(w, http.StatusOK, map[string]any{"reason": "timeout", "session": st})
			return
		case <-time.After(h.pollEvery):
		}
		// A long wait re-checks its token each poll: a revoked or expired
		// token (session closed, orchestrator turned off) ends the wait. A
		// resolver that cannot decide (a store outage) is 503 like the
		// middleware — never a 401 blaming the caller's token.
		valid, unavailable := h.tokenStillValid(r)
		if !valid {
			if unavailable {
				WriteProblem(w, http.StatusServiceUnavailable, "Authentication Unavailable",
					"The server could not verify the orchestrator token. Try again shortly.")
			} else {
				WriteProblem(w, http.StatusUnauthorized, "Unauthenticated", "The orchestrator token is not valid.")
			}
			return
		}
		next, err := h.store.GetConversation(ctx, c, view.ID)
		if err != nil {
			if ctx.Err() != nil {
				WriteJSON(w, http.StatusOK, map[string]any{"reason": "timeout", "session": st})
				return
			}
			h.cnv.fail(w, r, c, cnvAtConversation("orchestrator.sessions.wait", view.ID), err)
			return
		}
		view = next
	}
}

// --- answer -----------------------------------------------------------------

func (h *orchHandlers) answer(w http.ResponseWriter, r *http.Request) {
	c, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	view, ok := h.target(w, r, c, sc, "orchestrator.sessions.answer")
	if !ok {
		return
	}
	requestID := r.PathValue("requestId")
	if !validUUID(requestID) {
		// Audited like every bearer-surface denial (token's own project).
		h.cnv.denied(w, r, c, cnvAtProject("orchestrator.sessions.answer", sc.ProjectID), "malformed prompt id")
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such prompt.")
		return
	}
	var body cnvPermissionBody
	if err := DecodeJSON(r, &body); err != nil || strings.TrimSpace(body.OptionID) == "" {
		cnvInvalid(w, "option_id is required (one of the prompt's options).")
		return
	}
	p, err := h.orch.DecidePermissionAsOrchestrator(r.Context(), c, sc, view.ID, requestID, body.OptionID)
	if errors.Is(err, ErrOrchestratorAnswerRefused) {
		// The refusal is audited like every other denied write (ADR-0014 § 3);
		// the store's wrapped reason is logged, the 403 text is unchanged.
		detail := cnvSentinelDetail(err, ErrOrchestratorAnswerRefused)
		reason := detail
		if reason == "" {
			reason = "the prompt's repository does not allow orchestrator answers"
		}
		h.cnv.denied(w, r, c, cnvAtConversation("orchestrator.sessions.answer", view.ID), reason)
		WriteProblem(w, http.StatusForbidden, "Not Allowed", detail)
		return
	}
	if err != nil {
		h.cnv.fail(w, r, c, cnvAtConversation("orchestrator.sessions.answer", view.ID), err)
		return
	}
	WriteJSON(w, http.StatusOK, p)
}

// --- transcript -------------------------------------------------------------

type orchTranscript struct {
	Lines []string `json:"lines"`
	// After is the cursor for the next read: pass it back as ?after= to get
	// only what happened since.
	After     int64 `json:"after"`
	Truncated bool  `json:"truncated,omitempty"`
}

func (h *orchHandlers) transcript(w http.ResponseWriter, r *http.Request) {
	c, sc, ok := h.scope(w, r)
	if !ok {
		return
	}
	view, ok := h.target(w, r, c, sc, "orchestrator.sessions.transcript")
	if !ok {
		return
	}
	var after int64
	if v := r.URL.Query().Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			cnvInvalid(w, "after is the cursor a previous read returned.")
			return
		}
		after = n
	}
	out, err := orchReadTranscript(r.Context(), c, h.journal, view.ID, after)
	if err != nil {
		h.cnv.fail(w, r, c, cnvAtConversation("orchestrator.sessions.transcript", view.ID), err)
		return
	}
	WriteJSON(w, http.StatusOK, out)
}

// orchReadTranscript assembles up to orchMaxTranscriptLen bytes of transcript
// lines from `after` onward. When the FIRST line of a fresh read alone exceeds
// the budget, that line is cut to the budget and the cursor advances past it:
// a single oversized line must not stall every later read forever. Otherwise
// the read stops before the offending line and `After` stays at the previous
// event, so the next read resumes there.
func orchReadTranscript(ctx context.Context, c Caller, j OrchestratorJournal, conversationID string, after int64) (orchTranscript, error) {
	out := orchTranscript{Lines: []string{}, After: after}
	size := 0
	for page := 0; page < 20; page++ {
		envs, err := j.ConversationEventsAfter(ctx, c, conversationID, out.After, orchTranscriptPage)
		if err != nil {
			return out, err
		}
		for _, e := range envs {
			if line := orchLine(e); line != "" {
				if size+len(line) > orchMaxTranscriptLen {
					if size == 0 {
						// The line alone exceeds the budget: cut it and move past it.
						out.Lines = append(out.Lines, orchCutLine(line))
						out.After = e.GlobalSeq
						out.Truncated = true
						return out, nil
					}
					out.Truncated = true
					return out, nil
				}
				size += len(line)
				out.Lines = append(out.Lines, line)
			}
			out.After = e.GlobalSeq
		}
		if len(envs) < orchTranscriptPage {
			return out, nil
		}
	}
	// The 20-page cap was spent on full pages: one cheap probe says whether
	// events remain. A probe that cannot decide (a journal error) fails closed:
	// truncated: true, never a complete read that might be missing events.
	more, err := j.ConversationEventsAfter(ctx, c, conversationID, out.After, 1)
	if errors.Is(err, ErrConversationNotFound) || errors.Is(err, ErrConversationForbidden) {
		// Access ended mid-read: refuse exactly as a page read would.
		return orchTranscript{}, err
	}
	if err != nil || len(more) > 0 {
		out.Truncated = true
	}
	return out, nil
}

// orchWaitTimeout parses ?timeout (a whole number of seconds). Only values
// ABOVE the cap are clamped, and only BEFORE any Duration math: a huge value
// (a 9223372037-style overflow attempt) must never reach
// time.Duration(secs)*time.Second — the product would wrap negative and the
// wait would end instantly. A non-positive value is invalid, not a default:
// api/openapi.yaml declares minimum: 1, and the CLI's `wait --timeout 0` relies
// on the 422. ok is false for values that are not whole seconds or are
// non-positive.
func orchWaitTimeout(v string) (time.Duration, bool) {
	if v == "" {
		return orchDefaultWait, true
	}
	secs, err := strconv.Atoi(v)
	if err != nil || secs < 1 {
		return 0, false
	}
	const maxSecs = int(orchMaxWait / time.Second)
	if secs > maxSecs {
		return orchMaxWait, true
	}
	return time.Duration(secs) * time.Second, true
}

// orchCutLine cuts `line` to orchMaxTranscriptLen bytes on a rune boundary and
// appends the truncation marker.
func orchCutLine(line string) string {
	const suffix = "… (line truncated)"
	if len(line) <= orchMaxTranscriptLen {
		return line
	}
	keep := orchMaxTranscriptLen - len(suffix)
	for keep > 0 && !utf8.ValidString(line[:keep]) {
		keep--
	}
	return line[:keep] + suffix
}

// orchUserLabel names who sent a conversation.message.user. The payload's
// submitted_via is "orchestrator" for an orchestrator's message and empty
// otherwise (ADR-0062 § 4); "[you]" would be wrong for messages other
// people typed.
func orchUserLabel(submittedVia string) string {
	if submittedVia == "orchestrator" {
		return "[orchestrator]"
	}
	return "[person]"
}

// orchLine renders one journal event as one plain-text transcript line, or ""
// for events that carry nothing an orchestrator reads (deltas are folded by
// the agent's final message, sandbox and workspace bookkeeping is skipped).
func orchLine(e events.Envelope) string {
	var p map[string]any
	switch v := e.Payload.(type) {
	case map[string]any:
		p = v
	case json.RawMessage:
		_ = json.Unmarshal(v, &p)
	case []byte:
		_ = json.Unmarshal(v, &p)
	default:
		if b, err := json.Marshal(v); err == nil {
			_ = json.Unmarshal(b, &p)
		}
	}
	str := func(k string) string {
		if v, ok := p[k].(string); ok {
			return v
		}
		return ""
	}
	switch e.Type {
	case events.TypeConversationMessageUser:
		return orchUserLabel(str("submitted_via")) + " " + str("text")
	case events.TypeConversationMessageAgent:
		if final, _ := p["final"].(bool); !final && str("text") == "" {
			return ""
		}
		return "[agent] " + str("text")
	case events.TypeConversationToolCall:
		return ""
	case events.TypeConversationToolUpdate:
		st := str("status")
		if st != "completed" && st != "failed" {
			return ""
		}
		line := fmt.Sprintf("[tool %s] %s", st, str("title"))
		// The journal's own bounded, redacted preview — what a person watching
		// the chat sees — so the orchestrator can report a test summary.
		if out := strings.TrimSpace(str("output_preview")); out != "" {
			line += "\n" + out
			if tb, _ := p["truncated"].(bool); tb {
				line += "\n(output truncated)"
			}
		}
		return line
	case events.TypeConversationPermissionRequested:
		return fmt.Sprintf("[prompt %s] %s (%s)", str("permission_request_id"), str("title"), str("kind"))
	case events.TypeConversationPermissionDecided:
		who := "a person"
		if str("decided_by_kind") == "orchestrator" {
			who = "the orchestrator"
		}
		return fmt.Sprintf("[prompt %s] %s by %s: %s", str("permission_request_id"), str("status"), who, str("decision_option_id"))
	case events.TypeConversationTurnCompleted:
		return "[turn ended] " + str("stop_reason")
	case events.TypeConversationTurnCancelled:
		return "[turn cancelled]"
	case events.TypeConversationTurnInterrupted:
		return "[turn interrupted] " + str("reason")
	case events.TypeConversationEnvironmentFailed:
		return strings.TrimSpace(fmt.Sprintf("[environment failed] %s from %s: %s", str("kind"), str("file"), str("error")))
	case events.TypeConversationTurnFailed:
		return "[turn failed] " + strings.TrimSpace(str("stop_reason")+" "+str("message"))
	case "conversation.environment.prepared":
		cached := ""
		if c, _ := p["cached"].(bool); c {
			cached = ", cached"
		}
		return fmt.Sprintf("[environment] %s from %s%s", str("kind"), str("file"), cached)
	}
	return ""
}

// orchTokenInText is an orchestrator token, or 16+ characters of one, in text
// the orchestrator sends: stored verbatim, it would be readable by everyone
// who can read the target chat and handed to that chat's agent.
var orchTokenInText = regexp.MustCompile(`cot_[A-Za-z0-9_-]{16,}`)

const orchTokenRefusal = "The text contains an orchestrator token (cot_…); tokens are never sent to another chat."

func orchCarriesToken(text string) bool { return orchTokenInText.MatchString(text) }
