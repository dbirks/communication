package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/environment"
)

// writeFakeTool places an executable shell script named name in binDir.
func writeFakeTool(t *testing.T, binDir, name, script string) {
	t.Helper()
	path := filepath.Join(binDir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatalf("write fake %s: %v", name, err)
	}
}

// runEnvPrepareCLI runs the subcommand the way main does and returns the
// parsed Result plus the exit code, stdout and stderr text.
func runEnvPrepareCLI(t *testing.T, args ...string) (environment.Result, int, string, string) {
	t.Helper()
	var out, errOut strings.Builder
	code := runEnvPrepare(args, &out, &errOut)
	var res environment.Result
	if out.Len() > 0 {
		lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
		if len(lines) != 1 {
			t.Fatalf("stdout must be exactly one line, got %q", out.String())
		}
		if err := json.Unmarshal([]byte(lines[0]), &res); err != nil {
			t.Fatalf("stdout is not the Result JSON: %v (%q)", err, out.String())
		}
	}
	return res, code, out.String(), errOut.String()
}

// TestEnvPrepareMiseRepo covers the mise kind end to end with a fake mise:
// the result JSON is right, the tool sees its fixed safe-mode settings, and
// the scrubbed environment carries neither the planted GITHUB_TOKEN nor the
// harness's COMMUNICATION_DATABASE_URL.
func TestEnvPrepareMiseRepo(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	dataDir := filepath.Join(base, "mise-data")
	binDir := filepath.Join(base, "bin")
	for _, d := range []string{repo, dataDir, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "mise.toml"), []byte("[tools]\ngo = \"1.24\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	envFile := filepath.Join(base, "mise-env.txt")
	goBin := filepath.Join(dataDir, "installs", "go", "1.24", "bin")
	nodeBin := filepath.Join(dataDir, "installs", "node", "22", "bin")
	writeFakeTool(t, binDir, "mise", fmt.Sprintf(`
env | sort > %q
case "$1" in
  install)
    echo "mise: installed go 1.24.4"
    ;;
  env)
    printf '%%s' '{"PATH":"%s:%s:/usr/bin:/bin","GOBIN":"/home/agent/go/bin","GITHUB_TOKEN":"parsed-but-must-be-dropped"}'
    ;;
  ls)
    printf '%%s' '[{"tool_version":"go","version":"1.24.4"},{"tool_version":"node","version":"22.3.0"}]'
    ;;
esac
`, envFile, goBin, nodeBin))

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH")+string(os.PathListSeparator)+"/usr/bin:/bin")
	t.Setenv("MISE_DATA_DIR", dataDir)
	// The writable caches are read from these too; a run inside a chat pod
	// (where the image sets them) must not leak its own into the expectation.
	t.Setenv("MISE_CACHE_DIR", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("GITHUB_TOKEN", "planted-secret-must-not-reach-the-tool")
	t.Setenv("COMMUNICATION_DATABASE_URL", "postgres://ci:secret@127.0.0.1:55432/ci")

	res, code, _, errOut := runEnvPrepareCLI(t, "--repo", repo)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, errOut)
	}
	if res.Kind != environment.KindMise || res.File != "mise.toml" {
		t.Errorf("kind/file = %q %q, want mise mise.toml", res.Kind, res.File)
	}
	if res.Cached {
		t.Error("cached must be false")
	}
	if got := res.Versions["go"]; got != "1.24.4" {
		t.Errorf("versions[go] = %q, want 1.24.4", got)
	}
	if got := res.Versions["node"]; got != "22.3.0" {
		t.Errorf("versions[node] = %q, want 22.3.0", got)
	}
	// The two toolchain bins are prepended; anything else kept comes from
	// the process's own base PATH.
	if len(res.PathEntries) < 2 || res.PathEntries[0] != goBin || res.PathEntries[1] != nodeBin {
		t.Errorf("path_entries = %v, want it to start with %s and %s", res.PathEntries, goBin, nodeBin)
	}
	baseSet := map[string]bool{}
	for _, e := range strings.Split(os.Getenv("PATH"), ":") {
		baseSet[e] = true
	}
	for _, e := range res.PathEntries[2:] {
		if !baseSet[e] {
			t.Errorf("path_entries keeps non-base entry %q", e)
		}
	}
	// The mise data dir is a toolchain root: the go install dir becomes a
	// read-only grant.
	wantRO := filepath.Join(dataDir, "installs", "go", "1.24")
	found := false
	for _, d := range res.ReadOnlyDirs {
		if d == wantRO {
			found = true
		}
	}
	if !found {
		t.Errorf("read_only_dirs = %v, want it to contain %s", res.ReadOnlyDirs, wantRO)
	}
	if len(res.WritableCaches) != 1 || res.WritableCaches[0] != dataDir {
		t.Errorf("writable_caches = %v, want [%s]", res.WritableCaches, dataDir)
	}
	if len(res.EgressHosts) == 0 || res.EgressHosts[0] != "github.com" {
		t.Errorf("egress_hosts = %v, want the mise list starting with github.com", res.EgressHosts)
	}
	if _, ok := res.Env["GOBIN"]; !ok {
		t.Errorf("env = %v, want GOBIN kept", res.Env)
	}
	if _, ok := res.Env["GITHUB_TOKEN"]; ok {
		t.Errorf("env carries a credential-looking name: %v", res.Env)
	}

	// The fake recorded its full environment: fixed safe settings present,
	// planted secrets absent.
	recorded, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("fake mise recorded no env: %v", err)
	}
	envText := string(recorded)
	for _, want := range []string{
		"MISE_SAFE=1", "MISE_PARANOID=1", "MISE_YES=1",
		"MISE_TRUSTED_CONFIG_PATHS=" + repo,
		"MISE_DATA_DIR=" + dataDir,
	} {
		if !strings.Contains(envText, want) {
			t.Errorf("fake mise env missing %q:\n%s", want, envText)
		}
	}
	for _, forbidden := range []string{"GITHUB_TOKEN", "COMMUNICATION_DATABASE_URL", "planted-secret"} {
		if strings.Contains(envText, forbidden) {
			t.Errorf("fake mise env leaked %q:\n%s", forbidden, envText)
		}
	}
}

