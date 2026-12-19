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
)

// RegisterVisualsMCP exposes the ADR-0097 § 2 visuals tools as an MCP server
// over the Streamable HTTP transport: POST /api/v1/visuals/mcp speaks
// JSON-RPC 2.0 and answers every request with Content-Type: application/json
// (JSON-response mode — no SSE stream is ever opened); GET answers 405. It is
// the visuals twin of RegisterOrchestratorMCP and mirrors it exactly: the same
// framing, the same JSON-RPC protocol errors, and every tool served by
// dispatching an internal request back through this Server onto the bearer
// visuals routes in internal/api/visuals.go — so validation (internal/visuals),
// the conversation's redaction, the lease fence and the errors are the routes'
// own, and there is no second rule to keep in sync.
//
// Authentication is the CLI's own: the same `Authorization: Bearer vis_…`
// per-turn token, verified by the same RequireVisuals guard the REST routes
// run (which is why this registrar takes the verifier and mounts under
// HandleVisuals — a visuals route outside the prefix is a startup panic, the
// scope discipline the prefix guard exists for). The token is forwarded
// verbatim to the internal dispatch and re-verified there; it is never logged
// or echoed.
//
// The tools are visuals_publish, visuals_revise, visuals_list and
// visuals_show — the four operations of the CLI, under the names an MCP client
// discovers by tools/list.
func RegisterVisualsMCP(s *Server, tokens func() VisualsTokens) {
	s.HandleVisuals(tokens, "POST /api/v1/visuals/mcp", http.HandlerFunc(s.handleVisualsMCP))
	s.HandleVisuals(tokens, "GET /api/v1/visuals/mcp", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", "POST")
		WriteProblem(w, http.StatusMethodNotAllowed, "Method Not Allowed",
			"The MCP endpoint accepts POST only (JSON-response mode; no SSE stream).")
	}))
}

