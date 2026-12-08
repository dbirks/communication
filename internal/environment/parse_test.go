package environment

import (
	"reflect"
	"testing"
)

const basePATH = "/usr/local/bin:/usr/bin:/bin"

func TestParseMiseEnvJSON(t *testing.T) {
	realistic := `{
  "GOBIN": "/data/mise/installs/go/1.24.4/bin",
  "GOFLAGS": "",
  "GOPATH": "/data/mise/gopath",
  "GOTOOLCHAIN": "go1.24.4",
  "MISE_DATA_DIR": "/data/mise",
  "PATH": "/data/mise/installs/go/1.24.4/bin:/data/mise/shims:/usr/local/bin:/usr/bin:/bin",
  "PYTHONPATH": "/opt/conda/lib/python3.12/site-packages"
}`
	pathEntries, env, err := ParseMiseEnvJSON([]byte(realistic), basePATH)
	if err != nil {
		t.Fatalf("ParseMiseEnvJSON: %v", err)
	}
	wantPaths := []string{"/data/mise/installs/go/1.24.4/bin", "/data/mise/shims"}
	if !reflect.DeepEqual(pathEntries, wantPaths) {
		t.Errorf("pathEntries = %v, want %v", pathEntries, wantPaths)
	}
	wantEnv := map[string]string{
		"GOBIN":         "/data/mise/installs/go/1.24.4/bin",
		"GOFLAGS":       "",
		"GOPATH":        "/data/mise/gopath",
		"GOTOOLCHAIN":   "go1.24.4",
		"MISE_DATA_DIR": "/data/mise",
		"PYTHONPATH":    "/opt/conda/lib/python3.12/site-packages",
	}
	if !reflect.DeepEqual(env, wantEnv) {
		t.Errorf("env = %v, want %v", env, wantEnv)
	}
	if _, ok := env["PATH"]; ok {
		t.Error("PATH must never be set on the agent")
	}
}

func TestParseMiseEnvJSONDropsDenylisted(t *testing.T) {
	in := `{
  "GITHUB_TOKEN": "ghp_secret",
  "AWS_SECRET_ACCESS_KEY": "wJalrXUtnFEMI",
  "COMMUNICATION_X": "1",
  "HOME": "/home/agent",
  "TERM": "xterm-256color",
  "GOOD": "yes"
}`
	_, env, err := ParseMiseEnvJSON([]byte(in), basePATH)
	if err != nil {
		t.Fatalf("ParseMiseEnvJSON: %v", err)
	}
	if !reflect.DeepEqual(env, map[string]string{"GOOD": "yes"}) {
		t.Errorf("env = %v, want only GOOD", env)
	}
}

func TestParseMiseEnvJSONEdgeCases(t *testing.T) {
	// Duplicates and relative entries are handled; base entries dropped.
	pathEntries, env, err := ParseMiseEnvJSON([]byte(`{"PATH":"/a/bin:/a/bin:relative/d:/usr/bin"}`), basePATH)
	if err != nil {
		t.Fatal(err)
	}
	if len(env) != 0 {
		t.Errorf("env = %v, want empty", env)
	}
	if !reflect.DeepEqual(pathEntries, []string{"/a/bin"}) {
		t.Errorf("pathEntries = %v, want [/a/bin]", pathEntries)
	}

	// No PATH at all: no path entries, vars still parsed.
	pathEntries, env, err = ParseMiseEnvJSON([]byte(`{"A": "b"}`), basePATH)
	if err != nil {
		t.Fatal(err)
	}
	if len(pathEntries) != 0 || !reflect.DeepEqual(env, map[string]string{"A": "b"}) {
		t.Errorf("got %v %v", pathEntries, env)
	}

	// Non-string values are skipped.
	_, env, err = ParseMiseEnvJSON([]byte(`{"A": 1, "B": ["x"], "C": "c"}`), basePATH)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(env, map[string]string{"C": "c"}) {
		t.Errorf("env = %v, want only C", env)
	}

	// Invalid JSON is an error.
	if _, _, err = ParseMiseEnvJSON([]byte(`not json`), basePATH); err == nil {
		t.Error("expected error for invalid json")
	}
}