// TestEnvPrepareFlakeRepo covers the nix kind: canned print-dev-env JSON
// yields PATH entries, /nix/store read-only grant and store-dir versions.
func TestEnvPrepareFlakeRepo(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	binDir := filepath.Join(base, "bin")
	for _, d := range []string{repo, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "flake.nix"), []byte("{ devShells.default = ... }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	writeFakeTool(t, binDir, "nix", `
case "$1" in
  print-dev-env)
    printf '%s' '{"variables":{"PATH":{"type":"exported","value":"/nix/store/abc123-go-1.22.5/bin:/nix/store/def456-nodejs-22.3.0/bin:/usr/bin:/bin"},"IN_NIX_SHELL":{"type":"exported","value":"1"},"ignored":{"type":"var","value":"not-exported"}}}'
    ;;
  *)
    echo "nix: unexpected args: $@" >&2
    exit 2
    ;;
esac
`)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH")+string(os.PathListSeparator)+"/usr/bin:/bin")

	res, code, _, errOut := runEnvPrepareCLI(t, "--repo", repo)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, errOut)
	}
	if res.Kind != environment.KindFlake || res.File != "flake.nix" {
		t.Errorf("kind/file = %q %q, want flake flake.nix", res.Kind, res.File)
	}
	if res.Versions["go"] != "1.22.5" || res.Versions["nodejs"] != "22.3.0" {
		t.Errorf("versions = %v, want go 1.22.5 and nodejs 22.3.0", res.Versions)
	}
	wantPath := "/nix/store/abc123-go-1.22.5/bin,/nix/store/def456-nodejs-22.3.0/bin"
	if got := strings.Join(res.PathEntries, ","); got != wantPath {
		t.Errorf("path_entries = %q, want %q", got, wantPath)
	}
	found := false
	for _, d := range res.ReadOnlyDirs {
		if d == "/nix/store" {
			found = true
		}
	}
	if !found {
		t.Errorf("read_only_dirs = %v, want /nix/store", res.ReadOnlyDirs)
	}
	if _, ok := res.Env["IN_NIX_SHELL"]; ok {
		t.Errorf("env carries a denylisted name: %v", res.Env)
	}
	if len(res.EgressHosts) == 0 || res.EgressHosts[0] != "cache.nixos.org" {
		t.Errorf("egress_hosts = %v, want the nix list", res.EgressHosts)
	}
}

// TestEnvPrepareDevboxRepo covers the devbox kind: install then shellenv.
func TestEnvPrepareDevboxRepo(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	binDir := filepath.Join(base, "bin")
	for _, d := range []string{repo, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "devbox.json"), []byte(`{"packages": []}`), 0o644); err != nil {
		t.Fatal(err)
	}

	writeFakeTool(t, binDir, "devbox", `
