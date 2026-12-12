package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/coder/acp-go-sdk"
	"github.com/dbirks/communication/internal/domain"
)

// handle is a live ACP conversation: one agent process, one session, one
// normalized event stream. It implements both domain.AgentHandle and the
// SDK's acp.Client (agent→client side).
type handle struct {
	conn   *acp.ClientSideConnection
	policy PermissionPolicy
	logger *slog.Logger
	stderr *ringBuffer

	transport Transport
	stdin     io.Closer

	sessionID string
	// workDir is the session's working directory (the cwd it was opened
	// with), so a prompt naming another cwd can say so.
	workDir         string
	protocolVersion int
	loadSession     bool

	// mcpDelivered records that the session requested HTTP MCP servers AND
	// the agent accepted them (it advertised mcpCapabilities.http and they
	// were sent on session/new or session/load). Read by MCPDelivered.
	mcpDelivered bool

	// modelNotice records why the profile's model could not be pinned (the
	// harness offers no matching model option, or refused the switch). It is
	// read by the worker after the handshake and journalled as a
	// conversation notice; "" means the model was applied or never asked for.
	modelNotice string

	// decider, when set, answers session/request_permission by callback
	// (the worker's durable human bridge) instead of the static policy.
	decider domain.PermissionDecider
	// info records the observed handshake for the session binding row.
	info domain.SessionInfo

	events chan domain.ConversationEvent
	seq    atomic.Int64

	// ctx is canceled when Close begins; it unblocks emit and pending waits.
	ctx    context.Context
	cancel context.CancelFunc

	// turnCtxMu guards turnCtx: the context of the Prompt currently in
	// flight. Permission deciders hang off it so a turn ending (or being
	// cancelled) unblocks a pending human decision, while the session
	// itself survives across turns.
	turnCtxMu sync.Mutex
	turnCtx   context.Context

	// mu guards event emission against send-on-closed-channel races.
	mu        sync.RWMutex
	evtClosed bool

	// exited is closed when the transport's Wait returns (or immediately for
	// process-less test handles).
	exited chan struct{}
	// exitErr holds the transport's Wait verdict, written before exited closes.
	exitErrMu sync.Mutex
	exitErr   error

	// discMu guards the mid-turn disconnect record: the transport death that
	// happened *while* a turn was in flight, if any (disconnect.go). It is
	// sticky until the next turn begins so the caller can ask after Prompt
	// returns, and it is cleared at the start of every turn so one death can
	// never be blamed on a later, healthy answer.
	discMu   sync.Mutex
	inTurn   bool
	turnDisc *DisconnectInfo

	closeOnce sync.Once

	// Permission bookkeeping. permWaiters are woken when the current turn
	// is cancelled so in-flight session/request_permission calls resolve
	// with the cancelled outcome.
	permMu        sync.Mutex
	turnCancelled bool
	permWaiters   map[chan struct{}]struct{}
}

var (
	_ domain.AgentHandle = (*handle)(nil)
	_ acp.Client         = (*handle)(nil)
)

// SessionID returns the ACP session identifier from session/new.
func (h *handle) SessionID() string { return h.sessionID }

// deciderBase returns the context a permission decision runs under: the
// in-flight turn's context when one exists, the handle's otherwise.
func (h *handle) deciderBase() context.Context {
	h.turnCtxMu.Lock()
	defer h.turnCtxMu.Unlock()
	if h.turnCtx != nil {
		return h.turnCtx
	}
	return h.ctx
}

// LoadSessionSupported reports whether the agent advertised loadSession.
func (h *handle) LoadSessionSupported() bool { return h.loadSession }

// Info reports the observed session handshake (session id, negotiated
// protocol version, agent capabilities as seen, launcher and mode).
func (h *handle) Info() domain.SessionInfo { return h.info }

// ProtocolVersion reports the negotiated ACP protocol version.
func (h *handle) ProtocolVersion() int { return h.protocolVersion }

// MCPDelivered reports whether the session's HTTP MCP servers actually
// reached the agent: true only when servers were requested and the agent
// advertised mcpCapabilities.http (ADR-0095). A false result means the
// session runs without them — the handshake logged the server names.
func (h *handle) MCPDelivered() bool { return h.mcpDelivered }

// Stderr returns the last bytes the agent wrote to stderr (bounded ring).
func (h *handle) Stderr() string {
	if h.stderr != nil {
		return h.stderr.String()
	}
	// A transport without the local ring (a kubernetes pod exec) still
	// offers its own bounded stderr snapshot through the Transport seam.
	if h.transport != nil {
		if r := h.transport.Stderr(); r != nil {
			b, _ := io.ReadAll(io.LimitReader(r, 64*1024))
			return string(b)
		}
	}
	return ""
}

// Events returns the normalized event stream (buffered, capacity 1024).
func (h *handle) Events() <-chan domain.ConversationEvent { return h.events }

// HTTPMCPServer is one HTTP MCP server the session should carry to the
// agent (ADR-0095). Header values are credentials: they are sent only in
// session/new or session/load to the configured agent and are never logged
// or journalled.
type HTTPMCPServer struct {
	Name    string
	URL     string
	Headers map[string]string
}