// handleVisualsMCP is the JSON-RPC framing of the orchestrator endpoint's,
// kept as its own copy rather than shared code: the two servers answer
// different tool sets with different internal routes, and the framing is short
// enough that a reader of one should not have to read the other to know what
// this one does.
func (s *Server) handleVisualsMCP(w http.ResponseWriter, r *http.Request) {
	// One request per connection. An agent's MCP client reaches serve through
	// the sandbox's egress proxy (nono allow_domain), and in production a
	// Claude Code client got its first answer (server/discover, 200) and then
	// never completed a second request on the same pooled socket; closing
	// after each answer makes every JSON-RPC message a fresh connection, which
	// the CLI's one-request-per-process path already proves works. ADR-0098.
	w.Header().Set("Connection", "close")
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxJSONBodyBytes+1))
	if err != nil {
		WriteProblem(w, http.StatusBadRequest, "Bad Request", "The request body could not be read.")
		return
	}
	if len(body) > MaxJSONBodyBytes {
		WriteProblem(w, http.StatusRequestEntityTooLarge, "Request Entity Too Large", "The request body is too large.")
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		s.logger.Info("visuals mcp refused", slog.String("request_id", RequestIDFrom(r)), slog.Int("error_code", mcpErrParse), slog.Int("body_bytes", len(body)))
		s.writeMCPError(w, nil, mcpErrParse, "Parse error: the body is empty.")
		return
	}
	// JSON-RPC batching was removed from MCP in 2025-06-18: one message per POST.
	if trimmed[0] == '[' {
		s.logger.Info("visuals mcp refused", slog.String("request_id", RequestIDFrom(r)), slog.Int("error_code", mcpErrInvalidRequest), slog.Int("body_bytes", len(body)))
		s.writeMCPError(w, nil, mcpErrInvalidRequest, "Batch requests are not supported; send one JSON-RPC message per POST.")
		return
	}
	var msg mcpIn
	if err := json.Unmarshal(trimmed, &msg); err != nil {
		s.logger.Info("visuals mcp refused", slog.String("request_id", RequestIDFrom(r)), slog.Int("error_code", mcpErrParse), slog.Int("body_bytes", len(body)))
		s.writeMCPError(w, nil, mcpErrParse, "Parse error: the body is not valid JSON.")
		return
	}
	if msg.JSONRPC != "2.0" {
		s.logger.Info("visuals mcp refused", slog.String("request_id", RequestIDFrom(r)), slog.Int("error_code", mcpErrInvalidRequest), slog.Int("body_bytes", len(body)))
		s.writeMCPError(w, msg.ID, mcpErrInvalidRequest, "Invalid Request: jsonrpc must be \"2.0\".")
		return
	}
	if merr := mcpValidateRequest(r, &msg); merr != nil {
		s.writeMCPResult(w, msg.ID, nil, merr)
		return
	}
	// Notifications carry no id. Client responses carry an id and a result or
	// error but no method; accept both. Any other request with an id but no
	// method is invalid, rather than being mistaken for a notification.
	if msg.ID == nil || (msg.Method == "" && (msg.Result != nil || msg.Error != nil)) {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if msg.Method == "" {
		s.logger.Info("visuals mcp refused", slog.String("request_id", RequestIDFrom(r)), slog.Int("error_code", mcpErrInvalidRequest), slog.Int("body_bytes", len(body)))
		s.writeMCPError(w, msg.ID, mcpErrInvalidRequest, "Invalid Request: method must be a non-empty string.")
		return
	}
	result, merr := s.visualsMCPDispatch(w, r, &msg)
	if msg.modern && merr == nil {
		result, merr = mcpModernResult(result, "communication-visuals", msg.Method == "tools/list" || msg.Method == "server/discover")
	}
	if msg.modern && merr != nil && merr.Code == mcpErrMethodNotFound {
		merr.Status = http.StatusNotFound
	}
	// One line per answered request: the JSON-RPC method, the client's asked
	// protocol version on initialize, and the error code when there is one.
	// Never the body, the arguments or the token — this is what an operator
	// needs to see why an MCP client gave up after the first exchange.
	attrs := []any{slog.String("method", msg.Method), slog.String("request_id", RequestIDFrom(r)),
		slog.String("accept", r.Header.Get("Accept")), slog.String("user_agent", r.Header.Get("User-Agent"))}
	if msg.Method == "initialize" {
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		attrs = append(attrs, slog.String("client_protocol", p.ProtocolVersion))
	}
	if merr != nil {
		attrs = append(attrs, slog.Int("error_code", merr.Code))
	}
	s.logger.Info("visuals mcp", attrs...)
	if merr != nil {
		s.writeMCPResult(w, msg.ID, nil, merr)
		return
	}
	s.writeMCPResult(w, msg.ID, result, nil)
}

func (s *Server) visualsMCPDispatch(w http.ResponseWriter, r *http.Request, msg *mcpIn) (json.RawMessage, *mcpError) {
	switch msg.Method {
	case "server/discover":
		return mcpDiscoverResult("communication-visuals")
	case "initialize":
		if msg.modern {
			return nil, &mcpError{Code: mcpErrMethodNotFound, Message: fmt.Sprintf("Method not found: %q.", msg.Method)}
		}
		return s.visualsMCPInitialize(w, msg.Params)
	case "ping":
		if msg.modern {
			return nil, &mcpError{Code: mcpErrMethodNotFound, Message: fmt.Sprintf("Method not found: %q.", msg.Method)}
		}
		return json.RawMessage(`{}`), nil
	case "tools/list":
		b, err := json.Marshal(map[string]any{"tools": visualsMCPTools()})
		if err != nil {
			return nil, &mcpError{Code: mcpErrInvalidRequest, Message: "The tool list could not be encoded."}
		}
		return b, nil
	case "tools/call":
		return s.visualsMCPToolCall(r, msg.Params)
	default:
		return nil, &mcpError{Code: mcpErrMethodNotFound, Message: fmt.Sprintf("Method not found: %q.", msg.Method)}
	}
}

