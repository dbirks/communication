package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newMCPTestServer builds a server with the MCP endpoint registered over
// stub orchestrator routes, guarded by a fake resolver accepting one token.
func newMCPTestServer(t *testing.T) *Server {
	t.Helper()
	s := New(Config{ReplicaName: "replica-a", Version: "dev", PublicURL: "http://localhost:8080",
		Logger: discardLogger()}, fakeReadiness{expected: 3}, nil, nil)
	s.SetOrchestratorResolver(fakeOrchResolver{token: mcpTestToken})

	s.HandleOrchestrator("GET /api/v1/orchestrator/project", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Error("internal dispatch lost the Authorization header")
		}
		WriteJSON(w, http.StatusOK, map[string]any{"project_id": "p-1"})
	}))
	s.HandleOrchestrator("GET /api/v1/orchestrator/sessions", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]any{"sessions": []map[string]any{
			{"id": "s-1", "title": "Fix the build", "state": "idle", "repository": "comm"},
		}})
		if q := r.URL.Query(); q.Get("state") != "idle" || q.Get("repo") != "comm" {
			t.Errorf("list_sessions query = %v, want state=idle repo=comm", q)
		}
	}))
	s.HandleOrchestrator("POST /api/v1/orchestrator/sessions", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		WriteJSON(w, http.StatusCreated, map[string]any{"id": "s-new", "repository": body["repository"]})
	}))
	s.HandleOrchestrator("POST /api/v1/orchestrator/sessions/{id}/messages", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != "s-1" {
			t.Errorf("message target = %q, want s-1", r.PathValue("id"))
		}
		WriteProblem(w, http.StatusConflict, "Conflict", "A turn is already running.")
	}))
	s.HandleOrchestrator("POST /api/v1/orchestrator/sessions/{id}/prompts/{requestId}", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		WriteProblem(w, http.StatusForbidden, "Not Allowed", "repository answers are off")
	}))
	RegisterOrchestratorMCP(s)
	return s
}

const mcpTestToken = "cot_mcp_secret_token"

