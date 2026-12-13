package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The fakes below are the evidence: every state in the State table must be
// produced by a real child process on a real pipe, not by a stub.

const okInitResponse = `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentInfo":{"name":"fake","version":"9.9.9"}}}` + "\n"

// lookPathIn returns a LookPath seam that only knows dir, so the tests cannot
// accidentally resolve the host's real claude/codex/pi.
func lookPathIn(dir string) func(string) (string, error) {
	return func(name string) (string, error) {
		p := filepath.Join(dir, name)
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
			return "", fmt.Errorf("fake LookPath: %s not in %s: %w", name, dir, exec.ErrNotFound)
		}
		return p, nil
	}
}

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write fake %s: %v", name, err)
	}
	return p
}

// fakeHarness prints a version line like a CLI does.
func fakeHarness(t *testing.T, dir, name, version string) string {
	t.Helper()
	return writeScript(t, dir, name, "echo \""+version+"\"\n")
}

// shQuote quotes a path for the fake scripts, which are all POSIX sh.
func shQuote(s string) string { return "'" + s + "'" }

func optionsFor(t *testing.T, binDir, home string) Options {
	t.Helper()
	// Blank the credential-location overrides this host may carry, so the
	// probes only ever see the fake home.
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	return Options{
		LookPath: lookPathIn(binDir),
		Home:     home,
		Extra:    []string{binDir},
		Timeout:  5 * time.Second,
	}
}

func discover(t *testing.T, opt Options) map[string]Agent {
	t.Helper()
	agents := Discover(context.Background(), opt)
	if len(agents) != 3 {
		t.Fatalf("Discover returned %d agents, want 3", len(agents))
	}
	want := []string{"claude", "codex", "pi"}
	for i, id := range want {
		if agents[i].ID != id {
			t.Fatalf("agents[%d].ID = %q, want %q (catalog order)", i, agents[i].ID, id)
		}
	}
	m := make(map[string]Agent, 3)
	for _, a := range agents {
		m[a.ID] = a
	}
	return m
}

func TestDiscoverNothingInstalled(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	got := discover(t, optionsFor(t, bin, home))

	claude := got["claude"]
	if claude.State != NotInstalled {
		t.Errorf("claude state = %q, want %q (detail %q)", claude.State, NotInstalled, claude.Detail)
	}
	if claude.Harness != "" || claude.Adapter != "" || claude.HarnessVersion != "" {
		t.Errorf("claude paths/version not empty: %+v", claude)
	}
	if !strings.Contains(claude.InstallHint, "@agentclientprotocol/claude-agent-acp") {
		t.Errorf("claude install hint = %q", claude.InstallHint)
	}
	if claude.SignInHint != "claude auth login" {
		t.Errorf("claude sign-in hint = %q", claude.SignInHint)
	}
	// Claude and pi have no conclusive local negative probe; codex does.
	if claude.SignIn != SignInUnknown {
		t.Errorf("claude sign-in = %q, want %q", claude.SignIn, SignInUnknown)
	}
	if got["codex"].SignIn != NotSignedIn {
		t.Errorf("codex sign-in = %q, want %q", got["codex"].SignIn, NotSignedIn)
	}
	if got["pi"].SignIn != SignInUnknown {
		t.Errorf("pi sign-in = %q, want %q", got["pi"].SignIn, SignInUnknown)
	}
}