case "$1" in
  install)
    echo "devbox: packages installed"
    ;;
  shellenv)
    printf 'export PATH="/tmp/devbox-go/bin:/usr/bin:/bin"\nexport GREETING="hello \\"world\\""\nhash -r\n'
    ;;
  *)
    echo "devbox: unexpected args: $@" >&2
    exit 2
    ;;
esac
`)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH")+string(os.PathListSeparator)+"/usr/bin:/bin")

	res, code, _, errOut := runEnvPrepareCLI(t, "--repo", repo)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, errOut)
	}
	if res.Kind != environment.KindDevbox || res.File != "devbox.json" {
		t.Errorf("kind/file = %q %q, want devbox devbox.json", res.Kind, res.File)
	}
	if len(res.PathEntries) != 1 || res.PathEntries[0] != "/tmp/devbox-go/bin" {
		t.Errorf("path_entries = %v, want [/tmp/devbox-go/bin]", res.PathEntries)
	}
	if want := "hello \"world\""; res.Env["GREETING"] != want {
		t.Errorf("env[GREETING] = %q, want %q", res.Env["GREETING"], want)
	}
}

// TestEnvPrepareDevenvRepo covers the devenv kind: NUL-separated env from
// `devenv shell -- env -0`.
func TestEnvPrepareDevenvRepo(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	binDir := filepath.Join(base, "bin")
	for _, d := range []string{repo, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "devenv.nix"), []byte("{ pkgs, ... }:\n{\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	writeFakeTool(t, binDir, "devenv", `
printf 'PATH=/opt/devenv-tools/bin:/usr/bin:/bin\000LC_ALL=C.UTF-8\000'
`)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH")+string(os.PathListSeparator)+"/usr/bin:/bin")

	res, code, _, errOut := runEnvPrepareCLI(t, "--repo", repo)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, errOut)
	}
	if res.Kind != environment.KindDevenv || res.File != "devenv.nix" {
		t.Errorf("kind/file = %q %q, want devenv devenv.nix", res.Kind, res.File)
	}
	if len(res.PathEntries) != 1 || res.PathEntries[0] != "/opt/devenv-tools/bin" {
		t.Errorf("path_entries = %v, want [/opt/devenv-tools/bin]", res.PathEntries)
	}
	if res.Env["LC_ALL"] != "C.UTF-8" {
		t.Errorf("env[LC_ALL] = %q, want C.UTF-8", res.Env["LC_ALL"])
	}
}

// TestEnvPrepareNone checks that a repository with no declaration (and the
// "none" override) prints the none result and exits 0 without running a tool.
func TestEnvPrepareNone(t *testing.T) {
	repo := t.TempDir()

	res, code, out, errOut := runEnvPrepareCLI(t, "--repo", repo)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, errOut)
	}
	if res.Kind != environment.KindNone || res.File != "" {
		t.Errorf("kind/file = %q %q, want none \"\"", res.Kind, res.File)
	}
	if !strings.Contains(out, `"kind":"none"`) {
		t.Errorf("stdout = %q, want a \"kind\":\"none\" line", out)
	}
	if errOut != "" {
		t.Errorf("stderr = %q, want empty", errOut)
	}
}

// TestEnvPrepareToolFailure checks that a tool exiting non-zero fails the
// preparation with exit 1, NO stdout, and the error naming kind, file and
// the tool's stderr lines prefixed "env: ".
func TestEnvPrepareToolFailure(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	binDir := filepath.Join(base, "bin")
	for _, d := range []string{repo, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "mise.toml"), []byte("[tools]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	writeFakeTool(t, binDir, "mise", `
echo "mise: install blew up" >&2
exit 3
`)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH")+string(os.PathListSeparator)+"/usr/bin:/bin")

	res, code, out, errOut := runEnvPrepareCLI(t, "--repo", repo)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if out != "" {
		t.Errorf("a failed preparation wrote stdout: %q", out)
	}
	if !strings.Contains(errOut, "env: mise: install blew up") {
		t.Errorf("stderr missing the prefixed tool line: %q", errOut)
	}
	if !strings.Contains(errOut, "env-prepare: mise mise.toml:") {
		t.Errorf("stderr missing the final error line: %q", errOut)
	}
	_ = res
}

// TestEnvPrepareMissingTool checks the image-without-the-tool message.
func TestEnvPrepareMissingTool(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "devbox.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// An empty bin dir on PATH: no devbox anywhere.
	emptyBin := filepath.Join(base, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", emptyBin)

	_, code, out, errOut := runEnvPrepareCLI(t, "--repo", repo)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if out != "" {
		t.Errorf("a failed preparation wrote stdout: %q", out)
	}
	if !strings.Contains(errOut, "devbox is not installed in this image") {
		t.Errorf("stderr = %q, want the not-installed message", errOut)
	}
}

// ---------------------------------------------------------------------------
// ADR-0093 §5: --gc-root roots the flake dev shell with `nix print-dev-env
// --profile <path>` so the node's GC keeps it; every other kind ignores the
// flag.