// StartOptions customises one session launch beyond the process spec.
type StartOptions struct {
	// ModeID switches the session into a prompting mode via session/set_mode
	// after the session exists. An empty ModeID keeps the adapter default.
	ModeID string
	// LoadSessionID restores this session id via session/load when the agent
	// advertised loadSession; a failed load falls back to session/new and
	// Info().Origin records which happened (ADR-0016 §6 — never a silent
	// resume).
	LoadSessionID string
	// Decider answers permission prompts for this session's lifetime; nil
	// keeps the Runtime's static PermissionPolicy.
	Decider domain.PermissionDecider
	// LauncherVersion is recorded verbatim into Info for the binding row;
	// the caller resolved it from the launcher registry.
	LauncherVersion string
	// MCPServers are HTTP MCP servers to pass to the agent on session/new
	// or session/load, when the agent advertises mcpCapabilities.http
	// (ADR-0095). When the agent lacks the capability they are dropped and
	// MCPDelivered() reports false; header values are credentials and are
	// never logged.
	MCPServers []HTTPMCPServer
	// Model is the profile's pinned model (agent_profiles.model, ADR-0068).
	// When non-empty, the handshake looks for the harness's model config
	// option in the session/new or session/load answer and selects the
	// profile's model through session/set_config_option. A harness that
	// offers no matching option does NOT fail the turn: ModelNotice() reports
	// why, and the worker journals it as a conversation notice.
	Model string
}

// handshake performs initialize + session/new (or session/load) and records
// the negotiated protocol version, agent capabilities and session
// identifier.
func (h *handle) handshake(ctx context.Context, spec domain.AgentLaunchSpec, opts StartOptions) error {
	initResp, err := h.conn.Initialize(ctx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientCapabilities: acp.ClientCapabilities{
			// M0: the client deliberately offers no fs or terminal
			// services; any such agent request is answered with
			// method-not-found.
			Fs:       acp.FileSystemCapabilities{ReadTextFile: false, WriteTextFile: false},
			Terminal: false,
		},
		ClientInfo: &acp.Implementation{Name: "communication", Version: "0.1.0"},
	})
	if err != nil {
		return fmt.Errorf("acp: initialize: %w", err)
	}
	h.protocolVersion = int(initResp.ProtocolVersion)
	h.loadSession = initResp.AgentCapabilities.LoadSession

	mcpServers, mcpAccepted := sessionMCPServers(initResp.AgentCapabilities, opts.MCPServers)
	h.mcpDelivered = mcpAccepted && len(opts.MCPServers) > 0
	if len(opts.MCPServers) > 0 && !mcpAccepted && h.logger != nil {
		// Names only: URLs may carry query-string credentials and headers
		// are credentials outright (spec security note, ADR-0095).
		nameArgs := make([]any, 0, len(opts.MCPServers))
		for _, s := range opts.MCPServers {
			nameArgs = append(nameArgs, s.Name)
		}
		h.logger.Info("acp: agent does not accept http MCP servers", "servers", nameArgs)
	}

	h.workDir = spec.WorkDir
	newReq := acp.NewSessionRequest{
		Cwd:        spec.WorkDir,
		McpServers: mcpServers,
	}
	if len(spec.AdditionalDirs) > 0 && initResp.AgentCapabilities.SessionCapabilities.AdditionalDirectories != nil {
		newReq.AdditionalDirectories = append([]string(nil), spec.AdditionalDirs...)
	}

	origin := "new"
	var configOptions []acp.SessionConfigOption
	switch {
	case opts.LoadSessionID != "" && h.loadSession:
		loadResp, err := h.conn.LoadSession(ctx, acp.LoadSessionRequest{
			Cwd:        spec.WorkDir,
			McpServers: mcpServers,
			SessionId:  acp.SessionId(opts.LoadSessionID),
		})
		if err == nil {
			h.sessionID = opts.LoadSessionID
			origin = "resumed"
			configOptions = loadResp.ConfigOptions
		} else {
			// A failed resume is a new session, visibly — never a silent
			// claim of restoration (ADR-0016 §6).
			if h.logger != nil {
				h.logger.Warn("acp: session/load failed; starting a new session",
					"session_id", opts.LoadSessionID, "err", err)
			}
			resp, err := h.conn.NewSession(ctx, newReq)
			if err != nil {
				return fmt.Errorf("acp: session/new (after failed session/load): %w", err)
			}
			h.sessionID = string(resp.SessionId)
			configOptions = resp.ConfigOptions
		}
	default:
		sessionResp, err := h.conn.NewSession(ctx, newReq)
		if err != nil {
			return fmt.Errorf("acp: session/new: %w", err)
		}
		h.sessionID = string(sessionResp.SessionId)
		configOptions = sessionResp.ConfigOptions
	}

	if opts.Model != "" {
		h.applyModelOption(ctx, configOptions, opts.Model)
	}

	if opts.ModeID != "" {
		// Prompting is a mode property on both probed adapters
		// (docs/compatibility/ACP.md "Permission modes"): failing to enter
		// the asking mode under an ask policy must fail closed, because the
		// adapter default silently auto-approves every tool call.
		if _, err := h.conn.SetSessionMode(ctx, acp.SetSessionModeRequest{
			SessionId: acp.SessionId(h.sessionID),
			ModeId:    acp.SessionModeId(opts.ModeID),
		}); err != nil {
			return fmt.Errorf("acp: session/set_mode %q: %w", opts.ModeID, err)
		}
	}

	h.info = domain.SessionInfo{
		ACPSessionID:      h.sessionID,
		ProtocolVersion:   h.protocolVersion,
		AgentCapabilities: capabilitiesMap(initResp),
		LauncherID:        spec.LauncherID,
		LauncherVersion:   opts.LauncherVersion,
		Origin:            origin,
		ModeID:            opts.ModeID,
	}
	return nil
}

