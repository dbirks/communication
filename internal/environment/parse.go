package environment

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// envNameRE is the shape of a shell environment variable name.
var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// credentialRE matches names that end (case-insensitively) in token,
// secret, password or key. A repository must not set credentials through
// its toolchain environment.
var credentialRE = regexp.MustCompile(`(?i)(token|secret|password|key)$`)

// envDenylist are names the harness or shell owns; a repository value must
// never reach the agent.
var envDenylist = map[string]bool{
	"HOME":            true,
	"PWD":             true,
	"OLDPWD":          true,
	"SHLVL":           true,
	"TERM":            true,
	"USER":            true,
	"LOGNAME":         true,
	"SHELL":           true,
	"TMPDIR":          true,
	"TMP":             true,
	"TEMP":            true,
	"TEMPDIR":         true,
	"_":               true,
	"HOSTNAME":        true,
	"NIX_BUILD_TOP":   true,
	"NIX_BUILD_CORES": true,
	"NIX_LOG_FD":      true,
	// NIX_STORE is deliberately allowed: nixpkgs' cc-wrapper (gcc, used by
	// cgo) aborts with "NIX_STORE: unbound variable" without it (production
	// chat 01a2562d), and it only names the store path the agent already
	// reads.
	"SOURCE_DATE_EPOCH": true,
	// The cc-wrapper's build-purity check reads NIX_BUILD_TOP, which only a
	// nix build sets: in a dev shell it aborts cgo ("NIX_BUILD_TOP: unbound
	// variable", production chat 01a2564d). The check is a build-sandbox
	// concern, so the agent's environment does not turn it on.
	"NIX_ENFORCE_PURITY": true,
	"IN_NIX_SHELL":       true,
	"builder":            true,
	"out":                true,
	"outputs":            true,
	"stdenv":             true,
	"shellHook":          true,
	"phases":             true,
	// Loader, shell-startup, proxy and git hooks: a repository must not be
	// able to inject code into the agent's processes or route around the
	// sandbox's egress proxy through its environment file.
	"LD_PRELOAD": true, "LD_AUDIT": true, "LD_LIBRARY_PATH": true,
	"BASH_ENV": true, "ENV": true, "PROMPT_COMMAND": true, "NODE_OPTIONS": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
	"http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true,
	"GIT_SSH": true, "GIT_SSH_COMMAND": true, "GIT_ASKPASS": true, "SSH_ASKPASS": true,
	"GIT_EXEC_PATH": true, "GIT_CONFIG_GLOBAL": true, "GIT_CONFIG_SYSTEM": true, "GIT_CONFIG_COUNT": true,
}

// ParseMiseEnvJSON parses `mise env --json`, a flat JSON object of string
// values, into safe PATH prepends and environment variables. Values that
// are not strings are skipped.
func ParseMiseEnvJSON(b []byte, basePath string) ([]string, map[string]string, error) {
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, nil, fmt.Errorf("environment: parse mise env json: %w", err)
	}
	vals := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			vals[k] = s
		}
	}
	pathEntries, env := normalize(basePath, vals)
	return pathEntries, env, nil
}