func TestDiscoverACPOK(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	stdinLog := filepath.Join(t.TempDir(), "claude-adapter-stdin.log")
	fakeHarness(t, bin, "claude", "1.2.3 (Claude Code)")
	writeScript(t, bin, "claude-agent-acp", "head -n 1 > "+shQuote(stdinLog)+"\nprintf '%s' "+shQuote(okInitResponse)+"\nsleep 30\n")
	// codex: harness on PATH, adapter missing.
	fakeHarness(t, bin, "codex", "codex-cli 0.42.1")

	got := discover(t, optionsFor(t, bin, home))

	a := got["claude"]
	if a.State != ACPOK {
		t.Fatalf("claude state = %q detail=%q, want %q", a.State, a.Detail, ACPOK)
	}
	if a.HarnessVersion != "1.2.3" {
		t.Errorf("claude harness version = %q, want 1.2.3", a.HarnessVersion)
	}
	if a.ProtocolVersion != 1 {
		t.Errorf("claude protocol version = %d, want 1", a.ProtocolVersion)
	}
	if a.AgentInfo != "fake 9.9.9" {
		t.Errorf("claude agent info = %q, want \"fake 9.9.9\"", a.AgentInfo)
	}
	if !strings.HasSuffix(a.Adapter, "claude-agent-acp") {
		t.Errorf("claude adapter = %q", a.Adapter)
	}

	cx := got["codex"]
	if cx.State != Found {
		t.Errorf("codex state = %q detail=%q, want %q", cx.State, cx.Detail, Found)
	}
	if cx.HarnessVersion != "0.42.1" {
		t.Errorf("codex harness version = %q, want 0.42.1", cx.HarnessVersion)
	}
	if !strings.Contains(cx.Detail, "npm i -g @agentclientprotocol/codex-acp") {
		t.Errorf("codex detail lacks the install command: %q", cx.Detail)
	}

	pi := got["pi"]
	if pi.State != NotInstalled {
		t.Errorf("pi state = %q, want %q", pi.State, NotInstalled)
	}

	// The adapter must never have been asked for a session.
	logged, err := os.ReadFile(stdinLog)
	if err != nil {
		t.Fatalf("adapter never saw stdin: %v", err)
	}
	if !strings.Contains(string(logged), `"method":"initialize"`) {
		t.Errorf("adapter stdin did not carry initialize: %s", logged)
	}
	assertNoSessionTraffic(t, logged)
}

// assertNoSessionTraffic is the non-billing guarantee: discovery must never
// send the messages that reach a model.
func assertNoSessionTraffic(t *testing.T, logged []byte) {
	t.Helper()
	for _, banned := range []string{"session/new", "session/prompt", "session/load", "session/request"} {
		if strings.Contains(string(logged), banned) {
			t.Errorf("discovery sent %s; handshake must be the only message: %s", banned, logged)
		}
	}
	if lines := strings.Count(strings.TrimRight(string(logged), "\n"), "\n") + 1; lines > 1 {
		t.Errorf("discovery wrote %d messages, want exactly 1: %s", lines, logged)
	}
}

func TestDiscoverACPFailed(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	stdinLog := filepath.Join(t.TempDir(), "pi-adapter-stdin.log")
	fakeHarness(t, bin, "pi", "pi version 1.4.0")
	writeScript(t, bin, "pi-acp", "head -n 1 > "+shQuote(stdinLog)+"\nexit 1\n")

	got := discover(t, optionsFor(t, bin, home))

	a := got["pi"]
	if a.State != ACPFailed {
		t.Fatalf("pi state = %q detail=%q, want %q", a.State, a.Detail, ACPFailed)
	}
	if a.ProtocolVersion != 0 || a.AgentInfo != "" {
		t.Errorf("pi handshake fields should stay empty: %+v", a)
	}
	if a.Detail == "" {
		t.Error("failed probe must carry a reason")
	}
	assertNoSessionTraffic(t, mustRead(t, stdinLog))
}

func TestDiscoverACPUnknownOnTimeout(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	fakeHarness(t, bin, "codex", "codex-cli 0.42.1")
	writeScript(t, bin, "codex-acp", "sleep 10\n")

	opt := optionsFor(t, bin, home)
	opt.Timeout = 300 * time.Millisecond

	start := time.Now()
	got := discover(t, opt)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("timeout probe took %s, want ~300ms", elapsed)
	}

	a := got["codex"]
	if a.State != ACPUnknown {
		t.Fatalf("codex state = %q detail=%q, want %q", a.State, a.Detail, ACPUnknown)
	}
	if !strings.Contains(a.Detail, "not reported as broken") {
		t.Errorf("timeout detail must say it is not a failure: %q", a.Detail)
	}
	if !strings.Contains(a.Detail, "300ms") {
		t.Errorf("timeout detail should name the budget: %q", a.Detail)
	}
	// A silent adapter still does not make the harness look uninstalled.
	if a.HarnessVersion != "0.42.1" {
		t.Errorf("codex harness version = %q, want 0.42.1", a.HarnessVersion)
	}
}