func (s *Server) visualsMCPInitialize(w http.ResponseWriter, params json.RawMessage) (json.RawMessage, *mcpError) {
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
		"serverInfo":      map[string]any{"name": "communication-visuals", "version": "1"},
	})
	if err != nil {
		return nil, &mcpError{Code: mcpErrInvalidRequest, Message: "The initialize result could not be encoded."}
	}
	return result, nil
}

// --- tools ------------------------------------------------------------------

const (
	visualsDocShape = `A visual-doc/v1 object: {"schema":"visual-doc/v1","lens":"graph"|"tree","title":…,"summary"?:…,` +
		`"graph":{"kind":"flow"|"architecture"|"domain"|"auth"|"rules"|"tests","direction"?:…,` +
		`"groups"?:[{"id","label"}],"nodes":[{"id","label","group"?:…,"state","note"?:…,"refs"?:[{"path","line"?:…}]}],` +
		`"edges"?:[{"id","from","to","label"?:…,"state"}]} or "tree":{"root","entries":[{"path","type","state","note"?:…}]}.`

	visualsStates = `Every node, edge and entry carries a state of existing|added|changed|removed|proposed —` +
		` proposed is drawn dashed for work not yet built, never as a claim about the world;` +
		` refs name repository-relative source paths (no URLs, no absolute paths).`
)

func visualsMCPTools() []mcpTool {
	return []mcpTool{
		{
			Name: "visuals_publish",
			Description: "Publishes a new visual document into this agent's own conversation (revision 1). " +
				"body is " + visualsDocShape + " " + visualsStates +
				" The server validates, redacts and fences the write on the turn's lease; a refusal " +
				"(invalid schema, oversize body, a body naming an API token) comes back as isError with the " +
				"REST route's own problem+json body, whose code and pointers say what to fix.",
			InputSchema: mcpObject(map[string]any{
				"body": map[string]any{
					"type":        "object",
					"description": "The visual-doc/v1 document to publish.",
				},
			}, "body"),
		},
		{
			Name: "visuals_revise",
			Description: "Appends a revision to an existing visual document — never overwrites. " +
				"visual_id is the document's id (from visuals_list or a publish result); base_revision is the " +
				"head revision the caller read (a stale base is refused with isError carrying the current " +
				"head_revision — re-read the document and rebase); body is the complete new " +
				"visual-doc/v1 document, keeping the document's lens and its ids stable across revisions so " +
				"a reader sees what moved rather than a redraw. " +
				"body is " + visualsDocShape + " " + visualsStates,
			InputSchema: mcpObject(map[string]any{
				"visual_id":     mcpStringProp("The visual document's id."),
				"base_revision": mcpIntProp("The head revision being revised (required, at least 1)."),
				"body": map[string]any{
					"type":        "object",
					"description": "The complete new visual-doc/v1 document.",
				},
			}, "visual_id", "base_revision", "body"),
		},
		{
			Name: "visuals_list",
			Description: "Lists this agent's own conversation's visual documents — the visual-doc/v1 " +
				"pictures drawn here — most recently active first: id, title, lens, head_revision and " +
				"updated_at, head summary each, no bodies. The conversation keeps one document per " +
				"picture: revise an existing id instead of publishing a second copy of the same idea.",
			InputSchema: mcpObject(map[string]any{}),
		},
		{
			Name: "visuals_show",
			Description: "Reads one visual document: visual_id (from visuals_list or a publish result) " +
				"and optionally revision (the default is the head). Returns the parsed visual-doc/v1 body, " +
				"its stale flag (a later turn of this conversation changed a path the body refs), the turn " +
				"that wrote it, and the document's revision list. " + visualsStates,
			InputSchema: mcpObject(map[string]any{
				"visual_id": mcpStringProp("The visual document's id."),
				"revision":  mcpIntProp("A revision number to read; omit for the head."),
			}, "visual_id"),
		},
	}
}

// --- tools/call ---------------------------------------------------------------

