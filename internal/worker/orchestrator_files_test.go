package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/sandbox/nono"
)

func TestWriteOrchestratorTurnFiles(t *testing.T) {
	home := t.TempDir()
	const tok = "cot_unit-test-token-not-real"
	f, err := WriteOrchestratorTurnFiles(home, "http://communication.communication.svc:8080/", tok)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	b, err := os.ReadFile(f.TokenPath)
	if err != nil || string(b) != tok+"\n" {
		t.Fatalf("content = %q err=%v", b, err)
	}
	st, _ := os.Stat(f.TokenPath)
	if st.Mode().Perm() != 0o400 {
		t.Errorf("file mode = %v, want 0400", st.Mode().Perm())
	}
	dst, _ := os.Stat(filepath.Dir(f.TokenPath))
	if dst.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v, want 0700", dst.Mode().Perm())
	}
	if f.EgressHost != "communication.communication.svc" {
		t.Errorf("egress host = %q", f.EgressHost)
	}
	want := []string{"COMMUNICATION_ORCHESTRATOR_URL=http://communication.communication.svc:8080",
		"COMMUNICATION_ORCHESTRATOR_TOKEN_FILE=" + filepath.Join(home, ".communication", "orchestrator-token")}
	if strings.Join(f.Env, "|") != strings.Join(want, "|") {
		t.Errorf("env = %v, want %v", f.Env, want)
	}
	if strings.Contains(strings.Join(f.Env, " "), tok) {
		t.Fatal("the token is in the env")
	}

	// A second write replaces the 0400 file.
	f2, err := WriteOrchestratorTurnFiles(home, "https://serve.example", "cot_second-token-value")
	if err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if b, _ := os.ReadFile(f2.TokenPath); string(b) != "cot_second-token-value\n" {
		t.Errorf("rewrite content = %q", b)
	}
	if f2.EgressHost != "serve.example" {
		t.Errorf("https host without port = %q", f2.EgressHost)
	}

	if err := RemoveOrchestratorTurnFiles(f2); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := RemoveOrchestratorTurnFiles(f2); err != nil {
		t.Fatalf("second remove: %v", err)
	}
	if _, err := os.Stat(f2.TokenPath); !os.IsNotExist(err) {
		t.Errorf("file still exists: %v", err)
	}
}

func TestWriteOrchestratorTurnFilesRefusals(t *testing.T) {
	home := t.TempDir()
	const tok = "cot_secret-looking-value"
	for _, tc := range []struct{ name, home, url, token string }{
		{"ftp url", home, "ftp://x", tok},
		{"userinfo", home, "http://u:p@x", tok},
		{"query", home, "http://x/?a=1", tok},
		{"no host", home, "http://", tok},
		{"relative home", "rel/home", "http://x", tok},
		{"no prefix", home, "http://x", "abc_not-a-token"},
		{"newline", home, "http://x", "cot_two\nlines"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := WriteOrchestratorTurnFiles(tc.home, tc.url, tc.token)
			if err == nil {
				t.Fatal("accepted")
			}
			if strings.Contains(err.Error(), "secret-looking") || strings.Contains(err.Error(), "two") {
				t.Fatalf("the error names the token: %v", err)
			}
		})
	}
}

func TestOrchestratorPromptAndExtras(t *testing.T) {
	chat := Claim{Kind: "chat", Prompt: "hi"}
	if got := orchestratorPrompt(chat, "hi"); got != "hi" {
		t.Errorf("chat prompt changed: %q", got)
	}
	orch := Claim{Kind: "orchestrator", ProjectName: "Communication", OwnerName: "David"}
	got := orchestratorPrompt(orch, "start a session")
	if !strings.Contains(got, "communication sessions") || !strings.Contains(got, "Communication") ||
		!strings.HasSuffix(got, "start a session") {
		t.Errorf("orchestrator prompt = %q", got)
	}
	l := &TurnLoop{orch: OrchestratorConfig{URL: "http://serve:8080"}}
	env, egress, err := l.orchestratorUnitExtras(orch)
	if err != nil || len(env) != 1 || env[0] != "COMMUNICATION_ORCHESTRATOR_URL=http://serve:8080" || len(egress) != 1 || egress[0] != "serve" {
		t.Errorf("extras = %v %v %v", env, egress, err)
	}
	if env, egress, _ := l.orchestratorUnitExtras(chat); env != nil || egress != nil {
		t.Errorf("chat extras = %v %v", env, egress)
	}
	if err := l.orchestratorReady(orch); err == nil || !strings.Contains(err.Error(), "COMMUNICATION_ORCHESTRATOR_URL") {
		t.Errorf("ready without tokens: %v", err)
	}
}

func TestOrchestratorEgressHostIsSandboxValid(t *testing.T) {
	for _, raw := range []string{"http://communication.default.svc.cluster.local", "http://Serve:8080/base/", "https://communication.example.net"} {
		u, err := orchestratorURLParts(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if _, err := nono.NormalizeEgressHosts([]string{u.host}); err != nil {
			t.Errorf("%s: host %q refused by the sandbox: %v", raw, u.host, err)
		}
	}
}
