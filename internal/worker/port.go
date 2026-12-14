package worker

import (
	"context"
	"errors"
	"time"

	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/events"
)

// This file defines what the M2 turn-execution loop consumes. Everything is
// an interface or a plain struct so the loop is testable with fakes and no
// store type leaks into execution semantics (AGENTS.md dependency rule);
// *postgres.TurnStore implements TurnStore.

// ErrLeaseLost reports that a fenced write did not land because this
// process is not the current owner of the turn (ADR-0016 §3: "zero rows
// means the worker lost the turn and must stop writing, not renew harder").
// It is the loop's signal to stop touching the turn entirely — the honest
// terminal state is then somebody else's to write.
var ErrLeaseLost = errors.New("worker: lease lost (fencing token no longer current)")

// Claim is one turn won by ClaimTurn: the lease triple (turn id, worker id,
// fencing token) plus everything needed to run it without re-reading
// mutable state.
type Claim struct {
	TurnID         string
	ConversationID string
	ProjectID      string
	OrganizationID string
	WorkerID       string
	FencingToken   int64

	Prompt      string
	SubmittedBy string

	// LauncherID and PermissionMode come from the turn's agent
	// profile (ADR-0068: from the turn row, which was stamped from the
	// conversation's next-turn profile at enqueue); ModeID resolution (which
	// session mode makes a launcher ask) is the launcher registry's knowledge,
	// injected via Config.AskModeID.
	LauncherID string
	// PermissionMode is the turn's resolved permission axis: ask |
	// preapproved_within_sandbox | deny | autonomous_within_sandbox, plus
	// ADR-0096 § 2's `os_user` ("runs as your OS user"). `os_user` is the local
	// profile's value and reaches a worker only on a turn the claim guard let a
	// `local_profile` worker lease (internal/store/postgres/turns.go's
	// trnClaimSQL), which is why the loop reads it as data rather than
	// re-deriving it. The conversation path runs it (L2-B3): `claimRunsOsUser`
	// pairs this field with the mode, the unit is prepared unsandboxed with the
	// operator's real HOME, and the turn journals one `execution_policy` notice at
	// its start. The refusals that remain are two, and neither is a fallback: the
	// pipeline attempt path refuses it as a condition that can never run there
	// (internal/worker/agentturn.go's ErrOsUserAttemptRefused — a workflow attempt
	// has no operator accepting the policy), and a NON-local worker that somehow
	// holds an `os_user` lease is refused as a claim-guard failure
	// (internal/worker/turnloop.go's errOsUserOffLocalWorker). Neither refusal is
	// `default:`'s "unknown permission mode": the mode is known, and saying so is
	// what keeps an honest refusal from reading like corrupt data.
	PermissionMode string
	// WorkerLocal is the claiming worker's registered ADR-0096 § 2.4 fact
	// (workers.local_profile), read with the rest of the claim. It is carried
	// because the alternative is a second read of mutable state inside the
	// lease (ADR-0016's rule), and because the honest answer to "an os_user
	// turn reached a worker that is not the installation's own" is a refusal
	// that names what is missing, not a degraded run. The `os_user` arm in
	// internal/worker/turnloop.go is this field's reader: with PermissionMode it
	// forms `claimRunsOsUser`, the one gate every local-launch arm asks.
	WorkerLocal bool
	// AgentProfileID is the profile this turn runs on (ADR-0068). The turn
	// loop keeps one live agent instance per conversation AND per profile:
	// a profile change closes the live session and launches a NEW ACP session
	// on the new profile in the same workspace, never resuming the old
	// profile's session (session/load belongs to the harness that made it).
	AgentProfileID string

	// MailAllowed (ADR-0072) says this turn may dispatch agent mail: the
	// project's `agent_mail_enabled` setting is on, this turn is not itself
	// a mailed target turn, and its conversation is not the target of any
	// link (depth 1 — a mailed chat never asks). It is resolved at claim
	// time; DispatchMail re-checks the setting at dispatch.
	MailAllowed bool

	// RepositoryID is the repository the conversation was created bound to
	// (ADR-0067), "" for an unbound chat. A bound chat's workspace holds that
	// repository alone: the design scopes a chat to one repository, and with
	// one repository its declared environment can be prepared (ADR-0093).
	RepositoryID string

	// LocalFolderPath is the real path of the `local_folder` repository this
	// conversation is bound to, read from that repository row WITH the lease
	// (ADR-0096 § 3, ADR-0016: the loop decides from claim data, never from a
	// second read). "" means this turn has no bound folder and runs the ordinary
	// git workspace arm. It is a path and not a `file://` URL because the row
	// stores the URL and the worker's contract is the directory: the store
	// resolves one form into the other (`LocalFolderPathOf`), so the path a turn
	// runs in is read in exactly one place. The turn loop re-resolves it at turn
	// start (a folder that vanished or was replaced by a link is refused) — the
	// stored path is an intention, not a guarantee.
	LocalFolderPath string
	// LocalVCS is the bound folder's recorded version control, "git" or "none"
	// (repositories.local_vcs, migration 00044). It is carried because ADR-0096
	// § 3.4 requires the UI/store line "no checkpoint, no rollback" for a plain
	// folder to come from the row, and because the read-only state recorder must
	// not run a git command in a directory the operator never claimed was one.
	LocalVCS string
	// ProjectFolderCount is how many `local_folder` repositories the turn's
	// project binds. The claim carries it so the git arm can say why an UNBOUND
	// chat in such a project cannot run: a folder is only ever chatted by binding
	// to it and running in place, so a whole-project workspace would either clone
	// the operator's directory (the thing ADR-0096 § 3 forbids) or drop a
	// repository the chat can see. "" in LocalFolderPath with a count above zero
	// is that case, and the refusal names it.
	ProjectFolderCount int
	// Kind is the conversation's ADR-0095 kind: "chat" or "orchestrator". An
	// orchestrator turn gets the session tools (token file, CLI env, egress
	// to serve, MCP where the launcher takes it) and the tool brief.
	Kind string
	// ProjectName, OwnerID and OwnerName name the project and the person the
	// conversation belongs to (the orchestrator brief's placeholders; the
	// orchestrator token is minted for OwnerID).
	ProjectName string
	OwnerID     string
	OwnerName   string
}