func TestParseNixDevEnvJSON(t *testing.T) {
	realistic := `{
  "shell": "bash",
  "shellHook": "export __NIXpkgs=/nix/store/x; hash -r",
  "variables": {
    "PATH": {"type": "exported", "value": "/nix/store/8f1k-nodejs-22.11.0/bin:/nix/store/2abc-pnpm-9.15.0/bin:/usr/local/bin:/usr/bin:/bin"},
    "NODE_ENV": {"type": "exported", "value": "development"},
    "NIXOS_CONFIG": {"type": "exported", "value": "/etc/nixos/configuration.nix"},
    "HOME": {"type": "exported", "value": "/home/10001"},
    "SECRET_KEY": {"type": "exported", "value": "s3cr3t"},
    "GITHUB_TOKEN": {"type": "exported", "value": "ghp_x"},
    "COMMUNICATION_X": {"type": "exported", "value": "1"},
    "INHERITED_VAR": {"type": "var", "value": "keep-out"},
    "BUILD_PATHS": {"type": "array", "value": ["/nix/store/x"]},
    "ENV_CONFIG": {"type": "associative", "value": {"k": "v"}},
    "builder": {"type": "exported", "value": "stdenv"},
    "out": {"type": "exported", "value": "/nix/store/xyz"}
  }
}`
	pathEntries, env, err := ParseNixDevEnvJSON([]byte(realistic), basePATH)
	if err != nil {
		t.Fatalf("ParseNixDevEnvJSON: %v", err)
	}
	wantPaths := []string{"/nix/store/8f1k-nodejs-22.11.0/bin", "/nix/store/2abc-pnpm-9.15.0/bin"}
	if !reflect.DeepEqual(pathEntries, wantPaths) {
		t.Errorf("pathEntries = %v, want %v", pathEntries, wantPaths)
	}
	wantEnv := map[string]string{"NODE_ENV": "development", "NIXOS_CONFIG": "/etc/nixos/configuration.nix"}
	if !reflect.DeepEqual(env, wantEnv) {
		t.Errorf("env = %v, want %v", env, wantEnv)
	}
	if got := ToolchainDirs(pathEntries, "/data/mise"); !reflect.DeepEqual(got, []string{"/nix/store"}) {
		t.Errorf("ToolchainDirs = %v, want [/nix/store]", got)
	}
}

func TestParseNixDevEnvJSONEdgeCases(t *testing.T) {
	// Missing variables: empty, no error.
	pathEntries, env, err := ParseNixDevEnvJSON([]byte(`{"shell": "bash"}`), basePATH)
	if err != nil || len(pathEntries) != 0 || len(env) != 0 {
		t.Errorf("got %v %v %v", pathEntries, env, err)
	}
	// Invalid json and wrong top-level type are errors.
	if _, _, err := ParseNixDevEnvJSON([]byte(`{`), basePATH); err == nil {
		t.Error("expected error for invalid json")
	}
	if _, _, err := ParseNixDevEnvJSON([]byte(`["variables"]`), basePATH); err == nil {
		t.Error("expected error for non-object top level")
	}
	// "exported" with a non-string value is skipped.
	_, env, err = ParseNixDevEnvJSON([]byte(`{"variables":{"N":{"type":"exported","value":3},"S":{"type":"exported","value":"ok"}}}`), basePATH)
	if err != nil || !reflect.DeepEqual(env, map[string]string{"S": "ok"}) {
		t.Errorf("got %v %v", env, err)
	}
}

