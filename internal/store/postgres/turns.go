package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/events"
	"github.com/dbirks/communication/internal/worker"
)

// TurnStore is the execution worker's persistence face: the fenced claim /
// lease / transcript / permission / binding writes of ADR-0016 §3–§5. It
// implements worker.TurnStore; every turn-scoped write takes a FOR UPDATE
// row lock on the turn first and fails worker.ErrLeaseLost unless
// (turn, worker, fencing token) is the current triple, with the journal
// append in the same transaction — a stale owner cannot land even a partial
// write (ADR-0016 §9 obligation 2, "fail closed").
//
// The worker's journal INSERT lives here (trnAppendTx) rather than reusing
// AppendEvent because it must also set conversation_id — the transcript is
// this journal scoped to a conversation (ADR-0016), and the append path
// here is the one the conversation stream reads.
type TurnStore struct {
	Pool *pgxpool.Pool

	// Kind limits ClaimTurn to conversations of one kind ("chat" or
	// "orchestrator"); empty claims every kind. ADR-0095: a worker runs a
	// second turn loop for orchestrator turns, because an orchestrator turn
	// waits on chat turns, and one sequential loop would deadlock behind it.
	Kind string

	// LeaseTTL is the lease this store hands out at claim time; zero uses
	// worker.DefaultLeaseTTL (30 s, ADR-0016 §3).
	LeaseTTL time.Duration

	// MailAnswerTimeout bounds how long a dispatched ask may wait in `asked`
	// before the reconciler expires it; zero uses DefaultMailAnswerTimeout
	// (ADR-0072).
	MailAnswerTimeout time.Duration
	// MailCap caps the links one conversation may open; zero uses
	// DefaultMailCap (ADR-0072).
	MailCap int
}

var _ worker.TurnStore = (*TurnStore)(nil)

// trnErrStaleLease is the internal alias: every rejection paths back to
// worker.ErrLeaseLost so the loop has one error to branch on.
var trnErrStaleLease = worker.ErrLeaseLost

// trnClaimSQL is the claim statement ADR-0016 §3 pins verbatim (mirrored and
// exercised by migrate_test.go's migClaimSQL): FOR UPDATE SKIP LOCKED over
// queued turns, affinity through the live binding, fencing token drawn from
// the sequence at claim time.
//
// ADR-0096 § 2.4 (L-D2) adds the third arm: an `os_user` turn is claimed only by
// a worker that registered itself as this installation's local worker
// (guard 3 — "shared workers never claim a turn carrying it", written as the
// claim and not as a comment). The arm needs two joins, both on keys this
// statement already trusts:
//
//   - `ap` is the turn's own agent profile, joined by the SAME COALESCE the
//     post-claim detail read uses, so the guard sees the mode the turn will
//     really run and nothing drift-prone is derived twice;
//   - `wr` is the CLAIMING worker, joined on the statement's own worker-id
//     parameter. A worker id with no row now claims nothing at all instead of
//     reaching the write and dying on the worker_id foreign key — the same
//     honest answer, arrived at sooner.
//
// The COALESCE's third arm is the column default `ask` (migrations/00003), not
// a guess: it is what the mode of a turn with neither an override nor a readable
// profile row WOULD resolve to. Such a row is refused below rather than claimed,
// because the post-claim detail read joins the profile with INNER JOIN and would
// answer "leased, then unreadable" — an honest refusal at the claim beats a
// turn wedged in `leased` on a read that can never succeed. Nothing here reads
// the sandbox columns: a team lab runs `permissive-dev` legitimately, so
// enforcement is no proxy for local.
const trnClaimSQL = `
	UPDATE conversation_turns t
	SET status = 'leased',
	    worker_id = w.worker_id,
	    lease_expires_at = now() + make_interval(secs => $2::double precision),
	    fencing_token = nextval('conversation_turn_fencing_seq')
	FROM (
		SELECT c.id AS conversation_id, t2.id AS turn_id, $1::uuid AS worker_id
		FROM conversation_turns t2
		JOIN conversations c ON c.id = t2.conversation_id
		LEFT JOIN agent_profiles ap
		       ON ap.id = COALESCE(t2.agent_profile_id, c.agent_profile_id)
		JOIN workers wr ON wr.id = $1::uuid
		LEFT JOIN acp_session_bindings b
		       ON b.conversation_id = c.id AND b.status = 'connected'
		WHERE t2.status = 'queued'
		  AND c.status <> 'archived'
		  AND ap.id IS NOT NULL
		  AND (b.worker_id IS NULL OR b.worker_id = $1::uuid)
		  AND ($3::text = '' OR c.kind = $3::text)
		  AND NOT (COALESCE(t2.permission_override, ap.permission_mode, 'ask') = 'os_user'
		           AND NOT wr.local_profile)
		ORDER BY t2.created_at, t2.id
		FOR UPDATE OF t2 SKIP LOCKED
		LIMIT 1
	) w
	WHERE t.id = w.turn_id
	RETURNING t.id, t.conversation_id, t.worker_id, t.fencing_token`