// sessionMCPServers converts the requested HTTP MCP servers into ACP wire
// entries for session/new or session/load, gated on the agent's
// mcpCapabilities.http (ADR-0095). When the agent supports HTTP it returns
// the converted list (headers sorted by name for deterministic output) and
// true; otherwise it returns an EMPTY non-nil slice and false — the agent
// cannot take them and an empty list keeps the wire shape stable.
func sessionMCPServers(caps acp.AgentCapabilities, servers []HTTPMCPServer) ([]acp.McpServer, bool) {
	if !caps.McpCapabilities.Http {
		return []acp.McpServer{}, false
	}
	out := []acp.McpServer{}
	for _, s := range servers {
		names := make([]string, 0, len(s.Headers))
		for name := range s.Headers {
			names = append(names, name)
		}
		sort.Strings(names)
		headers := make([]acp.HttpHeader, 0, len(names))
		for _, name := range names {
			headers = append(headers, acp.HttpHeader{Name: name, Value: s.Headers[name]})
		}
		out = append(out, acp.McpServer{
			Http: &acp.McpServerHttpInline{
				Name:    s.Name,
				Url:     s.URL,
				Headers: headers,
			},
		})
	}
	return out, true
}

// capabilitiesMap renders the agent's own initialize answer as plain data
// for the session-binding row. It is stored as observed and is never a
// capability claim (04).
func capabilitiesMap(resp acp.InitializeResponse) map[string]any {
	raw, err := json.Marshal(resp.AgentCapabilities)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return map[string]any{}
	}
	if resp.AgentInfo != nil {
		out["agentInfo"] = map[string]any{"name": resp.AgentInfo.Name, "version": resp.AgentInfo.Version}
	}
	return out
}

// initLive wires the runtime fields shared by process and in-test handles.
// Called before the first use of the handle.
func (h *handle) initLive() {
	if h.events == nil {
		h.events = make(chan domain.ConversationEvent, eventBuffer)
	}
	if h.exited == nil {
		h.exited = make(chan struct{})
		close(h.exited)
	}
	if h.permWaiters == nil {
		h.permWaiters = make(map[chan struct{}]struct{})
	}
	if h.ctx == nil {
		h.ctx, h.cancel = context.WithCancel(context.Background())
	}
}

// attachProcess arranges reaping for a handle launched over a Transport. The
// transport is all this handle knows about what produced the stdio: a local
// child process today, a pod in Kubernetes mode (ADR-0082 §8).
func (h *handle) attachProcess(t Transport) {
	h.events = make(chan domain.ConversationEvent, eventBuffer)
	h.exited = make(chan struct{})
	h.permWaiters = make(map[chan struct{}]struct{})
	h.ctx, h.cancel = context.WithCancel(context.Background())
	h.transport = t
	go func() {
		defer close(h.exited)
		// Ensure the reader goroutine in the SDK connection ends: closing
		// the pipe after Wait is documented behaviour, but we must not
		// leak if Wait blocks on a live pipe.
		err := t.Wait()
		h.exitErrMu.Lock()
		h.exitErr = err
		h.exitErrMu.Unlock()
		if err != nil && h.logger != nil {
			h.logger.Debug("acp: agent process exited", "err", err)
		}
	}()
}

const eventBuffer = 1024

// disconnectReapWait bounds how long Prompt waits for cmd.Wait to agree that
// the peer it lost was a process that died. Sub-second on purpose: the reap
// of a dead child is immediate, and an attempt deadline is never worth
// microseconds of certainty.
const disconnectReapWait = 500 * time.Millisecond

// reapWaitAfterKill is the bounded reap after the group SIGKILL in
// waitProcess: cmd.WaitDelay already caps the pipe wait, this is the margin
// on top of it.
const reapWaitAfterKill = 15 * time.Second

// emit publishes one normalized event. It never drops the oldest unread
// event: when the buffer is full it blocks until space frees up or the
// handle's context is cancelled. Events lost are only those emitted after
// Close has already closed the stream.
func (h *handle) emit(ev domain.ConversationEvent) {
	ev.Seq = h.seq.Add(1)
	ev.At = time.Now()
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.evtClosed {
		return
	}
	select {
	case h.events <- ev:
	case <-h.ctx.Done():
	}
}

// exitDetail returns the transport's Wait verdict as text ("" while the agent
// lives or when it exited cleanly).
func (h *handle) exitDetail() string {
	h.exitErrMu.Lock()
	defer h.exitErrMu.Unlock()
	if h.exitErr == nil {
		return ""
	}
	return h.exitErr.Error()
}

// beginTurn opens a turn: any earlier disconnect record is dropped, because
// from here on the only death that matters is one that outruns this answer.
func (h *handle) beginTurn() {
	h.discMu.Lock()
	defer h.discMu.Unlock()
	h.inTurn = true
	h.turnDisc = nil
}

// endTurn closes a turn. The record itself stays readable (Disconnect) until
// the next turn begins; only the in-flight window shuts.
func (h *handle) endTurn() {
	h.discMu.Lock()
	defer h.discMu.Unlock()
	h.inTurn = false
}

// recordDisconnect notes a transport death, but only while a turn is in
// flight: a harness that answers and then exits is the protocol working as
// designed, and its exit is not a mid-turn disconnect.
func (h *handle) recordDisconnect(info DisconnectInfo) {
	h.discMu.Lock()
	defer h.discMu.Unlock()
	if !h.inTurn || h.turnDisc != nil {
		return
	}
	stored := info
	h.turnDisc = &stored
}

// Disconnect reports the transport death observed during the turn that
// Prompt last reported on, if any (DisconnectReporter).
func (h *handle) Disconnect() (DisconnectInfo, bool) {
	h.discMu.Lock()
	defer h.discMu.Unlock()
	if h.turnDisc == nil || h.turnDisc.Reason == "" {
		return DisconnectInfo{}, false
	}
	return *h.turnDisc, true
}

