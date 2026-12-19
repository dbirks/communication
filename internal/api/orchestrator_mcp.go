package api

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
)

// RegisterOrchestratorMCP exposes the orchestrator session tools (ADR-0095
// § 5, "Delivery") as an MCP server over the Streamable HTTP transport:
// POST /api/v1/orchestrator/mcp speaks JSON-RPC 2.0 and answers every
// request with Content-Type: application/json (JSON-response mode — no SSE
// stream is ever opened); GET answers 405. The same bearer-token guard as
// every other orchestrator route fronts it, and every tool is served by
// dispatching an internal request back through this Server, so authorization
// is exactly the orchestrator routes' own.
//
// Spec references (read 2026-12-10):
// https://modelcontextprotocol.io/specification/2025-11-25/basic/transports
// — POST answers requests with application/json or text/event-stream (this
// server always picks application/json), notifications/responses answer 202
// with no body, and a GET that cannot open an SSE stream answers 405.
// Batch requests were removed in 2025-06-18; they are rejected here.
func RegisterOrchestratorMCP(s *Server) {
	s.HandleOrchestrator("POST /api/v1/orchestrator/mcp", http.HandlerFunc(s.handleOrchestratorMCP))
	s.HandleOrchestrator("GET /api/v1/orchestrator/mcp", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", "POST")
		WriteProblem(w, http.StatusMethodNotAllowed, "Method Not Allowed",
			"The MCP endpoint accepts POST only (JSON-response mode; no SSE stream).")
	}))
}

// mcpProtocolVersions are the legacy protocol revisions this server serves
// through the initialize handshake. The modern 2026-07-28 revision is handled
// separately by server/discover and the stateless request envelope.
var mcpProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-03-26": true,
	"2025-06-18": true,
	"2025-11-25": true,
}

// mcpLatestProtocol is the newest revision that still uses initialize.
const mcpLatestProtocol = "2025-11-25"

// JSON-RPC error codes used here.
const (
	mcpErrInvalidRequest = -32600
	mcpErrMethodNotFound = -32601
	mcpErrInvalidParams  = -32602
	mcpErrParse          = -32700
)

type mcpIn struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"` // absent => notification
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
	modern  bool            // set after the request envelope is validated
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
	Status  int    `json:"-"`
}

type mcpOut struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *mcpError       `json:"error,omitempty"`
}