// ClaimTurn wins at most one queued turn for workerID. The detail read is a
// second statement: the claim itself is the pinned single statement, and
// what it describes (prompt, profile, project, the claiming worker's ADR-0096
// § 2.4 local fact, and the bound repository's folder facts) cannot change while
// we hold the lease. The folder facts — the bound `local_folder` repository's real
// path, its recorded version control, and how many folders the project binds — are
// read HERE rather than by a later query because the turn loop must not choose its
// workspace arm from a row read after the lease was taken: the directory a claim
// names is part of what the claim means (ADR-0096 § 3), and a claim that promised
// "run in place" from a statement run after the claim could be pointing at a
// directory somebody moved. The claim's `Kind`/`ID` for other repositories are not
// read here; ProjectRepos still lists the git rows.
func (s *TurnStore) ClaimTurn(ctx context.Context, workerID string) (worker.Claim, bool, error) {
	ttl := s.LeaseTTL
	if ttl <= 0 {
		ttl = worker.DefaultLeaseTTL
	}
	var (
		c            worker.Claim
		turnID       string
		conversation string
		owner        string
		boundKind    string
		folderURL    string
	)
	err := s.Pool.QueryRow(ctx, trnClaimSQL, workerID, ttl.Seconds(), s.Kind).
		Scan(&turnID, &conversation, &owner, &c.FencingToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return worker.Claim{}, false, nil
	}
	if err != nil {
		return worker.Claim{}, false, fmt.Errorf("postgres: claim turn: %w", err)
	}
	c.TurnID, c.ConversationID, c.WorkerID = turnID, conversation, owner

	err = s.Pool.QueryRow(ctx, `
		SELECT t.prompt, t.submitted_by::text, c.project_id::text, p.organization_id::text,
		       ap.launcher_id, COALESCE(t.permission_override, ap.permission_mode),
		       COALESCE(t.agent_profile_id, c.agent_profile_id)::text,
		       p.agent_mail_enabled AND t.mail_link_id IS NULL
		         AND NOT EXISTS (
		             SELECT 1 FROM conversation_links ml
		             WHERE ml.to_conversation_id = c.id
		         ),
		       COALESCE(c.repository_id::text, ''),
		       c.kind, p.name, c.created_by::text, COALESCE(owner.display_name, ''),
		       COALESCE(wr.local_profile, false),
		       COALESCE(r.kind, ''),
		       CASE WHEN r.kind = 'local_folder' THEN r.git_url ELSE '' END,
		       COALESCE(r.local_vcs, ''),
		       (SELECT count(*) FROM repositories f
		         WHERE f.project_id = c.project_id AND f.kind = 'local_folder')
		FROM conversation_turns t
		JOIN conversations c ON c.id = t.conversation_id
		JOIN projects p ON p.id = c.project_id
		JOIN agent_profiles ap ON ap.id = COALESCE(t.agent_profile_id, c.agent_profile_id)
		LEFT JOIN users owner ON owner.id = c.created_by
		LEFT JOIN workers wr ON wr.id = t.worker_id
		LEFT JOIN repositories r ON r.id = c.repository_id
		WHERE t.id = $1`, turnID).
		Scan(&c.Prompt, &c.SubmittedBy, &c.ProjectID, &c.OrganizationID, &c.LauncherID, &c.PermissionMode, &c.AgentProfileID, &c.MailAllowed, &c.RepositoryID,
			&c.Kind, &c.ProjectName, &c.OwnerID, &c.OwnerName, &c.WorkerLocal,
			&boundKind, &folderURL, &c.LocalVCS, &c.ProjectFolderCount)
	if c.Kind == "orchestrator" {
		// ADR-0095: an orchestrator drives chats through its session tools,
		// never through agent mail.
		c.MailAllowed = false
	}
	if err != nil {
		return worker.Claim{}, false, fmt.Errorf("postgres: read claimed turn %s: %w", turnID, err)
	}
	if boundKind == RepositoryKindLocalFolder {
		// The bound repository is a `local_folder` row, so this turn runs IN the
		// directory the row names. The column stores that path as a `file://` URL
		// (ADR-0096 § 3.2: the column stays credentialed-URL-shaped for anything
		// that scans it); this is the only place it becomes a path again, so the
		// worker's contract is a directory and never a URL to parse.
		c.LocalFolderPath = LocalFolderPathOf(folderURL)
		if c.LocalFolderPath == "" {
			// A folder row whose `git_url` is not a `file://` URL is a row this build
			// cannot honour, and the honest answer to that is a failed claim rather than
			// a claim with no folder on it. An empty path reads as "an ordinary git chat"
			// all the way to the workspace arm, which prepares a checkout of the
			// project's git repositories and answers the prompt beside a directory nobody
			// opened — the transcript describing a scope the operator never chose, which
			// is the fail-open ADR-0096 § 3.2 exists to close. The turn stays `queued`
			// and the turn's lease is left to expire the way every detail-read failure
			// this function can answer with leaves it: the reconciler marks it
			// interrupted and never a success (internal/store/postgres/reconciler.go),
			// so an undecodable row costs a turn with a sentence in the worker's log
			// rather than running a turn nobody asked for.
			return worker.Claim{}, false, fmt.Errorf(
				"postgres: claim turn %s: conversation %s is bound to the local folder repository %q, whose git_url "+
					"%q is not a file:// URL (ADR-0096 § 3.2), so this turn has no directory to run in: re-bind the "+
					"folder rather than editing the row", turnID, conversation, c.RepositoryID, folderURL)
		}
	}
	return c, true, nil
}

// trnFenceSELECT locks the turn row and returns its current lease triple
// and status. Every fenced write starts here: the row lock plus the
// in-transaction comparison is what makes "the dead owner's write cannot
// land even partially" true.
const trnFenceSELECT = `
	SELECT worker_id::text, fencing_token, status
	FROM conversation_turns WHERE id = $1::uuid FOR UPDATE`