// TurnEvent is one journal append made on behalf of a turn or conversation.
type TurnEvent struct {
	Type      string
	ActorKind string
	ActorID   string
	Payload   any
}

// TurnOutcome closes a turn. Exactly one of the four terminal statuses is
// reported, with the harness's stop reason only when the harness reported
// one — an interrupted turn has no stop reason by construction (migration
// 00003 conversation_turn_interrupted_unreasoned).
type TurnOutcome struct {
	Status      string // completed | cancelled | failed | interrupted
	StopReason  string
	Reason      string // interrupted only: shutdown | ...
	Message     string // failed only: bounded diagnostic
	RequestedBy string // cancelled only: who asked
}

// PermissionOpen creates one durable permission prompt. Deadline is when
// the offer stops being actionable.
type PermissionOpen struct {
	ACPRequestID string
	ToolCallID   string
	Title        string
	Kind         string
	Options      []events.PermissionOption
	Deadline     time.Time
}

// PermissionState is the durable answer to a prompt: pending until the API
// (a decision) or the worker (expiry/cancel) settles it.
type PermissionState struct {
	Status    string // pending | decided | expired | cancelled
	OptionID  string
	DecidedBy string
}

// Repo is one project repository to mirror into the conversation workspace.
type Repo struct {
	// ID is repositories.id. M2 did not need it (a clone is addressed by URL);
	// M3 must, because workspace_repos has an FK to repositories(id) and a
	// repository *name* cannot fill a uuid column — and guessing one from the
	// name would be a topology record nobody could verify.
	ID            string
	Name          string
	GitURL        string
	DefaultBranch string
	// CredentialSecretID (ADR-0061) is non-empty when the repository has a
	// GitHub credential the mirror clone/fetch must resolve; it names the
	// secret, never a value.
	CredentialSecretID string
	// EnvironmentOverride (ADR-0093) is the repository's environment override
	// as stored: "auto" (detection), "none" (never prepare) or one kind —
	// always a canonical word, never empty (the column is NOT NULL DEFAULT
	// 'auto'). The unit passes it to the environment preparation's
	// EnvRequest.Override, which Detect applies to the declaration files.
	EnvironmentOverride string
}