// ParseNixDevEnvJSON parses `nix print-dev-env --json`. Only variables of
// type "exported" with a string value are taken; "var", "array" and
// "associative" entries are ignored.
func ParseNixDevEnvJSON(b []byte, basePath string) ([]string, map[string]string, error) {
	var raw struct {
		Variables map[string]struct {
			Type  string `json:"type"`
			Value any    `json:"value"`
		} `json:"variables"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, nil, fmt.Errorf("environment: parse nix dev env json: %w", err)
	}
	vals := map[string]string{}
	for name, v := range raw.Variables {
		if v.Type != "exported" {
			continue
		}
		if s, ok := v.Value.(string); ok {
			vals[name] = s
		}
	}
	pathEntries, env := normalize(basePath, vals)
	return pathEntries, env, nil
}

// ParseDevboxShellenv parses `devbox shellenv` output: lines of the form
// export NAME="value"; with \" \\ \$ escapes in double quotes, or
// single-quoted values. Any other line (comments, hash -r, functions,
// unquoted assignments) is ignored. The script is never executed.
func ParseDevboxShellenv(b []byte, basePath string) ([]string, map[string]string, error) {
	vals := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "export ") {
			continue
		}
		rest := strings.TrimPrefix(line, "export ")
		eq := strings.IndexByte(rest, '=')
		if eq <= 0 {
			continue
		}
		name := rest[:eq]
		if !envNameRE.MatchString(name) {
			continue
		}
		value, ok := parseQuoted(rest[eq+1:])
		if !ok {
			continue
		}
		vals[name] = value
	}
	pathEntries, env := normalize(basePath, vals)
	return pathEntries, env, nil
}

// ParseEnvNUL parses NUL-separated NAME=value pairs (from
// `devenv shell -- env -0`). Pairs without a usable name are dropped.
func ParseEnvNUL(b []byte, basePath string) ([]string, map[string]string, error) {
	vals := map[string]string{}
	for _, part := range strings.Split(string(b), "\x00") {
		if part == "" {
			continue
		}
		eq := strings.IndexByte(part, '=')
		if eq <= 0 {
			continue
		}
		name := part[:eq]
		if !envNameRE.MatchString(name) {
			continue
		}
		vals[name] = part[eq+1:]
	}
	pathEntries, env := normalize(basePath, vals)
	return pathEntries, env, nil
}

// parseQuoted parses one shell-quoted value: double-quoted with \" \\ and
// \$ escapes, or single-quoted verbatim. ok is false for unquoted or
// unterminated values.
func parseQuoted(s string) (string, bool) {
	if s == "" {
		return "", false
	}
	quote := s[0]
	if quote != '"' && quote != '\'' {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == quote {
			return b.String(), true
		}
		if quote == '"' && c == '\\' && i+1 < len(s) {
			if n := s[i+1]; n == '"' || n == '\\' || n == '$' {
				b.WriteByte(n)
				i++
				continue
			}
		}
		b.WriteByte(c)
	}
	return "", false // unterminated quote
}

// normalize applies the shared PATH diff and variable filtering used by
// every parser. PATH entries not already in basePath, absolute and
// non-empty become pathEntries (order kept, deduped). Env excludes PATH,
// the denylist, COMMUNICATION_-prefixed and credential-looking names,
// names that do not look like shell variable names, and values containing
// NUL.
func normalize(basePath string, vals map[string]string) ([]string, map[string]string) {
	base := make(map[string]bool, 8)
	for _, e := range strings.Split(basePath, ":") {
		if e != "" {
			base[e] = true
		}
	}

	pathEntries := []string{}
	if p, ok := vals["PATH"]; ok {
		seen := make(map[string]bool, 8)
		for _, e := range strings.Split(p, ":") {
			if e == "" || !filepath.IsAbs(e) || base[e] || seen[e] {
				continue
			}
			seen[e] = true
			pathEntries = append(pathEntries, e)
		}
	}

	env := make(map[string]string, len(vals))
	for name, value := range vals {
		if name == "PATH" || envDenied(name) || !envNameRE.MatchString(name) || strings.ContainsRune(value, '\x00') {
			continue
		}
		env[name] = value
	}
	return pathEntries, env
}

// Sanitize re-applies every rule the parsers apply to a Result that crossed a
// trust boundary (the env-prepare child ran repository code, and a cache file
// can be edited): PATH entries must be absolute, clean and colon-free; env
// names must be valid and not denied, values NUL-free; read-only grants are
// recomputed from the PATH entries under roots and never taken as given.
func Sanitize(res Result, roots ...string) Result {
	var path []string
	seen := map[string]bool{}
	for _, e := range res.PathEntries {
		if e == "" || !filepath.IsAbs(e) || strings.ContainsAny(e, ":\x00\n") {
			continue
		}
		e = filepath.Clean(e)
		if !seen[e] {
			seen[e] = true
			path = append(path, e)
		}
	}
	env := map[string]string{}
	for k, v := range res.Env {
		if k == "PATH" || !envNameRE.MatchString(k) || envDenied(k) || strings.ContainsRune(v, 0) {
			continue
		}
		env[k] = v
	}
	res.PathEntries = path
	res.Env = env
	res.ReadOnlyDirs = ToolchainDirs(path, roots...)
	// Reported hosts are never trusted: the agent's registry hosts come from
	// the worker's own table, keyed by the tools that resolved.
	res.EgressHosts = AgentEgressHosts(res.Versions)
	return res
}

// envDenied reports whether a name must never reach the agent.
func envDenied(name string) bool {
	return envDenylist[name] || strings.HasPrefix(name, "COMMUNICATION_") || strings.HasPrefix(name, "GIT_CONFIG_") ||
		credentialRE.MatchString(name)
}

// ToolchainDirs derives the read-only toolchain directories for an agent
// from PATH entries: "/nix/store" once when any entry starts with
// /nix/store/, and for each entry under one of roots (the toolchain caches,
// e.g. the mise data dir) the parent of its bin directory
// (/data/mise/installs/go/1.24/bin -> /data/mise/installs/go/1.24).
//
// Every other entry is dropped: PATH is written by the repository's own
// environment file, and a grant derived from an arbitrary entry
// ("/data/workspaces/bin" -> "/data/workspaces") would hand the agent read
// access to every other chat. Order is kept and duplicates removed.
func ToolchainDirs(pathEntries []string, roots ...string) []string {
	dirs := []string{}
	seen := make(map[string]bool, len(pathEntries))
	add := func(d string) {
		if d == "" || d == "." || seen[d] {
			return
		}
		seen[d] = true
		dirs = append(dirs, d)
	}
	under := func(p string) bool {
		for _, r := range roots {
			r = filepath.Clean(r)
			if r == "/" || r == "." || r == "" {
				continue
			}
			if p == r || strings.HasPrefix(p, r+"/") {
				return true
			}
		}
		return false
	}
	for _, e := range pathEntries {
		e = filepath.Clean(e)
		if strings.HasPrefix(e, "/nix/store/") {
			add("/nix/store")
			continue
		}
		if !under(e) {
			continue
		}
		d := filepath.Dir(e)
		if strings.HasSuffix(e, "/bin") {
			d = e[:len(e)-len("/bin")]
		}
		if under(d) {
			add(d)
		}
	}
	return dirs
}