// trnCheckFence locks the turn and verifies the triple. whenNonTerminal
// additionally requires leased/running (transcript and lifecycle writes);
// lease checks against a terminal row are the double-finish case and are
// rejected the same way — the writer is no longer speaking for this turn.
func trnCheckFence(ctx context.Context, tx pgx.Tx, c worker.Claim) error {
	var owner string
	var token int64
	var status string
	err := tx.QueryRow(ctx, trnFenceSELECT, c.TurnID).Scan(&owner, &token, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return trnErrStaleLease
	}
	if err != nil {
		return fmt.Errorf("postgres: fence turn %s: %w", c.TurnID, err)
	}
	if owner != c.WorkerID || token != c.FencingToken {
		return trnErrStaleLease
	}
	if status != events.TurnStatusLeased && status != events.TurnStatusRunning {
		return trnErrStaleLease
	}
	return nil
}

// trnWithFencedTx runs fn inside a transaction that has already proven the
// lease triple, committing on success.
func (s *TurnStore) trnWithFencedTx(ctx context.Context, c worker.Claim, fn func(ctx context.Context, tx pgx.Tx) error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin fenced turn tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := trnCheckFence(ctx, tx, c); err != nil {
		return err
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres: commit fenced turn tx: %w", err)
	}
	return nil
}

