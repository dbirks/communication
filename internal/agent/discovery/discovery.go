// Package discovery answers one question cheaply and truthfully: which
// coding-agent harnesses are installed on this machine, whether their ACP
// adapter answers an `initialize` handshake, and whether the harness looks
// signed in.
//
// Nothing here talks to a model and nothing here touches the network. The
// probes are: path resolution, `<bin> --version` under a short timeout, one
// ACP `initialize` request per found adapter, and a stat/JSON-key-presence
// check on the harness's own credential file. `communication doctor --acp`
// spends two real paid turns per agent to prove a session works (L-D5 in
// docs/goals/local-first-and-visuals.md); discovery is the free layer that
// says what is on disk before anyone pays for that.
//
// Truthfulness rules this package is built around:
//
//   - State and SignIn are orthogonal. An installed-but-not-signed-in agent is
//     not broken and an agent whose adapter never answered is not "failed" —
//     it is ACPUnknown, so the UI can say "we could not tell" instead of
//     lying in either direction.
//   - Detail never carries an environment value or a file body. The probes
//     read only key names and exit statuses for exactly that reason.
//   - The child environment is built from scratch (PATH and HOME): ADR-0019 D4
//     forbids handing a discovered adapter the worker's credentials by
//     inheritance, and a discovery probe has no business holding any.
//
// The catalog is the built-in launcher registry (internal/agent/acp), so the
// ids stay `claude`, `codex`, `pi`. Wiring this into doctor, the worker or the
// first-run UI is deliberately not done here.
package discovery

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/dbirks/communication/internal/agent/acp"
)

// State is what discovery can assert about one agent's local availability.
type State string

const (
	// NotInstalled means neither the harness CLI nor its ACP adapter could be
	// found on disk.
	NotInstalled State = "not_installed"
	// Found means the harness or the adapter is on disk and its version was
	// read, but no ACP handshake has been observed (typically: the adapter is
	// not installed yet).
	Found State = "found"
	// ACPOK means the adapter was spawned and answered `initialize`.
	ACPOK State = "acp_ok"
	// ACPFailed means the adapter was spawned and `initialize` errored, the
	// process exited non-zero, or it answered with a JSON-RPC error.
	ACPFailed State = "acp_failed"
	// ACPUnknown means the probe timed out. It is never reported as broken:
	// a slow or silent adapter is an unprobed adapter, not a failing one.
	ACPUnknown State = "acp_unknown"
)

// SignIn is the orthogonal "does this harness have credentials" fact.
type SignIn string

const (
	// SignedIn means the harness's own credential store is present.
	SignedIn SignIn = "signed_in"
	// NotSignedIn means the probe is conclusive and found no credentials.
	NotSignedIn SignIn = "not_signed_in"
	// SignInUnknown means discovery has no reliable local probe for this
	// harness (or the probe could not run).
	SignInUnknown SignIn = "unknown"
)

// Agent is one catalog entry as observed on this machine.
type Agent struct {
	// ID is the launcher id: "claude", "codex" or "pi".
	ID string
	// Harness is the resolved absolute path of the user CLI (claude/codex/pi),
	// or "" when it was not found.
	Harness string
	// HarnessVersion is the first version token `<harness> --version` printed,
	// or "" when the CLI was absent or did not answer in time.
	HarnessVersion string
	// Adapter is the resolved absolute path of the ACP adapter executable
	// (claude-agent-acp, codex-acp, pi-acp), or "" when it was not found.
	Adapter string
	// State is the ACP availability state above.
	State State
	// SignIn is the credential state above.
	SignIn SignIn
	// SignInHint is the exact command a human runs to sign in, e.g.
	// "claude auth login". It is a hint, not a probe result.
	SignInHint string
	// InstallHint is the exact command that installs the missing adapter, e.g.
	// "npm i -g @agentclientprotocol/claude-agent-acp".
	InstallHint string
	// ProtocolVersion is `result.protocolVersion` from the observed
	// initialize response, 0 when no response was parsed.
	ProtocolVersion int
	// AgentInfo is the `result.agentInfo` name and version from the observed
	// initialize response, "" when no response was parsed.
	AgentInfo string
	// Detail is a short human-readable reason for State/SignIn. It never
	// contains an environment value or the contents of any file.
	Detail string
}