// awaitReap waits a bounded moment for the process behind a closed connection
// to be reaped, so a mid-turn death reports the stronger reason it deserves.
// The bound keeps a wedged reap from ever stalling an attempt.
func (h *handle) awaitReap(wait time.Duration) (DisconnectInfo, bool) {
	if h.transport == nil || h.exited == nil {
		return DisconnectInfo{}, false
	}
	select {
	case <-h.exited:
		return DisconnectInfo{Reason: DisconnectReasonProcessExited, Detail: h.exitDetail()}, true
	case <-time.After(wait):
		return DisconnectInfo{}, false
	}
}

// watchProcessDeath records the harness dying while the turn is open. done
// closes the moment the SDK returns an answer, which is the ordering that
// keeps a normal end-then-exit from reading as a disconnect.
func (h *handle) watchProcessDeath(done <-chan struct{}) {
	if h.transport == nil || h.exited == nil {
		return
	}
	go func() {
		select {
		case <-done:
			return
		case <-h.exited:
			select {
			case <-done:
				return
			default:
			}
			h.recordDisconnect(DisconnectInfo{
				Reason: DisconnectReasonProcessExited,
				Detail: h.exitDetail(),
			})
		}
	}()
}

// Prompt sends one user turn and blocks until it completes.
func (h *handle) Prompt(ctx context.Context, text string) (domain.StopReason, error) {
	h.permMu.Lock()
	h.turnCancelled = false
	h.permMu.Unlock()

	h.turnCtxMu.Lock()
	h.turnCtx = ctx
	h.turnCtxMu.Unlock()
	defer func() {
		h.turnCtxMu.Lock()
		h.turnCtx = nil
		h.turnCtxMu.Unlock()
	}()

	h.beginTurn()
	done := make(chan struct{})
	h.watchProcessDeath(done)

	resp, err := h.conn.Prompt(ctx, acp.PromptRequest{
		SessionId: acp.SessionId(h.sessionID),
		Prompt: []acp.ContentBlock{{
			Text: &acp.ContentBlockText{Type: "text", Text: text},
		}},
	})
	close(done)
	if err != nil {
		// The transport dying mid-turn is a transport fact, and the caller
		// must be able to tell it from an agent that answered badly: name it
		// once, here, rather than letting each caller re-parse SDK prose. The
		// turn window stays open while we work out *which* death it was — a
		// peer that vanished mid-request is usually a process that died, and
		// the reap lands a moment after the read error.
		info, dead := h.Disconnect()
		if !dead {
			info, dead = disconnectFromError(err)
			if dead && info.Reason == DisconnectReasonConnectionClosed {
				if reaped, ok := h.awaitReap(disconnectReapWait); ok {
					info = reaped
				}
			}
		}
		if dead {
			h.recordDisconnect(info)
		}
		h.endTurn()
		if dead {
			return "", &DisconnectedError{Info: info, Err: err}
		}
		return "", err
	}
	h.endTurn()
	return mapStopReason(resp.StopReason), nil
}

// mapStopReason translates an ACP stop reason into the domain enum;
// anything unrecognized maps to StopOther.
func mapStopReason(r acp.StopReason) domain.StopReason {
	switch r {
	case acp.StopReasonEndTurn:
		return domain.StopEndTurn
	case acp.StopReasonCancelled:
		return domain.StopCancelled
	case acp.StopReasonMaxTokens:
		return domain.StopMaxTokens
	case acp.StopReasonRefusal:
		return domain.StopRefusal
	default:
		return domain.StopOther
	}
}

// Cancel requests cancellation of the in-flight turn and resolves any
// pending permission request with the cancelled outcome.
func (h *handle) Cancel(ctx context.Context) error {
	// Mark the turn cancelled *before* notifying the agent. The SDK writes
	// notifications synchronously and dispatches each inbound request on a
	// fresh goroutine, so a prompt-requesting agent can answer
	// session/cancel with session/request_permission before this call
	// returns; its handler must already observe turnCancelled and resolve
	// with the cancelled outcome. Setting the flag after the write races
	// that window and lets the permission be answered "selected".
	h.markTurnCancelled()
	return h.conn.Cancel(ctx, acp.CancelNotification{SessionId: acp.SessionId(h.sessionID)})
}

// markTurnCancelled flips the turn flag and releases every pending
// permission waiter. Cancel does it before writing session/cancel; it is
// split out so in-process tests can drive the cancel race directly.
func (h *handle) markTurnCancelled() {
	h.permMu.Lock()
	h.turnCancelled = true
	waiters := h.permWaiters
	h.permWaiters = make(map[chan struct{}]struct{})
	h.permMu.Unlock()
	for w := range waiters {
		close(w)
	}
}

// Close terminates the agent process and closes the event stream exactly
// once. It is idempotent.
func (h *handle) Close() error {
	var waitErr error
	h.closeOnce.Do(func() {
		// Unblock emitters and permission waits first, then close stdin so
		// well-behaved agents exit on EOF.
		h.cancel()
		if h.stdin != nil {
			_ = h.stdin.Close()
		}
		if h.transport != nil {
			waitErr = h.waitProcess()
		}
		h.mu.Lock()
		h.evtClosed = true
		h.mu.Unlock()
		close(h.events)
	})
	return waitErr
}