// RenewLease extends the deadline strictly on the current triple. Zero
// affected rows is ErrLeaseLost: "the worker lost the turn and must stop
// writing, not renew harder" (ADR-0016 §3). It also refreshes the live
// binding's last_seen_at so liveness of the session travels with the lease.
func (s *TurnStore) RenewLease(ctx context.Context, c worker.Claim) error {
	ttl := s.LeaseTTL
	if ttl <= 0 {
		ttl = worker.DefaultLeaseTTL
	}
	return s.trnWithFencedTx(ctx, c, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE conversation_turns
			SET lease_expires_at = now() + make_interval(secs => $4::double precision)
			WHERE id = $1 AND worker_id = $2 AND fencing_token = $3
			  AND status IN ('leased', 'running')`,
			c.TurnID, c.WorkerID, c.FencingToken, ttl.Seconds())
		if err != nil {
			return fmt.Errorf("postgres: renew lease turn %s: %w", c.TurnID, err)
		}
		if tag.RowsAffected() == 0 {
			return trnErrStaleLease
		}
		_, err = tx.Exec(ctx, `
			UPDATE acp_session_bindings SET last_seen_at = now()
			WHERE conversation_id = (SELECT conversation_id FROM conversation_turns WHERE id = $1)
			  AND worker_id = $2 AND status = 'connected'`, c.TurnID, c.WorkerID)
		if err != nil {
			return fmt.Errorf("postgres: touch binding for turn %s: %w", c.TurnID, err)
		}
		return nil
	})
}

// BeginTurn moves the claimed turn leased→running and appends
// conversation.turn.started under the fence.
//
// It deliberately does NOT append conversation.message.user. That row belongs
// to the enqueue transaction in the control plane
// (CnvStore.PostMessage/CreateConversation), which is what makes ADR-0016 §7's
// "the transcript and the queued work can never disagree" literally true: one
// prompt, one user row, written with the turn itself. An append here produced
// a second copy of every prompt in the transcript, and in the wrong order —
// turn.started landed before the user's own message (observed in the integrated
// M2 lab run, 2026-10-15).
func (s *TurnStore) BeginTurn(ctx context.Context, c worker.Claim, bindingID string, sess domain.SessionInfo) error {
	return s.trnWithFencedTx(ctx, c, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			UPDATE conversation_turns
			SET status = 'running', started_at = COALESCE(started_at, now())
			WHERE id = $1`, c.TurnID); err != nil {
			return fmt.Errorf("postgres: mark turn running %s: %w", c.TurnID, err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE conversations SET status = 'active', updated_at = now()
			WHERE id = $1 AND status <> 'archived'`, c.ConversationID); err != nil {
			return fmt.Errorf("postgres: activate conversation %s: %w", c.ConversationID, err)
		}
		_, err := trnAppendTx(ctx, tx, c.OrganizationID, c.ProjectID, c.ConversationID, worker.TurnEvent{
			Type:      events.TypeConversationTurnStarted,
			ActorKind: events.ActorKindWorker,
			ActorID:   c.WorkerID,
			Payload: events.TurnStartedPayload{
				ConversationID: c.ConversationID,
				TurnID:         c.TurnID,
				WorkerID:       c.WorkerID,
				FencingToken:   c.FencingToken,
				BindingID:      bindingID,
				ACPSessionID:   sess.ACPSessionID,
				SessionOrigin:  orDefaultStr(sess.Origin, events.SessionOriginNew),
			},
		})
		return err
	})
}

// AppendTurnEvent is the fenced transcript append every worker-side event
// for a turn goes through (tool calls, coalesced agent text, terminal
// markers written by the caller).
func (s *TurnStore) AppendTurnEvent(ctx context.Context, c worker.Claim, ev worker.TurnEvent) error {
	return s.trnWithFencedTx(ctx, c, func(ctx context.Context, tx pgx.Tx) error {
		_, err := trnAppendTx(ctx, tx, c.OrganizationID, c.ProjectID, c.ConversationID, ev)
		return err
	})
}

// WorkspaceEvent appends a workspace- or sandbox-scoped event on this turn's
// fence. It is AppendTurnEvent with a name that says what the subject is: the
// payloads (workspace.prepared, sandbox.verified, …) describe a workspace and a
// policy rather than a transcript line, and the distinction is why the loop has
// two calls. Both are fenced, because every one of them reports a security fact
// about a run and an unfenced append is how a stale worker gets to lie about
// having sandboxed something.
//
// The fence is the owner+token pair, not the turn's status: capture-side
// events (workspace.committed, and the permission stragglers) legitimately
// arrive *after* the terminal write — that is D9's ordering, so a capture
// failure can never erase the fact that a turn happened. A lease stolen by a
// re-claim rotates the token, so the triple-only check still refuses the one
// writer it exists to refuse; requiring a non-terminal status here would make
// workspace.committed unjournalable by construction (deviation D24 says these
// appends "can legitimately be written after the turn has reached its terminal
// state" — this is that promise, kept).
func (s *TurnStore) WorkspaceEvent(ctx context.Context, c worker.Claim, ev worker.TurnEvent) error {
	return s.trnWithFenceTripleTx(ctx, c, func(ctx context.Context, tx pgx.Tx) error {
		_, err := trnAppendTx(ctx, tx, c.OrganizationID, c.ProjectID, c.ConversationID, ev)
		return err
	})
}

// AppendConversationEvent appends a conversation-scoped event that belongs
// to no in-flight turn (agent.session.connected/disconnected). Scope (org,
// project) is resolved from the conversation itself, so a caller cannot
// forge one; fencing does not apply because these rows are not turn-scoped
// writes (ADR-0016 §9 obligation 2 names turn writes and turn appends).
func (s *TurnStore) AppendConversationEvent(ctx context.Context, conversationID string, ev worker.TurnEvent) error {
	var projectID, orgID string
	if err := s.Pool.QueryRow(ctx, `
		SELECT c.project_id::text, p.organization_id::text
		FROM conversations c JOIN projects p ON p.id = c.project_id WHERE c.id = $1`,
		conversationID).Scan(&projectID, &orgID); err != nil {
		return fmt.Errorf("postgres: resolve conversation %s scope: %w", conversationID, err)
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin conversation event tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := trnAppendTx(ctx, tx, orgID, projectID, conversationID, ev); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// CancelRequested reports whether a cancel has been requested for this
// still-owned, non-terminal turn. No matching row means we are stale.
func (s *TurnStore) CancelRequested(ctx context.Context, c worker.Claim) (time.Time, bool, error) {
	var at *time.Time
	err := s.Pool.QueryRow(ctx, `
		SELECT cancel_requested_at FROM conversation_turns
		WHERE id = $1 AND worker_id = $2 AND fencing_token = $3
		  AND status IN ('leased', 'running')`,
		c.TurnID, c.WorkerID, c.FencingToken).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, trnErrStaleLease
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("postgres: read cancel flag turn %s: %w", c.TurnID, err)
	}
	if at == nil {
		return time.Time{}, false, nil
	}
	return *at, true, nil
}

// ControllerUser reads the current human controller (for cancelled-by
// attribution; "" when control is held by none).
func (s *TurnStore) ControllerUser(ctx context.Context, conversationID string) (string, bool, error) {
	var uid *string
	err := s.Pool.QueryRow(ctx, `
		SELECT controller_user_id::text FROM conversation_control WHERE conversation_id = $1`,
		conversationID).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("postgres: read control for %s: %w", conversationID, err)
	}
	if uid == nil {
		return "", true, nil
	}
	return *uid, true, nil
}

// FinishTurn writes the terminal row and exactly one terminal event, both
// under the fence. interrupted carries a reason and no stop reason (the DB
// enforces the pairing; a wrong combination here is a bug report, not a
// retry).
func (s *TurnStore) FinishTurn(ctx context.Context, c worker.Claim, o worker.TurnOutcome) error {
	eventType, payload, stop, err := trnTerminal(c, o)
	if err != nil {
		return err
	}
	return s.trnWithFencedTx(ctx, c, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			UPDATE conversation_turns
			SET status = $2, finished_at = now(), stop_reason = NULLIF($3, '')
			WHERE id = $1`, c.TurnID, o.Status, stop); err != nil {
			return fmt.Errorf("postgres: finish turn %s as %s: %w", c.TurnID, o.Status, err)
		}
		_, err := trnAppendTx(ctx, tx, c.OrganizationID, c.ProjectID, c.ConversationID, worker.TurnEvent{
			Type:      eventType,
			ActorKind: events.ActorKindWorker,
			ActorID:   c.WorkerID,
			Payload:   payload,
		})
		if err != nil {
			return err
		}
		// Agent mail (ADR-0072): if this turn is a link's answering turn, the
		// same fenced transaction settles the link, journals the answer on
		// both chats and queues the follow-up prompt on the asking chat.
		return trnResolveMailTx(ctx, tx, c, o)
	})
}