func (s *Server) handleOrchestratorMCP(w http.ResponseWriter, r *http.Request) {
	// One request per connection. An agent's MCP client reaches serve through
	// the sandbox's egress proxy (nono allow_domain), and in production a
	// Claude Code client got its first answer (server/discover, 200) and then
	// never completed a second request on the same pooled socket; closing
	// after each answer makes every JSON-RPC message a fresh connection, which
	// the CLI's one-request-per-process path already proves works. ADR-0098.
	w.Header().Set("Connection", "close")
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxJSONBodyBytes+1))
	if err != nil {
		s.mcpLogRequest("orchestrator mcp refused", r, len(body), nil, 0)
		WriteProblem(w, http.StatusBadRequest, "Bad Request", "The request body could not be read.")
		return
	}
	if len(body) > MaxJSONBodyBytes {
		s.mcpLogRequest("orchestrator mcp refused", r, len(body), nil, 0)
		WriteProblem(w, http.StatusRequestEntityTooLarge, "Request Entity Too Large", "The request body is too large.")
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		s.mcpLogRequest("orchestrator mcp refused", r, len(body), nil, mcpErrParse)
		s.writeMCPError(w, nil, mcpErrParse, "Parse error: the body is empty.")
		return
	}
	// JSON-RPC batching was removed from MCP in 2025-06-18: one message per POST.
	if trimmed[0] == '[' {
		s.mcpLogRequest("orchestrator mcp refused", r, len(body), nil, mcpErrInvalidRequest)
		s.writeMCPError(w, nil, mcpErrInvalidRequest, "Batch requests are not supported; send one JSON-RPC message per POST.")
		return
	}
	var msg mcpIn
	if err := json.Unmarshal(trimmed, &msg); err != nil {
		s.mcpLogRequest("orchestrator mcp refused", r, len(body), nil, mcpErrParse)
		s.writeMCPError(w, nil, mcpErrParse, "Parse error: the body is not valid JSON.")
		return
	}
	if msg.JSONRPC != "2.0" {
		s.mcpLogRequest("orchestrator mcp refused", r, len(body), &msg, mcpErrInvalidRequest)
		s.writeMCPError(w, msg.ID, mcpErrInvalidRequest, "Invalid Request: jsonrpc must be \"2.0\".")
		return
	}
	if merr := mcpValidateRequest(r, &msg); merr != nil {
		s.mcpLogRequest("orchestrator mcp refused", r, len(body), &msg, merr.Code)
		s.writeMCPResult(w, msg.ID, nil, merr)
		return
	}
	// Notifications carry no id. Client responses carry an id and a result or
	// error but no method; accept both. Any other request with an id but no
	// method is invalid, rather than being mistaken for a notification.
	if msg.ID == nil || (msg.Method == "" && (msg.Result != nil || msg.Error != nil)) {
		s.mcpLogRequest("orchestrator mcp", r, len(body), &msg, 0)
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if msg.Method == "" {
		s.mcpLogRequest("orchestrator mcp refused", r, len(body), &msg, mcpErrInvalidRequest)
		s.writeMCPError(w, msg.ID, mcpErrInvalidRequest, "Invalid Request: method must be a non-empty string.")
		return
	}
	result, merr := s.mcpDispatch(w, r, &msg)
	if msg.modern && merr == nil {
		result, merr = mcpModernResult(result, "communication-orchestrator", msg.Method == "tools/list" || msg.Method == "server/discover")
	}
	if msg.modern && merr != nil && merr.Code == mcpErrMethodNotFound {
		merr.Status = http.StatusNotFound
	}
	errCode := 0
	if merr != nil {
		errCode = merr.Code
	}
	s.mcpLogRequest("orchestrator mcp", r, len(body), &msg, errCode)
	if merr != nil {
		s.writeMCPResult(w, msg.ID, nil, merr)
		return
	}
	s.writeMCPResult(w, msg.ID, result, nil)
}

// mcpLogRequest is the one structured line each MCP endpoint owes per request —
// the line an operator reads to see why an MCP client gave up after the first
// exchange (the ADR-0098 production incident). msg is the endpoint's log name:
// "orchestrator mcp"/"visuals mcp" for a request that was answered or accepted,
// the same name plus " refused" for one turned away before dispatch. m is the
// parsed JSON-RPC envelope when one exists, so the method and the initialize
// client_protocol are logged whenever they are known; errCode is the JSON-RPC
// error code when the request carries one. The body, its arguments and the
// bearer token are never logged.
func (s *Server) mcpLogRequest(msg string, r *http.Request, bodyLen int, m *mcpIn, errCode int) {
	attrs := []any{
		slog.String("request_id", RequestIDFrom(r)),
		slog.String("accept", r.Header.Get("Accept")),
		slog.String("user_agent", r.Header.Get("User-Agent")),
		slog.Int("body_bytes", bodyLen),
	}
	if m != nil {
		attrs = append(attrs, slog.String("method", m.Method))
		if m.Method == "initialize" {
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(m.Params, &p)
			attrs = append(attrs, slog.String("client_protocol", p.ProtocolVersion))
		}
	}
	if errCode != 0 {
		attrs = append(attrs, slog.Int("error_code", errCode))
	}
	s.logger.Info(msg, attrs...)
}

func (s *Server) writeMCPResult(w http.ResponseWriter, id json.RawMessage, result json.RawMessage, merr *mcpError) {
	if id == nil {
		id = json.RawMessage("null")
	}
	status := http.StatusOK
	if merr != nil && merr.Status != 0 {
		status = merr.Status
	}
	WriteJSON(w, status, mcpOut{JSONRPC: "2.0", ID: id, Result: result, Error: merr})
}

func (s *Server) writeMCPError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	s.writeMCPResult(w, id, nil, &mcpError{Code: code, Message: message})
}

