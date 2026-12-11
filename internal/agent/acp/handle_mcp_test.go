package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/dbirks/communication/internal/domain"
)

// mcpFakeAgent is a fakeAgent that can advertise (or withhold) the
// mcpCapabilities.http flag and record the full session/load request, so the
// MCP handshake can be proven against a real agent-side connection.
type mcpFakeAgent struct {
	*fakeAgent
	httpMCP   bool
	loadReq   acp.LoadSessionRequest
	loadCalls int
}

func (f *mcpFakeAgent) Initialize(ctx context.Context, p acp.InitializeRequest) (acp.InitializeResponse, error) {
	resp, err := f.fakeAgent.Initialize(ctx, p)
	if err != nil {
		return resp, err
	}
	resp.AgentCapabilities.McpCapabilities.Http = f.httpMCP
	return resp, nil
}

func (f *mcpFakeAgent) LoadSession(ctx context.Context, p acp.LoadSessionRequest) (acp.LoadSessionResponse, error) {
	f.loadCalls++
	f.loadReq = p
	return f.fakeAgent.LoadSession(ctx, p)
}

// startMCPInProcess mirrors startInProcessOpts for the mcpFakeAgent and
// captures the handle's log output.
func startMCPInProcess(t *testing.T, fake *mcpFakeAgent, policy PermissionPolicy, opts StartOptions) (*handle, *bytes.Buffer, error) {
	t.Helper()
	clientToAgentR, clientToAgentW := io.Pipe()
	agentToClientR, agentToClientW := io.Pipe()

	logs := &bytes.Buffer{}
	h := &handle{policy: policy, stderr: newRingBuffer(maxStderrBytes)}
	h.logger = slog.New(slog.NewTextHandler(logs, nil))
	h.conn = acp.NewClientSideConnection(h, clientToAgentW, agentToClientR)
	h.initLive()

	asc := acp.NewAgentSideConnection(fake, agentToClientW, clientToAgentR)
	fake.fakeAgent.bind(asc, agentToClientW)

	t.Cleanup(func() { _ = h.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := h.handshake(ctx, domain.AgentLaunchSpec{WorkDir: t.TempDir(), LauncherID: "claude"}, opts)
	return h, logs, err
}

// ---------------------------------------------------------------------------
// Pure helper
// ---------------------------------------------------------------------------

func TestSessionMCPServersHTTPCap(t *testing.T) {
	caps := acp.AgentCapabilities{}
	caps.McpCapabilities.Http = true
	got, ok := sessionMCPServers(caps, []HTTPMCPServer{
		{
			Name: "comm",
			URL:  "https://api.example.com/mcp",
			Headers: map[string]string{
				"Zeta":          "z",
				"Authorization": "bearer-secret",
				"Alpha":         "a",
			},
		},
	})
	if !ok {
		t.Fatal("ok = false, want true when the agent advertises http MCP")
	}
	if len(got) != 1 {
		t.Fatalf("len = %d, want 1", len(got))
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(raw)
	for _, want := range []string{
		`"type":"http"`,
		`"name":"comm"`,
		`"url":"https://api.example.com/mcp"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("marshalled server missing %s in %s", want, s)
		}
	}
	// Headers are [{name,value}] pairs sorted by name for determinism.
	if !strings.Contains(s, `{"name":"Alpha","value":"a"},{"name":"Authorization","value":"bearer-secret"},{"name":"Zeta","value":"z"}`) {
		t.Errorf("headers not sorted [{name,value}] pairs in %s", s)
	}
}

func TestSessionMCPServersNoCap(t *testing.T) {
	caps := acp.AgentCapabilities{} // McpCapabilities.Http is false
	got, ok := sessionMCPServers(caps, []HTTPMCPServer{{Name: "comm", URL: "https://api.example.com/mcp"}})
	if ok {
		t.Error("ok = true, want false when the agent lacks http MCP capability")
	}
	if got == nil {
		t.Fatal("slice = nil, want empty non-nil")
	}
	if len(got) != 0 {
		t.Errorf("len = %d, want 0", len(got))
	}
}

func TestSessionMCPServersNilInput(t *testing.T) {
	caps := acp.AgentCapabilities{}
	caps.McpCapabilities.Http = true
	got, ok := sessionMCPServers(caps, nil)
	if !ok {
		t.Error("ok = false, want true when the agent advertises http MCP")
	}
	if got == nil {
		t.Fatal("slice = nil, want empty non-nil")
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != "[]" {
		t.Errorf("marshalled = %s, want []", raw)
	}
}

// ---------------------------------------------------------------------------
// Handshake over the in-process fake agent
// ---------------------------------------------------------------------------

func TestHandshakeSendsMCPWhenAgentSupportsHTTP(t *testing.T) {
	fake := &mcpFakeAgent{fakeAgent: newFakeAgent(), httpMCP: true}
	servers := []HTTPMCPServer{
		{Name: "comm", URL: "https://api.example.com/mcp", Headers: map[string]string{"Authorization": "bearer-secret"}},
	}
	h, _, err := startMCPInProcess(t, fake, PermissionDeny, StartOptions{MCPServers: servers})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if !h.MCPDelivered() {
		t.Error("MCPDelivered = false, want true")
	}
	fake.mu.Lock()
	lastNew := fake.lastNew
	fake.mu.Unlock()
	if len(lastNew.McpServers) != 1 {
		t.Fatalf("session/new McpServers = %d, want 1", len(lastNew.McpServers))
	}
	httpSrv := lastNew.McpServers[0].Http
	if httpSrv == nil {
		t.Fatalf("session/new McpServers[0] has no http variant: %+v", lastNew.McpServers[0])
	}
	if httpSrv.Name != "comm" || httpSrv.Url != "https://api.example.com/mcp" {
		t.Errorf("http server = name %q url %q, want comm / https://api.example.com/mcp", httpSrv.Name, httpSrv.Url)
	}
	if len(httpSrv.Headers) != 1 || httpSrv.Headers[0].Name != "Authorization" || httpSrv.Headers[0].Value != "bearer-secret" {
		t.Errorf("headers = %+v, want the Authorization pair", httpSrv.Headers)
	}
}

func TestHandshakeDropsMCPWithoutCap(t *testing.T) {
	fake := &mcpFakeAgent{fakeAgent: newFakeAgent(), httpMCP: false}
	servers := []HTTPMCPServer{
		{Name: "comm", URL: "https://api.example.com/mcp", Headers: map[string]string{"Authorization": "bearer-secret"}},
	}
	h, logs, err := startMCPInProcess(t, fake, PermissionDeny, StartOptions{MCPServers: servers})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if h.MCPDelivered() {
		t.Error("MCPDelivered = true, want false when the agent lacks the capability")
	}
	fake.mu.Lock()
	lastNew := fake.lastNew
	fake.mu.Unlock()
	raw, err := json.Marshal(lastNew.McpServers)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != "[]" {
		t.Errorf("session/new McpServers = %s, want []", raw)
	}
	// The log names the servers but never their URLs or header values.
	text := logs.String()
	if !strings.Contains(text, "acp: agent does not accept http MCP servers") {
		t.Errorf("log missing the drop notice: %s", text)
	}
	if !strings.Contains(text, "comm") {
		t.Errorf("log does not name the dropped server: %s", text)
	}
	if strings.Contains(text, "api.example.com") || strings.Contains(text, "bearer-secret") {
		t.Errorf("log leaked URL or header value: %s", text)
	}
}

func TestHandshakeLoadCarriesMCP(t *testing.T) {
	fake := &mcpFakeAgent{fakeAgent: newFakeAgent(), httpMCP: true}
	servers := []HTTPMCPServer{{Name: "comm", URL: "https://api.example.com/mcp"}}
	h, _, err := startMCPInProcess(t, fake, PermissionDeny, StartOptions{
		LoadSessionID: "prev-session",
		MCPServers:    servers,
	})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if h.SessionID() != "prev-session" {
		t.Fatalf("SessionID = %q, want prev-session (resumed)", h.SessionID())
	}
	if fake.loadCalls != 1 {
		t.Fatalf("session/load calls = %d, want 1", fake.loadCalls)
	}
	if len(fake.loadReq.McpServers) != 1 || fake.loadReq.McpServers[0].Http == nil ||
		fake.loadReq.McpServers[0].Http.Url != "https://api.example.com/mcp" {
		t.Errorf("session/load McpServers = %+v, want the http server", fake.loadReq.McpServers)
	}
	if !h.MCPDelivered() {
		t.Error("MCPDelivered = false, want true on the load path")
	}
}

func TestHandshakeNoServersNoLog(t *testing.T) {
	fake := &mcpFakeAgent{fakeAgent: newFakeAgent(), httpMCP: false}
	h, logs, err := startMCPInProcess(t, fake, PermissionDeny, StartOptions{})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if h.MCPDelivered() {
		t.Error("MCPDelivered = true, want false when no servers were requested")
	}
	if strings.Contains(logs.String(), "does not accept http MCP servers") {
		t.Errorf("drop notice logged with no servers requested: %s", logs.String())
	}
}