// trnTerminal validates an outcome against the vocabulary and builds its
// event payload.
func trnTerminal(c worker.Claim, o worker.TurnOutcome) (string, any, string, error) {
	switch o.Status {
	case events.TurnStatusCompleted:
		return events.TypeConversationTurnCompleted, events.TurnCompletedPayload{
			ConversationID: c.ConversationID, TurnID: c.TurnID, WorkerID: c.WorkerID,
			FencingToken: c.FencingToken, StopReason: o.StopReason,
		}, o.StopReason, nil
	case events.TurnStatusCancelled:
		return events.TypeConversationTurnCancelled, events.TurnCancelledPayload{
			ConversationID: c.ConversationID, TurnID: c.TurnID, WorkerID: c.WorkerID,
			FencingToken: c.FencingToken, StopReason: o.StopReason, RequestedBy: o.RequestedBy,
		}, o.StopReason, nil
	case events.TurnStatusFailed:
		return events.TypeConversationTurnFailed, events.TurnFailedPayload{
			ConversationID: c.ConversationID, TurnID: c.TurnID, WorkerID: c.WorkerID,
			FencingToken: c.FencingToken, StopReason: o.StopReason, Message: o.Message,
		}, o.StopReason, nil
	case events.TurnStatusInterrupted:
		reason := o.Reason
		if reason == "" {
			reason = events.InterruptShutdown
		}
		if !events.ValidInterruptReason(reason) {
			return "", nil, "", fmt.Errorf("postgres: unknown interrupt reason %q", reason)
		}
		return events.TypeConversationTurnInterrupted, events.TurnInterruptedPayload{
			ConversationID: c.ConversationID, TurnID: c.TurnID, WorkerID: c.WorkerID,
			FencingToken: c.FencingToken, Reason: reason,
		}, "", nil // interrupted never borrows a stop reason
	default:
		return "", nil, "", fmt.Errorf("postgres: %q is not a terminal turn status", o.Status)
	}
}

// ---------------------------------------------------------------- permission