// TestEnvPrepareFlakeGcRootProfileArg pins the profile argv: with --gc-root
// the fake nix sees --profile <path> as the last two arguments.
func TestEnvPrepareFlakeGcRootProfileArg(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	binDir := filepath.Join(base, "bin")
	gcRoot := filepath.Join(base, "gcroots", "chat-abc")
	for _, d := range []string{repo, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "flake.nix"), []byte("{ devShells.default = ... }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	argsFile := filepath.Join(base, "nix-args.txt")
	writeFakeTool(t, binDir, "nix", fmt.Sprintf(`
printf '%%s\n' "$@" > %q
case "$1" in
  print-dev-env)
    printf '%%s' '{"variables":{"PATH":{"type":"exported","value":"/nix/store/abc123-go-1.22.5/bin:/usr/bin:/bin"}}}'
    ;;
  *)
    echo "nix: unexpected args: $@" >&2
    exit 2
    ;;
esac
`, argsFile))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH")+string(os.PathListSeparator)+"/usr/bin:/bin")

	res, code, _, errOut := runEnvPrepareCLI(t, "--repo", repo, "--gc-root", gcRoot)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, errOut)
	}
	if res.Kind != environment.KindFlake {
		t.Fatalf("kind = %q, want flake", res.Kind)
	}
	recorded, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("fake nix recorded no argv: %v", err)
	}
	want := "print-dev-env --json --no-write-lock-file --option accept-flake-config false --profile " + gcRoot
	if got := strings.Join(strings.Fields(string(recorded)), " "); got != want {
		t.Errorf("nix argv =\n%s\nwant\n%s", got, want)
	}
}

// TestEnvPrepareFlakeNoGcRootNoProfileArg: without the flag print-dev-env
// keeps today's argv — no --profile at all.
func TestEnvPrepareFlakeNoGcRootNoProfileArg(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	binDir := filepath.Join(base, "bin")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "flake.nix"), []byte("{ devShells.default = ... }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	argsFile := filepath.Join(base, "nix-args.txt")
	writeFakeTool(t, binDir, "nix", fmt.Sprintf(`
printf '%%s\n' "$@" > %q
case "$1" in
  print-dev-env)
    printf '%%s' '{"variables":{"PATH":{"type":"exported","value":"/nix/store/abc123-go-1.22.5/bin:/usr/bin:/bin"}}}'
    ;;
  *)
    echo "nix: unexpected args: $@" >&2
    exit 2
    ;;
esac
`, argsFile))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH")+string(os.PathListSeparator)+"/usr/bin:/bin")

	if _, code, _, errOut := runEnvPrepareCLI(t, "--repo", repo); code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, errOut)
	}
	recorded, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("fake nix recorded no argv: %v", err)
	}
	if strings.Contains(string(recorded), "--profile") {
		t.Errorf("nix argv carries --profile without the flag:\n%s", recorded)
	}
}

// TestEnvPrepareMiseIgnoresGcRoot: the mise kind keeps its own roots inside
// the repository's toolchain volume — --gc-root never reaches mise's argv.
func TestEnvPrepareMiseIgnoresGcRoot(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	dataDir := filepath.Join(base, "mise-data")
	binDir := filepath.Join(base, "bin")
	for _, d := range []string{repo, dataDir, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "mise.toml"), []byte("[tools]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	argsFile := filepath.Join(base, "mise-args.txt")
	goBin := filepath.Join(dataDir, "installs", "go", "1.24", "bin")
	writeFakeTool(t, binDir, "mise", fmt.Sprintf(`
printf '%%s\n' "$@" > %q
case "$1" in
  install) ;;
  env)
    printf '%%s' '{"PATH":"%s:/usr/bin:/bin"}'
    ;;
  ls)
    printf '%%s' '[]'
    ;;
esac
`, argsFile, goBin))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH")+string(os.PathListSeparator)+"/usr/bin:/bin")
	t.Setenv("MISE_DATA_DIR", dataDir)

	_, code, _, errOut := runEnvPrepareCLI(t, "--repo", repo, "--gc-root", filepath.Join(base, "gcroots", "chat-xyz"))
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, errOut)
	}
	recorded, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("fake mise recorded no argv: %v", err)
	}
	if strings.Contains(string(recorded), "--profile") || strings.Contains(string(recorded), "gcroots") {
		t.Errorf("mise argv carries the gc-root flag:\n%s", recorded)
	}
}