// TurnStore is the loop's persistence port, implemented by
// *postgres.TurnStore. Every method whose name takes a Claim must fail with
// ErrLeaseLost when the (turn, worker, fencing token) triple is not the
// current one (ADR-0016 §9 obligation 2), and must write nothing in that
// case — fail closed, not partially.
type TurnStore interface {
	// ClaimTurn wins at most one queued turn (FOR UPDATE SKIP LOCKED,
	// conversation affinity through the live ACP binding).
	ClaimTurn(ctx context.Context, workerID string) (Claim, bool, error)
	// RenewLease extends the deadline; ErrLeaseLost when the triple no
	// longer matches.
	RenewLease(ctx context.Context, c Claim) error
	// BeginTurn moves leased→running and appends conversation.turn.started
	// and conversation.message.user in the same transaction.
	BeginTurn(ctx context.Context, c Claim, bindingID string, s domain.SessionInfo) error
	// AppendTurnEvent is the fenced journal append used for every
	// transcript write made on behalf of a turn.
	AppendTurnEvent(ctx context.Context, c Claim, ev TurnEvent) error
	// AppendConversationEvent appends a conversation-scoped event that
	// belongs to no turn (agent.session.connected/disconnected).
	AppendConversationEvent(ctx context.Context, conversationID string, ev TurnEvent) error
	// CancelRequested reads this turn's cancel flag; ErrLeaseLost when the
	// triple is stale.
	CancelRequested(ctx context.Context, c Claim) (time.Time, bool, error)
	// ControllerUser resolves the current controller for the cancelled-by
	// attribution; "" when control is held by none.
	ControllerUser(ctx context.Context, conversationID string) (string, bool, error)
	// FinishTurn writes the terminal row and the matching terminal event,
	// fenced on the triple.
	FinishTurn(ctx context.Context, c Claim, o TurnOutcome) error

	// OpenPermission inserts a pending prompt and appends
	// conversation.permission.requested, fenced on the triple.
	OpenPermission(ctx context.Context, c Claim, p PermissionOpen) (permissionID string, err error)
	// PermissionState reads the durable decision (polled/LISTENed by the
	// loop; no fencing — reading is safe for any owner).
	PermissionState(ctx context.Context, permissionID string) (PermissionState, error)
	// ClosePermission expires or cancels a still-pending prompt and appends
	// the decided event; returns the final state and whether this call
	// closed it (a decided row is never rewritten).
	ClosePermission(ctx context.Context, c Claim, permissionID, status string) (PermissionState, bool, error)
	// DecidePermissionByPolicy records a still-pending prompt as `decided` by
	// the turn's permission policy (ADR-0039 Option A): the row carries
	// decided_by_kind='policy' + the policy name and the chosen option, and
	// the decided event names the policy as the decider. Returns the final
	// state and whether this call decided it (a decided row is never
	// rewritten).
	DecidePermissionByPolicy(ctx context.Context, c Claim, permissionID, optionID, policy string) (PermissionState, bool, error)

	// ProjectRepos lists a project's repositories for workspace prep.
	ProjectRepos(ctx context.Context, projectID string) ([]Repo, error)

	// WorkspaceEvent appends a workspace-scoped journal event on this turn's
	// fence. It is separate from AppendTurnEvent because the subject is a
	// workspace, not a conversation transcript: workspace.prepared and
	// sandbox.verified carry grant roles and digest facts that a browser has no
	// business rendering as message content, and because several of them
	// (workspace.released, workspace.quarantined) can legitimately be written
	// after the turn has reached its terminal state.
	WorkspaceEvent(ctx context.Context, c Claim, ev TurnEvent) error

	// RecordBinding closes any stale live binding for the conversation and
	// inserts the new connected row; closedPrior lists the ids whose
	// bindings this call closed (so the loop can event them).
	RecordBinding(ctx context.Context, c Claim, s domain.SessionInfo) (bindingID string, closedPrior []string, err error)
	// ResumableSession returns the session id of a live binding this worker
	// lost its process for (worker restart before the reconciler noticed),
	// only when the recorded capabilities advertised loadSession and — since
	// ADR-0068 — the binding was launched by profileID. An empty profileID
	// skips the profile filter (the attempt path pins its profile in its plan;
	// nothing switches it mid-run): a switched conversation must launch NEW.
	ResumableSession(ctx context.Context, conversationID, workerID, profileID string) (domain.SessionInfo, bool, error)
	// CloseBinding marks this worker's live binding closed and returns the
	// affected ids for eventing.
	CloseBinding(ctx context.Context, conversationID, workerID, reason string) ([]string, error)
	// SetConversationStatus moves idle/active/disconnected as sessions come
	// and go.
	SetConversationStatus(ctx context.Context, conversationID, status string) error
}