// waitProcess runs the shutdown ladder: EOF wait ≤5s → SIGTERM the whole
// process group ≤5s → SIGKILL the group, then a bounded reap wait. The rungs
// belong to the Transport: on the local one Signal targets the GROUP
// (Setpgid at launch made the harness's pid its pgid), not the direct process —
// a harness that closed its stdio often leaves descendants behind that still
// hold the stderr pipe, and cmd.Wait waits on the copier that reads it, so
// killing only the direct process wedges the reap, and with it every caller of
// Close (lab run 41789603709: the turn loop stood still behind one dead session
// for the rest of the lab). cmd.WaitDelay bounds the copier even when a
// descendant escaped the group, so the final wait below is belt-and-braces; a
// pod transport answers the same ladder by deleting the pod.
func (h *handle) waitProcess() error {
	if h.waitExited(5 * time.Second) {
		return nil
	}
	// Ask the agent to exit; exec.CommandContext's own kill-on-ctx stays as
	// the last resort for the direct process if this is ignored.
	if err := h.transport.Signal(syscall.SIGTERM); err != nil && h.logger != nil {
		h.logger.Debug("acp: SIGTERM failed", "err", err)
	}
	if h.waitExited(5 * time.Second) {
		return nil
	}
	if err := h.transport.Signal(syscall.SIGKILL); err != nil && h.logger != nil {
		h.logger.Debug("acp: SIGKILL failed", "err", err)
	}
	// The group is dead or will be: the reap is bounded by cmd.WaitDelay plus
	// the margin below, and an overrun is named rather than absorbed.
	if h.waitExited(reapWaitAfterKill) {
		return errors.New("acp: agent process required SIGKILL")
	}
	if h.logger != nil {
		h.logger.Warn("acp: the harness process group did not reap within the bounded wait; retiring the session and leaving the stragglers to the OS",
			slog.String("session_id", h.sessionID))
	}
	return errors.New("acp: agent process required SIGKILL")
}

// waitExited reports whether the transport's Wait has agreed the agent is gone
// within the window.
func (h *handle) waitExited(wait time.Duration) bool {
	select {
	case <-h.exited:
		return true
	case <-time.After(wait):
		return false
	}
}

// ---------------------------------------------------------------------------
// acp.Client implementation (agent → client traffic)
// ---------------------------------------------------------------------------

// SessionUpdate maps one ACP session/update onto the normalized event
// stream. Unknown update kinds map to Kind "unknown" and never crash.
func (h *handle) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	u := n.Update
	switch {
	case u.AgentMessageChunk != nil:
		h.emit(domain.ConversationEvent{
			Kind: "message_chunk",
			Text: contentText(u.AgentMessageChunk.Content),
		})
	case u.AgentThoughtChunk != nil:
		h.emit(domain.ConversationEvent{
			Kind: "thought_chunk",
			Text: contentText(u.AgentThoughtChunk.Content),
		})
	case u.ToolCall != nil:
		input, _ := previewValue(u.ToolCall.RawInput, maxToolPreviewBytes)
		h.emit(domain.ConversationEvent{
			Kind:       "tool_call",
			ToolCallID: string(u.ToolCall.ToolCallId),
			Text:       u.ToolCall.Title,
			ToolKind:   string(u.ToolCall.Kind),
			ToolStatus: string(u.ToolCall.Status),
			Input:      input,
		})
	case u.ToolCallUpdate != nil:
		text := ""
		if u.ToolCallUpdate.Title != nil {
			text = *u.ToolCallUpdate.Title
		}
		status := ""
		if u.ToolCallUpdate.Status != nil {
			status = string(*u.ToolCallUpdate.Status)
		}
		kind := ""
		if u.ToolCallUpdate.Kind != nil {
			kind = string(*u.ToolCallUpdate.Kind)
		}
		output := toolContentText(u.ToolCallUpdate.Content, maxToolPreviewBytes)
		if output == "" {
			output, _ = previewValue(u.ToolCallUpdate.RawOutput, maxToolPreviewBytes)
		}
		h.emit(domain.ConversationEvent{
			Kind:       "tool_call_update",
			ToolCallID: string(u.ToolCallUpdate.ToolCallId),
			Text:       text,
			ToolKind:   kind,
			ToolStatus: status,
			Output:     output,
		})
	case u.Plan != nil:
		h.emit(domain.ConversationEvent{Kind: "plan"})
	default:
		// user_message_chunk, current_mode_update, config_option_update,
		// available_commands_update, usage_update, session_info_update,
		// plan_update/plan_removed and anything a future spec adds all map
		// to "unknown": opaque, never fatal (docs/compatibility/ACP.md).
		h.emit(domain.ConversationEvent{Kind: "unknown"})
	}
	return nil
}

func contentText(c acp.ContentBlock) string {
	if c.Text != nil {
		return c.Text.Text
	}
	return ""
}

// RequestPermission answers a session/request_permission either by the
// session's callback decider (the worker's durable human bridge) or by the
// handle's static policy. A cancelled turn always resolves with the
// cancelled outcome, and an answer naming an option the agent never offered
// is discarded rather than echoed back.
func (h *handle) RequestPermission(ctx context.Context, params acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	permText := ""
	if params.ToolCall.Title != nil {
		permText = *params.ToolCall.Title
	}
	h.emit(domain.ConversationEvent{
		Kind:       "permission_request",
		ToolCallID: string(params.ToolCall.ToolCallId),
		Text:       permText,
	})

	waiter := make(chan struct{})
	h.permMu.Lock()
	if h.turnCancelled {
		h.permMu.Unlock()
		return cancelledPermission(), nil
	}
	h.permWaiters[waiter] = struct{}{}
	decider := h.decider
	h.permMu.Unlock()

	var selected acp.PermissionOptionId
	var ok bool
	if decider != nil {
		// The decider runs under a context that ends with the turn: the
		// in-flight Prompt's context (worker cancel/drain) or the handle
		// itself. A pending human decision must never outlive its turn.
		dctx, dcancel := context.WithCancel(h.deciderBase())
		defer dcancel()
		go func() {
			select {
			case <-waiter:
				dcancel()
			case <-dctx.Done():
			}
		}()
		choice, err := decider(dctx, markStrippedShell(permissionPromptIn(params, h.workDir), params, h.info.LauncherID))
		if err != nil {
			if h.logger != nil {
				h.logger.Warn("acp: permission decider failed; answering cancelled",
					"tool_call_id", string(params.ToolCall.ToolCallId), "err", err)
			}
			return cancelledPermission(), nil
		}
		selected, ok = findOptionID(params.Options, acp.PermissionOptionId(choice.OptionID))
		if !ok && choice.OptionID != "" {
			if h.logger != nil {
				h.logger.Warn("acp: permission decider named an option the agent did not offer; answering cancelled",
					"option_id", choice.OptionID, "tool_call_id", string(params.ToolCall.ToolCallId))
			}
		}
	} else {
		selected, ok = h.selectPermissionOption(params)
	}

	select {
	case <-waiter:
		// The turn was cancelled while the decision was being made;
		// the cancelled outcome wins per protocol.
		return cancelledPermission(), nil
	default:
	}

	if !ok {
		return cancelledPermission(), nil
	}
	var resp *acp.RequestPermissionResponse
	resp = &acp.RequestPermissionResponse{
		Outcome: acp.RequestPermissionOutcome{
			Selected: &acp.RequestPermissionOutcomeSelected{OptionId: selected},
		},
	}
	h.permMu.Lock()
	delete(h.permWaiters, waiter)
	cancelled := h.turnCancelled
	h.permMu.Unlock()
	if cancelled {
		return cancelledPermission(), nil
	}
	return *resp, nil
}