func (s *Server) mcpDispatch(w http.ResponseWriter, r *http.Request, msg *mcpIn) (json.RawMessage, *mcpError) {
	switch msg.Method {
	case "server/discover":
		return mcpDiscoverResult("communication-orchestrator")
	case "initialize":
		if msg.modern {
			return nil, &mcpError{Code: mcpErrMethodNotFound, Message: fmt.Sprintf("Method not found: %q.", msg.Method)}
		}
		return s.mcpInitialize(w, msg.Params)
	case "ping":
		if msg.modern {
			return nil, &mcpError{Code: mcpErrMethodNotFound, Message: fmt.Sprintf("Method not found: %q.", msg.Method)}
		}
		return json.RawMessage(`{}`), nil
	case "tools/list":
		b, err := json.Marshal(map[string]any{"tools": mcpTools()})
		if err != nil {
			return nil, &mcpError{Code: mcpErrInvalidRequest, Message: "The tool list could not be encoded."}
		}
		return b, nil
	case "tools/call":
		return s.mcpToolCall(r, msg.Params)
	default:
		return nil, &mcpError{Code: mcpErrMethodNotFound, Message: fmt.Sprintf("Method not found: %q.", msg.Method)}
	}
}

func (s *Server) mcpInitialize(w http.ResponseWriter, params json.RawMessage) (json.RawMessage, *mcpError) {
	version := mcpLatestProtocol
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(params) > 0 && json.Unmarshal(params, &p) == nil && p.ProtocolVersion != "" {
		if mcpProtocolVersions[p.ProtocolVersion] {
			version = p.ProtocolVersion
		}
	}
	// Session id: issued per the Streamable HTTP session rules, but never
	// required on later calls — every call is stateless and the bearer token
	// carries all authority.
	var sid [16]byte
	if _, err := rand.Read(sid[:]); err != nil {
		return nil, &mcpError{Code: mcpErrInvalidRequest, Message: "The server could not create a session id."}
	}
	w.Header().Set("Mcp-Session-Id", base64.RawURLEncoding.EncodeToString(sid[:]))
	result, err := json.Marshal(map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": "communication-orchestrator", "version": "1"},
	})
	if err != nil {
		return nil, &mcpError{Code: mcpErrInvalidRequest, Message: "The initialize result could not be encoded."}
	}
	return result, nil
}