// OpenPermission inserts a pending prompt and appends
// conversation.permission.requested under the fence.
func (s *TurnStore) OpenPermission(ctx context.Context, c worker.Claim, p worker.PermissionOpen) (string, error) {
	options, err := json.Marshal(p.Options)
	if err != nil {
		return "", fmt.Errorf("postgres: encode permission options: %w", err)
	}
	var id string
	err = s.trnWithFencedTx(ctx, c, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO permission_requests
				(conversation_id, turn_id, acp_request_id, tool_call_id, tool_title, tool_kind, options, deadline_at)
			VALUES ($1, $2, $3, NULLIF($4, ''), $5, $6, $7::jsonb, $8)
			RETURNING id::text`,
			c.ConversationID, c.TurnID, p.ACPRequestID, p.ToolCallID, p.Title, p.Kind, options, p.Deadline).
			Scan(&id)
		if err != nil {
			return fmt.Errorf("postgres: open permission turn %s: %w", c.TurnID, err)
		}
		deadline := ""
		if !p.Deadline.IsZero() {
			deadline = p.Deadline.UTC().Format(time.RFC3339)
		}
		_, err = trnAppendTx(ctx, tx, c.OrganizationID, c.ProjectID, c.ConversationID, worker.TurnEvent{
			Type:      events.TypeConversationPermissionRequested,
			ActorKind: events.ActorKindWorker,
			ActorID:   c.WorkerID,
			Payload: events.PermissionRequestedPayload{
				ConversationID:      c.ConversationID,
				TurnID:              c.TurnID,
				PermissionRequestID: id,
				ToolCallID:          p.ToolCallID,
				Title:               p.Title,
				Kind:                p.Kind,
				Options:             p.Options,
				DeadlineAt:          deadline,
			},
		})
		return err
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// PermissionState reads a prompt's durable answer. Reads are unfenced by
// design: observing a decision cannot corrupt state (only writes fence).
func (s *TurnStore) PermissionState(ctx context.Context, permissionID string) (worker.PermissionState, error) {
	var st worker.PermissionState
	var optionID, decidedBy *string
	err := s.Pool.QueryRow(ctx, `
		SELECT status, decision_option_id, decided_by::text FROM permission_requests WHERE id = $1`,
		permissionID).Scan(&st.Status, &optionID, &decidedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, fmt.Errorf("postgres: permission %s: %w", permissionID, ErrNotFound)
	}
	if err != nil {
		return st, fmt.Errorf("postgres: read permission %s: %w", permissionID, err)
	}
	if optionID != nil {
		st.OptionID = *optionID
	}
	if decidedBy != nil {
		st.DecidedBy = *decidedBy
	}
	return st, nil
}

// ClosePermission expires or cancels a still-pending prompt and appends the
// decided event. A row the API already decided is returned as-is, never
// rewritten (the decision is durable before it is live, ADR-0016 §5). The
// fence triple must still match even on a terminal turn (a prompt can close
// after the turn ended).
func (s *TurnStore) ClosePermission(ctx context.Context, c worker.Claim, permissionID, status string) (worker.PermissionState, bool, error) {
	if status != events.PermissionStatusExpired && status != events.PermissionStatusCancelled {
		return worker.PermissionState{}, false, fmt.Errorf("postgres: ClosePermission cannot close as %q", status)
	}
	var closed bool
	var final worker.PermissionState
	err := s.trnWithFenceTripleTx(ctx, c, func(ctx context.Context, tx pgx.Tx) error {
		var st string
		var optionID, decidedBy *string
		err := tx.QueryRow(ctx, `
			UPDATE permission_requests SET status = $2, decided_at = now()
			WHERE id = $1 AND status = 'pending'
			RETURNING status`, permissionID, status).Scan(&st)
		if errors.Is(err, pgx.ErrNoRows) {
			// Someone else closed it — read what they wrote.
			err := tx.QueryRow(ctx, `
				SELECT status, decision_option_id, decided_by::text FROM permission_requests WHERE id = $1`,
				permissionID).Scan(&st, &optionID, &decidedBy)
			if err != nil {
				return fmt.Errorf("postgres: read permission %s: %w", permissionID, err)
			}
			final = trnPermState(st, optionID, decidedBy)
			return nil
		}
		if err != nil {
			return fmt.Errorf("postgres: close permission %s: %w", permissionID, err)
		}
		closed = true
		final = worker.PermissionState{Status: status}
		_, err = trnAppendTx(ctx, tx, c.OrganizationID, c.ProjectID, c.ConversationID, worker.TurnEvent{
			Type:      events.TypeConversationPermissionDecided,
			ActorKind: events.ActorKindWorker,
			ActorID:   c.WorkerID,
			Payload: events.PermissionDecidedPayload{
				ConversationID:      c.ConversationID,
				TurnID:              c.TurnID,
				PermissionRequestID: permissionID,
				Status:              status,
			},
		})
		return err
	})
	if err != nil {
		return worker.PermissionState{}, false, err
	}
	return final, closed, nil
}

func trnPermState(status string, optionID, decidedBy *string) worker.PermissionState {
	st := worker.PermissionState{Status: status}
	if optionID != nil {
		st.OptionID = *optionID
	}
	if decidedBy != nil {
		st.DecidedBy = *decidedBy
	}
	return st
}

// DecidePermissionByPolicy records a still-pending prompt as `decided` by the
// turn's permission policy (ADR-0039 Option A): the row carries
// decided_by_kind='policy', decided_by_policy (the profile's recorded mode)
// and the chosen option, and conversation.permission.decided is journalled
// with the policy named as the decider. Modelled on ClosePermission: a row
// the API already decided is returned as-is, never rewritten (the decision
// is durable before it is live, ADR-0016 §5), and the fence triple must still
// match even on a terminal turn (a prompt can close after the turn ended).
func (s *TurnStore) DecidePermissionByPolicy(ctx context.Context, c worker.Claim, permissionID, optionID, policy string) (worker.PermissionState, bool, error) {
	if policy == "" {
		return worker.PermissionState{}, false, fmt.Errorf("postgres: DecidePermissionByPolicy requires a policy name")
	}
	var closed bool
	var final worker.PermissionState
	decidedBy := "profile_policy:" + policy
	err := s.trnWithFenceTripleTx(ctx, c, func(ctx context.Context, tx pgx.Tx) error {
		var st string
		var readOption, readDecidedBy *string
		err := tx.QueryRow(ctx, `
			UPDATE permission_requests
			SET status = 'decided', decision_option_id = $2,
			    decided_by_kind = 'policy', decided_by_policy = $3, decided_at = now()
			WHERE id = $1 AND status = 'pending'
			RETURNING status`, permissionID, optionID, policy).Scan(&st)
		if errors.Is(err, pgx.ErrNoRows) {
			// Someone else closed it — read what they wrote.
			err := tx.QueryRow(ctx, `
				SELECT status, decision_option_id, decided_by::text FROM permission_requests WHERE id = $1`,
				permissionID).Scan(&st, &readOption, &readDecidedBy)
			if err != nil {
				return fmt.Errorf("postgres: read permission %s: %w", permissionID, err)
			}
			final = trnPermState(st, readOption, readDecidedBy)
			return nil
		}
		if err != nil {
			return fmt.Errorf("postgres: decide permission %s: %w", permissionID, err)
		}
		closed = true
		final = worker.PermissionState{Status: events.PermissionStatusDecided, OptionID: optionID, DecidedBy: decidedBy}
		_, err = trnAppendTx(ctx, tx, c.OrganizationID, c.ProjectID, c.ConversationID, worker.TurnEvent{
			Type:      events.TypeConversationPermissionDecided,
			ActorKind: events.ActorKindWorker,
			ActorID:   c.WorkerID,
			Payload: events.PermissionDecidedPayload{
				ConversationID:      c.ConversationID,
				TurnID:              c.TurnID,
				PermissionRequestID: permissionID,
				Status:              events.PermissionStatusDecided,
				DecisionOptionID:    optionID,
				DecidedBy:           decidedBy,
			},
		})
		return err
	})
	if err != nil {
		return worker.PermissionState{}, false, err
	}
	return final, closed, nil
}

// trnWithFenceTripleTx is trnWithFencedTx without the non-terminal status
// requirement: same owner+token check, usable while the turn is already
// closed (permission stragglers).
func (s *TurnStore) trnWithFenceTripleTx(ctx context.Context, c worker.Claim, fn func(context.Context, pgx.Tx) error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres: begin fenced tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var owner string
	var token int64
	err = tx.QueryRow(ctx, `
		SELECT worker_id::text, fencing_token FROM conversation_turns WHERE id = $1 FOR UPDATE`,
		c.TurnID).Scan(&owner, &token)
	if errors.Is(err, pgx.ErrNoRows) {
		return trnErrStaleLease
	}
	if err != nil {
		return fmt.Errorf("postgres: fence turn %s: %w", c.TurnID, err)
	}
	if owner != c.WorkerID || token != c.FencingToken {
		return trnErrStaleLease
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---------------------------------------------------------------- bindings

// RecordBinding closes any stale live binding for the conversation (a dead
// process left its row connected; the partial unique index allows only one)
// and inserts the new connected row.
func (s *TurnStore) RecordBinding(ctx context.Context, c worker.Claim, sess domain.SessionInfo) (string, []string, error) {
	caps, err := json.Marshal(orEmptyMap(sess.AgentCapabilities))
	if err != nil {
		return "", nil, fmt.Errorf("postgres: encode agent capabilities: %w", err)
	}
	var closed []string
	var id string
	err = s.trnWithFencedTx(ctx, c, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			UPDATE acp_session_bindings SET status = 'closed', disconnected_at = now()
			WHERE conversation_id = $1 AND status = 'connected'
			RETURNING id::text`, c.ConversationID)
		if err != nil {
			return fmt.Errorf("postgres: close stale bindings %s: %w", c.ConversationID, err)
		}
		for rows.Next() {
			var old string
			if err := rows.Scan(&old); err != nil {
				rows.Close()
				return fmt.Errorf("postgres: scan stale binding: %w", err)
			}
			closed = append(closed, old)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("postgres: close stale bindings: %w", err)
		}
		origin := orDefaultStr(sess.Origin, events.SessionOriginNew)
		if err := tx.QueryRow(ctx, `
			INSERT INTO acp_session_bindings
				(conversation_id, worker_id, acp_session_id, protocol_version, agent_capabilities,
				 launcher_id, launcher_version, session_origin, agent_profile_id)
			VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9)
			RETURNING id::text`,
			c.ConversationID, c.WorkerID, sess.ACPSessionID, sess.ProtocolVersion, caps,
			sess.LauncherID, sess.LauncherVersion, origin, cnvNullParam(c.AgentProfileID)).Scan(&id); err != nil {
			return err
		}
		if sess.OrchestratorTokenID == "" {
			return nil
		}
		// ADR-0095: this session replaces every earlier one of the
		// orchestrator, including any lost with its worker before a
		// reconciler pass saw it: their tokens end here. This session's
		// token is linked to its binding, so whoever closes the binding
		// later revokes exactly it.
		if _, err := tx.Exec(ctx, `
			UPDATE orchestrator_tokens SET revoked_at = now()
			WHERE conversation_id = $1 AND id <> $2::uuid AND revoked_at IS NULL`,
			c.ConversationID, sess.OrchestratorTokenID); err != nil {
			return fmt.Errorf("postgres: revoke replaced orchestrator tokens: %w", err)
		}
		tag, err := tx.Exec(ctx, `
			UPDATE orchestrator_tokens SET binding_id = $1::uuid
			WHERE id = $2::uuid AND conversation_id = $3 AND revoked_at IS NULL`,
			id, sess.OrchestratorTokenID, c.ConversationID)
		if err != nil {
			return fmt.Errorf("postgres: link orchestrator token: %w", err)
		}
		if tag.RowsAffected() != 1 {
			// Revoked (orchestrator turned off, profile cleared) between the
			// mint and this launch: a session holding a dead token would 401 on
			// every call with nothing to say why, so the launch fails instead.
			return fmt.Errorf("postgres: link orchestrator token: the token is revoked or not this conversation's")
		}
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	return id, closed, nil
}