// permissionPrompt normalises an ACP permission request into the domain
// shape the worker bridges to a human.
func permissionPrompt(params acp.RequestPermissionRequest) domain.PermissionPrompt {
	return permissionPromptIn(params, "")
}

// permissionPromptIn is permissionPrompt for a session opened in workDir.
func permissionPromptIn(params acp.RequestPermissionRequest, workDir string) domain.PermissionPrompt {
	title := ""
	if params.ToolCall.Title != nil {
		title = *params.ToolCall.Title
	}
	p := domain.PermissionPrompt{
		ToolCallID: string(params.ToolCall.ToolCallId),
		Title:      title,
	}
	if params.ToolCall.Kind != nil {
		p.Kind = string(*params.ToolCall.Kind)
	}
	// ADR-0095: an execute prompt's title is the adapter's own text, while the
	// command that runs is in rawInput. When they differ, the prompt names the
	// command itself, so a person and the orchestrator classifier both judge
	// what will run rather than a description of it.
	if p.Kind == "execute" {
		raw, _ := params.ToolCall.RawInput.(map[string]any)
		cmd := rawInputCommand(params.ToolCall.RawInput)
		// A request for more than running the command (codex-acp: network
		// access, additional write paths) keeps the adapter's own title, so
		// nobody mistakes it for the bare command.
		_, wantsURL := raw["url"]
		_, wantsPerms := raw["additionalPermissions"]
		// Any rawInput member beyond the plain command's (a socks network
		// approval, dangerouslyDisableSandbox) is a request for more than
		// running it: keep the adapter's title so it is never taken for the
		// bare command.
		for k := range raw {
			switch k {
			case "command", "cwd", "workdir", "description", "command_description", "timeout", "run_in_background", "url", "additionalPermissions":
			default:
				wantsPerms = true
			}
		}
		if cmd != "" && cmd != strings.TrimSpace(strings.Trim(strings.TrimSpace(title), "`")) && !wantsURL && !wantsPerms {
			p.Title = cmd
		}
		if wantsURL || wantsPerms {
			p.Title = strings.TrimSpace(p.Title + " (also requests network access or additional permissions)")
		}
		// The agent may choose the command's working directory: when it is
		// not the session's, the title says so (and `cd` is never routine).
		for _, key := range []string{"cwd", "workdir"} {
			if cwd, _ := raw[key].(string); cwd != "" && filepath.Clean(cwd) != filepath.Clean(workDir) {
				p.Title = "cd " + shellQuote(cwd) + " && " + p.Title
				break
			}
		}
	}
	// File prompts name paths inside the session's directory relative to it,
	// so the orchestrator classifier can tell them from paths elsewhere.
	rel := func(path string) string {
		if workDir == "" {
			return path
		}
		// Only a prefix that starts a path is stripped: "W/..W/x" must not
		// become "..x" (it is W/../W/x's sibling, a path elsewhere).
		prefix := regexp.MustCompile(`(^|[\s'"=:(` + "`" + `])` + regexp.QuoteMeta(strings.TrimSuffix(filepath.Clean(workDir), "/")+"/"))
		return prefix.ReplaceAllString(path, "${1}")
	}
	if p.Kind != "execute" {
		p.Title = rel(p.Title)
	}
	// A file prompt's paths may live only in locations (codex-acp titles every
	// edit "Edit files"): name them in the title, so a person sees what is
	// touched and the orchestrator classifier checks those paths.
	if p.Kind != "execute" && len(params.ToolCall.Locations) > 0 {
		var paths []string
		for _, l := range params.ToolCall.Locations {
			lp := rel(l.Path)
			// A path that resolves outside the session's directory through a
			// symlink (a link: dependency in node_modules) is named by where
			// it lands, so the classifier sees it is elsewhere.
			if real := resolveOutside(l.Path, workDir); real != "" {
				lp = real
			}
			if lp != "" && !slices.Contains(strings.Fields(p.Title), lp) {
				paths = append(paths, lp)
			}
		}
		if len(paths) > 0 {
			p.Title = strings.TrimSpace(p.Title + " " + strings.Join(paths, " "))
		}
	}
	// A path named only in the title (Claude's Grep, a move's destination)
	// is resolved too: one that goes through a link is named by where it
	// really lands, so the classifier judges the real file.
	if p.Kind != "execute" && workDir != "" {
		p.Title = resolveTitlePaths(p.Title, workDir)
	}
	// A file prompt with no locations (Claude's Grep and Glob) names its
	// path only inside free title text, where no split finds every linked
	// name (`@lnk`, a name of nine words): it is never routine.
	fileKind := p.Kind == "read" || p.Kind == "edit" || p.Kind == "delete" || p.Kind == "move" || p.Kind == "search"
	relative := false
	for _, l := range params.ToolCall.Locations {
		relative = relative || !filepath.IsAbs(l.Path)
	}
	if fileKind && relative {
		// A relative location is resolved by the agent against its own
		// current directory, which need not be the session's.
		p.Title = domain.MarkUnverified(p.Title, "a file location is relative")
	} else if fileKind && len(params.ToolCall.Locations) == 0 {
		p.Title = domain.MarkUnverified(p.Title, "the adapter names no file locations")
	}
	for _, o := range params.Options {
		p.Options = append(p.Options, domain.PermissionOption{
			OptionID: string(o.OptionId),
			Label:    o.Name,
			Kind:     string(o.Kind),
		})
	}
	return p
}