func (s *Server) visualsMCPToolCall(r *http.Request, params json.RawMessage) (json.RawMessage, *mcpError) {
	var p struct {
		Name      string                     `json:"name"`
		Arguments map[string]json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Name == "" {
		return nil, &mcpError{Code: mcpErrInvalidParams, Message: "params must carry the tool name and optional arguments."}
	}
	text, isErr, perr := s.runVisualsMCPTool(r, p.Name, p.Arguments)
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

// argRaw reads one required argument as the raw JSON the caller sent. The value
// is handed to the REST route untouched: what a non-object body is worth is the
// route's validator's answer (a 422 problem at /body), never a second opinion
// here.
func argRaw(args map[string]json.RawMessage, key string) (json.RawMessage, error) {
	raw, ok := args[key]
	if !ok {
		return nil, fmt.Errorf("argument %q is required.", key)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("argument %q must not be empty.", key)
	}
	return raw, nil
}

// argInt reads one required integer argument.
func argInt(args map[string]json.RawMessage, key string) (int64, error) {
	raw, ok := args[key]
	if !ok {
		return 0, fmt.Errorf("argument %q is required.", key)
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, fmt.Errorf("argument %q must be an integer.", key)
	}
	return v, nil
}

// runVisualsMCPTool runs one tool by dispatching an internal request through
// this Server onto the bearer visuals routes, so the routes' own authorization,
// validation, redaction and errors decide. The incoming Authorization header is
// forwarded verbatim; it is never logged or echoed.
func (s *Server) runVisualsMCPTool(r *http.Request, name string, args map[string]json.RawMessage) (string, bool, *mcpError) {
	grant, ok := VisualsGrantFrom(r.Context())
	if !ok {
		// Unreachable behind RequireVisuals, which stores the grant or never
		// reaches the handler. Saying so is cheaper than guessing a destination.
		return "", false, &mcpError{Code: mcpErrInvalidRequest, Message: "The visuals token resolved to no grant."}
	}
	var method, path string
	var body []byte
	switch name {
	case "visuals_publish":
		doc, err := argRaw(args, "body")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		// The token names the only conversation it can publish into: the envelope
		// the REST route takes, with the destination the guard already proved. An
		// agent cannot aim this tool at another chat even in principle.
		body, _ = json.Marshal(map[string]any{"conversation_id": grant.ConversationID, "body": doc})
		method, path = http.MethodPost, VisualsRoutePrefix+"/publish"
	case "visuals_revise":
		id, err := argString(args, "visual_id")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		base, err := argInt(args, "base_revision")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		doc, err := argRaw(args, "body")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		body, _ = json.Marshal(map[string]any{"base_revision": base, "body": doc})
		method, path = http.MethodPost, VisualsRoutePrefix+"/"+url.PathEscape(id)+"/revise"
	case "visuals_list":
		method, path = http.MethodGet, VisualsRoutePrefix
	case "visuals_show":
		id, err := argString(args, "visual_id")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		revision, err := optInt(args, "revision")
		if err != nil {
			return "", false, &mcpError{Code: mcpErrInvalidParams, Message: err.Error()}
		}
		method, path = http.MethodGet, VisualsRoutePrefix+"/"+url.PathEscape(id)
		if _, present := args["revision"]; present {
			// Forward every supplied integer, including zero and negative values:
			// the REST route owns the 422 for revisions below 1.
			path += "?revision=" + strconv.FormatInt(revision, 10)
		}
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
	return visMCPErrorText(name, rec.Result().StatusCode, rec.Body.Bytes()), true, nil
}

// visMCPErrorText renders one refused REST call as tool-error text: the
// route's own problem+json body, re-indented. The visuals refusals never echo
// the caller's text — a 422 names JSON pointers and rules, a 409 names the head
// to rebase on — so everything the route would have told the CLI, the agent
// gets here too, stable codes (visual_document_invalid, base_revision_stale,
// …) and all, rather than a detail line that drops the problems list a 422
// carries.
func visMCPErrorText(name string, status int, body []byte) string {
	if text := mcpPrettyJSON(body); text != "" {
		return text
	}
	return fmt.Sprintf("The %s call failed with HTTP %d.", name, status)
}