func TestParseDevboxShellenv(t *testing.T) {
	realistic := `hash -r
export DB_DRIVER="postgres";
export DB_HOST="db.internal:5432";
export GREETING="say \"hi\" now";
export WIN_PATH="C:\\Users\\dev";
export BUDGET="costs \$5";
export SINGLE='raw value';
export UNQUOTED=plain;
export BAD NAME="x";
export GITHUB_TOKEN="ghp_x";
export AWS_SECRET_ACCESS_KEY="wJalrXUtnFEMI";
export COMMUNICATION_X="1";
export TERM="xterm-256color";
export PATH="/data/devbox/pkgs/nodejs-22.11.0/bin:/data/devbox/pkgs/pnpm-9.15.0/bin:/usr/local/bin:/usr/bin:/bin";
myfunc() { echo hi; }
# a comment
export UNTERMINATED="oops
`
	pathEntries, env, err := ParseDevboxShellenv([]byte(realistic), basePATH)
	if err != nil {
		t.Fatalf("ParseDevboxShellenv: %v", err)
	}
	wantPaths := []string{"/data/devbox/pkgs/nodejs-22.11.0/bin", "/data/devbox/pkgs/pnpm-9.15.0/bin"}
	if !reflect.DeepEqual(pathEntries, wantPaths) {
		t.Errorf("pathEntries = %v, want %v", pathEntries, wantPaths)
	}
	wantEnv := map[string]string{
		"DB_DRIVER": "postgres",
		"DB_HOST":   "db.internal:5432",
		"GREETING":  `say "hi" now`,
		"WIN_PATH":  `C:\Users\dev`,
		"BUDGET":    "costs $5",
		"SINGLE":    "raw value",
	}
	if !reflect.DeepEqual(env, wantEnv) {
		t.Errorf("env = %v, want %v", env, wantEnv)
	}

	// Empty input is fine.
	pathEntries, env, err = ParseDevboxShellenv([]byte(""), basePATH)
	if err != nil || len(pathEntries) != 0 || len(env) != 0 {
		t.Errorf("empty input: got %v %v %v", pathEntries, env, err)
	}
}

func TestParseEnvNUL(t *testing.T) {
	in := "PATH=/data/devenv/installs/go/1.24.4/bin:/data/devenv/installs/python/3.12.3/bin:/usr/local/bin:/usr/bin:/bin\x00GOOS=linux\x00OLDPWD=/workspace\x00MY PASSWORD=no\x00API_TOKEN=tok\x00GREETING=hello\x00"
	pathEntries, env, err := ParseEnvNUL([]byte(in), basePATH)
	if err != nil {
		t.Fatalf("ParseEnvNUL: %v", err)
	}
	wantPaths := []string{"/data/devenv/installs/go/1.24.4/bin", "/data/devenv/installs/python/3.12.3/bin"}
	if !reflect.DeepEqual(pathEntries, wantPaths) {
		t.Errorf("pathEntries = %v, want %v", pathEntries, wantPaths)
	}
	wantEnv := map[string]string{"GOOS": "linux", "GREETING": "hello"}
	if !reflect.DeepEqual(env, wantEnv) {
		t.Errorf("env = %v, want %v", env, wantEnv)
	}

	// No NULs at all still parses a single pair; empty input is empty.
	_, env, err = ParseEnvNUL([]byte("A=b"), basePATH)
	if err != nil || !reflect.DeepEqual(env, map[string]string{"A": "b"}) {
		t.Errorf("got %v %v", env, err)
	}
	pathEntries, env, err = ParseEnvNUL([]byte(""), basePATH)
	if err != nil || len(pathEntries) != 0 || len(env) != 0 {
		t.Errorf("empty: got %v %v %v", pathEntries, env, err)
	}
}

func TestNormalizeDenylist(t *testing.T) {
	vals := map[string]string{
		"HOME":               "/h",
		"PWD":                "/p",
		"OLDPWD":             "/o",
		"SHLVL":              "1",
		"TERM":               "xterm",
		"USER":               "agent",
		"LOGNAME":            "agent",
		"SHELL":              "/bin/sh",
		"TMPDIR":             "/tmp/x",
		"TMP":                "/tmp",
		"TEMP":               "/tmp",
		"TEMPDIR":            "/tmp",
		"_":                  "/bin/sh",
		"HOSTNAME":           "node",
		"NIX_BUILD_TOP":      "/b",
		"NIX_BUILD_CORES":    "4",
		"NIX_LOG_FD":         "3",
		"NIX_STORE":          "/nix/store",
		"NIX_ENFORCE_PURITY": "1",
		"SOURCE_DATE_EPOCH":  "1",
		"IN_NIX_SHELL":       "impure",
		"builder":            "stdenv",
		"out":                "/nix/store/x",
		"outputs":            "out",
		"stdenv":             "1",
		"shellHook":          "echo",
		"phases":             "installPhase",
		"COMMUNICATION_X":    "1",
		"COMMUNICATION":      "1",   // prefix is COMMUNICATION_, exact name is fine
		"SSH_KEY":            "pem", // case-insensitive key$
		"MyPassword":         "x",
		"BAD NAME":           "x", // not a variable name
		"OK_VAR":             "yes",
	}
	_, env := normalize(basePATH, vals)
	want := map[string]string{"COMMUNICATION": "1", "NIX_STORE": "/nix/store", "OK_VAR": "yes"}
	if !reflect.DeepEqual(env, want) {
		t.Fatalf("env = %v, want %v", env, want)
	}
}

