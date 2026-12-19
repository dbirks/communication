package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// mcpModernTestDo sends one request using the 2026-07-28 per-request envelope
// and the HTTP headers that the official TypeScript transport derives from it.
func mcpModernTestDo(t *testing.T, s *Server, path, token, method string, params map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = map[string]any{
		mcpProtocolVersionMetaKey: mcpModernProtocol,
		mcpClientCapabilitiesKey:  map[string]any{},
		"io.modelcontextprotocol/clientInfo": map[string]any{
			"name": "mcp-discover-test", "version": "1",
		},
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": "modern-" + method, "method": method, "params": params,
	})
	if err != nil {
		t.Fatalf("marshal modern request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", mcpModernProtocol)
	req.Header.Set("Mcp-Method", method)
	if method == "tools/call" {
		name, _ := params["name"].(string)
		req.Header.Set("Mcp-Name", name)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func requireMCPDiscoveryShape(t *testing.T, result map[string]any, serverName string) {
	t.Helper()
	if result["resultType"] != "complete" {
		t.Errorf("resultType = %v, want complete", result["resultType"])
	}
	versions, _ := result["supportedVersions"].([]any)
	seenModern, seenLegacy := false, false
	for _, raw := range versions {
		version, _ := raw.(string)
		seenModern = seenModern || version == mcpModernProtocol
		seenLegacy = seenLegacy || version == "2025-11-25"
	}
	if !seenModern || !seenLegacy {
		t.Errorf("supportedVersions = %v, want modern and legacy revisions", versions)
	}
	capabilities, _ := result["capabilities"].(map[string]any)
	if _, ok := capabilities["tools"].(map[string]any); !ok {
		t.Errorf("capabilities = %v, want tools object", capabilities)
	}
	meta, _ := result["_meta"].(map[string]any)
	info, _ := meta[mcpServerInfoMetaKey].(map[string]any)
	if info["name"] != serverName || info["version"] != "1" {
		t.Errorf("serverInfo metadata = %v, want %s@1", info, serverName)
	}
	if _, ok := result["ttlMs"].(float64); !ok {
		t.Errorf("ttlMs = %v, want a number", result["ttlMs"])
	}
	if result["cacheScope"] != "private" {
		t.Errorf("cacheScope = %v, want private", result["cacheScope"])
	}
}

func requireModernResultFields(t *testing.T, result map[string]any, serverName string, cacheable bool) {
	t.Helper()
	if result["resultType"] != "complete" {
		t.Errorf("resultType = %v, want complete", result["resultType"])
	}
	meta, _ := result["_meta"].(map[string]any)
	info, _ := meta[mcpServerInfoMetaKey].(map[string]any)
	if info["name"] != serverName {
		t.Errorf("serverInfo metadata = %v, want %s", info, serverName)
	}
	if cacheable {
		if _, ok := result["ttlMs"].(float64); !ok || result["cacheScope"] != "private" {
			t.Errorf("cache hints = ttlMs %v cacheScope %v, want 0/private", result["ttlMs"], result["cacheScope"])
		}
	}
}

func TestOrchestratorMCPDiscoverThenStatelessTools(t *testing.T) {
	s := newMCPTestServer(t)
	const path = "/api/v1/orchestrator/mcp"

	rec := mcpModernTestDo(t, s, path, mcpTestToken, "server/discover", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("discover status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if sid := rec.Header().Get("Mcp-Session-Id"); sid != "" {
		t.Errorf("discover issued a session id %q; modern requests are stateless", sid)
	}
	requireMCPDiscoveryShape(t, mcpResult(t, rec), "communication-orchestrator")

	// No initialize or notifications/initialized is sent between these calls.
	rec = mcpModernTestDo(t, s, path, mcpTestToken, "tools/list", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list status = %d, body = %s", rec.Code, rec.Body.String())
	}
	listed := mcpResult(t, rec)
	requireModernResultFields(t, listed, "communication-orchestrator", true)
	if tools, _ := listed["tools"].([]any); len(tools) != 8 {
		t.Errorf("tools/list returned %d tools, want 8", len(tools))
	}

	rec = mcpModernTestDo(t, s, path, mcpTestToken, "tools/call", map[string]any{
		"name": "project", "arguments": map[string]any{},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call status = %d, body = %s", rec.Code, rec.Body.String())
	}
	called := mcpResult(t, rec)
	requireModernResultFields(t, called, "communication-orchestrator", false)
	if called["isError"] != false {
		t.Errorf("project tools/call isError = %v, result = %v", called["isError"], called)
	}
}

func TestVisualsMCPDiscoverThenStatelessTools(t *testing.T) {
	fx := newVisMCPFixture(t)
	const path = "/api/v1/visuals/mcp"

	rec := mcpModernTestDo(t, fx.server, path, visTokenOK, "server/discover", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("discover status = %d, body = %s", rec.Code, rec.Body.String())
	}
	requireMCPDiscoveryShape(t, visMCPResult(t, rec), "communication-visuals")

	rec = mcpModernTestDo(t, fx.server, path, visTokenOK, "tools/list", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list status = %d, body = %s", rec.Code, rec.Body.String())
	}
	listed := visMCPResult(t, rec)
	requireModernResultFields(t, listed, "communication-visuals", true)
	if tools, _ := listed["tools"].([]any); len(tools) != 4 {
		t.Errorf("tools/list returned %d tools, want 4", len(tools))
	}

	rec = mcpModernTestDo(t, fx.server, path, visTokenOK, "tools/call", map[string]any{
		"name": "visuals_list", "arguments": map[string]any{},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call status = %d, body = %s", rec.Code, rec.Body.String())
	}
	called := visMCPResult(t, rec)
	requireModernResultFields(t, called, "communication-visuals", false)
	if _, isErr := visMCPTool(t, called); isErr {
		t.Errorf("visuals_list tools/call failed: %v", called)
	}
}

func TestOrchestratorMCPModernTransportValidation(t *testing.T) {
	s := newMCPTestServer(t)
	const path = "/api/v1/orchestrator/mcp"

	// A modern body without its HTTP mirrors is rejected as a header mismatch,
	// rather than silently being treated as a legacy request.
	body := `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+mcpTestToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing modern headers status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Error *mcpError `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error == nil || out.Error.Code != mcpErrHeaderMismatch {
		t.Errorf("missing modern headers error = %s, want -32020", rec.Body.String())
	}

	// An unsupported modern version carries the actionable supported list.
	body = `{"jsonrpc":"2.0","id":2,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2027-01-01","io.modelcontextprotocol/clientCapabilities":{}}}}`
	req = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+mcpTestToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2027-01-01")
	req.Header.Set("Mcp-Method", "server/discover")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unsupported version status = %d, body = %s", rec.Code, rec.Body.String())
	}
	out.Error = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Error == nil || out.Error.Code != mcpErrUnsupportedProtocol {
		t.Fatalf("unsupported version error = %s, want -32022", rec.Body.String())
	}
	data, _ := out.Error.Data.(map[string]any)
	supported, _ := data["supported"].([]any)
	if len(supported) == 0 || supported[0] != mcpModernProtocol {
		t.Errorf("unsupported version data = %v, want supported versions", out.Error.Data)
	}
}

// --- The real Claude Code clients' exact exchange ---------------------------
//
// Captured 2026-12-19 (task MCP-claude-local) from the real Claude Code clients
// talking to these handlers on a scratch replica that logged every request and
// response: the installed CLI 2.1.351, and — through claude-agent-sdk 0.3.323,
// the host library the worker's ACP adapter drives, with the same mcpServers
// entry shape the worker joins (name, URL, Authorization header) — the
// production-version client, user agent "claude-code/2.1.323 (sdk-ts,
// agent-sdk/0.3.323)". Every client opened with this discover probe and then
// listed and called tools on the 2026-07-28 envelope with no initialize; the
// exchanges below are the literal bodies and headers the clients sent and the
// responses they accepted. A change that breaks this exchange is a regression
// against the shipped clients, not a protocol refinement.

// The bodies below are byte-for-byte the requests the captured clients sent
// (extracted from the exchange log, not retyped): discover and tools/call from
// claude-code/2.1.323 (sdk-ts, agent-sdk/0.3.323), the tools/list vendor-_meta
// variant from claude-code/2.1.351 (sdk-cli).

// realClaudeDiscoverBody is the server/discover probe the production client
// opened with; it carries the extensions capability the production build
// advertises.
const realClaudeDiscoverBody = `{"jsonrpc":"2.0","id":"server-discover-probe-1","method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"claude-code","title":"Claude Code","version":"2.1.323","description":"Anthropic's agentic coding tool","websiteUrl":"https://claude.com/claude-code"},"io.modelcontextprotocol/clientCapabilities":{"roots":{"listChanged":true},"elicitation":{"form":{},"url":{}},"extensions":{"io.modelcontextprotocol/tasks":{}}}}}}`

// realClaudeToolsListBody is the tools/list that followed the probe on the same
// connection, no initialize in between.
const realClaudeToolsListBody = `{"method":"tools/list","jsonrpc":"2.0","id":0,"params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"claude-code","title":"Claude Code","version":"2.1.323","description":"Anthropic's agentic coding tool","websiteUrl":"https://claude.com/claude-code"},"io.modelcontextprotocol/clientCapabilities":{"roots":{"listChanged":true},"elicitation":{"form":{},"url":{}},"extensions":{"io.modelcontextprotocol/tasks":{}}}}}}`

// realClaudeToolsListBody351 is claude-code/2.1.351's tools/list: the same
// envelope plus a vendor _meta key (com.anthropic/tool-search). Unknown _meta
// keys must not be refused.
const realClaudeToolsListBody351 = `{"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"claude-code","title":"Claude Code","version":"2.1.351","description":"Anthropic's agentic coding tool","websiteUrl":"https://claude.com/claude-code"},"io.modelcontextprotocol/clientCapabilities":{"roots":{"listChanged":true},"elicitation":{"form":{},"url":{}},"extensions":{"io.modelcontextprotocol/tasks":{}}},"com.anthropic/tool-search":{}}},"jsonrpc":"2.0","id":0}`

// realClaudeToolsCallBody is the tools/call that followed, with the client's
// tool-use id and progress token in _meta and the Mcp-Name header mirror.
const realClaudeToolsCallBody = `{"method":"tools/call","params":{"name":"visuals_list","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"claude-code","title":"Claude Code","version":"2.1.323","description":"Anthropic's agentic coding tool","websiteUrl":"https://claude.com/claude-code"},"io.modelcontextprotocol/clientCapabilities":{"roots":{"listChanged":true},"elicitation":{"form":{},"url":{}}},"claudecode/toolUseId":"toolu_01D5GD3za1ZVDAJdanAHRWBu","progressToken":1}},"jsonrpc":"2.0","id":1}`

// realClaudeCodeDo POSTs one literal captured request with the headers the
// real client sent alongside it (the capture's header set, minus the ones a
// test must not send: no Connection, no Accept-Encoding).
func realClaudeCodeDo(t *testing.T, s *Server, path, token, body, method string, extra map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "claude-code/2.1.323 (sdk-ts, agent-sdk/0.3.323)")
	req.Header.Set("Mcp-Protocol-Version", mcpModernProtocol)
	req.Header.Set("Mcp-Method", method)
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// realClaudeCodeID decodes the JSON-RPC id of a response body.
func realClaudeCodeID(t *testing.T, rec *httptest.ResponseRecorder) json.RawMessage {
	t.Helper()
	var out struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return out.ID
}

// TestVisualsMCPRealClaudeCodeExchange replays the captured production-client
// exchange against the visuals endpoint: the discover probe, the tools/list
// and the tools/call that followed it with no initialize, and the 2.1.351
// vendor-_meta variant of the list.
func TestVisualsMCPRealClaudeCodeExchange(t *testing.T) {
	fx := newVisMCPFixture(t)
	const path = "/api/v1/visuals/mcp"

	// The discover probe: 200, JSON-response mode, the probe's string id echoed
	// back, the discovery shape, and no session id — the modern era is stateless.
	rec := realClaudeCodeDo(t, fx.server, path, visTokenOK, realClaudeDiscoverBody, "server/discover", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("discover status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if sid := rec.Header().Get("Mcp-Session-Id"); sid != "" {
		t.Errorf("discover issued a session id %q; the stateless era has none", sid)
	}
	if id := realClaudeCodeID(t, rec); string(id) != `"server-discover-probe-1"` {
		t.Errorf("discover id = %s, want the probe's string id echoed back", id)
	}
	res := visMCPResult(t, rec)
	requireMCPDiscoveryShape(t, res, "communication-visuals")
	versions, _ := res["supportedVersions"].([]any)
	if len(versions) == 0 || versions[0] != mcpModernProtocol {
		t.Errorf("supportedVersions = %v, want the modern revision first", versions)
	}

	// The tools/list that followed, and the 2.1.351 variant carrying a vendor
	// _meta key: both answered, four tools each.
	rec = realClaudeCodeDo(t, fx.server, path, visTokenOK, realClaudeToolsListBody, "tools/list", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list status = %d, body = %s", rec.Code, rec.Body.String())
	}
	listed := visMCPResult(t, rec)
	requireModernResultFields(t, listed, "communication-visuals", true)
	if tools, _ := listed["tools"].([]any); len(tools) != 4 {
		t.Errorf("tools/list returned %d tools, want 4", len(tools))
	}
	rec = realClaudeCodeDo(t, fx.server, path, visTokenOK, realClaudeToolsListBody351, "tools/list", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list (vendor _meta) status = %d, body = %s", rec.Code, rec.Body.String())
	}
	vendor := visMCPResult(t, rec)
	if tools, _ := vendor["tools"].([]any); len(tools) != 4 {
		t.Errorf("tools/list with com.anthropic/tool-search listed %d tools, want 4", len(tools))
	}

	// The tools/call that followed: the tool ran, isError false, the token's own
	// conversation's document in the text.
	rec = realClaudeCodeDo(t, fx.server, path, visTokenOK, realClaudeToolsCallBody, "tools/call",
		map[string]string{"Mcp-Name": "visuals_list"})
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call status = %d, body = %s", rec.Code, rec.Body.String())
	}
	called := visMCPResult(t, rec)
	requireModernResultFields(t, called, "communication-visuals", false)
	text, isErr := visMCPTool(t, called)
	if isErr {
		t.Errorf("visuals_list tools/call failed: %q", text)
	}
	if !strings.Contains(text, visDocA) {
		t.Errorf("visuals_list text = %q, want the fixture document", text)
	}
}

// TestOrchestratorMCPRealClaudeCodeExchange is the same captured exchange
// replayed against the orchestrator endpoint: the shared discover helper and
// envelope rules serve both, so both must keep answering the shipped clients.
func TestOrchestratorMCPRealClaudeCodeExchange(t *testing.T) {
	s := newMCPTestServer(t)
	const path = "/api/v1/orchestrator/mcp"

	rec := realClaudeCodeDo(t, s, path, mcpTestToken, realClaudeDiscoverBody, "server/discover", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("discover status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if id := realClaudeCodeID(t, rec); string(id) != `"server-discover-probe-1"` {
		t.Errorf("discover id = %s, want the probe's string id echoed back", id)
	}
	requireMCPDiscoveryShape(t, mcpResult(t, rec), "communication-orchestrator")

	rec = realClaudeCodeDo(t, s, path, mcpTestToken, realClaudeToolsListBody, "tools/list", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list status = %d, body = %s", rec.Code, rec.Body.String())
	}
	listed := mcpResult(t, rec)
	requireModernResultFields(t, listed, "communication-orchestrator", true)
	if tools, _ := listed["tools"].([]any); len(tools) != 8 {
		t.Errorf("tools/list returned %d tools, want 8", len(tools))
	}

	callBody := strings.Replace(realClaudeToolsCallBody, `"name":"visuals_list"`, `"name":"project"`, 1)
	rec = realClaudeCodeDo(t, s, path, mcpTestToken, callBody, "tools/call",
		map[string]string{"Mcp-Name": "project"})
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call status = %d, body = %s", rec.Code, rec.Body.String())
	}
	called := mcpResult(t, rec)
	requireModernResultFields(t, called, "communication-orchestrator", false)
	if called["isError"] != false {
		t.Errorf("project tools/call isError = %v, result = %v", called["isError"], called)
	}
}

// TestMCPAnswersCloseTheConnection pins ADR-0098's one-request-per-connection
// rule on both endpoints: every answer carries Connection: close.
func TestMCPAnswersCloseTheConnection(t *testing.T) {
	for _, path := range []string{"/api/v1/visuals/mcp", "/api/v1/orchestrator/mcp"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s := &Server{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			if path == "/api/v1/visuals/mcp" {
				s.handleVisualsMCP(w, r)
			} else {
				s.handleOrchestratorMCP(w, r)
			}
		}))
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		_ = resp.Body.Close()
		if !resp.Close {
			t.Errorf("%s: the answer did not close the connection (Connection: %q)", path, resp.Header.Get("Connection"))
		}
		srv.Close()
	}
}

// TestMCPProtocolVersionEraIsStrictDates pins the era classification: only a
// strict, real YYYY-MM-DD date is compared against the modern revision at all,
// so junk in a protocol-version header can no longer flip a legacy request into
// the modern era by lexical accident ("banana" and "2026-7-28" both compare
// >= "2026-07-28" as strings). A well-formed date is a date, even an absurd
// one: 9999-01-01 is a valid revision shape and stays modern era.
func TestMCPProtocolVersionEraIsStrictDates(t *testing.T) {
	for _, tc := range []struct {
		version string
		modern  bool
		why     string
	}{
		{mcpModernProtocol, true, "the modern revision itself"},
		{"2027-01-01", true, "a well-formed future revision is modern era"},
		{"9999-01-01", true, "a well-formed date is a date: only junk falls back to legacy"},
		{"2025-11-25", false, "the newest initialize-era revision"},
		{"2024-11-05", false, "the oldest supported revision"},
		{"banana", false, "junk must not flip a legacy request into the modern era"},
		{"2026-7-28", false, "unpadded shape is junk — and lexically above 2026-07-28"},
		{"2026-13-45", false, "digit shape but not a real date"},
		{"2026-02-30", false, "February never has a 30th"},
		{"", false, "the empty header is legacy"},
		{"2026-07-28 ", false, "a trailing space is junk"},
	} {
		if got := mcpIsModernProtocolVersion(tc.version); got != tc.modern {
			t.Errorf("mcpIsModernProtocolVersion(%q) = %v, want %v (%s)", tc.version, got, tc.modern, tc.why)
		}
	}
}

// TestMCPJunkProtocolHeaderFallsBackToLegacy pins the fix end to end: a legacy
// request (no _meta envelope) whose MCP-Protocol-Version header is junk must be
// served as legacy, not refused as a malformed modern request. Before strict
// date validation "banana" compared >= "2026-07-28" and dragged this request
// into the modern era, where it died on the missing envelope.
func TestMCPJunkProtocolHeaderFallsBackToLegacy(t *testing.T) {
	s := newMCPTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/orchestrator/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+mcpTestToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "banana")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("junk header status = %d, want the legacy 200 answer: %s", rec.Code, rec.Body.String())
	}
	res := mcpResult(t, rec)
	if tools, _ := res["tools"].([]any); len(tools) != 8 {
		t.Errorf("junk header answered %d tools, want the legacy 8-tool list", len(tools))
	}
}