func TestDiscoverACPUnknownWhenParentContextDone(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	fakeHarness(t, bin, "claude", "1.2.3")
	writeScript(t, bin, "claude-agent-acp", "sleep 10\n")

	fakeHarness(t, bin, "claude", "1.2.3")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, a := range Discover(ctx, optionsFor(t, bin, home)) {
		// A cancelled run looked at nothing, so it may not claim the agent is
		// missing either: unknown, and nothing spent.
		if a.State != ACPUnknown {
			t.Errorf("%s: cancelled state = %q detail=%q, want %q", a.ID, a.State, a.Detail, ACPUnknown)
		}
		if a.SignIn != SignInUnknown {
			t.Errorf("%s: cancelled sign-in = %q, want %q", a.ID, a.SignIn, SignInUnknown)
		}
	}
}

func TestDiscoverFindsBinaryInKnownLocation(t *testing.T) {
	home := t.TempDir()
	local := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeHarness(t, local, "claude", "1.2.3")
	opt := optionsFor(t, t.TempDir(), home) // empty bin dir + failing-enough PATH
	// Nothing on the fake PATH: only the fixed known-location scan can find it.
	opt.LookPath = func(string) (string, error) { return "", exec.ErrNotFound }

	a := discover(t, opt)["claude"]
	if a.State != Found {
		t.Fatalf("claude state = %q detail=%q, want %q", a.State, a.Detail, Found)
	}
	if a.Harness != filepath.Join(local, "claude") {
		t.Errorf("claude harness = %q, want the ~/.local/bin path", a.Harness)
	}
}

func TestDiscoverVersionProbeTimesOut(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	writeScript(t, bin, "claude", "sleep 10\n")
	writeScript(t, bin, "claude-agent-acp", "head -n 1 >/dev/null\nprintf '%s' "+shQuote(okInitResponse)+"\nsleep 30\n")

	opt := optionsFor(t, bin, home)
	opt.Timeout = 600 * time.Millisecond // version budget: 300ms

	a := discover(t, opt)["claude"]
	if a.HarnessVersion != "" {
		t.Errorf("silent --version must yield no version, got %q", a.HarnessVersion)
	}
	if a.State != ACPOK {
		t.Errorf("claude state = %q, want %q (the version probe is orthogonal)", a.State, ACPOK)
	}
}