// --- tools ------------------------------------------------------------------

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func mcpObject(props map[string]any, required ...string) map[string]any {
	schema := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	// JSON Schema's required member is optional. Omitting it for a no-argument
	// tool is important: a nil variadic slice would otherwise marshal as
	// `"required":null`, which the MCP TypeScript SDK rejects while validating
	// tools/list.
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func mcpStringProp(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func mcpIntProp(description string) map[string]any {
	return map[string]any{"type": "integer", "description": description}
}

func mcpTools() []mcpTool {
	return []mcpTool{
		{
			Name:        "project",
			Description: "Returns the orchestrator's project: its id, its repositories with the answer level the orchestrator has for their prompts, and the agent profiles (id, name, launcher) usable to start sessions.",
			InputSchema: mcpObject(map[string]any{}),
		},
		{
			Name:        "list_sessions",
			Description: "Lists the project's sessions with id, title, repository, agent_profile_id, state (idle, running, waiting or archived) and updated_at; state and repository filter the list.",
			InputSchema: mcpObject(map[string]any{
				"state": mcpStringProp("Only sessions in this state (idle, running, waiting, archived)."),
				"repo":  mcpStringProp("Only sessions whose repository matches this name."),
			}),
		},
		{
			Name:        "read_session",
			Description: "Reads a session's transcript as plain-text lines; pass the previous response's after cursor back to fetch only what happened since.",
			InputSchema: mcpObject(map[string]any{
				"id":    mcpStringProp("The session id."),
				"after": mcpIntProp("Cursor from a previous read; omit to read from the start."),
			}, "id"),
		},
		{
			Name:        "send_message",
			Description: "Queues a text message to a session; an isError result means the session is busy — call wait_session first.",
			InputSchema: mcpObject(map[string]any{
				"id":   mcpStringProp("The session id."),
				"text": mcpStringProp("The message text to send."),
			}, "id", "text"),
		},
		{
			Name:        "start_session",
			Description: "Starts a new session in a repository with an agent profile (name or id from the project tool) and an initial prompt, returning its id.",
			InputSchema: mcpObject(map[string]any{
				"repository": mcpStringProp("Repository name, as listed by the project tool (empty for none)."),
				"agent":      mcpStringProp("Agent profile name or id."),
				"prompt":     mcpStringProp("The first prompt for the session."),
				"title":      mcpStringProp("Optional title; derived from the prompt when omitted."),
			}, "repository", "agent", "prompt"),
		},
		{
			Name:        "wait_session",
			Description: "Waits until the session's current turn ends (turn_ended) or a prompt needs answering (prompt_pending), bounded by timeout_seconds, then returns the session.",
			InputSchema: mcpObject(map[string]any{
				"id":              mcpStringProp("The session id."),
				"timeout_seconds": mcpIntProp("Maximum seconds to wait (default 300, at most 600)."),
			}, "id"),
		},
		{
			Name:        "list_prompts",
			Description: "Returns the session including its pending_prompts, each with the options that can answer it.",
			InputSchema: mcpObject(map[string]any{
				"id": mcpStringProp("The session id."),
			}, "id"),
		},
		{
			Name:        "answer_prompt",
			Description: "Answers one of a session's pending prompts with one of its option ids; refused unless the prompt's repository allows orchestrator answers.",
			InputSchema: mcpObject(map[string]any{
				"id":        mcpStringProp("The session id."),
				"prompt_id": mcpStringProp("The pending prompt's id."),
				"option_id": mcpStringProp("The option id chosen to answer it."),
			}, "id", "prompt_id", "option_id"),
		},
	}
}

// --- tools/call ---------------------------------------------------------------

func (s *Server) mcpToolCall(r *http.Request, params json.RawMessage) (json.RawMessage, *mcpError) {
	var p struct {
		Name      string                     `json:"name"`
		Arguments map[string]json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Name == "" {
		return nil, &mcpError{Code: mcpErrInvalidParams, Message: "params must carry the tool name and optional arguments."}
	}
	text, isErr, perr := s.runOrchestratorMCPTool(r, p.Name, p.Arguments)
	if perr != nil {
		return nil, perr
	}
	b, err := json.Marshal(map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": isErr,
	})
	if err != nil {
		return nil, &mcpError{Code: mcpErrInvalidRequest, Message: "The tool result could not be encoded."}
	}
	return b, nil
}

// argString reads one required string argument.
func argString(args map[string]json.RawMessage, key string) (string, error) {
	raw, ok := args[key]
	if !ok {
		return "", fmt.Errorf("argument %q is required.", key)
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil || strings.TrimSpace(v) == "" {
		return "", fmt.Errorf("argument %q must be a non-empty string.", key)
	}
	return v, nil
}

func optString(args map[string]json.RawMessage, key string) string {
	if raw, ok := args[key]; ok {
		var v string
		if json.Unmarshal(raw, &v) == nil {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func optInt(args map[string]json.RawMessage, key string) (int64, error) {
	if raw, ok := args[key]; ok {
		var v int64
		if err := json.Unmarshal(raw, &v); err != nil {
			return 0, fmt.Errorf("argument %q must be an integer.", key)
		}
		return v, nil
	}
	return 0, nil
}

// runOrchestratorMCPTool runs one tool by dispatching an internal request
// through this Server, so the route's own authorization decides. The incoming
// Authorization header is forwarded verbatim; it is never logged or echoed.
func (s *Server) runOrchestratorMCPTool(r *http.Request, name string, args map[string]json.RawMessage) (string, bool, *mcpError) {
	const orchBase = "/api/v1/orchestrator"
	var method, path string
	var body []byte
	switch name {
	case "project":
		method, path = http.MethodGet, orchBase+"/project"
	case "list_sessions":
		q := url.Values{}
		if v := optString(args, "state"); v != "" {
			q.Set("state", v)
		}
		if v := optString(args, "repo"); v != "" {
			q.Set("repo", v)
		}
		method, path = http.MethodGet, orchBase+"/sessions"
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
	case "read_session":
		id, err := argString(args, "id")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		after, err := optInt(args, "after")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		path = orchBase + "/sessions/" + url.PathEscape(id) + "/transcript"
		if after > 0 {
			path += "?after=" + strconv.FormatInt(after, 10)
		}
		method = http.MethodGet
	case "send_message":
		id, err := argString(args, "id")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		text, err := argString(args, "text")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		body, _ = json.Marshal(map[string]string{"text": text})
		method, path = http.MethodPost, orchBase+"/sessions/"+url.PathEscape(id)+"/messages"
	case "start_session":
		// The repository may be empty (a session bound to none), so it is not
		// read with argString, which refuses "".
		repo := optString(args, "repository")
		agent, err := argString(args, "agent")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		prompt, err := argString(args, "prompt")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		b := map[string]string{"repository": repo, "agent": agent, "prompt": prompt}
		if title := optString(args, "title"); title != "" {
			b["title"] = title
		}
		body, _ = json.Marshal(b)
		method, path = http.MethodPost, orchBase+"/sessions"
	case "wait_session":
		id, err := argString(args, "id")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		path = orchBase + "/sessions/" + url.PathEscape(id) + "/wait"
		if secs, err := optInt(args, "timeout_seconds"); err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		} else if secs > 0 {
			path += "?timeout=" + strconv.FormatInt(secs, 10)
		}
		method = http.MethodGet
	case "list_prompts":
		id, err := argString(args, "id")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		method, path = http.MethodGet, orchBase+"/sessions/"+url.PathEscape(id)
	case "answer_prompt":
		id, err := argString(args, "id")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		promptID, err := argString(args, "prompt_id")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		optionID, err := argString(args, "option_id")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		body, _ = json.Marshal(map[string]string{"option_id": optionID})
		method, path = http.MethodPost, orchBase+"/sessions/"+url.PathEscape(id)+"/prompts/"+url.PathEscape(promptID)
	default:
		return "", false, &mcpError{Code: mcpErrInvalidParams, Message: fmt.Sprintf("Unknown tool %q; call tools/list.", name)}
	}

	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(r.Context(), method, path, rdr)
	if err != nil {
		return "", false, &mcpError{Code: mcpErrInvalidParams, Message: "The internal request could not be built."}
	}
	req.Header.Set("Content-Type", "application/json")
	if auth := r.Header.Get("Authorization"); auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	if rec.Result().StatusCode >= 200 && rec.Result().StatusCode < 300 {
		return mcpPrettyJSON(rec.Body.Bytes()), false, nil
	}
	detail := mcpProblemDetail(rec.Body.Bytes())
	if name == "send_message" && rec.Result().StatusCode == http.StatusConflict {
		text := "session is busy; call wait_session first."
		if detail != "" {
			text += " (" + detail + ")"
		}
		return text, true, nil
	}
	if detail == "" {
		detail = fmt.Sprintf("The %s call failed with HTTP %d.", name, rec.Result().StatusCode)
	}
	return detail, true, nil
}

// mcpProblemDetail pulls the detail (falling back to the title) out of a
// problem+json error body, or the raw text if it is not problem+json.
func mcpProblemDetail(b []byte) string {
	var p Problem
	if json.Unmarshal(bytes.TrimSpace(b), &p) == nil && p.Title != "" {
		if d := strings.TrimSpace(p.Detail); d != "" {
			return d
		}
		return p.Title
	}
	return strings.TrimSpace(string(b))
}

// mcpPrettyJSON re-indents a JSON body for the tool text; non-JSON bodies
// pass through trimmed.
func mcpPrettyJSON(b []byte) string {
	var buf bytes.Buffer
	if err := json.Indent(&buf, bytes.TrimSpace(b), "", "  "); err != nil {
		return strings.TrimSpace(string(b))
	}
	return buf.String()
}