// mcpDo POSTs one JSON-RPC message (or raw body) with the test token.
func mcpDo(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/orchestrator/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+mcpTestToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// mcpResult decodes the result field of a JSON-RPC response.
func mcpResult(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out struct {
		Result map[string]any `json:"result"`
		Error  *mcpError      `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	if out.Error != nil {
		t.Fatalf("unexpected JSON-RPC error %+v", out.Error)
	}
	return out.Result
}

func TestOrchestratorMCPInitialize(t *testing.T) {
	s := newMCPTestServer(t)

	rec := mcpDo(t, s, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"probe","version":"1.0.0"}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, want 200", rec.Code)
	}
	t.Logf("initialize response: %d bytes: %s", rec.Body.Len(), rec.Body.String())
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json (JSON-response mode)", ct)
	}
	if sid := rec.Header().Get("Mcp-Session-Id"); sid == "" {
		t.Error("initialize did not return an Mcp-Session-Id header")
	}
	res := mcpResult(t, rec)
	if res["protocolVersion"] != "2025-06-18" {
		t.Errorf("protocolVersion = %v, want the client's echoed 2025-06-18", res["protocolVersion"])
	}
	caps, _ := res["capabilities"].(map[string]any)
	if _, ok := caps["tools"]; !ok {
		t.Errorf("capabilities = %v, want tools", caps)
	}
	info, _ := res["serverInfo"].(map[string]any)
	if info["name"] != "communication-orchestrator" || info["version"] != "1" {
		t.Errorf("serverInfo = %v", info)
	}

	// The other Streamable HTTP revision named by clients is echoed too.
	rec = mcpDo(t, s, `{"jsonrpc":"2.0","id":3,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if res := mcpResult(t, rec); res["protocolVersion"] != "2025-03-26" {
		t.Errorf("protocolVersion = %v, want the client's echoed 2025-03-26", res["protocolVersion"])
	}

	// An unsupported version gets the latest supported one.
	rec = mcpDo(t, s, `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	if res := mcpResult(t, rec); res["protocolVersion"] != mcpLatestProtocol {
		t.Errorf("protocolVersion = %v, want %s", res["protocolVersion"], mcpLatestProtocol)
	}
}

func TestOrchestratorMCPNotificationAndPing(t *testing.T) {
	s := newMCPTestServer(t)
	rec := mcpDo(t, s, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if rec.Code != http.StatusAccepted {
		t.Errorf("notification status = %d, want 202", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("notification body = %q, want empty", rec.Body.String())
	}
	rec = mcpDo(t, s, `{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	if res := mcpResult(t, rec); res == nil || len(res) != 0 {
		t.Errorf("ping result = %v, want {}", res)
	}
}

func TestOrchestratorMCPToolsList(t *testing.T) {
	s := newMCPTestServer(t)
	rec := mcpDo(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	res := mcpResult(t, rec)
	tools, ok := res["tools"].([]any)
	if !ok {
		t.Fatalf("tools/list result = %v", res)
	}
	want := map[string]bool{"project": false, "list_sessions": false, "read_session": false,
		"send_message": false, "start_session": false, "wait_session": false,
		"list_prompts": false, "answer_prompt": false}
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		name, _ := tool["name"].(string)
		if _, known := want[name]; !known {
			t.Errorf("unexpected tool %q", name)
			continue
		}
		want[name] = true
		if tool["description"] == "" || tool["inputSchema"] == nil {
			t.Errorf("tool %q lacks description or inputSchema", name)
		}
		schema, _ := tool["inputSchema"].(map[string]any)
		if required, present := schema["required"]; present {
			if _, ok := required.([]any); !ok {
				t.Errorf("tool %q inputSchema.required = %#v, want omitted or an array", name, required)
			}
		}
	}
	if len(tools) != 8 {
		t.Errorf("tool count = %d, want 8", len(tools))
	}
	for name, seen := range want {
		if !seen {
			t.Errorf("missing tool %q", name)
		}
	}
}

func TestOrchestratorMCPToolsCall(t *testing.T) {
	s := newMCPTestServer(t)

	// list_sessions: the stub's JSON, pretty-printed, as text.
	rec := mcpDo(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_sessions","arguments":{"state":"idle","repo":"comm"}}}`)
	res := mcpResult(t, rec)
	if res["isError"] != false {
		t.Errorf("isError = %v, want false", res["isError"])
	}
	content, _ := res["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %v, want one item", content)
	}
	item, _ := content[0].(map[string]any)
	text, _ := item["text"].(string)
	if item["type"] != "text" || !strings.Contains(text, "s-1") || !strings.Contains(text, "Fix the build") {
		t.Errorf("list_sessions text = %q", text)
	}

	// send_message on a busy session: isError with the wait_session advice.
	rec = mcpDo(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send_message","arguments":{"id":"s-1","text":"go"}}}`)
	res = mcpResult(t, rec)
	if res["isError"] != true {
		t.Errorf("isError = %v, want true", res["isError"])
	}
	content, _ = res["content"].([]any)
	item, _ = content[0].(map[string]any)
	if text, _ = item["text"].(string); !strings.Contains(text, "wait_session") {
		t.Errorf("send_message 409 text = %q, want it to mention wait_session", text)
	}

	// answer_prompt refused: isError with the problem's detail as text.
	rec = mcpDo(t, s, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"answer_prompt","arguments":{"id":"s-1","prompt_id":"pr-1","option_id":"opt-1"}}}`)
	res = mcpResult(t, rec)
	if res["isError"] != true {
		t.Errorf("isError = %v, want true", res["isError"])
	}
	content, _ = res["content"].([]any)
	item, _ = content[0].(map[string]any)
	if text, _ = item["text"].(string); !strings.Contains(text, "repository answers are off") {
		t.Errorf("answer_prompt 403 text = %q, want the problem detail", text)
	}

	// start_session with an empty repository starts an unbound session.
	rec = mcpDo(t, s, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"start_session","arguments":{"repository":"","agent":"Claude Code","prompt":"hi"}}}`)
	res = mcpResult(t, rec)
	if res["isError"] != false {
		t.Errorf("start_session without a repository: isError = %v, want false (%v)", res["isError"], res["content"])
	}

	// Unknown tool name is a protocol error, not a tool result.
	rec = mcpDo(t, s, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"rm_rf","arguments":{}}}`)
	var out struct {
		Error *mcpError `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error == nil || out.Error.Code != mcpErrInvalidParams {
		t.Errorf("unknown tool = %s, want -32602 error", rec.Body.String())
	}
}

func TestOrchestratorMCPProtocolErrors(t *testing.T) {
	s := newMCPTestServer(t)

	// Unknown method: -32601.
	rec := mcpDo(t, s, `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`)
	var out struct {
		Error *mcpError `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error == nil || out.Error.Code != mcpErrMethodNotFound {
		t.Fatalf("unknown method = %s, want -32601", rec.Body.String())
	}

	// A request with an id but no method is invalid, not a notification.
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":2}`,
		`{"jsonrpc":"2.0","id":3,"method":""}`,
	} {
		rec = mcpDo(t, s, body)
		var missing struct {
			Error *mcpError `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &missing); err != nil || missing.Error == nil || missing.Error.Code != mcpErrInvalidRequest {
			t.Errorf("missing method = %s, want -32600 error", rec.Body.String())
		}
	}

	// Batch: rejected with a JSON-RPC error.
	rec = mcpDo(t, s, `[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":2,"method":"ping"}]`)
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error == nil || out.Error.Code != mcpErrInvalidRequest {
		t.Errorf("batch = %s, want a -32600 error", rec.Body.String())
	}

	// GET: 405, no SSE stream.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/orchestrator/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+mcpTestToken)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d, want 405", rec.Code)
	}
}

func TestOrchestratorMCPAuthAndTokenConfidentiality(t *testing.T) {
	s := newMCPTestServer(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

	for name, mutate := range map[string]func(*http.Request){
		"no bearer":   func(*http.Request) {},
		"wrong token": func(r *http.Request) { r.Header.Set("Authorization", "Bearer cot_wrong") },
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/orchestrator/mcp", strings.NewReader(body))
		mutate(req)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", name, rec.Code)
		}
		if strings.Contains(rec.Body.String(), mcpTestToken) {
			t.Errorf("%s: token leaked in response body", name)
		}
	}

	// The token must never appear in any successful response body either
	// (initialize, tools/list, tools/call including an error result).
	for _, b := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		body,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send_message","arguments":{"id":"s-1","text":"x"}}}`,
	} {
		rec := mcpDo(t, s, b)
		if strings.Contains(rec.Body.String(), mcpTestToken) ||
			strings.Contains(strings.Join(rec.Header().Values("Mcp-Session-Id"), ""), mcpTestToken) {
			t.Errorf("token leaked: %s", rec.Body.String())
		}
	}
}