func TestToolchainDirs(t *testing.T) {
	tests := []struct {
		name  string
		input []string
		want  []string
	}{
		{"nix and mise, dedup",
			[]string{"/data/mise/installs/go/1.24.4/bin", "/nix/store/8f1k-nodejs-22.11.0/bin", "/data/mise/installs/go/1.24.4/bin", "/nix/store/2abc-pnpm-9.15.0/bin"},
			[]string{"/data/mise/installs/go/1.24.4", "/nix/store"}},
		{"no nix store", []string{"/data/mise/installs/go/1.24.4/bin", "/data/mise/shims"},
			[]string{"/data/mise/installs/go/1.24.4", "/data/mise"}},
		{"nix store path without bin", []string{"/nix/store/8f1k-nodejs-22.11.0/bin"},
			[]string{"/nix/store"}},
		{"empty", nil, []string{}},
		{"entries outside the toolchain roots give no grant",
			[]string{"/data/workspaces/bin", "/usr/local/sbin", "/", "/data/mise/../workspaces/x/bin"},
			[]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ToolchainDirs(tt.input, "/data/mise"); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ToolchainDirs(%v) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestEnvNameAndCredentialPatterns(t *testing.T) {
	for _, name := range []string{"GITHUB_TOKEN", "api_secret", "PASSWORD", "SSH_KEY", "MyKey",
		"LD_PRELOAD", "HTTPS_PROXY", "no_proxy", "GIT_SSH_COMMAND", "GIT_CONFIG_KEY_0", "BASH_ENV"} {
		if !envDenied(name) {
			t.Errorf("%s should be denied", name)
		}
	}
	// Names that merely contain, but do not end in, the words are allowed.
	for _, name := range []string{"TOKENS2", "MONK_EY", "GOFLAGS", "KEYS", "secretly"} {
		if envDenied(name) {
			t.Errorf("%s should not be denied", name)
		}
	}
	for _, name := range []string{"COMMUNICATION_HOME", "COMMUNICATION_"} {
		if !envDenied(name) {
			t.Errorf("%s should be denied (COMMUNICATION_ prefix)", name)
		}
	}
}

func TestSanitizeNeverTrustsAnAnswersGrantsOrEnv(t *testing.T) {
	in := Result{
		PathEntries:  []string{"/toolchains/mise/installs/go/1.27/bin", "relative/bin", "/a:/b", "/nix/store/x-go-1.27/bin"},
		Env:          map[string]string{"GOFLAGS": "-mod=mod", "GITHUB_TOKEN": "x", "LD_PRELOAD": "/x.so", "PATH": "/evil", "bad-name": "1"},
		ReadOnlyDirs: []string{"/data/workspaces", "/"},
	}
	out := Sanitize(in, "/toolchains")
	if !reflect.DeepEqual(out.PathEntries, []string{"/toolchains/mise/installs/go/1.27/bin", "/nix/store/x-go-1.27/bin"}) {
		t.Errorf("PathEntries = %v", out.PathEntries)
	}
	if !reflect.DeepEqual(out.Env, map[string]string{"GOFLAGS": "-mod=mod"}) {
		t.Errorf("Env = %v", out.Env)
	}
	if !reflect.DeepEqual(out.ReadOnlyDirs, []string{"/toolchains/mise/installs/go/1.27", "/nix/store"}) {
		t.Errorf("ReadOnlyDirs = %v, want recomputed toolchain dirs only", out.ReadOnlyDirs)
	}
}