// ResumableSession returns the live binding this worker lost its process
// for, but only when the recorded capabilities advertised loadSession —
// session/load is attempted only if advertised (04, ADR-0016 §6) — and, since
// ADR-0068, only when that binding was launched by the profile the claiming
// turn runs on (profileID): a switched conversation must launch NEW, because
// session/load restores the OLD harness's own history, not the new profile's.
// An empty profileID is the attempt path's "no profile filter" (a run pins its
// profile in its plan; nothing switches it under the attempt).
func (s *TurnStore) ResumableSession(ctx context.Context, conversationID, workerID, profileID string) (domain.SessionInfo, bool, error) {
	var info domain.SessionInfo
	var caps []byte
	err := s.Pool.QueryRow(ctx, `
		SELECT acp_session_id, protocol_version, agent_capabilities, launcher_id, launcher_version, session_origin
		FROM acp_session_bindings
		WHERE conversation_id = $1 AND worker_id = $2 AND status = 'connected'
		  AND agent_capabilities ->> 'loadSession' = 'true'
		  AND ($3::text = '' OR agent_profile_id = NULLIF($3, '')::uuid)
		ORDER BY connected_at DESC, id DESC
		LIMIT 1`, conversationID, workerID, profileID).
		Scan(&info.ACPSessionID, &info.ProtocolVersion, &caps, &info.LauncherID, &info.LauncherVersion, &info.Origin)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.SessionInfo{}, false, nil
	}
	if err != nil {
		return domain.SessionInfo{}, false, fmt.Errorf("postgres: look up resumable session for %s: %w", conversationID, err)
	}
	return info, info.ACPSessionID != "", nil
}

