package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/authz"
	"github.com/dbirks/communication/internal/events"
)

// These tests pin what a browser can observe on the M2 conversation surface:
// which status a role gets, what a 409 body must carry, and that the internal
// lease machinery stays server-side. The database semantics behind them — CAS,
// the one-active-turn index, transcript replay and gap-safety — are proven
// against a real PostgreSQL in internal/store/postgres/conversations_test.go.
//
// The fake is a *policy* fake: it answers like the store answers, including the
// conflicts, so a handler that stopped asking the store a question would fail
// here rather than discover it in production.

const (
	cnvTProject = "01987a6c-4d5e-7f1a-9b2c-3d4e5f6a7b80"
	cnvTConv    = "01987a70-1111-7000-8000-abcdef012345"
	cnvTTurn    = "01987a73-4444-7000-8000-abcdef012345"
	cnvTProfile = "01987a71-2222-7000-8000-abcdef012345"
	cnvTPerms   = "01987a72-3333-7000-8000-abcdef012345"
	cnvTUserA   = "u-a"
	cnvTUserB   = "u-b"
)

// --- fake store ---------------------------------------------------------

type cnvFakeStore struct {
	chat     ConversationView
	profiles []AgentProfileView

	profileCreated []AgentProfileCreateInput
	profilePatched []cnvProfilePatchCall
	// restoredVersions records the restore writes the handler made (ADR-0058:
	// restore version n is a new write whose snapshot equals version n's).
	restoredVersions []cnvVersionRestoreCall
	// versionConflict makes the fake answer a restore the way the real store
	// answers a stale optimistic-concurrency token (ADR-0058).
	versionConflict bool

	myRole     string
	controller string
	version    int

	created  []cnvCreateCall
	messaged []cnvMessageCall
	// mailAsked records the ADR-0072 § 9 composer @-asks the handler made,
	// so a test can prove the route forwarded repo+question unchanged.
	mailAsked []cnvMailAskCall
	// mailToErr scripts a store-side refusal on the @-ask arm (the setting
	// off, the cap, the depth rule) — everything the fake cannot see in its
	// own fields.
	mailToErr error
	taken     []int
	returned  []int
	cancelled int
	// switched records the ADR-0068 switch writes the handler made, so a test
	// can prove the route forwarded the body unchanged.
	switched []cnvSwitchCall
	// scoped records the ADR-0067 amendment scope writes the handler made,
	// same purpose: the PATCH body must reach the store verbatim ("" = the
	// whole project).
	scoped []cnvScopeCall
	// repoIDs is the fake project's repositories as ids (ADR-0067 amendment):
	// the changeScope route speaks ids, and the fake answers a well-formed id
	// outside this set the way the real store does — 422
	// repository_not_in_project, identically for every foreign id.
	repoIDs map[string]string
	decided []cnvDecideCall
	denied  []cnvDenial
	// authFails flips visibility: the fake answers every read as the store
	// answers a non-member, which is the only way to test that 404 (not 403) is
	// what an outsider sees on every route.
	authFails bool
	customErr error
	// decideConflict makes the fake answer the way the store answers a decision
	// on a request that is already answered: a conflict naming the request, not
	// a second write.
	decideConflict bool
	eventsRead     int
	// lastListOrigin and lastListQuery are the ADR-0043 filters the handler
	// forwarded, so a test can prove the query string reached the store
	// unchanged. lastListRepository is ADR-0067's repository filter, same
	// purpose.
	lastListOrigin     string
	lastListQuery      string
	lastListRepository string
	// repos is the set of repository NAMES the fake's project has (ADR-0067).
	// The fake answers a filter or a create binding like the real store: a
	// well-formed name outside the set is ErrConversationRepositoryNotFound
	// (404) on the list and ErrConversationValidation (422) on the create —
	// the two arms differ on purpose, and a handler that flattened them would
	// fail here.
	repos []string
	// listRepositoryID/listRepositoryName/listLastLine are the ADR-0065
	// fields a test stamps onto the fake's one list row; the handler test
	// then reads them back off the wire. Unset = the thread is unbound
	// and/or the agent is silent, which the route must answer as nulls.
	listRepositoryID   *string
	listRepositoryName *string
	listLastLine       *string
	// listPendingPermission stamps the pending-permission flag onto the
	// fake's one list row; the handler test then reads it back off the wire.
	listPendingPermission bool
	// usage is the scripted answer for GET /api/v1/agent-profiles/{id}/usage;
	// usageErr answers ErrProfileNotFound (the invisible-subject arm) when set.
	usage      AgentProfileUsage
	usageErr   error
	usageCalls []string
	// apmLockCalls / apmLockReads record the lock dispatch + status reads the
	// handler made, so a test can prove the store was (or was not) asked.
	apmLockCalls []cnvCreateLockCall
	apmLockReads []string
}

type cnvCreateCall struct{ projectID, profileID, title, prompt, repository string }
type cnvSwitchCall struct{ conversationID, agentProfileID string }
type cnvScopeCall struct{ conversationID, repositoryID string }
type cnvMessageCall struct {
	conversationID, prompt string
}
type cnvMailAskCall struct {
	conversationID, repo, question string
}
type cnvDenial struct {
	// subject is the conversation id, or the project id for a project-scoped
	// route — the two ways a conversation attempt can be refused.
	subject, action string
}
type cnvDecideCall struct {
	conversationID, requestID, optionID string
}

type cnvCreateLockCall struct {
	profileID string
}

type cnvVersionRestoreCall struct {
	profileID string
	version   int
}