// TestEnvPrepareGcRootMustBeAbsoluteClean refuses a relative or unclean
// --gc-root with exit 1 and a clear stderr line, before anything runs.
func TestEnvPrepareGcRootMustBeAbsoluteClean(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "mise.toml"), []byte("[tools]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"relative/chat-1", "/abs/./chat-1", "/abs/x/../chat-1"} {
		_, code, out, errOut := runEnvPrepareCLI(t, "--repo", repo, "--gc-root", bad)
		if code != 1 {
			t.Errorf("gc-root %q: exit = %d, want 1", bad, code)
		}
		if out != "" {
			t.Errorf("gc-root %q: a refused flag wrote stdout: %q", bad, out)
		}
		if !strings.Contains(errOut, "--gc-root must be an absolute, clean path") {
			t.Errorf("gc-root %q: stderr = %q, want the clear refusal line", bad, errOut)
		}
	}
}

// TestScrubbedEnvKeepsTheSandboxProxy: the sandbox's proxy reaches the tool
// (without it every download is a direct connect Landlock refuses), while
// anything else from the process environment still does not.
func TestScrubbedEnvKeepsTheSandboxProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:41234")
	t.Setenv("https_proxy", "http://127.0.0.1:41234")
	t.Setenv("GH_TOKEN", "not-for-the-tool")
	env := scrubbedEnv(environment.KindMise, "/repo")
	joined := strings.Join(env, "\n")
	for _, want := range []string{"HTTPS_PROXY=http://127.0.0.1:41234", "https_proxy=http://127.0.0.1:41234", "MISE_SAFE=1"} {
		if !strings.Contains(joined, want) {
			t.Errorf("scrubbed env lacks %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "GH_TOKEN") {
		t.Errorf("scrubbed env carries GH_TOKEN:\n%s", joined)
	}
}

// TestApplyEnvPrepareHome: --home becomes the tools' HOME and leaves argv.
func TestApplyEnvPrepareHome(t *testing.T) {
	t.Setenv("HOME", "/launcher-home")
	t.Setenv("TMPDIR", "/tmp")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/10001")
	t.Setenv("XDG_STATE_HOME", "/launcher-home/.local/state")
	rest, err := applyEnvPrepareHome([]string{"--repo", "/r", "--home", "/chat/home", "--tmpdir", "/unit/scratch", "--override", "flake"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(rest, " "); got != "--repo /r --override flake" {
		t.Errorf("rest = %q", got)
	}
	if os.Getenv("HOME") != "/chat/home" {
		t.Errorf("HOME = %q", os.Getenv("HOME"))
	}
	if os.Getenv("TMPDIR") != "/unit/scratch" || os.Getenv("XDG_RUNTIME_DIR") != "/unit/scratch" {
		t.Errorf("TMPDIR = %q", os.Getenv("TMPDIR"))
	}
	if _, ok := os.LookupEnv("XDG_STATE_HOME"); ok {
		t.Errorf("XDG_STATE_HOME still set")
	}
	if _, err := applyEnvPrepareHome([]string{"--home", "relative"}); err == nil {
		t.Errorf("a relative --home was accepted")
	}
	if _, err := applyEnvPrepareHome([]string{"--tmpdir", "tmp"}); err == nil {
		t.Errorf("a relative --tmpdir was accepted")
	}
}

// TestProfileBinVersions: a devbox-style profile bin of symlinks into the
// store yields the packages' versions (environments run 48055274632).
func TestProfileBinVersions(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, "store")
	old := nixStoreDir
	nixStoreDir = store
	t.Cleanup(func() { nixStoreDir = old })
	for _, f := range []string{"abc-go-1.27.4/share/go/bin/go", "def-nodejs-24.22.3/bin/node", "def-nodejs-24.22.3/bin/npm"} {
		p := filepath.Join(store, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(root, "repo", ".devbox", "nix", "profile", "default", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"go":   "abc-go-1.27.4/share/go/bin/go",
		"node": "def-nodejs-24.22.3/bin/node",
		"npm":  "def-nodejs-24.22.3/bin/npm",
	} {
		if err := os.Symlink(filepath.Join(store, target), filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Symlink(filepath.Join(root, "missing"), filepath.Join(bin, "dangling"))
	got := nixStoreVersions([]string{bin, "/usr/bin"})
	if got["go"] != "1.27.4" || got["nodejs"] != "24.22.3" || len(got) != 2 {
		t.Errorf("versions = %v", got)
	}
}

// TestSplitStoreName follows Nix's parseDrvName and drops output suffixes.
func TestSplitStoreName(t *testing.T) {
	for in, want := range map[string][2]string{
		"abc-go-1.27.4":                    {"go", "1.27.4"},
		"abc-nodejs-slim-24.22.3-corepack": {"nodejs-slim", "24.22.3"},
		"abc-glibc-2.44-57-bin":            {"glibc", "2.44-57"},
		"abc-gcc-wrapper-16.2.0":           {"gcc-wrapper", "16.2.0"},
		"abc-python3-3.13.1":               {"python3", "3.13.1"},
		"abc-bash-5.3p20":                  {"bash", "5.3p20"},
	} {
		name, version, ok := splitStoreName(in)
		if !ok || name != want[0] || version != want[1] {
			t.Errorf("splitStoreName(%q) = %q %q %v, want %q %q", in, name, version, ok, want[0], want[1])
		}
	}
	for _, in := range []string{"abc-profile", "nodash", "abc-"} {
		if _, _, ok := splitStoreName(in); ok {
			t.Errorf("splitStoreName(%q) ok", in)
		}
	}
}

// devenv's preparation preloads the root-open shim when the image has it, and
// no other kind ever gets LD_PRELOAD.
func TestScrubbedEnvPreloadsTheRootShimForDevenvOnly(t *testing.T) {
	shim := filepath.Join(t.TempDir(), "nix-root-opath.so")
	if err := os.WriteFile(shim, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := devenvRootShim
	devenvRootShim = shim
	t.Cleanup(func() { devenvRootShim = old })

	has := func(env []string) bool {
		for _, kv := range env {
			if kv == "LD_PRELOAD="+shim {
				return true
			}
		}
		return false
	}
	if !has(scrubbedEnv(environment.KindDevenv, "/repo")) {
		t.Error("devenv preparation does not preload the root shim")
	}
	for _, k := range []environment.Kind{environment.KindMise, environment.KindToolVersions, environment.KindFlake, environment.KindDevbox} {
		for _, kv := range scrubbedEnv(k, "/repo") {
			if strings.HasPrefix(kv, "LD_PRELOAD=") {
				t.Errorf("%s preparation got %s", k, kv)
			}
		}
	}
	devenvRootShim = filepath.Join(t.TempDir(), "missing.so")
	if has(scrubbedEnv(environment.KindDevenv, "/repo")) {
		t.Error("LD_PRELOAD set although the shim is not installed")
	}
}

// TestEnvLineLogForwardsLinesAsTheyArrive: the tool's lines reach stderr while
// it runs (the worker's live tail reads them), prefixed; past the stream cap
// only a bounded tail is kept and flushed with a count of what was dropped.
func TestEnvLineLogForwardsLinesAsTheyArrive(t *testing.T) {
	var out bytes.Buffer
	l := &envLineLog{out: &out}
	_, _ = l.Write([]byte("copying path one\ncopying pa"))
	if got := out.String(); got != "env: copying path one\n" {
		t.Fatalf("after the first line, stderr = %q; want it forwarded at once", got)
	}
	_, _ = l.Write([]byte("th two\n"))
	if !strings.HasSuffix(out.String(), "env: copying path two\n") {
		t.Fatalf("a line split across writes was not forwarded whole: %q", out.String())
	}

	out.Reset()
	l = &envLineLog{out: &out}
	for i := 0; i < envLineStreamCap+envLineLogCap+5; i++ {
		fmt.Fprintf(l, "line %d\n", i)
	}
	if n := strings.Count(out.String(), "\n"); n != envLineStreamCap {
		t.Fatalf("forwarded %d lines before the cap, want %d", n, envLineStreamCap)
	}
	l.flush(&out)
	s := out.String()
	if !strings.Contains(s, "env: … 5 lines not shown\n") {
		t.Errorf("flush did not say how many lines were dropped")
	}
	want := fmt.Sprintf("env: line %d\n", envLineStreamCap+envLineLogCap+4)
	if !strings.HasSuffix(s, want) {
		t.Errorf("flush did not end with the last line %q", want)
	}
}