// MailAsk is one mail command the agent emitted (ADR-0072): the target
// repository name and the question. Inputs of the mail tool; its output is
// the answer, delivered as the follow-up prompt on the asking chat.
type MailAsk struct {
	Repo     string
	Question string
}

// MailResult is the store's answer for one MailAsk. State is "asked" (a
// link row exists; LinkID names it) or "rejected" (no link; Reason says
// why). Rejection is not an error: the turn completed, this ask was simply
// not honoured.
type MailResult struct {
	Repo     string
	Question string
	State    string
	LinkID   string
	Reason   string
}

// MailPort is the agent-mail persistence surface (ADR-0072). It is a
// separate port from TurnStore — not a method set bolted onto it — so every
// existing TurnStore fake stays a fake and a worker without the mail
// migration simply has no mail port: NewTurnLoop type-asserts its store.
type MailPort interface {
	// DispatchMail interprets the asking turn's mail commands: for each
	// honoured ask it creates the linked target conversation, enqueues its
	// read-only (permission_override='ask') answer turn, and journals
	// conversation.mail.asked; every rejected ask journals the same event
	// with state "rejected". Fenced on the asking turn's lease triple: a
	// stale worker dispatches nothing.
	DispatchMail(ctx context.Context, c Claim, asks []MailAsk) ([]MailResult, error)
	// EnqueueMailNotice queues a system-authored follow-up prompt on a
	// conversation (the answer or rejection notice for an ask). It is a
	// no-op — inserted=false, nil error — when the conversation already
	// carries a non-terminal turn or is archived: a human prompt always
	// wins the race against a notice.
	EnqueueMailNotice(ctx context.Context, conversationID, prompt, submittedBy string) (inserted bool, err error)
}

// MailRepoAccess is what the worker must know about a conversation before it
// builds a sandbox (ADR-0072 § 12).
type MailRepoAccess struct {
	// Asked says the conversation is the *asked side* of an agent-mail link:
	// another chat's question brought this agent into being here.
	Asked bool
	// EditsApproved says a person has authorised this chat to change its
	// repository: they answered one of its prompts with an `allow_*` option (a
	// durable row naming them, ADR-0016 § 5's answer recorded per ADR-0039 — a
	// *policy* verdict is not a person), or they hold the controller lock and
	// queued this turn themselves, which is their own instruction. Neither arm
	// is ever inferred from an agent's words, and a turn the mail channel
	// authored never counts as a person's yes.
	EditsApproved bool
}

// ReadOnlyRepo is the rule § 12 enforces: the asked side runs with its
// repository mounted read-only, and nothing else does. A chat that is not
// asked-side is an ordinary conversation; an asked chat whose edits a person
// approved is no longer read-only.
func (a MailRepoAccess) ReadOnlyRepo() bool { return a.Asked && !a.EditsApproved }

// MailSandboxPort is the read of that state. It is a separate port asserted
// beside MailPort's (so a store fake that speaks dispatch but not this stays
// the fake it was): a worker whose store cannot answer it has no read-only
// mounts, which is exactly the pre-§ 12 shape — and it keeps failing closed on
// `ask` under ADR-0069, so the missing read cannot widen a sandbox.
type MailSandboxPort interface {
	// MailRepoAccess answers the § 12 question for the turn about to launch.
	MailRepoAccess(ctx context.Context, c Claim) (MailRepoAccess, error)
}