// CloseBinding marks this worker's live binding closed and returns the
// affected ids so the loop can event them.
func (s *TurnStore) CloseBinding(ctx context.Context, conversationID, workerID, reason string) ([]string, error) {
	// ADR-0095: an orchestrator token linked to a closed binding ends in the
	// same statement, whatever happens to the worker's own revoke after it.
	rows, err := s.Pool.Query(ctx, `
		WITH closed AS (
			UPDATE acp_session_bindings SET status = 'closed', disconnected_at = now()
			WHERE conversation_id = $1 AND worker_id = $2 AND status = 'connected'
			RETURNING id),
		revoked AS (
			UPDATE orchestrator_tokens SET revoked_at = now()
			WHERE binding_id IN (SELECT id FROM closed) AND revoked_at IS NULL)
		SELECT id::text FROM closed`, conversationID, workerID)
	if err != nil {
		return nil, fmt.Errorf("postgres: close bindings %s: %w", conversationID, err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("postgres: scan closed binding: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SetConversationStatus moves a conversation between idle/active/
// disconnected; an archived conversation never moves (read-only).
func (s *TurnStore) SetConversationStatus(ctx context.Context, conversationID, status string) error {
	switch status {
	case "idle", "active", "disconnected":
	default:
		return fmt.Errorf("postgres: refuse to set conversation status %q from the worker", status)
	}
	_, err := s.Pool.Exec(ctx, `
		UPDATE conversations SET status = $2, updated_at = now()
		WHERE id = $1 AND status <> 'archived'`, conversationID, status)
	if err != nil {
		return fmt.Errorf("postgres: set conversation %s status %s: %w", conversationID, status, err)
	}
	return nil
}

// ProjectRepos lists the project's repositories for workspace prep, in stable name
// order, and answers with the `git` rows only.
//
// A `local_folder` row (ADR-0096 § 3, migrations 00044/00047) is skipped here rather
// than refused, and the skip is safe because of what the claim carries. The
// conversation path prepares every repository in this list as a git working tree:
// mirror clone, linked worktree, run ref, the ADR-0091 contract this read exists to
// serve. A folder row is none of those — it is a directory that already exists on
// someone's machine with their uncommitted work in it — and ADR-0096 § 3.1 says
// binding it in place is a local-only exception to that contract while § 3.3 forbids
// the product from ever running commit, push, stash, reset or clean against it. So
// handing the row to preparation would clone the operator's own directory and give
// the agent a COPY of the thing they bound, which is exactly what the section exists
// to prevent.
//
// Skipping it silently would be the other wrong answer: a workspace missing a
// repository the chat can see is a lie about scope, ADR-0067's whole subject. The lie
// is closed one level up instead of in this list. ClaimTurn reads
// ProjectFolderCount with the lease, and the turn loop REFUSES a whole-project turn
// in a project that binds folders rather than preparing part of it. A chat bound to
// one repository is not part of anything — ADR-0067 D3 makes the binding the scope —
// so a git-bound chat in a project that also holds folders is unchanged, and a
// folder-bound chat never consults this list at all: it runs in the row's directory.
//
// An unknown kind is an error rather than a skip: a row this build has no rule for
// stops the turn instead of vanishing from it.
func (s *TurnStore) ProjectRepos(ctx context.Context, projectID string) ([]worker.Repo, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT id::text, name, git_url, default_branch, COALESCE(credential_secret_id::text, ''),
		       environment_override, kind
		FROM repositories WHERE project_id = $1 ORDER BY name`,
		projectID)
	if err != nil {
		return nil, fmt.Errorf("postgres: list repositories for %s: %w", projectID, err)
	}
	defer rows.Close()
	var out []worker.Repo
	for rows.Next() {
		var r worker.Repo
		var kind string
		if err := rows.Scan(&r.ID, &r.Name, &r.GitURL, &r.DefaultBranch, &r.CredentialSecretID,
			&r.EnvironmentOverride, &kind); err != nil {
			return nil, fmt.Errorf("postgres: scan repository: %w", err)
		}
		if kind == RepositoryKindLocalFolder {
			continue
		}
		if kind != RepositoryKindGit && kind != "" {
			return nil, fmt.Errorf("postgres: repository %q (%s): unknown kind %q", r.Name, r.ID, kind)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- journal

// trnAppendTx inserts one conversation-scoped journal row in tx. It is the
// worker's own insert (events.go belongs to the control-plane slice) and it
// lists conversation_id — the column that makes the row visible to the
// conversation stream (ADR-0016 §9 obligation 1 states the control plane's
// duty; this is the worker's equivalent for its own appends).
func trnAppendTx(ctx context.Context, tx pgx.Tx, organizationID, projectID, conversationID string, ev worker.TurnEvent) (events.Envelope, error) {
	if ev.Type == "" {
		return events.Envelope{}, errors.New("postgres: turn event requires a type")
	}
	if !events.ValidActorKind(ev.ActorKind) {
		return events.Envelope{}, fmt.Errorf("postgres: turn event actor kind %q is not allowed", ev.ActorKind)
	}
	if ev.ActorID == "" {
		return events.Envelope{}, errors.New("postgres: turn event requires an actor id")
	}
	payload, err := prjPayloadJSON(ev.Payload)
	if err != nil {
		return events.Envelope{}, err
	}
	if err := LockEventJournal(ctx, tx, projectID, organizationID); err != nil {
		return events.Envelope{}, err
	}
	var env events.Envelope
	var payloadRaw []byte
	err = tx.QueryRow(ctx, `
		INSERT INTO domain_events
			(type, organization_id, project_id, conversation_id, actor_kind, actor_id, payload)
		VALUES ($1, $2::uuid, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, $5, $6, $7::jsonb)
		RETURNING `+prjEventColumns,
		ev.Type, organizationID, prjCleanUUID(projectID), prjCleanUUID(conversationID),
		ev.ActorKind, ev.ActorID, payload).
		Scan(&env.GlobalSeq, &env.EventID, &env.Type, &env.SchemaVersion, &env.OccurredAt,
			&env.OrganizationID, &env.ProjectID, &env.ConversationID,
			&env.RunID, &env.NodeExecutionID, &env.AttemptID,
			&env.Actor.Kind, &env.Actor.ID, &env.TraceID, &payloadRaw)
	if err != nil {
		return events.Envelope{}, fmt.Errorf("postgres: append conversation event (%s): %w", ev.Type, err)
	}
	env.Payload = json.RawMessage(payloadRaw)
	if _, err := tx.Exec(ctx, `INSERT INTO outbox (global_seq) VALUES ($1)`, env.GlobalSeq); err != nil {
		return events.Envelope{}, fmt.Errorf("postgres: append outbox row: %w", err)
	}
	return env, nil
}

func orDefaultStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func orEmptyMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