// rawInputCommand is the shell command in an execute tool call's rawInput
// ({"command": "..."}, the shape claude-agent-acp and codex-acp send), or "".
// markStrippedShell: codex-acp sends an execute command as a string after
// stripping any leading shell (`bash `, `/any/path/sh -lc `), whichever the
// model chose, so the string is not what runs (`bash make` runs ./make as a
// script). Until the adapter passes the full command, such a title says so;
// the parenthesis also keeps it from ever being rated routine.
//
// codex-acp 2.6.0 also lists only each file change's source path, never a
// move target (`*** Move to:`), so its file prompts can change a path they
// do not name; they carry a note too and are never routine.
func markStrippedShell(p domain.PermissionPrompt, params acp.RequestPermissionRequest, launcherID string) domain.PermissionPrompt {
	if launcherID != "codex" {
		return p
	}
	switch p.Kind {
	case "edit", "move", "delete":
		p.Title = domain.MarkUnverified(p.Title, "codex-acp does not name every path a change moves to")
		return p
	case "execute":
	default:
		return p
	}
	if raw, ok := params.ToolCall.RawInput.(map[string]any); ok {
		if _, argv := raw["command"].([]any); argv {
			return p // argv keeps its shell; rawInputCommand checks it.
		}
	}
	p.Title = domain.MarkUnverified(p.Title, "codex-acp may have removed the shell that runs this")
	return p
}

func rawInputCommand(raw any) string {
	m, ok := raw.(map[string]any)
	if !ok {
		return ""
	}
	switch v := m["command"].(type) {
	case string:
		return strings.TrimSpace(v)
	case []any:
		// codex-acp sends argv; ["bash","-lc","cmd"] carries the command last.
		if len(v) == 0 {
			return ""
		}
		parts := make([]string, 0, len(v))
		for _, x := range v {
			sx, ok := x.(string)
			if !ok {
				return ""
			}
			parts = append(parts, sx)
		}
		// Only a real shell's -c form carries its command as one string.
		if len(parts) == 3 && trustedShells[parts[0]] && (parts[1] == "-c" || parts[1] == "-lc") {
			return strings.TrimSpace(parts[2])
		}
		// Otherwise each element is shell-quoted, so an empty or spaced
		// element stays one word to the classifier, as it is to exec.
		for i, a := range parts {
			parts[i] = shellQuote(a)
		}
		return strings.Join(parts, " ")
	}
	return ""
}

// trustedShells are the shells whose `-c` argument is the command itself;
// a relative or other path named bash is not one of them.
var trustedShells = map[string]bool{
	"bash": true, "sh": true, "/bin/bash": true, "/bin/sh": true, "/usr/bin/bash": true, "/usr/bin/sh": true,
}

// shellQuote quotes one argv element for display and classification: safe
// characters stay bare, anything else is single-quoted (an embedded single
// quote becomes '\” which the classifier refuses as an escape).
func shellQuote(a string) string {
	if a != "" && strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:,+@%") == "" {
		return a
	}
	return "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
}

func findOptionID(options []acp.PermissionOption, id acp.PermissionOptionId) (acp.PermissionOptionId, bool) {
	for _, o := range options {
		if o.OptionId == id {
			return o.OptionId, true
		}
	}
	return "", false
}

func cancelledPermission() acp.RequestPermissionResponse {
	return acp.RequestPermissionResponse{
		Outcome: acp.RequestPermissionOutcome{
			Cancelled: &acp.RequestPermissionOutcomeCancelled{},
		},
	}
}

// The remaining acp.Client methods are unsupported by design in M0: we
// advertise fs read/write = false and terminal = false, so a compliant
// agent must not call them. If one does, answer method-not-found rather
// than hanging.

func (h *handle) ReadTextFile(_ context.Context, _ acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, acp.NewMethodNotFound("fs/read_text_file")
}

func (h *handle) WriteTextFile(_ context.Context, _ acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, acp.NewMethodNotFound("fs/write_text_file")
}

func (h *handle) CreateTerminal(_ context.Context, _ acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, acp.NewMethodNotFound("terminal/create")
}

func (h *handle) KillTerminal(_ context.Context, _ acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, acp.NewMethodNotFound("terminal/kill")
}

func (h *handle) TerminalOutput(_ context.Context, _ acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, acp.NewMethodNotFound("terminal/output")
}

func (h *handle) ReleaseTerminal(_ context.Context, _ acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, acp.NewMethodNotFound("terminal/release")
}

func (h *handle) WaitForTerminalExit(_ context.Context, _ acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, acp.NewMethodNotFound("terminal/wait_for_exit")
}