// WorkspacePrep prepares the per-conversation working directory before a
// session launches and reports human-readable notes (clone failures) for the
// transcript — never fatal unless the directory itself cannot exist
// (communication-spec/05 layout: repos/<name>/, scratch/, meta/).
type WorkspacePrep interface {
	Prepare(ctx context.Context, conversationID string, repos []Repo) (workDir string, notes []string, err error)
}

// VisualsTokens is the worker's port on the ADR-0097 § 2 credential: the
// per-turn bearer token the `visuals` tool service authenticates. It is a separate
// port rather than methods bolted onto TurnStore (MailPort's reasoning): a store
// that does not speak it leaves every turn running without the tool, which is the
// pre-ADR-0097 shape, and the worker imports no driver, so the mint lives behind
// an interface exactly as the orchestrator's does.
//
// The mint is the ONLY opt-in read on the worker side. It is refused — typed, with
// ErrVisualsMintRefused — when the turn's stamped profile has visuals_enabled off,
// and the worker never reads the flag itself to guess ahead of that answer: one
// authority, in the one statement that also writes the row.
type VisualsTokens interface {
	// MintVisualsToken returns the token and its id; the id is nothing the caller
	// keeps — revoke is by turn, so a turn's teardown ends every credential minted
	// for it. userID is the conversation's owner as the claim read it, and profileID
	// is the profile the TURN was stamped with: the mint re-checks both against the
	// conversation, the membership and the turn row in its own statement, so an owner
	// or a profile that moved between the claim and the mint refuses the token rather
	// than minting a wider one. A caller that cannot name the owner its conversation
	// belongs to (the pipeline attempt's seam today carries no user) passes "" and is
	// refused — the store's WHERE c.created_by = $5 makes that refusal the honest
	// answer rather than a guess.
	MintVisualsToken(ctx context.Context, projectID, conversationID, turnID, userID, profileID string, ttl time.Duration) (token, tokenID string, err error)
	// ExtendVisualsToken raises one turn's live tokens to that turn's CURRENT
	// lease_expires_at and reports whether anything was raised. It can never widen
	// the credential past the lease the control plane wrote: the store applies the
	// live-lease predicate in the same statement.
	//
	// What that predicate is NOT is a fence. The statement matches the turn row's
	// status and deadline, not the (worker, fencing_token) pair, so a worker that
	// lost the turn but did not know it yet still gets extended == true while the new
	// holder renews the same lease — the token's ceiling is the lease's, and this
	// worker's own dead-handle discovery (the lease renewal refusing it, or
	// turnloop's lost-lease teardown) is what actually stops it beating. A stale
	// extension therefore cannot outlive the takeover by more than one tick, and it
	// cannot outlive the lease at all; saying "the same fact the lease renewal
	// reports" would overstate what this one statement asserts.
	ExtendVisualsToken(ctx context.Context, turnID string) (extended bool, err error)
	// RevokeVisualsToken ends every live token of one turn. A failure is not
	// fatal by ADR-0097 § 2's own rule: the token dies at lease expiry regardless.
	RevokeVisualsToken(ctx context.Context, turnID string) error
}

// VisualStaleness is the worker's port on the ADR-0097 § 4 flip: at the end of a
// turn that changed repository paths, the loop hands the store those paths and the
// store marks stale every visual revision of the same conversation an earlier turn
// published or revised that refs one of them. It is a separate port from
// VisualsTokens on purpose: the credential is the AGENT's door into the store and
// needs a profile opt-in, while the flip is the WORKER's own turn-end bookkeeping
// and runs whether or not this turn held a token — a diagram an earlier turn drew
// goes stale when a later turn moves its ground, and the later turn needs no
// visuals profile for that to be true.
//
// The call is best effort by contract: the caller logs an error and the turn
// stands (the flag is advisory, and the terminal state is already written when
// this runs), and the store itself caps the path list, treats an empty set as a
// no-op and repeats as no-ops.
type VisualStaleness interface {
	// MarkStaleForChangedPaths marks stale the earlier-turn revisions of one
	// conversation whose refs intersect the paths `turnID` changed, and returns how
	// many rows it flipped. projectID and conversationID travel with the claim: the
	// flip touches no document outside that conversation in that project.
	MarkStaleForChangedPaths(ctx context.Context, projectID, conversationID, turnID string, paths []string) (int, error)
}