func cnvNewFakeStore() *cnvFakeStore {
	controller := cnvTUserA
	previous := ""
	return &cnvFakeStore{
		myRole:     string(authz.RoleMaintainer),
		controller: cnvTUserA,
		version:    1,
		repos:      []string{"acme-api", "zeta"},
		repoIDs:    map[string]string{"acme-api": cnvFakeRepoAcmeAPI, "zeta": cnvFakeRepoZeta},
		profiles: []AgentProfileView{
			{ID: cnvTProfile, Name: "Claude Code", LauncherID: "claude", PermissionMode: "ask", CreatedAt: prjFixedTime, Version: 1},
			{ID: "p-2", Name: "Codex", LauncherID: "codex", PermissionMode: "ask", CreatedAt: prjFixedTime, Version: 1},
		},
		chat: ConversationView{
			ID:               cnvTConv,
			ProjectID:        cnvTProject,
			AgentProfileID:   cnvTProfile,
			AgentProfileName: "Claude Code",
			LauncherID:       "claude",
			Title:            "Fix the flaky test",
			Status:           "active",
			CreatedBy:        cnvTUserA,
			CreatedAt:        prjFixedTime,
			UpdatedAt:        prjFixedTime,
			Control: ConversationControlView{
				Kind: events.ControllerKindHuman, UserID: &controller,
				DisplayName: strPtr("Alice"), PreviousUserID: &previous, Version: 1,
			},
			PendingPermissions: []PermissionRequestView{},
		},
	}
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// cnvFakeHasRepo answers whether the fake's project has a repository name
// (ADR-0067).
func cnvFakeHasRepo(f *cnvFakeStore, name string) bool {
	for _, r := range f.repos {
		if r == name {
			return true
		}
	}
	return false
}

// cnvActiveTurn is the turn the fake reports as in flight.
func (f *cnvFakeStore) cnvActiveTurn(status string) {
	worker := "01987a74-5555-7000-8000-abcdef012345"
	f.chat.ActiveTurn = &ConversationTurnView{
		ID: cnvTTurn, ConversationID: cnvTConv, Status: status,
		SubmittedBy: cnvTUserA, CreatedAt: prjFixedTime, WorkerID: &worker,
	}
}

func (f *cnvFakeStore) visible(c Caller) bool {
	if f.authFails || f.customErr != nil {
		return false
	}
	return authz.CanView(c.IsOrgAdmin, authz.Role(f.myRole))
}

// syncControl keeps the view's control row the single answer, so a test cannot
// make the fake contradict itself between the control object and the fields the
// handlers reason about.
func (f *cnvFakeStore) syncControl() {
	f.chat.Control.Version = f.version
	if f.controller == "" {
		f.chat.Control.Kind = events.ControllerKindNone
		f.chat.Control.UserID = nil
		f.chat.Control.DisplayName = nil
		return
	}
	f.chat.Control.Kind = events.ControllerKindHuman
	f.chat.Control.UserID = &f.controller
	name := "Alice"
	if f.controller == cnvTUserB {
		name = "Bob"
	}
	f.chat.Control.DisplayName = &name
}

func (f *cnvFakeStore) setActive(status string) {
	worker := "01987a74-5555-7000-8000-abcdef012345"
	f.chat.ActiveTurn = &ConversationTurnView{
		ID: cnvTTurn, ConversationID: cnvTConv, Status: status,
		SubmittedBy: cnvTUserA, CreatedAt: prjFixedTime, WorkerID: &worker,
	}
}

func (f *cnvFakeStore) conflict(kind, detail string, turn *ConversationTurnView) error {
	f.syncControl()
	control := f.chat.Control
	return &ConversationConflict{
		Kind: kind, Detail: detail, ConversationID: cnvTConv, Control: &control, ActiveTurn: turn,
	}
}

func (f *cnvFakeStore) ListAgentProfiles(context.Context, Caller) ([]AgentProfileView, error) {
	if f.customErr != nil {
		return nil, f.customErr
	}
	return f.profiles, nil
}

func (f *cnvFakeStore) Usage(_ context.Context, _ Caller, profileID string) (AgentProfileUsage, error) {
	f.usageCalls = append(f.usageCalls, profileID)
	if f.usageErr != nil {
		return AgentProfileUsage{}, f.usageErr
	}
	return f.usage, nil
}

func (f *cnvFakeStore) CreateAPMLockRequest(_ context.Context, c Caller, profileID string) (APMLockRequestView, error) {
	if !f.visible(c) {
		return APMLockRequestView{}, ErrProfileNotFound
	}
	f.apmLockCalls = append(f.apmLockCalls, cnvCreateLockCall{profileID})
	return APMLockRequestView{RequestID: "apm-lock-queued", Status: "queued"}, nil
}

func (f *cnvFakeStore) GetAPMLockRequest(_ context.Context, c Caller, profileID string) (APMLockRequestView, error) {
	if !f.visible(c) {
		return APMLockRequestView{}, ErrProfileNotFound
	}
	f.apmLockReads = append(f.apmLockReads, profileID)
	return APMLockRequestView{RequestID: "apm-lock-queued", Status: "done"}, nil
}

func (f *cnvFakeStore) ListAgentProfileVersions(_ context.Context, c Caller, profileID string) ([]AgentProfileVersion, error) {
	if !f.visible(c) {
		return nil, ErrProfileNotFound
	}
	if f.customErr != nil {
		return nil, f.customErr
	}
	p := f.findProfile(profileID)
	if p == nil {
		return nil, ErrProfileNotFound
	}
	snap, err := json.Marshal(map[string]any{
		"name":            p.Name,
		"launcher_id":     p.LauncherID,
		"permission_mode": p.PermissionMode,
	})
	if err != nil {
		return nil, err
	}
	out := make([]AgentProfileVersion, 0, p.Version)
	for v := 1; v <= p.Version; v++ {
		createdBy := "01987a71-2222-7000-8000-abcdef012345"
		out = append(out, AgentProfileVersion{
			ProfileID: p.ID, Version: v,
			Snapshot:  json.RawMessage(snap),
			CreatedBy: createdBy, CreatedAt: p.CreatedAt, Note: nil,
		})
	}
	return out, nil
}

func (f *cnvFakeStore) GetAgentProfileVersion(_ context.Context, c Caller, profileID string, version int) (AgentProfileVersion, error) {
	if !f.visible(c) {
		return AgentProfileVersion{}, ErrProfileNotFound
	}
	if f.customErr != nil {
		return AgentProfileVersion{}, f.customErr
	}
	p := f.findProfile(profileID)
	if p == nil || version < 1 || version > p.Version {
		return AgentProfileVersion{}, ErrAgentProfileVersionNotFound
	}
	snap, err := json.Marshal(map[string]any{
		"name":            p.Name,
		"launcher_id":     p.LauncherID,
		"permission_mode": p.PermissionMode,
	})
	if err != nil {
		return AgentProfileVersion{}, err
	}
	return AgentProfileVersion{
		ProfileID: p.ID, Version: version, Snapshot: json.RawMessage(snap),
		CreatedBy: "01987a71-2222-7000-8000-abcdef012345", CreatedAt: p.CreatedAt, Note: nil,
	}, nil
}

func (f *cnvFakeStore) RestoreAgentProfileVersion(_ context.Context, c Caller, profileID string, version int) (AgentProfileView, int, error) {
	if !f.visible(c) {
		return AgentProfileView{}, 0, ErrProfileNotFound
	}
	p := f.findProfile(profileID)
	if p == nil {
		return AgentProfileView{}, 0, ErrProfileNotFound
	}
	if version < 1 || version > p.Version {
		return AgentProfileView{}, 0, ErrAgentProfileVersionNotFound
	}
	if f.versionConflict {
		return AgentProfileView{}, 0, ErrProfileVersionConflict
	}
	f.restoredVersions = append(f.restoredVersions, cnvVersionRestoreCall{profileID: profileID, version: version})
	// A restore is a new write whose snapshot equals version n's: it lands as
	// the next version and the token moves.
	p.Version = version + 1
	return *p, p.Version, nil
}

func (f *cnvFakeStore) ListConversations(ctx context.Context, c Caller, projectID, origin, query, repository string) ([]ConversationSummaryView, error) {
	if !f.visible(c) {
		return nil, ErrConversationNotFound
	}
	if projectID != cnvTProject {
		return nil, ErrConversationNotFound
	}
	// ADR-0067: a repository filter naming no repository of the project is a
	// 404 before any row read — the store, not the handler, owns that answer.
	if repository != "" && !cnvFakeHasRepo(f, repository) {
		return nil, ErrConversationRepositoryNotFound
	}
	f.lastListOrigin = origin
	f.lastListQuery = query
	f.lastListRepository = repository
	f.syncControl()
	return []ConversationSummaryView{{
		ID: cnvTConv, ProjectID: cnvTProject, AgentProfileID: cnvTProfile,
		Title: f.chat.Title, Status: f.chat.Status, CreatedBy: f.chat.CreatedBy,
		CreatedAt: f.chat.CreatedAt, UpdatedAt: f.chat.UpdatedAt,
		Control: f.chat.Control, Origin: f.chat.Origin, RunLink: f.chat.RunLink,
		RepositoryID: f.listRepositoryID, RepositoryName: f.listRepositoryName,
		LastAgentLine: f.listLastLine, PendingPermission: f.listPendingPermission,
	}}, nil
}

func (f *cnvFakeStore) CreateConversation(_ context.Context, c Caller, projectID, profileID, title, prompt, repository string) (ConversationView, error) {
	if !f.visible(c) {
		return ConversationView{}, ErrConversationNotFound
	}
	if !authz.CanManage(c.IsOrgAdmin, authz.Role(f.myRole)) && f.myRole == string(authz.RoleViewer) {
		return ConversationView{}, ErrConversationForbidden
	}
	if projectID != cnvTProject {
		return ConversationView{}, ErrConversationNotFound
	}
	known := false
	for _, p := range f.profiles {
		if p.ID == profileID {
			known = true
		}
	}
	if !known {
		return ConversationView{}, fmt.Errorf("%w: no such agent profile in your organization", ErrConversationValidation)
	}
	// ADR-0067: a create body naming a repository the project does not have is
	// a 422 (the field is wrong), not the list's 404 (the resource is absent).
	if repository != "" && !cnvFakeHasRepo(f, repository) {
		return ConversationView{}, fmt.Errorf("%w: no such repository %q in this project", ErrConversationValidation, repository)
	}
	f.created = append(f.created, cnvCreateCall{projectID, profileID, title, prompt, repository})
	f.version = 1
	f.controller = c.UserID
	f.syncControl()
	out := f.chat
	out.ID = "conv-new"
	out.Title = title
	out.Control = f.chat.Control
	return out, nil
}

func (f *cnvFakeStore) GetConversation(_ context.Context, c Caller, conversationID string) (ConversationView, error) {
	if !f.visible(c) || conversationID != cnvTConv {
		return ConversationView{}, ErrConversationNotFound
	}
	f.syncControl()
	return f.chat, nil
}

func (f *cnvFakeStore) AuthorizeConversation(_ context.Context, c Caller, conversationID string) (string, error) {
	if !f.visible(c) || conversationID != cnvTConv {
		return "", ErrConversationNotFound
	}
	return cnvTProject, nil
}

func (f *cnvFakeStore) RecordDenied(_ context.Context, _ Caller, conversationID, action string) error {
	f.denied = append(f.denied, cnvDenial{conversationID, action})
	return nil
}

func (f *cnvFakeStore) RecordProjectDenied(_ context.Context, _ Caller, projectID, action string) error {
	f.denied = append(f.denied, cnvDenial{projectID, action})
	return nil
}

func (f *cnvFakeStore) PostMessage(_ context.Context, c Caller, conversationID, prompt string) (ConversationTurnView, error) {
	if !f.visible(c) {
		return ConversationTurnView{}, ErrConversationNotFound
	}
	if f.myRole == string(authz.RoleViewer) {
		return ConversationTurnView{}, ErrConversationForbidden
	}
	if f.controller != c.UserID {
		return ConversationTurnView{}, f.conflict(ConflictNotController, "Alice holds the controller lock", nil)
	}
	f.messaged = append(f.messaged, cnvMessageCall{conversationID, prompt})
	if f.chat.ActiveTurn != nil {
		return ConversationTurnView{}, f.conflict(ConflictTurnInProgress, "A turn is already running", f.chat.ActiveTurn)
	}
	return ConversationTurnView{
		ID: cnvTTurn, ConversationID: conversationID, Status: events.TurnStatusQueued,
		Prompt: prompt, SubmittedBy: c.UserID, CreatedAt: prjFixedTime,
	}, nil
}

// AskRepoMail implements the ADR-0072 § 9 @-ask arm the way the real store
// answers it: visibility, then the writer role, then the controller lock
// (403 identity, the ADR-0068 switch precedent), then the project's
// repository set — and it queues NOTHING on this conversation.
func (f *cnvFakeStore) AskRepoMail(_ context.Context, c Caller, conversationID, repoName, question string) (ConversationMailAskView, error) {
	if !f.visible(c) {
		return ConversationMailAskView{}, ErrConversationNotFound
	}
	if f.myRole == string(authz.RoleViewer) {
		return ConversationMailAskView{}, ErrConversationForbidden
	}
	if f.controller != c.UserID {
		return ConversationMailAskView{}, fmt.Errorf("%w: Alice holds the controller lock; only the controller may ask another repository's agent", ErrConversationForbidden)
	}
	if f.mailToErr != nil {
		return ConversationMailAskView{}, f.mailToErr
	}
	if !cnvFakeHasRepo(f, repoName) {
		return ConversationMailAskView{}, fmt.Errorf("%w: mail_to: no repository named %q in this project", ErrConversationBadRequest, repoName)
	}
	f.mailAsked = append(f.mailAsked, cnvMailAskCall{conversationID, repoName, question})
	return ConversationMailAskView{
		LinkID: "01987a76-1111-7000-8000-000000000001", ToConversationID: "chat-linked-1",
		Repo: repoName, Question: question, State: events.MailStateAsked,
	}, nil
}

func (f *cnvFakeStore) TakeControl(_ context.Context, c Caller, conversationID string, version int) (ConversationView, error) {
	if !f.visible(c) {
		return ConversationView{}, ErrConversationNotFound
	}
	if f.myRole == string(authz.RoleViewer) {
		return ConversationView{}, ErrConversationForbidden
	}
	f.taken = append(f.taken, version)
	// The fake applies the same rule the database does: a holder is unchanged
	// when the caller already holds the lock at the version it sent.
	if f.controller == c.UserID {
		f.syncControl()
		return f.chat, nil
	}
	if f.version != version {
		return ConversationView{}, f.conflict(ConflictControlVersionStale,
			fmt.Sprintf("conversation_control.version is %d, not %d.", f.version, version), nil)
	}
	f.chat.Control.PreviousUserID = strPtr(f.controller)
	f.controller = c.UserID
	f.version++
	f.syncControl()
	return f.chat, nil
}

func (f *cnvFakeStore) ReturnControl(_ context.Context, c Caller, conversationID string, version int) (ConversationView, error) {
	if !f.visible(c) {
		return ConversationView{}, ErrConversationNotFound
	}
	if f.myRole == string(authz.RoleViewer) {
		return ConversationView{}, ErrConversationForbidden
	}
	f.returned = append(f.returned, version)
	if f.controller != c.UserID {
		return ConversationView{}, f.conflict(ConflictNotController, "Alice holds the controller lock", nil)
	}
	if f.version != version {
		return ConversationView{}, f.conflict(ConflictControlVersionStale,
			fmt.Sprintf("conversation_control.version is %d, not %d.", f.version, version), nil)
	}
	previous := ""
	if f.chat.Control.PreviousUserID != nil {
		previous = *f.chat.Control.PreviousUserID
	}
	f.chat.Control.PreviousUserID = strPtr(f.controller)
	f.controller = previous
	f.version++
	f.syncControl()
	return f.chat, nil
}

func (f *cnvFakeStore) CancelTurn(_ context.Context, c Caller, conversationID string) (ConversationTurnView, error) {
	if !f.visible(c) {
		return ConversationTurnView{}, ErrConversationNotFound
	}
	if f.myRole == string(authz.RoleViewer) {
		return ConversationTurnView{}, ErrConversationForbidden
	}
	f.cancelled++
	if f.controller != c.UserID {
		return ConversationTurnView{}, f.conflict(ConflictNotController, "Alice holds the controller lock", nil)
	}
	if f.chat.ActiveTurn == nil {
		return ConversationTurnView{}, f.conflict(ConflictNoActiveTurn, "No turn is queued or running", nil)
	}
	return *f.chat.ActiveTurn, nil
}

// SwitchAgent answers the way the ADR-0068 store answers: role gate, identity
// gate (403, not the not-controller 409 the prompt route uses), mid-turn 409,
// unknown profile 400, and a fresh conversation view on success.
func (f *cnvFakeStore) SwitchAgent(_ context.Context, c Caller, conversationID, agentProfileID string) (ConversationView, error) {
	if !f.visible(c) {
		return ConversationView{}, ErrConversationNotFound
	}
	if f.myRole == string(authz.RoleViewer) {
		return ConversationView{}, ErrConversationForbidden
	}
	if f.controller != c.UserID {
		return ConversationView{}, fmt.Errorf("%w: Alice holds the controller lock; only the controller may switch the agent for the next turn", ErrConversationForbidden)
	}
	if f.chat.ActiveTurn != nil {
		return ConversationView{}, f.conflict(ConflictTurnInProgress,
			"A turn is already queued or running for this conversation; the agent changes only between turns.", f.chat.ActiveTurn)
	}
	if f.findProfile(agentProfileID) == nil {
		return ConversationView{}, fmt.Errorf("%w: agent_profile_id is not one of this project's agent profiles", ErrConversationBadRequest)
	}
	f.switched = append(f.switched, cnvSwitchCall{conversationID, agentProfileID})
	f.chat.AgentProfileID = agentProfileID
	if p := f.findProfile(agentProfileID); p != nil {
		f.chat.AgentProfileName = p.Name
		f.chat.LauncherID = p.LauncherID
		f.chat.AgentProfileModel = p.Model
	}
	return f.chat, nil
}

func (f *cnvFakeStore) ChangeScope(_ context.Context, c Caller, conversationID, repositoryID string) (ConversationView, error) {
	if !f.visible(c) {
		return ConversationView{}, ErrConversationNotFound
	}
	if f.myRole == string(authz.RoleViewer) {
		return ConversationView{}, ErrConversationForbidden
	}
	if f.controller != c.UserID {
		return ConversationView{}, f.conflict(ConflictNotController,
			"Alice holds the controller lock; only the controller may change the conversation's repository.", nil)
	}
	// The whole project (""), else one of the fake's own repository ids — a
	// well-formed id outside the set is the real store's 422, identically for
	// every foreign id so a probe leaks nothing.
	if repositoryID != "" && f.repoNameByID(repositoryID) == "" {
		return ConversationView{}, fmt.Errorf("%w: repository_not_in_project: repository_id is not a repository of this conversation's project", ErrConversationValidation)
	}
	f.scoped = append(f.scoped, cnvScopeCall{conversationID, repositoryID})
	if repositoryID == "" {
		f.chat.RepositoryID = nil
	} else {
		id := repositoryID
		f.chat.RepositoryID = &id
	}
	return f.chat, nil
}

// repoNameByID answers the fake's repositories lookup for the scope route:
// "" (the whole project) is always legal, an id one of the project's rows
// carry answers its name, everything else answers "".
func (f *cnvFakeStore) repoNameByID(id string) string {
	for name, rid := range f.repoIDs {
		if rid == id {
			return name
		}
	}
	return ""
}

func (f *cnvFakeStore) DecidePermission(_ context.Context, c Caller, conversationID, requestID, optionID string) (PermissionRequestView, error) {
	if !f.visible(c) {
		return PermissionRequestView{}, ErrConversationNotFound
	}
	if f.myRole == string(authz.RoleViewer) {
		return PermissionRequestView{}, ErrConversationForbidden
	}
	if f.controller != c.UserID {
		return PermissionRequestView{}, f.conflict(ConflictNotController, "Alice holds the controller lock", nil)
	}
	if requestID != cnvTPerms {
		return PermissionRequestView{}, ErrConversationNotFound
	}
	if f.decideConflict {
		return PermissionRequestView{}, f.conflict(ConflictPermissionNotPending,
			"the request is already decided or expired", nil)
	}
	if optionID != "allow_once" && optionID != "reject_once" {
		return PermissionRequestView{}, fmt.Errorf("%w: the agent did not offer option_id %q", ErrConversationValidation, optionID)
	}
	f.decided = append(f.decided, cnvDecideCall{conversationID, requestID, optionID})
	return PermissionRequestView{
		ID: requestID, ConversationID: conversationID, TurnID: cnvTTurn,
		Status: events.PermissionStatusDecided, ToolTitle: "Write a file", ToolKind: "edit",
		Options:          []PermissionOptionView{{OptionID: optionID, Label: "Allow once", Kind: "allow_once"}},
		DecidedBy:        strPtr(c.UserID),
		DecisionOptionID: strPtr(optionID),
		RequestedAt:      prjFixedTime,
		DecidedAt:        strptrTime(),
	}, nil
}

func strptrTime() *time.Time {
	t := prjFixedTime.Add(time.Minute)
	return &t
}

var (
	_ ConversationStore = (*cnvFakeStore)(nil)
	_ ProfileStore      = (*cnvFakeStore)(nil)
)

// cnvFakeDigestPattern is the store's apm_lock_digest CHECK, restated in the fake.
var cnvFakeDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// --- mounting -----------------------------------------------------------

func cnvMount(t *testing.T, store *cnvFakeStore, stream ConversationEventStream, auth Authenticator) *Server {
	t.Helper()
	if stream == nil {
		// Always mounted: an unregistered stream route would answer 404 and let a
		// test mistake the router's not-found for the handler's.
		stream = &cnvFakeStream{}
	}
	s := New(Config{ReplicaName: "replica-a", Version: "dev", PublicURL: "http://localhost:8080",
		Logger: discardLogger()}, fakeReadiness{expected: 3}, auth, nil)
	RegisterConversations(s, store, store, stream)
	return s
}

// cnvCaller is a signed-in user; the session is faked because this file tests
// conversation authorization, not ADR-0012's login flow.
func cnvCaller(userID string) Authenticator {
	return principalAuth(&Principal{UserID: userID, OrganizationID: "o-1",
		DisplayName: userID, CSRFToken: "csrf-token-value"}, nil)
}

func cnvPost(t *testing.T, s *Server, userID, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(string(data)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://localhost:8080")
	req.Header.Set(HeaderCSRFToken, "csrf-token-value")
	return do(t, s, req)
}

func TestConversationsAnonymousIsUnauthorized(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, principalAuth(nil, ErrUnauthenticated))
	for _, r := range []struct {
		method, target string
	}{
		{http.MethodGet, "http://localhost:8080/api/v1/agent-profiles"},
		{http.MethodGet, "http://localhost:8080/api/v1/projects/" + cnvTProject + "/conversations"},
		{http.MethodGet, "http://localhost:8080/api/v1/conversations/" + cnvTConv},
		{http.MethodPost, "http://localhost:8080/api/v1/conversations/" + cnvTConv + "/messages"},
		{http.MethodGet, "http://localhost:8080/api/v1/conversations/" + cnvTConv + "/events"},
	} {
		rec := do(t, s, request(r.method, r.target, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s = %d, want 401 (%s)", r.method, r.target, rec.Code, rec.Body)
		}
	}
}

func TestConversationsMutationWithoutCSRF(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	req := httptest.NewRequest(http.MethodPost, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/take-control",
		strings.NewReader(`{"version":1}`))
	req.Header.Set("Content-Type", "application/json")
	rec := do(t, s, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("take-control without CSRF = %d, want 403 (%s)", rec.Code, rec.Body)
	}
	if len(store.taken) != 0 {
		t.Errorf("store saw %d take-control calls; CSRF must be refused before the store", len(store.taken))
	}
}

func TestListAgentProfiles(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := do(t, s, request(http.MethodGet, "http://localhost:8080/api/v1/agent-profiles", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /agent-profiles = %d (%s)", rec.Code, rec.Body)
	}
	var out struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body)
	}
	if len(out.Items) != 2 || out.Items[0]["name"] != "Claude Code" {
		t.Fatalf("items = %s, want the two seeded profiles", rec.Body)
	}
	if out.Items[0]["permission_mode"] != "ask" {
		t.Errorf("permission_mode = %v, want ask: no launcher has a verified sandbox", out.Items[0]["permission_mode"])
	}
	if _, ok := out.Items[0]["version"]; !ok || out.Items[0]["version"] != float64(1) {
		t.Errorf("version = %v, want 1 (ADR-0058): the current version is the optimistic-concurrency token", out.Items[0]["version"])
	}
}

// TestListConversationsOriginAndQuery pins the ADR-0043 list filters: the
// handler validates them with a 400 in the file's problem shape before any
// store call, and forwards valid values unchanged.
func TestListConversationsOriginAndQuery(t *testing.T) {
	listTarget := "http://localhost:8080/api/v1/projects/" + cnvTProject + "/conversations"

	t.Run("invalid origin is 400 and never reaches the store", func(t *testing.T) {
		store := cnvNewFakeStore()
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		rec := do(t, s, request(http.MethodGet, listTarget+"?origin=bogus", nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET ?origin=bogus = %d (%s), want 400", rec.Code, rec.Body)
		}
		if prob := decodeProblem(t, rec); !strings.Contains(prob.Detail, "invalid_origin") {
			t.Errorf("detail = %q, want it to name invalid_origin", prob.Detail)
		}
		if store.lastListOrigin != "" {
			t.Errorf("store called with origin %q for an invalid origin", store.lastListOrigin)
		}
	})

	t.Run("q longer than 200 characters is 400 invalid_query", func(t *testing.T) {
		store := cnvNewFakeStore()
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		long := strings.Repeat("a", 201)
		rec := do(t, s, request(http.MethodGet, listTarget+"?q="+long, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET ?q=<201 chars> = %d (%s), want 400", rec.Code, rec.Body)
		}
		if prob := decodeProblem(t, rec); !strings.Contains(prob.Detail, "invalid_query") {
			t.Errorf("detail = %q, want it to name invalid_query", prob.Detail)
		}
		if store.lastListQuery != "" {
			t.Errorf("store called with query %q for an oversized q", store.lastListQuery)
		}
	})

	t.Run("valid filters are forwarded to the store and echoed in the rows", func(t *testing.T) {
		store := cnvNewFakeStore()
		link := &ConversationRunLinkView{
			RunID: "run-1", NodeExecutionID: "ne-1", NodeInstanceKey: "a",
			AttemptID: "att-1", AttemptNumber: 2,
		}
		store.chat.Origin = "run"
		store.chat.RunLink = link
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		rec := do(t, s, request(http.MethodGet, listTarget+"?origin=run&q=Fix%20the%20flaky%20test", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET ?origin=run&q=... = %d (%s), want 200", rec.Code, rec.Body)
		}
		if store.lastListOrigin != "run" || store.lastListQuery != "Fix the flaky test" {
			t.Errorf("store saw origin=%q query=%q, want run / Fix the flaky test",
				store.lastListOrigin, store.lastListQuery)
		}
		var out struct {
			Items []struct {
				Origin  string                   `json:"origin"`
				RunLink *ConversationRunLinkView `json:"run_link"`
			} `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v (%s)", err, rec.Body)
		}
		if len(out.Items) != 1 || out.Items[0].Origin != "run" || out.Items[0].RunLink == nil ||
			out.Items[0].RunLink.AttemptNumber != 2 {
			t.Errorf("items = %s, want one run-linked row carrying its run_link", rec.Body)
		}
	})

	t.Run("no filters is still a plain list", func(t *testing.T) {
		store := cnvNewFakeStore()
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		rec := do(t, s, request(http.MethodGet, listTarget, nil))
		if rec.Code != http.StatusOK || store.lastListOrigin != "" || store.lastListQuery != "" {
			t.Fatalf("GET list = %d (origin=%q query=%q), want a plain list", rec.Code,
				store.lastListOrigin, store.lastListQuery)
		}
	})
}

// TestListConversationsRepositoryFilter pins ADR-0067's repository query
// filter on the route: a malformed name is a 400 that never reaches the
// store (the origin/q discipline), a well-formed name the project does not
// have is the store's 404 (not an empty 200 that pretends it does), a valid
// name reaches the store unchanged, and a non-member still gets the plain
// project 404 — a filter cannot out-see membership.
func TestListConversationsRepositoryFilter(t *testing.T) {
	listTarget := "http://localhost:8080/api/v1/projects/" + cnvTProject + "/conversations"

	t.Run("malformed repository is 400 and never reaches the store", func(t *testing.T) {
		store := cnvNewFakeStore()
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		for _, bad := range []string{"..", "no such/thing", strings.Repeat("r", 101)} {
			rec := do(t, s, request(http.MethodGet, listTarget+"?repository="+url.QueryEscape(bad), nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("GET ?repository=%q = %d (%s), want 400", bad, rec.Code, rec.Body)
			}
			if prob := decodeProblem(t, rec); !strings.Contains(prob.Detail, "invalid_repository") {
				t.Errorf("detail = %q, want it to name invalid_repository", prob.Detail)
			}
		}
		if store.lastListRepository != "" {
			t.Errorf("store called with repository %q for an invalid filter", store.lastListRepository)
		}
	})

	t.Run("unknown repository is 404, not an empty list", func(t *testing.T) {
		store := cnvNewFakeStore()
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		rec := do(t, s, request(http.MethodGet, listTarget+"?repository=other-org-repo", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET ?repository=other-org-repo = %d (%s), want 404", rec.Code, rec.Body)
		}
		if prob := decodeProblem(t, rec); !strings.Contains(prob.Detail, "repository") {
			t.Errorf("detail = %q, want it to name the repository", prob.Detail)
		}
	})

	t.Run("valid repository is forwarded to the store", func(t *testing.T) {
		store := cnvNewFakeStore()
		repoID := "01987a70-1111-7000-8000-abcdef012345"
		store.listRepositoryID, store.listRepositoryName = &repoID, strPtr("acme-api")
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		rec := do(t, s, request(http.MethodGet, listTarget+"?repository=acme-api", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET ?repository=acme-api = %d (%s), want 200", rec.Code, rec.Body)
		}
		if store.lastListRepository != "acme-api" {
			t.Errorf("store saw repository %q, want acme-api", store.lastListRepository)
		}
		var out struct {
			Items []ConversationSummaryView `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v (%s)", err, rec.Body)
		}
		if len(out.Items) != 1 || out.Items[0].RepositoryName == nil || *out.Items[0].RepositoryName != "acme-api" {
			t.Errorf("items = %s, want the row echoing its repository", rec.Body)
		}
	})

	t.Run("a non-member is 404 with or without the filter", func(t *testing.T) {
		store := cnvNewFakeStore()
		store.authFails = true
		s := cnvMount(t, store, nil, cnvCaller("stranger"))
		rec := do(t, s, request(http.MethodGet, listTarget+"?repository=acme-api", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET ?repository=... as a stranger = %d (%s), want 404", rec.Code, rec.Body)
		}
		if store.lastListRepository != "" {
			t.Errorf("the filter reached the store (%q) past a denied caller", store.lastListRepository)
		}
	})
}

// TestCreateConversationInRepository pins ADR-0067's create arm on the
// route: the repository name rides the one request that carries the profile
// and the first message, a well-formed name the project does not have is 422
// (a wrong body field, not a missing filter target), and a malformed one is
// refused before the store is asked.
func TestCreateConversationInRepository(t *testing.T) {
	createTarget := "http://localhost:8080/api/v1/projects/" + cnvTProject + "/conversations"

	t.Run("repository rides the create", func(t *testing.T) {
		store := cnvNewFakeStore()
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		rec := cnvPost(t, s, cnvTUserA, createTarget,
			map[string]any{"agent_profile_id": cnvTProfile, "title": "Chat in storefront", "prompt": "hi", "repository": "acme-api"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST conversations = %d (%s)", rec.Code, rec.Body)
		}
		if len(store.created) != 1 || store.created[0].repository != "acme-api" || store.created[0].prompt != "hi" {
			t.Fatalf("create calls = %+v, want one call carrying repository=acme-api and the first message", store.created)
		}
	})

	t.Run("repository the project does not have is 422", func(t *testing.T) {
		store := cnvNewFakeStore()
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		rec := cnvPost(t, s, cnvTUserA, createTarget,
			map[string]any{"agent_profile_id": cnvTProfile, "title": "x", "repository": "mallory-repo"})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 (%s)", rec.Code, rec.Body)
		}
		if prob := decodeProblem(t, rec); !strings.Contains(prob.Detail, "repository") {
			t.Errorf("detail = %q, want it to name the repository", prob.Detail)
		}
		if len(store.created) != 0 {
			t.Errorf("store was called with %+v although the repository is not the project's", store.created)
		}
	})

	t.Run("malformed repository never reaches the store", func(t *testing.T) {
		store := cnvNewFakeStore()
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		rec := cnvPost(t, s, cnvTUserA, createTarget,
			map[string]any{"agent_profile_id": cnvTProfile, "title": "x", "repository": "../../etc"})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 (%s)", rec.Code, rec.Body)
		}
		if len(store.created) != 0 {
			t.Errorf("store was called with %+v although validation failed", store.created)
		}
	})

	t.Run("omitted repository is the plain unbound create", func(t *testing.T) {
		store := cnvNewFakeStore()
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		rec := cnvPost(t, s, cnvTUserA, createTarget,
			map[string]any{"agent_profile_id": cnvTProfile, "title": "unbound"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST conversations = %d (%s)", rec.Code, rec.Body)
		}
		if len(store.created) != 1 || store.created[0].repository != "" {
			t.Fatalf("create calls = %+v, want one unbound call", store.created)
		}
	})
}

// TestConversationSummaryADR0065Fields pins the wire of the three fields
// ADR-0065 adds to ConversationSummary: a repo-bound, speaking thread
// answers repository_id/repository_name/last_agent_line, and an unbound or
// silent thread answers the same keys as nulls — never omitted, never an
// empty string standing in for "not served".
func TestConversationSummaryADR0065Fields(t *testing.T) {
	listTarget := "http://localhost:8080/api/v1/projects/" + cnvTProject + "/conversations"

	t.Run("served values ride the list row", func(t *testing.T) {
		store := cnvNewFakeStore()
		repoID := "01987a70-1111-7000-8000-abcdef012345"
		repoName := "acme-api"
		line := "I pushed the fix."
		store.listRepositoryID, store.listRepositoryName, store.listLastLine = &repoID, &repoName, &line
		store.listPendingPermission = true
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		rec := do(t, s, request(http.MethodGet, listTarget, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET list = %d (%s), want 200", rec.Code, rec.Body)
		}
		var out struct {
			Items []ConversationSummaryView `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v (%s)", err, rec.Body)
		}
		if len(out.Items) != 1 {
			t.Fatalf("items = %s, want one row", rec.Body)
		}
		v := out.Items[0]
		if v.RepositoryID == nil || *v.RepositoryID != repoID {
			t.Errorf("repository_id = %v, want %q", v.RepositoryID, repoID)
		}
		if v.RepositoryName == nil || *v.RepositoryName != repoName {
			t.Errorf("repository_name = %v, want %q", v.RepositoryName, repoName)
		}
		if v.LastAgentLine == nil || *v.LastAgentLine != line {
			t.Errorf("last_agent_line = %v, want %q", v.LastAgentLine, line)
		}
		if !v.PendingPermission {
			t.Errorf("pending_permission = %v, want true", v.PendingPermission)
		}
	})

	t.Run("unbound and silent answer nulls, not omissions", func(t *testing.T) {
		store := cnvNewFakeStore()
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		rec := do(t, s, request(http.MethodGet, listTarget, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET list = %d (%s), want 200", rec.Code, rec.Body)
		}
		var out struct {
			Items []map[string]json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v (%s)", err, rec.Body)
		}
		if len(out.Items) != 1 {
			t.Fatalf("items = %s, want one row", rec.Body)
		}
		for _, key := range []string{"repository_id", "repository_name", "last_agent_line"} {
			raw, ok := out.Items[0][key]
			if !ok {
				t.Errorf("%s is missing from the row: %s", key, rec.Body)
				continue
			}
			if string(raw) != "null" {
				t.Errorf("%s = %s, want null", key, raw)
			}
		}
	})
}

func TestCreateConversation(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/projects/"+cnvTProject+"/conversations",
		map[string]any{"agent_profile_id": cnvTProfile, "title": "Fix the flaky test", "prompt": "start"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST conversations = %d (%s)", rec.Code, rec.Body)
	}
	if len(store.created) != 1 || store.created[0].prompt != "start" {
		t.Fatalf("create calls = %+v", store.created)
	}
	body := decodeBody(t, rec)
	control, ok := body["control"].(map[string]any)
	if !ok || control["version"] != float64(1) || control["user_id"] != cnvTUserA {
		t.Fatalf("control = %v, want the creator holding version 1", body["control"])
	}
	if body["active_turn"] != nil {
		t.Errorf("active_turn = %v; the create response carries the conversation, not a turn read", body["active_turn"])
	}
}

func TestCreateConversationValidation(t *testing.T) {
	for _, tt := range []struct {
		name string
		body map[string]any
	}{
		{"missing title", map[string]any{"agent_profile_id": cnvTProfile}},
		{"empty title", map[string]any{"agent_profile_id": cnvTProfile, "title": "   "}},
		{"long title", map[string]any{"agent_profile_id": cnvTProfile, "title": strings.Repeat("t", 201)}},
		{"missing profile", map[string]any{"title": "x"}},
		{"malformed profile id", map[string]any{"agent_profile_id": "not-a-uuid", "title": "x"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := cnvNewFakeStore()
			s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
			rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/projects/"+cnvTProject+"/conversations", tt.body)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422 (%s)", rec.Code, rec.Body)
			}
			if len(store.created) != 0 {
				t.Errorf("store was called with %+v although validation failed", store.created)
			}
		})
	}
}

func TestCreateConversationUnknownProfileIs422(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/projects/"+cnvTProject+"/conversations",
		map[string]any{"agent_profile_id": "01987a71-9999-7000-8000-abcdef012345", "title": "x"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (%s)", rec.Code, rec.Body)
	}
}

// TestConversationsNonMemberIsNotFoundEverywhere is the existence-leak gate:
// every route, including the stream, answers 404 and writes an audit row
// (ADR-0014 §3, ADR-0016 §8).
func TestConversationsNonMemberIsNotFoundEverywhere(t *testing.T) {
	store := cnvNewFakeStore()
	store.authFails = true
	s := cnvMount(t, store, nil, cnvCaller("stranger"))

	paths := []struct {
		method, target string
		body           map[string]any
	}{
		{http.MethodGet, "/api/v1/projects/" + cnvTProject + "/conversations", nil},
		{http.MethodPost, "/api/v1/projects/" + cnvTProject + "/conversations", map[string]any{"agent_profile_id": cnvTProfile, "title": "x"}},
		{http.MethodGet, "/api/v1/conversations/" + cnvTConv, nil},
		{http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/messages", map[string]any{"prompt": "hi"}},
		{http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/take-control", map[string]any{"version": 1}},
		{http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/return-control", map[string]any{"version": 1}},
		{http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/cancel", map[string]any{}},
		{http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/permissions/" + cnvTPerms, map[string]any{"option_id": "allow_once"}},
	}
	for _, p := range paths {
		target := "http://localhost:8080" + p.target
		var rec *httptest.ResponseRecorder
		if p.method == http.MethodGet {
			rec = do(t, s, request(http.MethodGet, target, nil))
		} else {
			rec = cnvPost(t, s, "stranger", target, p.body)
		}
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404 (%s)", p.method, p.target, rec.Code, rec.Body)
			continue
		}
		if prob := decodeProblem(t, rec); prob.Title == "" {
			t.Errorf("%s: problem has no title", p.target)
		}
	}
	// Agent profiles are organization-scoped, not project-scoped: an outsider to
	// the project still lists them, which is why they are absent from the loop.
	rec := do(t, s, request(http.MethodGet, "http://localhost:8080/api/v1/agent-profiles", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("agent-profiles = %d, want 200 for an organization member", rec.Code)
	}
	if len(store.denied) != len(paths) {
		t.Errorf("audit rows = %d, want one per refused route (%d)", len(store.denied), len(paths))
	}
}

// --- viewer: read-only ---------------------------------------------------

func TestViewerReadsButCannotWrite(t *testing.T) {
	for _, tt := range []struct {
		name   string
		method string
		target string
		body   map[string]any
		calls  func(f *cnvFakeStore) int
	}{
		{"message", http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/messages",
			map[string]any{"prompt": "hi"}, func(f *cnvFakeStore) int { return len(f.messaged) }},
		{"take-control", http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/take-control",
			map[string]any{"version": 1}, func(f *cnvFakeStore) int { return len(f.taken) }},
		{"return-control", http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/return-control",
			map[string]any{"version": 2}, func(f *cnvFakeStore) int { return len(f.returned) }},
		{"cancel", http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/cancel",
			map[string]any{}, func(f *cnvFakeStore) int { return f.cancelled }},
		{"permission", http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/permissions/" + cnvTPerms,
			map[string]any{"option_id": "allow_once"}, func(f *cnvFakeStore) int { return len(f.decided) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := cnvNewFakeStore()
			store.myRole = string(authz.RoleViewer)
			s := cnvMount(t, store, nil, cnvCaller(cnvTUserB))
			rec := cnvPost(t, s, cnvTUserB, "http://localhost:8080"+tt.target, tt.body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s = %d, want 403 (%s)", tt.name, rec.Code, rec.Body)
			}
			if prob := decodeProblem(t, rec); prob.Status != 403 || prob.Title != "Forbidden" {
				t.Errorf("%s problem = %+v, want a 403 Forbidden", tt.name, prob)
			}
			if tt.calls(store) != 0 {
				t.Errorf("%s reached the store (%d calls); a viewer must be refused before any write", tt.name, tt.calls(store))
			}
			if len(store.denied) != 1 || store.denied[0].action != "conversation."+tt.name {
				t.Errorf("audit rows = %+v, want one conversation.%s", store.denied, tt.name)
			}
		})
	}

	// The same viewer reads normally, including control state and the stream.
	store := cnvNewFakeStore()
	store.myRole = string(authz.RoleViewer)
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserB))
	if rec := do(t, s, request(http.MethodGet, "http://localhost:8080/api/v1/conversations/"+cnvTConv, nil)); rec.Code != http.StatusOK {
		t.Errorf("viewer GET conversation = %d, want 200 (%s)", rec.Code, rec.Body)
	}
}

// --- control -------------------------------------------------------------

func TestTakeControlAcquiresAndBumpsVersion(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserB))
	rec := cnvPost(t, s, cnvTUserB, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/take-control",
		map[string]any{"version": 1})
	if rec.Code != http.StatusOK {
		t.Fatalf("take-control = %d (%s)", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	control := body["control"].(map[string]any)
	if control["user_id"] != cnvTUserB || control["version"] != float64(2) {
		t.Fatalf("control = %v, want u-b at version 2", control)
	}
	if control["previous_user_id"] != cnvTUserA {
		t.Errorf("previous_user_id = %v, want the controller handed over from", control["previous_user_id"])
	}
}

// TestTakeControlLoserGetsCurrentControlState is the ADR-0016 §3 UX promise:
// the 409 carries the control state the winner produced, so the client can
// re-present it instead of guessing.
func TestTakeControlLoserGetsCurrentControlState(t *testing.T) {
	store := cnvNewFakeStore()
	store.version = 4
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserB))
	rec := cnvPost(t, s, cnvTUserB, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/take-control",
		map[string]any{"version": 2})
	if rec.Code != http.StatusConflict {
		t.Fatalf("take-control with a stale version = %d, want 409 (%s)", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["type"] != "https://communication.dev/errors/control-version-stale" {
		t.Errorf("type = %v", body["type"])
	}
	control, ok := body["control"].(map[string]any)
	if !ok {
		t.Fatalf("no control object in %s", rec.Body)
	}
	if control["version"] != float64(4) || control["user_id"] != cnvTUserA {
		t.Errorf("control = %v, want the winner's state (u-a at 4)", control)
	}
	if body["conversation_id"] != cnvTConv {
		t.Errorf("conversation_id = %v", body["conversation_id"])
	}
	if body["active_turn"] != nil {
		t.Errorf("active_turn = %v, want null for a control conflict", body["active_turn"])
	}
	// The problem is still a Problem: a client that only understands RFC 9457
	// must not have to special-case this route.
	if prob := decodeProblem(t, rec); prob.Status != 409 || prob.Title == "" || prob.Detail == "" {
		t.Errorf("problem = %+v, want type/title/status/detail alongside the conflict fields", prob)
	}
}

func TestTakeControlIsIdempotentForTheHolder(t *testing.T) {
	store := cnvNewFakeStore()
	store.version = 3
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/take-control",
		map[string]any{"version": 3})
	if rec.Code != http.StatusOK {
		t.Fatalf("re-taking control as the holder = %d, want 200 (%s)", rec.Code, rec.Body)
	}
	if store.version != 3 {
		t.Errorf("version moved to %d; an idempotent take must not bump the counter", store.version)
	}
}

func TestReturnControlHandsBackOrGoesNone(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/return-control",
		map[string]any{"version": 1})
	if rec.Code != http.StatusOK {
		t.Fatalf("return-control = %d (%s)", rec.Code, rec.Body)
	}
	if store.controller != "" {
		t.Fatalf("controller = %q, want none: no previous holder existed", store.controller)
	}
	body := decodeBody(t, rec)
	if body["control"].(map[string]any)["kind"] != events.ControllerKindNone {
		t.Errorf("control = %v, want kind none", body["control"])
	}
}

func TestReturnControlByNonHolderIs409(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserB))
	rec := cnvPost(t, s, cnvTUserB, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/return-control",
		map[string]any{"version": 1})
	if rec.Code != http.StatusConflict {
		t.Fatalf("return-control by a non-holder = %d, want 409 (%s)", rec.Code, rec.Body)
	}
	if body := decodeBody(t, rec); body["type"] != "https://communication.dev/errors/not-controller" {
		t.Errorf("type = %v", body["type"])
	}
}

// --- messages, cancel, permissions ---------------------------------------

func TestPostMessageQueuesTurn(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/messages",
		map[string]any{"prompt": "please add a regression test"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("post message = %d, want 202 (%s)", rec.Code, rec.Body)
	}
	turn := decodeBody(t, rec)
	if turn["status"] != events.TurnStatusQueued || turn["prompt"] != "please add a regression test" {
		t.Fatalf("turn = %v", turn)
	}
	if turn["conversation_id"] != cnvTConv {
		t.Errorf("turn conversation_id = %v", turn["conversation_id"])
	}
	// The lease machinery is server-side only: a browser may see which worker
	// claimed the turn, but never the deadline or the fencing token that would
	// let it arbitrate a lease (ADR-0016 §4).
	for _, forbidden := range []string{"lease_expires_at", "fencing_token", "lease_taken_at"} {
		if _, ok := turn[forbidden]; ok {
			t.Errorf("turn exposed %q; fencing is server-side only (ADR-0016 §4)", forbidden)
		}
	}
}

func TestPostMessageSecondTurnIs409(t *testing.T) {
	store := cnvNewFakeStore()
	store.setActive(events.TurnStatusRunning)
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/messages",
		map[string]any{"prompt": "and one more thing"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("second message = %d, want 409 (%s)", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	if body["type"] != "https://communication.dev/errors/turn-in-progress" {
		t.Errorf("type = %v", body["type"])
	}
	turn, ok := body["active_turn"].(map[string]any)
	if !ok || turn["status"] != events.TurnStatusRunning || turn["id"] != cnvTTurn {
		t.Fatalf("active_turn = %v, want the running turn", body["active_turn"])
	}
	if _, leaked := turn["fencing_token"]; leaked {
		t.Errorf("active_turn leaked fencing_token")
	}
}

func TestPostMessageWithoutControlIs409(t *testing.T) {
	store := cnvNewFakeStore()
	store.controller = cnvTUserB
	store.version = 2
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/messages",
		map[string]any{"prompt": "hi"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("message without the lock = %d, want 409 (%s)", rec.Code, rec.Body)
	}
	if len(store.messaged) != 0 {
		t.Errorf("the store was asked to queue a turn (%+v) even though nobody holds control", store.messaged)
	}
}

// ADR-0072 § 9: the composer `@<repo> <question>` ask rides the same
// messages route with `mail_to`. The handler dispatches through the store's
// mail arm (never queueing a turn on this chat), refuses a mail-off project
// and a non-controller on 403 identity, answers a repository the project
// does not have with 400, and bounds the body before the store is asked.

func TestPostMessageMailToDispatchesAsk(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/messages",
		map[string]any{"prompt": "does GET /search take cursor params?", "mail_to": "acme-api"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("mail ask = %d, want 202 (%s)", rec.Code, rec.Body)
	}
	if len(store.messaged) != 0 {
		t.Errorf("a mail ask queued a turn on the asking chat (%+v); § 9 dispatches, it does not prompt", store.messaged)
	}
	if len(store.mailAsked) != 1 {
		t.Fatalf("mail arm calls = %d, want 1 (%+v)", len(store.mailAsked), store.mailAsked)
	}
	call := store.mailAsked[0]
	if call.conversationID != cnvTConv || call.repo != "acme-api" ||
		call.question != "does GET /search take cursor params?" {
		t.Errorf("mail arm got %+v, want the conversation, repo and question forwarded", call)
	}
	ask := decodeBody(t, rec)
	if ask["state"] != events.MailStateAsked || ask["repo"] != "acme-api" {
		t.Errorf("ask body = %v", ask)
	}
	if ask["link_id"] == "" || ask["to_conversation_id"] == "" {
		t.Errorf("ask body lost the link or the linked chat: %v", ask)
	}
	// A ConversationTurn is NOT the mail response: no turn was created.
	if _, ok := ask["status"].(string); ok && ask["prompt"] != nil {
		t.Errorf("mail ask answered with a turn body: %v", ask)
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/conversations/chat-linked-1" {
		t.Errorf("Location = %q, want the linked chat the ask opened", loc)
	}
}

func TestPostMessageMailToWithoutControlIs403(t *testing.T) {
	store := cnvNewFakeStore()
	store.controller = cnvTUserB
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/messages",
		map[string]any{"prompt": "ask my repo's agent", "mail_to": "acme-api"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("mail ask without the lock = %d, want 403 (%s)", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	detail, _ := body["detail"].(string)
	if !strings.Contains(detail, "controller") {
		t.Errorf("403 detail = %q, want it to name the controller rule", detail)
	}
	if len(store.mailAsked) != 0 {
		t.Errorf("a non-controller dispatched mail (%+v)", store.mailAsked)
	}
}

func TestPostMessageMailToRefusedWhenMailOff(t *testing.T) {
	store := cnvNewFakeStore()
	// The real store re-reads the project setting inside the transaction and
	// wraps the denial in its sentence; the fake scripts the same answer.
	store.mailToErr = fmt.Errorf("%w: agent mail is switched off for this project", ErrConversationForbidden)
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/messages",
		map[string]any{"prompt": "ask my repo's agent", "mail_to": "acme-api"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("mail ask with the setting off = %d, want 403 (%s)", rec.Code, rec.Body)
	}
	if body := decodeBody(t, rec); !strings.Contains(fmt.Sprint(body["detail"]), "switched off") {
		t.Errorf("refusal detail = %v, want it to name the switch", body)
	}
}

func TestPostMessageMailToForeignRepoIs400(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/messages",
		map[string]any{"prompt": "hello?", "mail_to": "not-a-repo-of-this-project"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("mail ask to a foreign repo = %d, want 400 (%s)", rec.Code, rec.Body)
	}
	body := decodeBody(t, rec)
	detail, _ := body["detail"].(string)
	if !strings.Contains(detail, "not-a-repo-of-this-project") {
		t.Errorf("400 detail = %q, want it to name the repository", detail)
	}
	if len(store.mailAsked) != 0 {
		t.Errorf("a foreign repo dispatched (%+v)", store.mailAsked)
	}
}

func TestPostMessageMailToLengthIs422(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/messages",
		map[string]any{"prompt": strings.Repeat("q", cnvMaxMailQuestionLen+1), "mail_to": "acme-api"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("over-long mail question = %d, want 422 (%s)", rec.Code, rec.Body)
	}
	rec = cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/messages",
		map[string]any{"prompt": "short?", "mail_to": strings.Repeat("r", cnvMaxMailRepoLen+1)})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("over-long mail_to = %d, want 422 (%s)", rec.Code, rec.Body)
	}
	if len(store.mailAsked) != 0 {
		t.Errorf("over-long bodies reached the store (%+v)", store.mailAsked)
	}
}

func TestCancelTurn(t *testing.T) {
	store := cnvNewFakeStore()
	store.setActive(events.TurnStatusRunning)
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/cancel", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("cancel = %d, want 202 (%s)", rec.Code, rec.Body)
	}
	if store.cancelled != 1 {
		t.Fatalf("cancel calls = %d", store.cancelled)
	}
}

func TestCancelWithNoActiveTurnIs409(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/cancel", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("cancel with no turn = %d, want 409 (%s)", rec.Code, rec.Body)
	}
	if body := decodeBody(t, rec); body["type"] != "https://communication.dev/errors/no-active-turn" {
		t.Errorf("type = %v", body["type"])
	}
}

func TestDecidePermission(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/permissions/"+cnvTPerms,
		map[string]any{"option_id": "allow_once"})
	if rec.Code != http.StatusOK {
		t.Fatalf("permission decision = %d (%s)", rec.Code, rec.Body)
	}
	if len(store.decided) != 1 || store.decided[0].optionID != "allow_once" {
		t.Fatalf("decisions = %+v", store.decided)
	}
	body := decodeBody(t, rec)
	if body["status"] != events.PermissionStatusDecided || body["decided_by"] != cnvTUserA {
		t.Fatalf("permission = %v", body)
	}
}

func TestDecidePermissionUnknownRequestIs404(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/permissions/01987a72-9999-7000-8000-abcdef012345",
		map[string]any{"option_id": "allow_once"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown permission request = %d, want 404 (no id-valid-but-not-visible 200) (%s)", rec.Code, rec.Body)
	}
	if len(store.decided) != 0 {
		t.Errorf("decisions = %+v, want none", store.decided)
	}
}

func TestDecidePermissionAlreadyAnsweredIs409(t *testing.T) {
	store := cnvNewFakeStore()
	store.customErr = nil
	// The fake refuses an option it was not offered; a request that is no longer
	// pending is the same shape of refusal from the store.
	decide := func() *httptest.ResponseRecorder {
		s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
		return cnvPost(t, s, cnvTUserA, "http://localhost:8080/api/v1/conversations/"+cnvTConv+"/permissions/"+cnvTPerms,
			map[string]any{"option_id": "allow_always"})
	}
	if rec := decide(); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unoffered option = %d, want 422 (%s)", rec.Code, rec.Body)
	}
	// The store reports the same conflict the real one reports for a request
	// that is not pending.
	store.decideConflict = true
	if rec := decide(); rec.Code != http.StatusConflict {
		t.Fatalf("answered request = %d, want 409 (%s)", rec.Code, rec.Body)
	} else if body := decodeBody(t, rec); body["type"] != "https://communication.dev/errors/permission-not-pending" {
		t.Errorf("type = %v", body["type"])
	}
}

// --- request validation --------------------------------------------------

func TestConversationRouteValidation(t *testing.T) {
	for _, tt := range []struct {
		name, method, target string
		body                 any
		want                 int
	}{
		{"unknown project route", http.MethodGet, "/api/v1/projects/" + cnvTProject + "/nope", nil, http.StatusNotFound},
		{"malformed project id", http.MethodGet, "/api/v1/projects/not-a-uuid/conversations", nil, http.StatusNotFound},
		{"malformed conversation id", http.MethodGet, "/api/v1/conversations/not-a-uuid", nil, http.StatusNotFound},
		{"malformed turn id on the control path", http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/permissions/not-a-uuid",
			map[string]any{"option_id": "allow_once"}, http.StatusNotFound},
		{"empty prompt", http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/messages", map[string]any{"prompt": "  "}, http.StatusUnprocessableEntity},
		{"oversized prompt", http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/messages",
			map[string]any{"prompt": strings.Repeat("p", 65537)}, http.StatusUnprocessableEntity},
		{"missing version", http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/take-control", map[string]any{}, http.StatusUnprocessableEntity},
		{"version zero", http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/take-control", map[string]any{"version": 0}, http.StatusUnprocessableEntity},
		{"unknown field", http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/take-control",
			map[string]any{"version": 1, "worker_id": "mine"}, http.StatusBadRequest},
		{"malformed json", http.MethodPost, "/api/v1/conversations/" + cnvTConv + "/messages", "{", http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := cnvNewFakeStore()
			s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
			var rec *httptest.ResponseRecorder
			switch tt.body.(type) {
			case string:
				req := httptest.NewRequest(tt.method, "http://localhost:8080"+tt.target, strings.NewReader(tt.body.(string)))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Origin", "http://localhost:8080")
				req.Header.Set(HeaderCSRFToken, "csrf-token-value")
				rec = do(t, s, req)
			case map[string]any:
				rec = cnvPost(t, s, cnvTUserA, "http://localhost:8080"+tt.target, tt.body)
			default:
				rec = do(t, s, request(tt.method, "http://localhost:8080"+tt.target, nil))
			}
			if rec.Code != tt.want {
				t.Fatalf("%s %s = %d, want %d (%s)", tt.method, tt.target, rec.Code, tt.want, rec.Body)
			}
			if tt.want == http.StatusUnprocessableEntity {
				// A 422 must say what is wrong in the caller's terms: which field,
				// and what about it.
				if prob := decodeProblem(t, rec); prob.Title != "Validation Failed" || prob.Detail == "" {
					t.Errorf("problem = %+v, want a Validation Failed problem naming the field", prob)
				}
			}
			if tt.want == http.StatusNotFound && strings.Contains(tt.target, "/conversations") && len(store.denied) == 0 {
				t.Errorf("%s %s wrote no audit row although it refused", tt.method, tt.target)
			}
		})
	}
}

// --- profile writes (ADR-0030) ------------------------------------------

// cnvProfilePatchCall records what a PATCH asked for, so a test can assert the
// handler forwarded the triple verbatim rather than a normalised guess.
type cnvProfilePatchCall struct {
	profileID     string
	packageRef    *string
	target        *string
	lockDigest    *string
	askedOrgAdmin bool
	version       *int
	// visuals records what the PATCH's `visuals_enabled` member forwarded to the
	// store: nil means the body did not name it (ADR-0097 § 2's absent-means-
	// nothing), a pointer records the explicit value.
	visuals *bool
}

func (f *cnvFakeStore) createdProfile(name, launcher string) AgentProfileView {
	return AgentProfileView{
		ID: "p-" + name, Name: name, LauncherID: launcher,
		PermissionMode: "ask", CreatedAt: prjFixedTime, Version: 1,
	}
}

func (f *cnvFakeStore) findProfile(id string) *AgentProfileView {
	for i := range f.profiles {
		if f.profiles[i].ID == id {
			return &f.profiles[i]
		}
	}
	return nil
}

// CreateAgentProfile answers the way the store answers: the library role is the
// gate, and a duplicate name in the organization is a conflict, not a second row.
func (f *cnvFakeStore) CreateAgentProfile(_ context.Context, c Caller, in AgentProfileCreateInput) (AgentProfileView, error) {
	if !c.IsOrgAdmin {
		return AgentProfileView{}, ErrProfileForbidden
	}
	for _, p := range f.profiles {
		if p.Name == in.Name {
			return AgentProfileView{}, ErrProfileConflict
		}
	}
	view := f.createdProfile(in.Name, in.LauncherID)
	// The store-side answer mirrors the real one (ADR-0069 amendment 2026-11-11):
	// the launch axes the handler resolved land on the row, "" keeps the column
	// default the fake already prints (`ask`).
	if in.PermissionMode != "" {
		view.PermissionMode = in.PermissionMode
	}
	// ADR-0097 § 2: the create carries the visuals opt-in as submitted (the zero
	// value is opted out), and the view answers from it.
	view.VisualsEnabled = in.VisualsEnabled
	f.profiles = append(f.profiles, view)
	f.profileCreated = append(f.profileCreated, in)
	return view, nil
}

// PatchAgentProfileAPM answers with the store's own refusals, including the named
// 422 codes, so a handler that stopped validating still gets the store's answer
// and the two can never drift silently.
func (f *cnvFakeStore) PatchAgentProfileAPM(_ context.Context, c Caller, profileID string, in AgentProfileAPMPatch) (AgentProfileView, error) {
	if !apmPinComplete(in) {
		return AgentProfileView{}, &AgentProfileProblemError{Code: ProfileCodeAPMIncomplete,
			Detail: "the three apm members must be set or cleared together"}
	}
	p := f.findProfile(profileID)
	if p == nil {
		return AgentProfileView{}, ErrProfileNotFound
	}
	if !c.IsOrgAdmin {
		return AgentProfileView{}, ErrProfileForbidden
	}
	// The store's adapter answers "" or absent with an explicit null, because
	// "stages nothing" must not be readable as a target named "".
	set := func(dst **string, v *string) {
		if v == nil || *v == "" {
			*dst = nil
			return
		}
		*dst = v
	}
	digest := ""
	if in.APMLockDigest != nil {
		digest = *in.APMLockDigest
	}
	if digest != "" && !cnvFakeDigestPattern.MatchString(digest) {
		return AgentProfileView{}, &AgentProfileProblemError{Code: "apm_lock_digest_invalid",
			Detail: "apm_lock_digest must be sha256:<64 lowercase hex>"}
	}
	set(&p.APMPackageRef, in.APMPackageRef)
	set(&p.APMTarget, in.APMTarget)
	set(&p.APMLockDigest, in.APMLockDigest)
	// ADR-0097 § 2: the flag follows the MODEL's rule, not the triple's — an
	// absent member moves nothing; an explicit one lands.
	if in.VisualsEnabled != nil {
		p.VisualsEnabled = *in.VisualsEnabled
	}
	f.profilePatched = append(f.profilePatched, cnvProfilePatchCall{
		profileID: profileID, packageRef: in.APMPackageRef, target: in.APMTarget,
		lockDigest: in.APMLockDigest, askedOrgAdmin: c.IsOrgAdmin, version: in.Version,
		visuals: in.VisualsEnabled,
	})
	if in.Version != nil {
		p.Version = *in.Version + 1
	}
	return *p, nil
}
