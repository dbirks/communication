package api

import (
	"encoding/json"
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