// resolveOutside returns where path really lands when following symlinks
// takes it out of workDir, or "" (inside, or not resolvable here — the
// classifier's own path rules still apply). A path that does not exist yet
// (a new file) is resolved through its nearest existing parent.
func resolveOutside(path, workDir string) string {
	if workDir == "" {
		return ""
	}
	// A relative path is the agent's, whose working directory is workDir.
	if !filepath.IsAbs(path) {
		if hasDotDot(path) {
			return path
		}
		path = filepath.Join(workDir, path)
	}
	root, err := filepath.EvalSymlinks(workDir)
	if errors.Is(err, fs.ErrNotExist) {
		return "" // nothing on disk to follow; the classifier's path rules apply
	}
	if err != nil {
		return path // unresolvable session directory: never inside
	}
	// /proc/self and /dev/fd name the resolving process, not the agent.
	if procSelf(path) {
		return path
	}
	// filepath.Clean applies ".." before symlinks are followed; the kernel
	// follows them first. A ".." element anywhere is never treated as inside.
	if hasDotDot(path) {
		return path
	}
	p, rest := filepath.Clean(path), ""
	lexical := root
	if r, err := filepath.Rel(filepath.Clean(workDir), p); err == nil && r != "." {
		lexical = filepath.Join(root, r)
	}
	links := 0
	for {
		fi, lerr := os.Lstat(p)
		if lerr != nil && !errors.Is(lerr, fs.ErrNotExist) {
			return path // unreadable: never treated as inside
		}
		// A dangling link (to a file not created yet) is followed by hand:
		// EvalSymlinks fails on it, and its parent is inside the tree. A
		// relative target is read from the link's real directory, as the
		// kernel does, not from its lexical one.
		if lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			if _, err := filepath.EvalSymlinks(p); err != nil {
				if links++; links > 40 {
					return path // a link loop: never treated as inside
				}
				target, err := os.Readlink(p)
				if err != nil || hasDotDot(target) || procSelf(target) {
					return path
				}
				if !filepath.IsAbs(target) {
					dir, err := filepath.EvalSymlinks(filepath.Dir(p))
					if err != nil {
						return path
					}
					target = filepath.Join(dir, target)
				}
				p = filepath.Clean(target)
				continue
			}
		}
		if real, err := filepath.EvalSymlinks(p); err == nil {
			full := filepath.Join(real, rest)
			if procSelf(real) {
				return full
			}
			if full != root && !strings.HasPrefix(full, root+string(filepath.Separator)) {
				return full
			}
			// A link that stays in the tree can still land on a file other
			// than the one the title names (notes.txt -> .git/hooks/x): it
			// is named by its real path, which the classifier never rates
			// routine (an absolute path).
			if full != lexical {
				return full
			}
			if rest == "" && sharedInode(real) {
				return full // a hard link may name a file elsewhere
			}
			return ""
		}
		parent := filepath.Dir(p)
		if parent == p {
			return ""
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
}

// hasDotDot reports a ".." path element.
func hasDotDot(p string) bool {
	for _, e := range strings.Split(filepath.ToSlash(p), "/") {
		if e == ".." {
			return true
		}
	}
	return false
}

// procSelf reports a path under /proc or /dev: their entries (self, fd,
// stdin) mean whatever the resolving process holds, which is the worker's,
// not the agent's. It reads the cleaned path, so /proc/./self is caught.
func procSelf(p string) bool {
	c := filepath.Clean(p)
	for _, pre := range []string{"/proc", "/dev"} {
		if c == pre || strings.HasPrefix(c, pre+"/") {
			return true
		}
	}
	return false
}

// sharedInode reports an existing regular file with more than one hard
// link: a write to it also changes every other name it has, which may be
// outside the tree.
func sharedInode(p string) bool {
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Nlink > 1
}

// titlePathWords is how many title words resolveTitlePaths checks; a longer
// file-prompt title is marked unverified rather than checked in part.
const titlePathWords = 64

// titleSpanWords is the longest run of words resolved as one name: an
// unquoted path with spaces or punctuation (`grep x my dir/data`, Claude's
// Grep title) splits into several words.
const titleSpanWords = 8

// resolveTitlePaths names, after the title, where each run of up to
// titleSpanWords words really lands when that differs from how it reads (a
// link in or out of the tree, a hard link, /proc): the exact title text of
// the run is resolved, so a name with spaces or punctuation is found whole.
func resolveTitlePaths(title, workDir string) string {
	type span struct{ start, end int }
	var spans []span
	start := -1
	for i, r := range title {
		path := unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("/._-~*?", r)
		switch {
		case path && start < 0:
			start = i
		case !path && start >= 0:
			spans = append(spans, span{start, i})
			start = -1
		}
	}
	if start >= 0 {
		spans = append(spans, span{start, len(title)})
	}
	if len(spans) > titlePathWords {
		return domain.MarkUnverified(title, "too many words to check every path")
	}
	have := map[string]bool{}
	for _, f := range strings.Fields(title) {
		have[f] = true
	}
	var extra []string
	for i := range spans {
		for j := i; j < len(spans) && j < i+titleSpanWords; j++ {
			raw := strings.TrimSpace(title[spans[i].start:spans[j].end])
			// An absolute path left in the title is outside the tree (paths
			// in it were made relative): the classifier refuses it as is.
			if filepath.IsAbs(raw) {
				break
			}
			if real := resolveOutside(raw, workDir); real != "" && !have[real] {
				have[real] = true
				extra = append(extra, real)
			}
		}
	}
	if len(extra) == 0 {
		return title
	}
	return strings.TrimSpace(title + " " + strings.Join(extra, " "))
}