func TestSignInProbeReadsOnlyPresence(t *testing.T) {
	bin := t.TempDir()
	home := t.TempDir()
	fakeHarness(t, bin, "claude", "1.2.3")
	fakeHarness(t, bin, "codex", "0.42.1")
	fakeHarness(t, bin, "pi", "1.4.0")

	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), []byte(`{"secret":"not-read"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".pi", "agent", "models.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// claude: no .credentials.json, but .claude.json carries the account key.
	if err := os.WriteFile(filepath.Join(home, ".claude.json"),
		[]byte(`{"installMethod":"x","oauthAccount":{"secret":"not-read"},"numStartups":9}`), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, a := range discover(t, optionsFor(t, bin, home)) {
		if a.SignIn != SignedIn {
			t.Errorf("%s sign-in = %q, want %q", a.ID, a.SignIn, SignedIn)
		}
		if strings.Contains(a.Detail, "not-read") {
			t.Errorf("%s detail leaked file contents: %q", a.ID, a.Detail)
		}
	}

	// A .claude.json without the key stays unknown, not signed in.
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"oauthAccount":null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"installMethod":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if a := discover(t, optionsFor(t, bin, home))["claude"]; a.SignIn != SignInUnknown {
		t.Errorf("claude sign-in without oauthAccount = %q, want %q", a.SignIn, SignInUnknown)
	}
}

func TestSignInProbeHonoursCredentialDirOverrides(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	fakeHarness(t, bin, "codex", "0.42.1")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	opt := optionsFor(t, bin, home)
	t.Setenv("CODEX_HOME", dir) // applied after optionsFor, which clears it
	if a := discover(t, opt)["codex"]; a.SignIn != SignedIn {
		t.Errorf("codex sign-in with $CODEX_HOME/auth.json = %q, want %q", a.SignIn, SignedIn)
	}
}

// TestProbeChildEnvironmentIsMinimal is the credential-leak guarantee: the
// adapter is spawned with PATH and HOME and nothing else, even though the
// parent test process carries an API key.
func TestProbeChildEnvironmentIsMinimal(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	t.Setenv("OPENAI_API_KEY", "test-key-must-not-travel")
	t.Setenv("COMMUNICATION_DATABASE_URL", "postgres://must-not-travel")

	envLog := filepath.Join(t.TempDir(), "child-env.txt")
	fakeHarness(t, bin, "claude", "1.2.3")
	writeScript(t, bin, "claude-agent-acp", "env > "+shQuote(envLog)+"\nprintf '%s' "+shQuote(okInitResponse)+"\nsleep 30\n")

	// The parent really does hold the secrets, or this test proves nothing.
	if !strings.Contains(strings.Join(os.Environ(), "\n"), "OPENAI_API_KEY=test-key-must-not-travel") {
		t.Fatal("test environment did not carry the canary variable")
	}

	if a := discover(t, optionsFor(t, bin, home))["claude"]; a.State != ACPOK {
		t.Fatalf("claude state = %q detail=%q, want %q", a.State, a.Detail, ACPOK)
	}

	// The contract is on the environment we hand the child: exactly PATH and
	// HOME. /bin/sh adds its own bookkeeping (PWD/OLDPWD/SHLVL/_) after exec,
	// so the dump is checked for those and for the canaries, nothing else.
	opt := optionsFor(t, bin, home)
	if names := envNamesFrom(opt.normalize().Env); strings.Join(names, ",") != "PATH,HOME" {
		t.Errorf("default probe env is %q, want exactly PATH,HOME", strings.Join(names, ","))
	}
	names := envNames(t, mustRead(t, envLog))
	if len(names) == 0 {
		t.Fatal("child dumped no environment")
	}
	shellOwn := map[string]bool{"PATH": true, "HOME": true, "PWD": true, "OLDPWD": true, "SHLVL": true, "_": true}
	for _, n := range names {
		if !shellOwn[n] {
			t.Errorf("probe child environment carried %s; discovery sends only PATH and HOME", n)
		}
	}
	raw := string(mustRead(t, envLog))
	for _, banned := range []string{"test-key-must-not-travel", "must-not-travel", "DATABASE_URL"} {
		if strings.Contains(raw, banned) {
			t.Errorf("probe child environment leaked %q", banned)
		}
	}
}

// TestProbeCwdIsThrowaway checks that the adapter runs outside the caller's
// tree and that the directory is gone afterwards.
func TestProbeCwdIsThrowaway(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	cwdLog := filepath.Join(t.TempDir(), "child-cwd.txt")
	fakeHarness(t, bin, "pi", "1.4.0")
	writeScript(t, bin, "pi-acp", "pwd > "+shQuote(cwdLog)+"\nprintf '%s' "+shQuote(okInitResponse)+"\nsleep 30\n")

	if a := discover(t, optionsFor(t, bin, home))["pi"]; a.State != ACPOK {
		t.Fatalf("pi state = %q detail=%q, want %q", a.State, a.Detail, ACPOK)
	}
	cwd := strings.TrimSpace(string(mustRead(t, cwdLog)))
	if cwd == "" || cwd == t.TempDir() || cwd == home {
		t.Fatalf("adapter ran in %q, want a throwaway directory", cwd)
	}
	if !strings.HasPrefix(cwd, filepath.Clean(os.TempDir())) {
		t.Errorf("adapter cwd %q is not under the temp dir", cwd)
	}
	if _, err := os.Stat(cwd); !os.IsNotExist(err) {
		t.Errorf("throwaway cwd %q survived the probe (stat: %v)", cwd, err)
	}
}

// TestVersionProbeCwdIsThrowaway is the same rule checked on the `--version`
// child: a CLI shim that writes to its cwd must not be able to write into the
// user's home or into the process's own working directory.
func TestVersionProbeCwdIsThrowaway(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	cwdLog := filepath.Join(t.TempDir(), "version-cwd.txt")
	// The fake writes a marker into its cwd, records where that cwd was, and
	// then prints its version like a CLI does.
	writeScript(t, bin, "claude", ": > touched\npwd > "+shQuote(cwdLog)+"\necho 1.2.3\n")

	processCwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	// No adapter on PATH, so State is Found and the version run stands alone.
	a := discover(t, optionsFor(t, bin, home))["claude"]
	if a.HarnessVersion != "1.2.3" {
		t.Fatalf("claude harness version = %q, want 1.2.3 (detail %q)", a.HarnessVersion, a.Detail)
	}

	for _, dir := range []string{home, processCwd} {
		if _, err := os.Stat(filepath.Join(dir, "touched")); !os.IsNotExist(err) {
			t.Errorf("--version wrote into %q (stat: %v); the version probe must run in a throwaway cwd", dir, err)
		}
	}

	cwd := strings.TrimSpace(string(mustRead(t, cwdLog)))
	if cwd == "" || cwd == home || cwd == processCwd {
		t.Fatalf("--version ran in %q, want a throwaway directory", cwd)
	}
	if !strings.HasPrefix(cwd, filepath.Clean(os.TempDir())) {
		t.Errorf("--version cwd %q is not under the temp dir", cwd)
	}
	if _, err := os.Stat(cwd); !os.IsNotExist(err) {
		t.Errorf("throwaway cwd %q survived the version probe (stat: %v)", cwd, err)
	}
}

// TestHandshakeRecordsRPCError covers the honest middle case: the adapter is
// there and answering, and it says no. That is a failed handshake, not a
// missing agent.
func TestHandshakeRecordsRPCError(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	fakeHarness(t, bin, "claude", "1.2.3")
	// A real adapter frames each message with a newline; a fake that skips it
	// would be testing the reader's patience instead of the verdict.
	errResponse := `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"method not found"}}` + "\n"
	writeScript(t, bin, "claude-agent-acp", "printf '%s' "+shQuote(errResponse)+"sleep 30\n")

	a := discover(t, optionsFor(t, bin, home))["claude"]
	if a.State != ACPFailed {
		t.Fatalf("claude state = %q detail=%q, want %q", a.State, a.Detail, ACPFailed)
	}
	if !strings.Contains(a.Detail, "-32601") {
		t.Errorf("detail should carry the JSON-RPC code: %q", a.Detail)
	}
	if a.ProtocolVersion != 0 || a.AgentInfo != "" {
		t.Errorf("an error reply must not fill in handshake fields: %+v", a)
	}
}

func TestHandshakeIgnoresOtherMessages(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	fakeHarness(t, bin, "claude", "1.2.3")
	body := "echo 'banner text that is not json'\n" +
		"echo '" + `{"jsonrpc":"2.0","method":"session/update","params":{}}` + "'\n" +
		"echo '" + `{"jsonrpc":"2.0","id":7,"result":{}}` + "'\n" +
		"printf '%s' " + shQuote(okInitResponse) + "\nsleep 30\n"
	writeScript(t, bin, "claude-agent-acp", body)

	a := discover(t, optionsFor(t, bin, home))["claude"]
	if a.State != ACPOK || a.AgentInfo != "fake 9.9.9" {
		t.Fatalf("claude = %+v, want acp_ok with the id-1 response parsed", a)
	}
}

func TestAdapterFoundWithoutHarnessStillProbed(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	writeScript(t, bin, "claude-agent-acp", "printf '%s' "+shQuote(okInitResponse)+"\nsleep 30\n")

	a := discover(t, optionsFor(t, bin, home))["claude"]
	if a.State != ACPOK {
		t.Fatalf("claude state = %q detail=%q, want %q", a.State, a.Detail, ACPOK)
	}
	if a.Harness != "" || a.HarnessVersion != "" {
		t.Errorf("absent harness must stay empty: %+v", a)
	}
}

// TestTeardownKillsTheWholeProcessGroup is the leak check: the fake adapter
// answers the handshake and then backgrounds a `sleep 30` — the shape a real
// npm shim has, with the actual server sitting next to its wrapper — and
// records both pids. After Discover returns, neither may still exist.
func TestTeardownKillsTheWholeProcessGroup(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	shPID := filepath.Join(t.TempDir(), "adapter.pid")
	sleepPID := filepath.Join(t.TempDir(), "child.pid")
	fakeHarness(t, bin, "claude", "1.2.3")
	writeScript(t, bin, "claude-agent-acp",
		"echo $$ > "+shQuote(shPID)+"\n"+
			"sleep 30 & echo $! > "+shQuote(sleepPID)+"\n"+
			"printf '%s' "+shQuote(okInitResponse)+"\n"+
			"wait\n")

	if a := discover(t, optionsFor(t, bin, home))["claude"]; a.State != ACPOK {
		t.Fatalf("claude state = %q, want %q", a.State, ACPOK)
	}

	for _, f := range []string{shPID, sleepPID} {
		pid := readPID(t, f)
		deadline := time.Now().Add(5 * time.Second)
		for syscall.Kill(pid, 0) == nil {
			if time.Now().After(deadline) {
				t.Fatalf("pid %d recorded in %s survived discovery: the process group was not killed", pid, f)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	raw := strings.TrimSpace(string(mustRead(t, path)))
	pid, err := strconv.Atoi(raw)
	if err != nil {
		t.Fatalf("%s holds no pid (%q): the adapter never started", path, raw)
	}
	return pid
}

func TestFirstVersion(t *testing.T) {
	cases := map[string]string{
		"1.2.3":                    "1.2.3",
		"codex-cli 0.42.1":         "0.42.1",
		"pi version 1.4.0\n":       "1.4.0",
		"2.0.0-beta.1":             "2.0.0-beta.1",
		"v11.0.0":                  "11.0.0",
		"no digits here":           "",
		"":                         "",
		"claude 9.9\n":             "9.9",
		"1.2.3 (Claude Code for!)": "1.2.3",
	}
	for in, want := range cases {
		if got := firstVersion(in); got != want {
			t.Errorf("firstVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHasJSONKeyPresenceOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.json")
	if err := os.WriteFile(path, []byte(`{"a":{"deep":{"secret":"hunter2"}},"b":[1,2],"oauthAccount":{"token":"hunter2"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !hasJSONKey(path, "oauthAccount") {
		t.Error("hasJSONKey missed a present key")
	}
	if hasJSONKey(path, "nope") {
		t.Error("hasJSONKey invented a key")
	}
	if hasJSONKey(filepath.Join(dir, "missing.json"), "oauthAccount") {
		t.Error("hasJSONKey matched a missing file")
	}
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if hasJSONKey(path, "oauthAccount") {
		t.Error("hasJSONKey matched an unparseable file")
	}
}

func TestInitResponseIDForms(t *testing.T) {
	for _, raw := range []string{`{"id":1,"result":{}}`, `{"id":"1","result":{}}`} {
		var r initResponse
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			t.Fatal(err)
		}
		if !r.isResponseTo(1) {
			t.Errorf("%s must answer request 1", raw)
		}
	}
	var r initResponse
	if err := json.Unmarshal([]byte(`{"id":2,"result":{}}`), &r); err != nil {
		t.Fatal(err)
	}
	if r.isResponseTo(1) {
		t.Error("id 2 must not answer request 1")
	}
}

func TestDefaultEnvIsBuiltFromScratch(t *testing.T) {
	t.Setenv("PATH", "/usr/bin")
	opt := Options{Home: "/home/tester", Extra: []string{"/opt/extra/bin"}}.normalize()
	got := strings.Join(opt.Env, "\n")
	if strings.Contains(got, "OPENAI") || strings.Contains(got, "DATABASE") {
		t.Errorf("default env is not minimal: %s", got)
	}
	if !strings.Contains(got, "HOME=/home/tester") {
		t.Errorf("default env lost HOME: %s", got)
	}
	if !strings.HasPrefix(got, "PATH=/usr/bin:") || !strings.Contains(got, ":/opt/extra/bin:") {
		t.Errorf("default env PATH wrong: %s", got)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return raw
}

func envNames(t *testing.T, dump []byte) []string {
	t.Helper()
	return envNamesFrom(strings.Split(string(dump), "\n"))
}

// envNamesFrom takes "NAME=value" entries and returns the names.
func envNamesFrom(entries []string) []string {
	var names []string
	for _, line := range entries {
		if i := strings.Index(line, "="); i > 0 {
			names = append(names, line[:i])
		}
	}
	return names
}