// Options tunes discovery. The zero value probes this machine.
type Options struct {
	// LookPath resolves a bare command name against PATH. Default
	// exec.LookPath.
	LookPath func(string) (string, error)
	// Home is the user home whose config directories are checked for
	// credentials and for the known-location scan. Default os.UserHomeDir.
	Home string
	// Extra names additional directories to scan for binaries. They are also
	// appended to the probe child's PATH so an adapter that shells out to its
	// own harness finds it.
	Extra []string
	// Timeout bounds each probe (version and ACP handshake alike). Default 5s;
	// the version probe uses half of it, capped at 2s.
	Timeout time.Duration
	// Env is the complete environment handed to probe children. Default: PATH
	// and HOME only, built from scratch — credential values are never
	// forwarded (ADR-0019 D4).
	Env []string
}

// Defaults for Options.
const (
	defaultProbeTimeout = 5 * time.Second
	defaultVersionCap   = 2 * time.Second
	// teardownGrace is how long a probed adapter gets to exit on its own after
	// we close its stdin, before its process group is killed.
	teardownGrace = time.Second
)

// candidate is one catalog row: what to look for and what to say about it.
type candidate struct {
	id          string
	harnessBin  string
	adapterExec string
	signInHint  string
	installHint string
}

// Discover probes the catalog and returns one Agent per entry, in catalog
// order (claude, codex, pi). Probes run in parallel and the call returns once
// all of them have a verdict or ctx is done; a cancelled context yields the
// honest unknown states rather than an error.
func Discover(ctx context.Context, opt Options) []Agent {
	o := opt.normalize()
	cats := catalog()

	out := make([]Agent, len(cats))
	var wg sync.WaitGroup
	for i, c := range cats {
		wg.Add(1)
		go func(i int, c candidate) {
			defer wg.Done()
			out[i] = o.probe(ctx, c)
		}(i, c)
	}
	wg.Wait()
	return out
}

// normalize fills in the documented defaults.
func (o Options) normalize() Options {
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.Home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			o.Home = h
		}
	}
	if o.Timeout <= 0 {
		o.Timeout = defaultProbeTimeout
	}
	if len(o.Env) == 0 {
		o.Env = o.defaultEnv()
	}
	return o
}

// defaultEnv builds the child environment from scratch: PATH (the process
// PATH plus every directory discovery scans, so a found-but-off-PATH adapter
// can still reach its harness) and HOME. Nothing else — no token, no database
// URL, no proxy credentials.
func (o Options) defaultEnv() []string {
	path := os.Getenv("PATH")
	for _, dir := range o.searchDirs() {
		if dir == "" {
			continue
		}
		if path == "" {
			path = dir
		} else {
			path += string(os.PathListSeparator) + dir
		}
	}
	env := make([]string, 0, 2)
	if path != "" {
		env = append(env, "PATH="+path)
	}
	if o.Home != "" {
		env = append(env, "HOME="+o.Home)
	}
	return env
}

// knownDirs are the fixed install locations scanned when PATH does not know
// the binary. A fixed allowlist, not a walk of PATH: the point is to find the
// common npm/brew/local installs, not to invent a PATH.
func (o Options) knownDirs() []string {
	if o.Home == "" {
		return []string{"/usr/local/bin", "/opt/homebrew/bin"}
	}
	return []string{
		filepath.Join(o.Home, ".local", "bin"),
		filepath.Join(o.Home, ".claude", "local"),
		filepath.Join(o.Home, ".npm-global", "bin"),
		"/usr/local/bin",
		"/opt/homebrew/bin",
		filepath.Join(o.Home, ".bun", "bin"),
	}
}

// searchDirs is the directory list used for the fallback scan and for the
// probe child's PATH: operator-supplied extras first (an explicit override
// should win), then the fixed known locations.
func (o Options) searchDirs() []string {
	dirs := make([]string, 0, len(o.Extra)+6)
	for _, d := range o.Extra {
		if d != "" {
			dirs = append(dirs, d)
		}
	}
	return append(dirs, o.knownDirs()...)
}

// catalog builds the candidate rows from the launcher registry, so adapter
// executable names and install hints cannot drift from internal/agent/acp.
func catalog() []candidate {
	hints := map[string]string{
		// Verified against the CLIs installed on the probe host (2026-12-13):
		// `claude auth login`, `codex login`, `pi auth login <provider>`.
		"claude": "claude auth login",
		"codex":  "codex login",
		"pi":     "pi auth login <provider>",
	}
	ids := []string{"claude", "codex", "pi"}
	cats := make([]candidate, 0, len(ids))
	for _, id := range ids {
		l, ok := acp.LookupLauncher(id)
		if !ok {
			continue
		}
		c := candidate{
			id:          id,
			harnessBin:  id,
			adapterExec: l.Executable,
			signInHint:  hints[id],
		}
		if l.Package != "" {
			c.installHint = "npm i -g " + l.Package
		}
		cats = append(cats, c)
	}
	return cats
}
